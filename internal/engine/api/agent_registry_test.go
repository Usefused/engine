package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// agentPostgresFixture isolates every run in a disposable schema and never falls back to a production DSN.
func agentPostgresFixture(t *testing.T) (context.Context, store.Store, store.ConfigRepository, *pgxpool.Pool, accesscontrol.Actor) {
	t.Helper()
	dsn := os.Getenv("FUSED_AGENT_TEST_DATABASE_URL")
	// Database integration is opt-in and requires an explicitly selected local test database.
	if dsn == "" {
		t.Skip("FUSED_AGENT_TEST_DATABASE_URL is required for isolated agent integration tests")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	schema := "agent_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	// The generated identifier contains only ASCII letters/digits and cannot inject SQL.
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); admin.Close() })
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	pool, err := db.InitEnginePostgres(ctx, u.String())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	s := store.NewPostgresStore(pool)
	configs := store.NewPostgresConfigRepository(pool)
	actor := seedBridgePostgresActor(t, ctx, s)
	return accesscontrol.ContextWithActor(ctx, actor), s, configs, pool, actor
}

// agentFixtureCard supplies a valid protocol card independently from Fused registration metadata.
func agentFixtureCard(endpoint, description string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"name": "Billing Agent", "description": description, "version": "1.0.0", "supportedInterfaces": []any{map[string]string{"url": endpoint, "protocolBinding": "HTTP+JSON", "protocolVersion": "1.0"}}, "capabilities": map[string]any{}, "defaultInputModes": []string{"text/plain"}, "defaultOutputModes": []string{"text/plain"}, "skills": []any{map[string]any{"id": "invoices", "name": "Invoice questions", "description": "Answers invoice questions", "tags": []string{"billing"}}}})
	return raw
}

// agentHTTPRequest exercises the real router while letting tests choose management or runtime authentication explicitly.
func agentHTTPRequest(t *testing.T, router http.Handler, ctx context.Context, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	r := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	// Runtime requests use only a bearer credential and never inherit a management API key.
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

// registerFixtureAgent retains the exact registration returned by production validation and persistence.
func registerFixtureAgent(t *testing.T, router http.Handler, ctx context.Context, name, endpoint string) models.AgentRegistration {
	t.Helper()
	w := agentHTTPRequest(t, router, ctx, "POST", "/agents", "", map[string]any{"name": name, "environment": "production", "owner": "platform", "card": agentFixtureCard(endpoint, "Answers invoice questions")})
	require.Equal(t, 200, w.Code, w.Body.String())
	var value models.AgentRegistration
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &value))
	return value
}

