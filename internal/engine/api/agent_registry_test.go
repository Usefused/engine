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

// TestRegisteredAgentBearerOriginPostgres proves registration can precede setup while calls still require both credentials and grants.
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
	// A bearer-only card can be catalogued before its owner supplies private credentials.
	pending := agentHTTPRequest(t, router, ctx, "POST", "/agents", "", map[string]any{"name": "pending", "environment": "development", "owner": "demo", "card": card})
	require.Equal(t, http.StatusOK, pending.Code, pending.Body.String())
	var unconfigured models.AgentRegistration
	require.NoError(t, json.Unmarshal(pending.Body.Bytes(), &unconfigured))
	require.Equal(t, uuid.Nil, unconfigured.Upstream.BucketID)
	registered := agentHTTPRequest(t, router, ctx, "POST", "/agents", "", map[string]any{"name": "billing", "environment": "development", "owner": "demo", "card": card, "upstream": map[string]any{"bucket_id": bucket.ID, "secret_ref": "${bucket.secrets.ORIGIN_TOKEN}"}})
	require.Equal(t, 200, registered.Code, registered.Body.String())
	var billing models.AgentRegistration
	require.NoError(t, json.Unmarshal(registered.Body.Bytes(), &billing))
	support := registerFixtureAgent(t, router, ctx, "support", origin.URL)
	token, _ := issueFixtureAgentToken(t, router, ctx, support.ID)
	message := json.RawMessage(`{"message":{"messageId":"invoice-check","role":"ROLE_USER","parts":[{"text":"Invoice status?"}]}}`)
	// Even an approved caller cannot discover or contact an unconfigured protected destination.
	caller := models.AgentCaller{Kind: "agent", ID: support.ID, AccountID: actor.AccountID}
	require.NoError(t, agentRepository(s).SetGrant(ctx, actor.AccountID, models.AgentGrant{Caller: caller, TargetID: unconfigured.ID, Active: true}, actor.SubjectID))
	// Discovery must filter the pending destination even after the grant has been saved.
	discovery := agentHTTPRequest(t, router, t.Context(), "GET", "/v1/agents/discover", token, nil)
	require.Equal(t, http.StatusOK, discovery.Code)
	require.JSONEq(t, `{"agents":[],"next_cursor":null}`, discovery.Body.String())
	blocked := agentHTTPRequest(t, router, t.Context(), "POST", "/a2a/"+unconfigured.ID.String()+"/message:send", token, message)
	require.Equal(t, http.StatusForbidden, blocked.Code)
	require.Zero(t, calls.Load())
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