// issueFixtureAgentToken obtains a real one-time credential and retains its revocation ID.
func issueFixtureAgentToken(t *testing.T, router http.Handler, ctx context.Context, id uuid.UUID) (string, uuid.UUID) {
	t.Helper()
	w := agentHTTPRequest(t, router, ctx, "POST", "/agents/"+id.String()+"/tokens", "", map[string]string{"name": "test deployment"})
	require.Equal(t, 200, w.Code, w.Body.String())
	var result struct {
		Token    string                    `json:"token"`
		Metadata models.AgentTokenMetadata `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	return result.Token, result.Metadata.ID
}

// TestRegisteredAgentBearerOriginPostgres proves a picker-authored reference resolves an encrypted origin credential after grant checks.
func TestRegisteredAgentBearerOriginPostgres(t *testing.T) {
	ctx, s, configs, _, actor := agentPostgresFixture(t)
	masterKey := bytes.Repeat([]byte{7}, 32)
	bucket, err := s.CreateBucket(ctx, "agent-origin", false)
	require.NoError(t, err)
	var calls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the stored origin credential may reach this server, never the calling agent's runtime token.
		require.Equal(t, "Bearer fixture-origin-token", r.Header.Get("Authorization"))
		calls.Add(1)
		w.Header().Set("Content-Type", "application/a2a+json")
		_, _ = w.Write([]byte(`{"message":{"messageId":"origin-reply","contextId":"origin-context","role":"ROLE_AGENT","parts":[{"text":"Invoice is paid"}]}}`))
	}))
	defer origin.Close()
	server := NewEngineGRPCServer(s, nil, masterKey, configs, nil, auth.NewTokenValidator(s), nil)
	router := chi.NewRouter()
	MountAgentControlRoutes(router, s)
	MountAgentRuntimeRoutes(router, server, "https://fused.example")
	router.Put("/workspace/buckets/{id}/secrets", UpsertBucketSecretHandler(s, masterKey))
	stored := agentHTTPRequest(t, router, ctx, "PUT", "/workspace/buckets/"+bucket.ID.String()+"/secrets", "", map[string]any{"key_name": "ORIGIN_TOKEN", "value": "fixture-origin-token"})
	require.Equal(t, http.StatusNoContent, stored.Code, stored.Body.String())
	var card map[string]any
	require.NoError(t, json.Unmarshal(agentFixtureCard(origin.URL, "Invoice questions"), &card))
	card["securitySchemes"] = map[string]any{"origin": map[string]any{"httpAuthSecurityScheme": map[string]string{"scheme": "bearer"}}}
	card["securityRequirements"] = []any{map[string]any{"schemes": map[string]any{"origin": map[string]any{"list": []string{}}}}}
	registered := agentHTTPRequest(t, router, ctx, "POST", "/agents", "", map[string]any{"name": "billing", "environment": "development", "owner": "demo", "card": card, "upstream": map[string]any{"bucket_id": bucket.ID, "secret_ref": "${bucket.secrets.ORIGIN_TOKEN}"}})
	require.Equal(t, 200, registered.Code, registered.Body.String())
	var billing models.AgentRegistration
	require.NoError(t, json.Unmarshal(registered.Body.Bytes(), &billing))
	support := registerFixtureAgent(t, router, ctx, "support", origin.URL)
	token, _ := issueFixtureAgentToken(t, router, ctx, support.ID)
	message := json.RawMessage(`{"message":{"messageId":"invoice-check","role":"ROLE_USER","parts":[{"text":"Invoice status?"}]}}`)
	denied := agentHTTPRequest(t, router, t.Context(), "POST", "/a2a/"+billing.ID.String()+"/message:send", token, message)
	require.Equal(t, 403, denied.Code)
	require.Zero(t, calls.Load())
	require.NoError(t, agentRepository(s).SetGrant(ctx, actor.AccountID, models.AgentGrant{Caller: models.AgentCaller{Kind: "agent", ID: support.ID}, TargetID: billing.ID, Active: true}, actor.SubjectID))
	allowed := agentHTTPRequest(t, router, t.Context(), "POST", "/a2a/"+billing.ID.String()+"/message:send", token, message)
	require.Equal(t, 200, allowed.Code, allowed.Body.String())
	require.Contains(t, allowed.Body.String(), "Invoice is paid")
	require.NotContains(t, allowed.Body.String(), "fixture-origin-token")
	require.EqualValues(t, 1, calls.Load())
}

// TestRegisteredAgentsPostgresLifecycle proves real registration, directed grants, task ownership, and immediate revocation.
func TestRegisteredAgentsPostgresLifecycle(t *testing.T) {
	ctx, s, configs, pool, actor := agentPostgresFixture(t)
	var calls atomic.Int32
	// The local origin records real dispatches while returning caller-independent provider IDs for mapping checks.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The caller's Fused runtime credential must never reach the registered origin.
		require.Empty(t, r.Header.Get("Authorization"))
		require.Equal(t, "1.0", r.Header.Get("A2A-Version"))
		calls.Add(1)
		w.Header().Set("Content-Type", "application/a2a+json")
		task := map[string]any{"id": "remote-task", "contextId": "remote-context", "status": map[string]string{"state": "TASK_STATE_WORKING"}}
		// Message responses use the A2A one-of envelope; task routes return the task itself.
		if strings.HasSuffix(r.URL.Path, "/message:send") {
			_ = json.NewEncoder(w).Encode(map[string]any{"task": task})
			return
		}
		_ = json.NewEncoder(w).Encode(task)
	}))
	defer origin.Close()
	server := NewEngineGRPCServer(s, nil, nil, configs, nil, auth.NewTokenValidator(s), nil)
	router := chi.NewRouter()
	MountAgentControlRoutes(router, s)
	MountAgentRuntimeRoutes(router, server, "https://fused.example")
	MountAppExecutionRoute(router, server)
	support := registerFixtureAgent(t, router, ctx, "support", origin.URL)
	billing := registerFixtureAgent(t, router, ctx, "billing", origin.URL)
	payroll := registerFixtureAgent(t, router, ctx, "payroll", origin.URL)
	supportToken, supportTokenID := issueFixtureAgentToken(t, router, ctx, support.ID)
	billingToken, _ := issueFixtureAgentToken(t, router, ctx, billing.ID)
	repository := agentRepository(s)
	grant := models.AgentGrant{Caller: models.AgentCaller{Kind: "agent", ID: support.ID}, TargetID: billing.ID, Active: true}
	require.NoError(t, repository.SetGrant(ctx, actor.AccountID, grant, actor.SubjectID))
	discovery := agentHTTPRequest(t, router, t.Context(), "GET", "/v1/agents/discover", supportToken, nil)
	require.Equal(t, 200, discovery.Code, discovery.Body.String())
	require.Contains(t, discovery.Body.String(), billing.ID.String())
	require.NotContains(t, discovery.Body.String(), payroll.ID.String())
	card := agentHTTPRequest(t, router, t.Context(), "GET", "/v1/agents/"+billing.ID.String()+"/card", supportToken, nil)
	require.Equal(t, 200, card.Code)
	require.Contains(t, card.Body.String(), "https://fused.example/a2a/")
	require.NotContains(t, card.Body.String(), origin.URL)
	message := json.RawMessage(`{"message":{"messageId":"first","role":"ROLE_USER","parts":[{"text":"Invoice status?"}]}}`)
	allowed := agentHTTPRequest(t, router, t.Context(), "POST", "/a2a/"+billing.ID.String()+"/message:send", supportToken, message)
	require.Equal(t, 200, allowed.Code, allowed.Body.String())
	require.EqualValues(t, 1, calls.Load())
	require.NotContains(t, allowed.Body.String(), "remote-task")
	var response struct {
		Task struct {
			ID        string `json:"id"`
			ContextID string `json:"contextId"`
		} `json:"task"`
	}
	require.NoError(t, json.Unmarshal(allowed.Body.Bytes(), &response))
	require.NotEmpty(t, response.Task.ID)
	read := agentHTTPRequest(t, router, t.Context(), "GET", "/a2a/"+billing.ID.String()+"/tasks/"+response.Task.ID, supportToken, nil)
	require.Equal(t, 200, read.Code, read.Body.String())
	require.EqualValues(t, 2, calls.Load())
	denied := agentHTTPRequest(t, router, t.Context(), "POST", "/a2a/"+support.ID.String()+"/message:send", billingToken, message)
	require.Equal(t, 403, denied.Code)
	require.EqualValues(t, 2, calls.Load())
	// Even an independently permitted caller cannot reuse another principal's task handle.
	require.NoError(t, repository.SetGrant(ctx, actor.AccountID, models.AgentGrant{Caller: models.AgentCaller{Kind: "agent", ID: billing.ID}, TargetID: billing.ID, Active: true}, actor.SubjectID))
	foreign := agentHTTPRequest(t, router, t.Context(), "GET", "/a2a/"+billing.ID.String()+"/tasks/"+response.Task.ID, billingToken, nil)
	require.Equal(t, 403, foreign.Code)
	require.EqualValues(t, 2, calls.Load())
	canceled := agentHTTPRequest(t, router, t.Context(), "POST", "/a2a/"+billing.ID.String()+"/tasks/"+response.Task.ID+":cancel", supportToken, nil)
	require.Equal(t, 200, canceled.Code, canceled.Body.String())
	require.EqualValues(t, 3, calls.Load())
	// Redirect responses must not move gateway credentials or repeat the message at another origin.
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, origin.URL+"/message:send", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	redirectAgent := registerFixtureAgent(t, router, ctx, "redirect-fixture", redirect.URL)
	require.NoError(t, repository.SetGrant(ctx, actor.AccountID, models.AgentGrant{Caller: grant.Caller, TargetID: redirectAgent.ID, Active: true}, actor.SubjectID))
	redirected := agentHTTPRequest(t, router, t.Context(), "POST", "/a2a/"+redirectAgent.ID.String()+"/message:send", supportToken, message)
	require.Equal(t, 502, redirected.Code)
	require.EqualValues(t, 3, calls.Load())
	updated := agentHTTPRequest(t, router, ctx, "PUT", "/agents/"+billing.ID.String(), "", map[string]any{"expected_revision": 1, "card": agentFixtureCard(origin.URL, "Explains invoice status")})
	require.Equal(t, 200, updated.Code, updated.Body.String())
	require.Contains(t, updated.Body.String(), `"revision":2`)
	stale := agentHTTPRequest(t, router, ctx, "PUT", "/agents/"+billing.ID.String(), "", map[string]any{"expected_revision": 1, "status": "disabled"})
	require.Equal(t, 409, stale.Code)
	// App grants are independent from Support Agent's relationship and use immutable app-version selections.
	testAgentConsumerPublication(t, ctx, s, configs, server, router, actor, billing, message, store.AppKindSDK)
	testAgentConsumerPublication(t, ctx, s, configs, server, router, actor, billing, message, store.AppKindMCP)
	// Changing connection identity requires explicit review and invalidates existing conversation handles.
	connectionChange := map[string]any{"expected_revision": 2, "card": agentFixtureCard(origin.URL+"/v2", "Moved deployment"), "upstream": map[string]string{"url": origin.URL + "/v2"}}
	unreviewed := agentHTTPRequest(t, router, ctx, "PUT", "/agents/"+billing.ID.String(), "", connectionChange)
	require.Equal(t, 409, unreviewed.Code, unreviewed.Body.String())
	connectionChange["accept_binding_change"] = true
	reviewed := agentHTTPRequest(t, router, ctx, "PUT", "/agents/"+billing.ID.String(), "", connectionChange)
	require.Equal(t, 200, reviewed.Code, reviewed.Body.String())
	oldTask := agentHTTPRequest(t, router, t.Context(), "GET", "/a2a/"+billing.ID.String()+"/tasks/"+response.Task.ID, supportToken, nil)
	require.Equal(t, 403, oldTask.Code)
	grant.Active = false
	require.NoError(t, repository.SetGrant(ctx, actor.AccountID, grant, actor.SubjectID))
	before := calls.Load()
	revoked := agentHTTPRequest(t, router, t.Context(), "POST", "/a2a/"+billing.ID.String()+"/message:send", supportToken, message)
	require.Equal(t, 403, revoked.Code)
	require.Equal(t, before, calls.Load())
	filtered := agentHTTPRequest(t, router, t.Context(), "GET", "/v1/agents/discover", supportToken, nil)
	require.NotContains(t, filtered.Body.String(), billing.ID.String())
	require.NoError(t, repository.RevokeToken(ctx, actor.AccountID, support.ID, supportTokenID))
	expired := agentHTTPRequest(t, router, t.Context(), "GET", "/v1/agents/discover", supportToken, nil)
	require.Equal(t, 401, expired.Code)
	var hashes int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM fused_agent_tokens WHERE token_hash=$1`, auth.HashToken(supportToken)).Scan(&hashes))
	require.Equal(t, 1, hashes)
	// A valid runtime token still cannot mutate control-plane registrations without a management actor.
	control := agentHTTPRequest(t, router, t.Context(), "PUT", "/agents/"+support.ID.String(), billingToken, map[string]any{"status": "disabled", "expected_revision": 1})
	require.Equal(t, 401, control.Code)
}

// testAgentConsumerPublication exercises agent-only SDK plan/apply, real family-token authentication, and revocation.
func testAgentConsumerPublication(t *testing.T, ctx context.Context, s store.Store, configs store.ConfigRepository, server *EngineGRPCServer, router http.Handler, actor accesscontrol.Actor, target models.AgentRegistration, message json.RawMessage, kind store.AppKind) {
	t.Helper()
	name := "agent-consumer-" + kind.String()
	deliveryMode := store.AppDeliveryModeAPI
	language := "typescript"
	// MCP families own a transport and have no SDK/API delivery mode.
	if kind == store.AppKindMCP {
		deliveryMode = ""
		language = ""
	}
	family, _, err := s.CreateOrGetAppFamily(ctx, store.AppFamily{AppFamilyID: uuid.New(), AccountID: actor.AccountID, Kind: kind, CanonicalName: name, DisplayName: name, TargetLanguage: language, DeliveryMode: deliveryMode, OwnerSubjectID: actor.SubjectID})
	require.NoError(t, err)
	grant := models.AgentGrant{Caller: models.AgentCaller{Kind: "app", ID: family.AppFamilyID}, TargetID: target.ID, Active: true}
	doc := map[string]any{"apiVersion": "fused/v1", "kind": kind.String(), "name": name, "version": "1.0.0", "language": "typescript", "bucket": "default", "generate": false, "agents": map[string]models.AgentReference{"billing": {Agent: "billing", Environment: "production"}}}
	// MCP consumers describe their transport without requesting a generated package.
	if kind == store.AppKindMCP {
		delete(doc, "language")
		delete(doc, "generate")
		doc["description"] = "Calls Billing Agent"
	}
	body, _ := json.Marshal(map[string]any{"source_hash": "agent-consumer-test", "config_key": kind.String() + ":" + name + ":1.0.0", "config": doc})
	registry := &generationPlanningRegistryTrap{RegistryClient: &mockRegistryClient{}, t: t}
	planHandler := SDKConfigPlanHandler(configs, s, registry)
	applyHandler := SDKConfigApplyHandler(configs, s, nil, registry)
	// Both delivery surfaces share grants while retaining their existing publication adapters.
	if kind == store.AppKindMCP {
		planHandler = MCPConfigPlanHandler(configs, s, registry)
		applyHandler = MCPConfigApplyHandler(configs, s, registry)
	}
	// A new consumer needs an explicit family identity before an access manager can approve it.
	unregistered := httptest.NewRecorder()
	planHandler(unregistered, httptest.NewRequest("POST", "/plan", bytes.NewReader(bytes.ReplaceAll(body, []byte(name), []byte(name+"-new")))).WithContext(ctx))
	require.Equal(t, http.StatusConflict, unregistered.Code, unregistered.Body.String())
	require.Contains(t, unregistered.Body.String(), `"code":"agent_app_family_required"`)
	denied := httptest.NewRecorder()
	planHandler(denied, httptest.NewRequest("POST", "/sdk-config/plan", bytes.NewReader(body)).WithContext(ctx))
	// Missing grants are actionable authorization denials, never retryable internal errors.
	require.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())
	require.Contains(t, denied.Body.String(), `"code":"agent_access_denied"`)
	require.NoError(t, agentRepository(s).SetGrant(ctx, actor.AccountID, grant, actor.SubjectID))
	planned := httptest.NewRecorder()
	planHandler(planned, httptest.NewRequest("POST", "/sdk-config/plan", bytes.NewReader(body)).WithContext(ctx))
	require.Equal(t, 200, planned.Code, planned.Body.String())
	var receipt struct {
		PlanID uuid.UUID `json:"plan_id"`
	}
	require.NoError(t, json.Unmarshal(planned.Body.Bytes(), &receipt))
	plan, err := configs.GetConfigPlan(ctx, receipt.PlanID)
	require.NoError(t, err)
	applyBody, err := json.Marshal(map[string]any{"plan_id": plan.ID, "source_hash": plan.SourceHash})
	require.NoError(t, err)
	// A saved review cannot recreate a grant revoked after planning.
	grant.Active = false
	require.NoError(t, agentRepository(s).SetGrant(ctx, actor.AccountID, grant, actor.SubjectID))
	rejected := httptest.NewRecorder()
	applyHandler(rejected, httptest.NewRequest("POST", "/apply", bytes.NewReader(applyBody)).WithContext(ContextWithAuthorizedPlanRevision(ctx, plan.Revision)))
	require.Equal(t, http.StatusForbidden, rejected.Code, rejected.Body.String())
	require.Contains(t, rejected.Body.String(), `"code":"agent_access_denied"`)
	grant.Active = true
	require.NoError(t, agentRepository(s).SetGrant(ctx, actor.AccountID, grant, actor.SubjectID))
	appliedResponse := httptest.NewRecorder()
	applyHandler(appliedResponse, httptest.NewRequest("POST", "/apply", bytes.NewReader(applyBody)).WithContext(ContextWithAuthorizedPlanRevision(ctx, plan.Revision)))
	require.Equal(t, 200, appliedResponse.Code, appliedResponse.Body.String())
	var applied bridgePostgresApplyResult
	require.NoError(t, json.Unmarshal(appliedResponse.Body.Bytes(), &applied))
	identity, err := server.tokenValidator.Validate(ctx, applied.AppID, applied.ExecutionToken)
	require.NoError(t, err)
	bindings, err := server.AttachedAgents(ctx, identity)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	output, err := server.ExecuteAttachedAgent(ctx, identity, "agent:billing:sendMessage", message)
	require.NoError(t, err)
	require.Contains(t, string(output), "fused_")
	// Real restricted credentials intersect the family grant with the selected whole-agent alias.
	narrowToken := "agent-selected-" + kind.String()
	_, err = s.CreateAppToken(ctx, store.AppTokenIssue{ID: uuid.New(), AppFamilyID: family.AppFamilyID, TokenHash: auth.HashToken(narrowToken), Name: "selected agent", Policy: store.AppTokenPolicy{AllowedOperations: []string{"agent:billing"}}, BindingMode: store.AppTokenBindingDynamic})
	require.NoError(t, err)
	narrow, err := server.tokenValidator.Validate(ctx, applied.AppID, narrowToken)
	require.NoError(t, err)
	_, err = server.ExecuteAttachedAgent(ctx, narrow, "agent:billing:sendMessage", message)
	require.NoError(t, err)
	// Changing the destination binding counts strict whole-agent tokens as affected by capability expansion.
	expands, affected, err := s.AssessAppCapabilityExpansion(ctx, family.AppFamilyID, []string{"agent:" + target.ID.String() + ":" + strings.Repeat("b", 64) + ":operation:agent:billing"})
	require.NoError(t, err)
	require.True(t, expands)
	require.Equal(t, 2, affected)
	// SDK delivery additionally exercises its public REST authentication boundary.
	if kind == store.AppKindSDK {
		response := agentHTTPRequest(t, router, t.Context(), "POST", "/v1/apps/"+applied.AppID.String()+"/executions", applied.ExecutionToken, map[string]any{"operation": "agent:billing:sendMessage", "input": message})
		require.Equal(t, 200, response.Code, response.Body.String())
	}
	// Narrow tokens cannot obtain the same target merely because their app family has a grant.
	restricted := identity
	restricted.TokenPolicy = store.AppTokenPolicy{AllowedOperations: []string{"another_operation"}}
	_, err = server.ExecuteAttachedAgent(ctx, restricted, "agent:billing:sendMessage", message)
	require.ErrorIs(t, err, store.ErrAgentUnavailable)
	grant.Active = false
	require.NoError(t, agentRepository(s).SetGrant(ctx, actor.AccountID, grant, actor.SubjectID))
	_, err = server.ExecuteAttachedAgent(ctx, identity, "agent:billing:sendMessage", message)
	require.ErrorIs(t, err, store.ErrAgentUnavailable)
}