// testAgentConsumerPublication proves bucket-free publication and independently authorized agent invocation.
func testAgentConsumerPublication(t *testing.T, ctx context.Context, s store.Store, configs store.ConfigRepository, server *EngineGRPCServer, router http.Handler, actor accesscontrol.Actor, target models.AgentRegistration, message json.RawMessage, kind store.AppKind) {
	t.Helper()
	name := "agent-consumer-" + kind.String()
	_, err := s.GetAppFamilyByIdentity(ctx, actor.AccountID, kind.String(), name)
	require.ErrorIs(t, err, store.ErrAppFamilyNotFound)
	doc := map[string]any{"apiVersion": "fused/v1", "kind": kind.String(), "name": name, "version": "1.0.0", "language": "typescript", "generate": false, "agents": map[string]models.AgentReference{"billing": {Agent: "billing", Environment: "production"}}}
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
	// Catalogue permission is required even when the caller has app-create authority.
	limited := actor
	var limitedGrants []accesscontrol.Grant
	for _, permission := range accesscontrol.AllPermissions() {
		// Remove only catalogue visibility so the test cannot pass due to an unrelated denial.
		if permission != accesscontrol.PermissionAgentRead {
			limitedGrants = append(limitedGrants, accesscontrol.Grant{Permission: permission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID}})
		}
	}
	limited.Authorization, err = accesscontrol.NewAuthorizationSnapshot(1, limitedGrants...)
	require.NoError(t, err)
	denied := httptest.NewRecorder()
	planHandler(denied, httptest.NewRequest("POST", "/plan", bytes.NewReader(body)).WithContext(accesscontrol.ContextWithActor(ctx, limited)))
	require.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())
	require.Contains(t, denied.Body.String(), "agent.read")
	// Selection creates no family or grant during planning and needs no placeholder service.
	planned := httptest.NewRecorder()
	planHandler(planned, httptest.NewRequest("POST", "/sdk-config/plan", bytes.NewReader(body)).WithContext(ctx))
	require.Equal(t, 200, planned.Code, planned.Body.String())
	_, err = s.GetAppFamilyByIdentity(ctx, actor.AccountID, kind.String(), name)
	require.ErrorIs(t, err, store.ErrAppFamilyNotFound)
	require.Contains(t, planned.Body.String(), "Creating this app does not grant agent access")
	var receipt struct {
		PlanID uuid.UUID `json:"plan_id"`
	}
	require.NoError(t, json.Unmarshal(planned.Body.Bytes(), &receipt))
	plan, err := configs.GetConfigPlan(ctx, receipt.PlanID)
	require.NoError(t, err)
	require.Contains(t, string(plan.RequiredPermissions), "agent.read")
	require.NotContains(t, string(plan.RequiredPermissions), "bucket.use")
	require.NotContains(t, string(plan.DesiredState), "bucket")
	applyBody, err := json.Marshal(map[string]any{"plan_id": plan.ID, "source_hash": plan.SourceHash})
	require.NoError(t, err)
	// Apply creates the family and runtime token atomically while keeping every agent unapproved.
	appliedResponse := httptest.NewRecorder()
	applyHandler(appliedResponse, httptest.NewRequest("POST", "/apply", bytes.NewReader(applyBody)).WithContext(ContextWithAuthorizedPlanRevision(ctx, plan.Revision)))
	require.Equal(t, 200, appliedResponse.Code, appliedResponse.Body.String())
	var applied bridgePostgresApplyResult
	require.NoError(t, json.Unmarshal(appliedResponse.Body.Bytes(), &applied))
	runtime, err := s.GetAppRuntime(ctx, applied.AppID)
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, runtime.BucketID)
	identity, err := server.tokenValidator.Validate(ctx, applied.AppID, applied.ExecutionToken)
	require.NoError(t, err)
	family, err := s.GetAppFamilyByIdentity(ctx, actor.AccountID, kind.String(), name)
	require.NoError(t, err)
	bindings, err := server.AttachedAgents(ctx, identity)
	require.NoError(t, err)
	require.Empty(t, bindings)
	_, err = server.ExecuteAttachedAgent(ctx, identity, "agent:billing:sendMessage", message)
	require.ErrorIs(t, err, store.ErrAgentUnavailable)
	grants, err := agentRepository(s).Grants(ctx, actor.AccountID, target.ID)
	require.NoError(t, err)
	for _, existing := range grants {
		require.NotEqual(t, family.AppFamilyID, existing.Caller.ID, "publication must not create a grant")
	}
	// Approval targets the newly created stable family; the original package and token become usable unchanged.
	grant := models.AgentGrant{Caller: models.AgentCaller{Kind: "app", ID: family.AppFamilyID}, TargetID: target.ID, Active: true}
	require.NoError(t, agentRepository(s).SetGrant(ctx, actor.AccountID, grant, actor.SubjectID))
	bindings, err = server.AttachedAgents(ctx, identity)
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

// TestAgentOnlyPlanRejectsChangedRegistration prevents deferred grants from weakening deployment review.
func TestAgentOnlyPlanRejectsChangedRegistration(t *testing.T) {
	for _, kind := range []store.AppKind{store.AppKindSDK, store.AppKindMCP} {
		// Each delivery adapter must retain the same immutable registration check at apply.
		t.Run(kind.String(), func(t *testing.T) {
			ctx, s, configs, _, _ := agentPostgresFixture(t)
			router := chi.NewRouter()
			MountAgentControlRoutes(router, s)
			target := registerFixtureAgent(t, router, ctx, "billing", "https://agents.example/a2a")
			doc := map[string]any{"apiVersion": "fused/v1", "kind": kind.String(), "name": "agent-only-review", "version": "1.0.0", "bucket": "default", "agents": map[string]models.AgentReference{"billing": {Agent: "billing", Environment: "production"}}}
			registry := &generationPlanningRegistryTrap{RegistryClient: &mockRegistryClient{}, t: t}
			planHandler, applyHandler := SDKConfigPlanHandler(configs, s, registry), SDKConfigApplyHandler(configs, s, nil, registry)
			// Delivery-specific metadata changes neither the selected target nor grant policy.
			if kind == store.AppKindMCP {
				doc["description"] = "Ask Billing about invoices."
				planHandler, applyHandler = MCPConfigPlanHandler(configs, s, registry), MCPConfigApplyHandler(configs, s, registry)
			} else {
				doc["language"], doc["generate"] = "typescript", false
			}
			body, err := json.Marshal(map[string]any{"source_hash": "agent-only-review", "config_key": kind.String() + ":agent-only-review:1.0.0", "config": doc})
			require.NoError(t, err)
			planned := httptest.NewRecorder()
			planHandler(planned, httptest.NewRequest("POST", "/plan", bytes.NewReader(body)).WithContext(ctx))
			require.Equal(t, http.StatusOK, planned.Code, planned.Body.String())
			var receipt struct {
				PlanID uuid.UUID `json:"plan_id"`
			}
			require.NoError(t, json.Unmarshal(planned.Body.Bytes(), &receipt))
			plan, err := configs.GetConfigPlan(ctx, receipt.PlanID)
			require.NoError(t, err)
			// Changing reviewed metadata after planning must require a fresh review even without any grant.
			updated := agentHTTPRequest(t, router, ctx, "PUT", "/agents/"+target.ID.String(), "", map[string]any{"expected_revision": target.Revision, "card": agentFixtureCard("https://agents.example/a2a", "Updated billing capabilities")})
			require.Equal(t, http.StatusOK, updated.Code, updated.Body.String())
			applyBody, err := json.Marshal(map[string]any{"plan_id": plan.ID, "source_hash": plan.SourceHash})
			require.NoError(t, err)
			applied := httptest.NewRecorder()
			applyHandler(applied, httptest.NewRequest("POST", "/apply", bytes.NewReader(applyBody)).WithContext(ContextWithAuthorizedPlanRevision(ctx, plan.Revision)))
			require.Equal(t, http.StatusConflict, applied.Code, applied.Body.String())
			require.Contains(t, applied.Body.String(), "agent_attachment_changed")
		})
	}
}

// TestAppBucketPolicy keeps mixed scopes on the same credential boundary as ordinary service apps.
func TestAppBucketPolicy(t *testing.T) {
	// Both adapters must accept an agent alone but reject the same draft once it includes a service.
	for _, kind := range []string{"mcp", "sdk"} {
		doc := sdkConfigDocument{APIVersion: "fused/v1", Kind: kind, Name: "support-test", Version: "1.0.0", Agents: map[string]models.AgentReference{"support": {Agent: "support", Environment: "development"}}}
		validate := validateSDKConfigDocument
		doc.Language = "typescript"
		// MCP uses description metadata and its own hosted document validator.
		if kind == "mcp" {
			doc.Language = ""
			doc.Description = "Contact support"
			validate = func(config sdkConfigDocument) error {
				// Exercise the same kind-specific validator used for hosted plan requests.
				return validateAppConfigDocument(config, kind)
			}
		}
		require.NoError(t, validate(doc))
		// The first service adds a provider credential requirement independent of the agent.
		doc.Services = map[string]sdkConfigServiceDoc{"invoices": {Version: "v1", Operations: []string{"getInvoice"}}}
		require.ErrorContains(t, validate(doc), "exactly one bucket")
		// The same mixed scope becomes valid once it declares a credential route.
		doc.Bucket = "services"
		require.NoError(t, validate(doc))
	}
}

// TestAppBucketPolicyAtRuntime protects REST and gRPC callers from missing or corrupt provider bindings.
func TestAppBucketPolicyAtRuntime(t *testing.T) {
	scope := &store.AppRuntime{Kind: store.AppKindSDK, ScopeSchemaVersion: models.AppScopeSchemaVersion, Selections: []byte("[]")}
	require.True(t, validProviderScope(scope))
	// An absent or unreadable scope cannot substitute for an explicit empty selection.
	scope.Selections = []byte("null")
	require.False(t, validProviderScope(scope))
	// Recheck the persisted service list even when planning already approved the app.
	physical, err := json.Marshal([]models.SDKSelection{{
		ServiceID: uuid.New(), ServiceVersionID: uuid.New(), SchemaVersion: models.AppSelectionSchemaVersion,
	}})
	require.NoError(t, err)
	scope.Selections = physical
	require.False(t, validProviderScope(scope))
	// A real binding admits this service without making a corrupt scope acceptable.
	scope.BucketID = uuid.New()
	require.True(t, validProviderScope(scope))
	scope.Selections = nil
	require.False(t, validProviderScope(scope))
}
