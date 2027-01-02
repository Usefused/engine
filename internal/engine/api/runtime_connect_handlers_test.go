package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/credentialkeys"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// connectRuntimeIntegrationStore extends integrationRuntimeStore with in-memory OAuth connections
// and connect session storage for full-stack runtime connect and in-band action_required tests.
type connectRuntimeIntegrationStore struct {
	*integrationRuntimeStore
	connMu          sync.RWMutex
	connections     map[uuid.UUID]store.AuthConnection
	createdSessions []store.ConnectSession
}

// GetBucket returns an active bucket stub for the configured runtime test bucket.
func (s *connectRuntimeIntegrationStore) GetBucket(_ context.Context, id uuid.UUID) (*store.Bucket, error) {
	return &store.Bucket{ID: id, Name: "default"}, nil
}

// GetLatestWorkspaceServiceVersionByWorkspace resolves the first enabled version string for serviceID.
func (s *connectRuntimeIntegrationStore) GetLatestWorkspaceServiceVersionByWorkspace(_ context.Context, serviceID uuid.UUID) (string, error) {
	// Return the fixture's active version when configured for serviceID.
	if versions := s.versions[serviceID]; len(versions) > 0 {
		return versions[0].Version, nil
	}
	return "", store.ErrWorkspaceServiceVersionNotFound
}

// GetWorkspaceServiceVersion resolves a pinned workspace service version by service and version IDs.
func (s *connectRuntimeIntegrationStore) GetWorkspaceServiceVersion(_ context.Context, serviceID, versionID uuid.UUID) (*store.WorkspaceServiceVersion, error) {
	for _, v := range s.versions[serviceID] {
		// Return the exact matching pinned service version row.
		if v.ServiceVersionID == versionID {
			copied := v
			return &copied, nil
		}
	}
	return nil, store.ErrWorkspaceServiceVersionNotFound
}

// CreateConnectSession records one-time OAuth connect sessions created by Engine.
func (s *connectRuntimeIntegrationStore) CreateConnectSession(_ context.Context, session store.ConnectSession) (*store.ConnectSession, error) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	// Allocate a session UUID when callers pass a zero ID.
	if session.ID == uuid.Nil {
		session.ID = uuid.New()
	}
	session.CreatedAt = time.Now().UTC()
	s.createdSessions = append(s.createdSessions, session)
	copied := session
	return &copied, nil
}

// GetAuthConnection returns the matching bucket/service/user/auth connection if connected.
func (s *connectRuntimeIntegrationStore) GetAuthConnection(_ context.Context, bucketID, serviceID uuid.UUID, endUserRef, authName string) (*store.AuthConnection, error) {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	for _, conn := range s.connections {
		// Match exact bucket, service, end_user_ref, and optional auth_name.
		if conn.BucketID == bucketID && conn.ServiceID == serviceID && conn.EndUserRef == endUserRef && (authName == "" || conn.AuthName == authName) {
			copied := conn
			return &copied, nil
		}
	}
	return nil, nil
}

// GetAuthConnectionByIDForBuckets returns a connection by UUID strictly inside bucketIDs.
func (s *connectRuntimeIntegrationStore) GetAuthConnectionByIDForBuckets(_ context.Context, id uuid.UUID, bucketIDs []uuid.UUID) (*store.AuthConnection, error) {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	conn, ok := s.connections[id]
	// Missing connection IDs return nil without error matching PostgresStore semantics.
	if !ok {
		return nil, nil
	}
	for _, allowed := range bucketIDs {
		// Enforce bucket isolation before returning the connection record.
		if conn.BucketID == allowed {
			copied := conn
			return &copied, nil
		}
	}
	return nil, nil
}

// ListAuthConnections lists connections filtered by bucket, optional serviceID, and optional endUserRef.
func (s *connectRuntimeIntegrationStore) ListAuthConnections(_ context.Context, bucketID uuid.UUID, serviceID *uuid.UUID, endUserRef string) ([]store.AuthConnection, error) {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	var out []store.AuthConnection
	for _, conn := range s.connections {
		// Enforce bucket boundary on every listed connection.
		if conn.BucketID != bucketID {
			continue
		}
		// Apply optional service filter.
		if serviceID != nil && *serviceID != uuid.Nil && conn.ServiceID != *serviceID {
			continue
		}
		// Apply optional end_user_ref filter.
		if endUserRef != "" && conn.EndUserRef != endUserRef {
			continue
		}
		out = append(out, conn)
	}
	return out, nil
}

// TouchAuthConnectionLastUsed is a no-op telemetry hook in memory tests.
func (s *connectRuntimeIntegrationStore) TouchAuthConnectionLastUsed(_ context.Context, _ uuid.UUID, _ time.Time) error {
	return nil
}

// saveOAuthConnection encrypts and stores an active or reconnect-required OAuth connection for endUserRef.
func (s *connectRuntimeIntegrationStore) saveOAuthConnection(t *testing.T, bucketID, serviceID, serviceVersionID uuid.UUID, endUserRef, authName, accessToken, refreshState string) store.AuthConnection {
	t.Helper()
	wrappedDEK, dek, err := store.WrapDEK(s.masterKey)
	// Encryption setup failures indicate a broken test harness.
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encAccess, err := store.EncryptWithDEK(dek, accessToken)
	// Access token encryption must succeed cleanly.
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}
	expiresAt := time.Now().UTC().Add(time.Hour)
	conn := store.AuthConnection{
		ID:                   uuid.New(),
		BucketID:             bucketID,
		ServiceID:            serviceID,
		ServiceVersionID:     serviceVersionID,
		AuthType:             "oauth",
		AuthName:             authName,
		EndUserRef:           endUserRef,
		EncryptedDEK:         wrappedDEK,
		EncryptedAccessToken: encAccess,
		ExpiresAt:            &expiresAt,
		RefreshState:         refreshState,
		CreatedAt:            time.Now().UTC(),
		UpdatedAt:            time.Now().UTC(),
	}
	s.connMu.Lock()
	// Replace any existing connection for the same bucket/service/user/auth tuple.
	for id, existing := range s.connections {
		if existing.BucketID == bucketID && existing.ServiceID == serviceID && existing.EndUserRef == endUserRef && existing.AuthName == authName {
			conn.ID = id
			break
		}
	}
	s.connections[conn.ID] = conn
	s.connMu.Unlock()
	return conn
}

// oauthRuntimeHarness bundles the full Engine HTTP router (/v1/execute, /v1/executions/*, /v1/connect/*, /mcp)
// configured with one OAuth2-protected workspace service (`github`) and a live mock provider server.
type oauthRuntimeHarness struct {
	router       chi.Router
	store        *connectRuntimeIntegrationStore
	bucketID     uuid.UUID
	serviceID    uuid.UUID
	versionID    uuid.UUID
	otherSvcID   uuid.UUID
	providerHits *atomic.Int32
	closeFn      func()
}

// newOAuthRuntimeHarness constructs a live Engine runtime test stack with OAuth2 application credentials in the bucket.
func newOAuthRuntimeHarness(t *testing.T) *oauthRuntimeHarness {
	t.Helper()
	masterKey := []byte("01234567890123456789012345678901")
	bucketID := uuid.New()
	githubSvcID := uuid.New()
	githubVerID := uuid.New()
	otherSvcID := uuid.New()
	otherVerID := uuid.New()

	var providerHits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Require the exact end-user OAuth bearer token minted after browser authorization.
		if r.Header.Get("Authorization") != "Bearer gho_live_token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		providerHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"repos":["fused/core","fused/sdk"]}`))
	}))

	clientIDKey, clientSecretKey, ok := credentialkeys.OAuthApplication("github_oauth")
	// Production OAuth application key derivation must always succeed for valid scheme names.
	if !ok {
		t.Fatal("derive OAuth application keys failed")
	}
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encClientID, err := store.EncryptWithDEK(dek, "gh-app-client-id")
	if err != nil {
		t.Fatalf("EncryptWithDEK client_id: %v", err)
	}
	encClientSecret, err := store.EncryptWithDEK(dek, "gh-app-client-secret")
	if err != nil {
		t.Fatalf("EncryptWithDEK client_secret: %v", err)
	}

	githubMeta := &fusedobject.ServiceMetadata{
		ID:               githubSvcID,
		ServiceVersionID: githubVerID,
		Name:             "GitHub",
		BaseURL:          provider.URL,
		AuthConfigs: fusedobject.AuthConfigs{{
			Name: "github_oauth",
			Type: "oauth2",
			OAuth2Flows: fusedobject.OAuth2Flows{
				"authorizationCode": {
					AuthorizationURL: "https://auth.example/authorize",
					TokenURL:         "https://auth.example/token",
					Scopes:           map[string]string{"repo": "Repository access", "read:user": "Read user"},
				},
			},
			PKCERequired: true,
		}},
	}

	baseStore := &integrationRuntimeStore{
		tokens:    map[uuid.UUID]store.ExecutionToken{},
		byHash:    map[string]uuid.UUID{},
		bindings:  map[uuid.UUID][]store.ExecutionTokenBinding{},
		masterKey: masterKey,
		services: []store.WorkspaceService{
			{ServiceID: githubSvcID, ServiceSlug: "@local/github", ServiceVersionID: githubVerID, Version: "1.0.0"},
			{ServiceID: otherSvcID, ServiceSlug: "@local/other-svc", ServiceVersionID: otherVerID, Version: "1.0.0"},
		},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			githubSvcID: {{ID: uuid.New(), ServiceID: githubSvcID, Version: "1.0.0", ServiceVersionID: githubVerID, Status: "active"}},
			otherSvcID:  {{ID: uuid.New(), ServiceID: otherSvcID, Version: "1.0.0", ServiceVersionID: otherVerID, Status: "active"}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			githubVerID: githubMeta,
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			githubVerID: {{
				ID:          uuid.New(),
				Name:        "listRepos",
				Description: "List repositories for the connected GitHub user.",
				Method:      "GET",
				Path:        "/user/repos",
				Responses:   fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}},
				SecurityRequirements: authrouting.Requirements{{
					Schemes: []authrouting.Requirement{{Scheme: "github_oauth"}},
				}},
			}},
		},
		webhooks: map[uuid.UUID][]fusedobject.Webhook{},
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			bucketID: {
				clientIDKey: {
					WorkspaceSecretMeta: store.WorkspaceSecretMeta{
						ID:             uuid.New(),
						BucketID:       bucketID,
						ServiceID:      githubSvcID,
						KeyName:        clientIDKey,
						CredentialType: "oauth",
					},
					EncryptedValue: encClientID,
					EncryptedDEK:   wrappedDEK,
				},
				clientSecretKey: {
					WorkspaceSecretMeta: store.WorkspaceSecretMeta{
						ID:             uuid.New(),
						BucketID:       bucketID,
						ServiceID:      githubSvcID,
						KeyName:        clientSecretKey,
						CredentialType: "oauth",
					},
					EncryptedValue: encClientSecret,
					EncryptedDEK:   wrappedDEK,
				},
			},
		},
	}

	st := &connectRuntimeIntegrationStore{
		integrationRuntimeStore: baseStore,
		connections:             map[uuid.UUID]store.AuthConnection{},
	}

	validator := auth.NewExecutionTokenValidator(st)
	quota := auth.NewTokenQuotaLimiter()
	catalog := sandbox.NewFlatCatalogResolver(st, uuid.Nil)
	physical := sandbox.NewTokenPhysicalExecutor(st, masterKey, engine.NewDispatcher(), nil)
	runtimeExec := sandbox.NewTokenRuntimeExecutor(catalog, physical, &stubCapabilityAppRunner{}, quota)
	connectSvc := NewRuntimeConnectService(RuntimeConnectDeps{
		Store:       st,
		Verifier:    &mockVerifier{serviceMetadata: githubMeta},
		MasterKey:   masterKey,
		RedirectURI: "https://engine.example.com/workspace/connect/callback",
		Validator:   validator,
	})
	mcpHandler := sandbox.NewTokenMCPHandler(validator, runtimeExec)
	mcpHandler.SetConnectActionMinter(connectSvc.MintMCPConnectAction)

	router := chi.NewRouter()
	MountTokenRuntimeRoutes(router, TokenRuntimeHandlerDeps{
		Validator: validator,
		Executor:  runtimeExec,
		Connect:   connectSvc,
	})
	connectSvc.MountRoutes(router)
	sandbox.MountTokenMCPRoutes(router, mcpHandler)

	return &oauthRuntimeHarness{
		router:       router,
		store:        st,
		bucketID:     bucketID,
		serviceID:    githubSvcID,
		versionID:    githubVerID,
		otherSvcID:   otherSvcID,
		providerHits: &providerHits,
		closeFn:      provider.Close,
	}
}

// TestInBandOAuthExecuteRerunAndIdempotencyRelease verifies zero-friction in-band OAuth links on POST /v1/execute,
// read_handle issuance (including unkeyed sync reads), idempotency key release, rerun after connect, and reconnect flows.
func TestInBandOAuthExecuteRerunAndIdempotencyRelease(t *testing.T) {
	h := newOAuthRuntimeHarness(t)
	defer h.closeFn()

	token := "fused-tok-oauth-inband-1"
	h.store.addToken(token, store.ExecutionToken{
		Name:              "dynamic-github-token",
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"github:*"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	// 1) First call with unconnected end_user_ref and an explicit Idempotency-Key returns status="action_required" + authorize_url.
	execBody := `{"operation":"github:listRepos","input":{},"selector":{"end_user_ref":"user_42","return_url":"https://app.example/connected"}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/execute", strings.NewReader(execBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-gh-1")
	rr := httptest.NewRecorder()
	h.router.ServeHTTP(rr, req)

	// Action-required responses use HTTP 200 receipt envelope with status_code 409.
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 action_required envelope, got %d: %s", rr.Code, rr.Body.String())
	}
	rawBody := rr.Body.String()
	// Runtime receipt must never leak internal bucket, grant, token, or service UUIDs.
	for _, forbidden := range []string{"bucket_id", "grant_id", "token_id", "auth_connection_id", h.bucketID.String(), h.serviceID.String()} {
		if strings.Contains(rawBody, forbidden) {
			t.Fatalf("runtime action_required response leaked internal identifier %q: %s", forbidden, rawBody)
		}
	}

	var firstReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(rr.Body.Bytes(), &firstReceipt); err != nil {
		t.Fatalf("decode first receipt: %v", err)
	}
	// Verify complete action_required receipt contract and persisted connect session.
	if firstReceipt.Status != runtimeStatusActionRequired || firstReceipt.StatusCode != http.StatusConflict {
		t.Fatalf("unexpected receipt status=%q status_code=%d", firstReceipt.Status, firstReceipt.StatusCode)
	}
	if firstReceipt.ActionRequired == nil {
		t.Fatalf("expected action_required payload on receipt: %+v", firstReceipt)
	}
	if firstReceipt.ActionRequired.Type != "oauth_connect" || firstReceipt.ActionRequired.Reason != "connection_required" || firstReceipt.ActionRequired.Service != "github" || firstReceipt.ActionRequired.AuthName != "github_oauth" {
		t.Fatalf("unexpected action_required fields: %+v", firstReceipt.ActionRequired)
	}
	parsedAuthURL, err := url.Parse(firstReceipt.ActionRequired.AuthorizeURL)
	if err != nil || parsedAuthURL.Scheme != "https" || parsedAuthURL.Query().Get("state") == "" || parsedAuthURL.Query().Get("code_challenge") == "" {
		t.Fatalf("invalid authorize_url %q: %v", firstReceipt.ActionRequired.AuthorizeURL, err)
	}
	if firstReceipt.Error == nil || firstReceipt.Error.Code != "connection_required" || firstReceipt.Error.Retryable == nil || !*firstReceipt.Error.Retryable {
		t.Fatalf("unexpected error detail: %+v", firstReceipt.Error)
	}
	if firstReceipt.ReadHandle == "" {
		t.Fatalf("expected non-empty read_handle on action_required receipt for post-OAuth rerun")
	}
	if len(h.store.createdSessions) != 1 || h.store.createdSessions[0].EndUserRef != "user_42" || h.store.createdSessions[0].ReturnURL != "https://app.example/connected" {
		t.Fatalf("unexpected persisted connect sessions: %+v", h.store.createdSessions)
	}

	// 2) Unkeyed sync native read hitting connection_required MUST also issue a read_handle so rerun works.
	unkeyedReq := httptest.NewRequest(http.MethodPost, "/v1/execute", strings.NewReader(execBody))
	unkeyedReq.Header.Set("Authorization", "Bearer "+token)
	unkeyedReq.Header.Set("Content-Type", "application/json")
	unkeyedRR := httptest.NewRecorder()
	h.router.ServeHTTP(unkeyedRR, unkeyedReq)
	var unkeyedReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(unkeyedRR.Body.Bytes(), &unkeyedReceipt); err != nil {
		t.Fatalf("decode unkeyed receipt: %v", err)
	}
	if unkeyedReceipt.Status != runtimeStatusActionRequired || unkeyedReceipt.ReadHandle == "" || unkeyedReceipt.ActionRequired == nil {
		t.Fatalf("unkeyed sync read must return action_required with read_handle, got %+v", unkeyedReceipt)
	}

	// 3) Simulate user_42 finishing the browser OAuth flow and persisting their encrypted AuthConnection.
	h.store.saveOAuthConnection(t, h.bucketID, h.serviceID, h.versionID, "user_42", "github_oauth", "gho_live_token", "")

	// 4) Rerunning the original action_required execution via read_handle succeeds immediately against GitHub.
	rerunReq := httptest.NewRequest(http.MethodPost, "/v1/executions/"+firstReceipt.ExecutionID.String()+"/rerun", bytes.NewReader([]byte(`{}`)))
	rerunReq.Header.Set("Authorization", "Bearer "+token)
	rerunReq.Header.Set("Content-Type", "application/json")
	rerunReq.Header.Set("X-Execution-Read-Handle", firstReceipt.ReadHandle)
	rerunRR := httptest.NewRecorder()
	h.router.ServeHTTP(rerunRR, rerunReq)
	if rerunRR.Code != http.StatusOK {
		t.Fatalf("expected 200 on post-OAuth rerun, got %d: %s", rerunRR.Code, rerunRR.Body.String())
	}
	var rerunReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(rerunRR.Body.Bytes(), &rerunReceipt); err != nil {
		t.Fatalf("decode rerun receipt: %v", err)
	}
	if rerunReceipt.Status != runtimeStatusCompleted || !strings.Contains(string(rerunReceipt.Output), "fused/core") {
		t.Fatalf("expected completed rerun with provider repos, got body=%s", rerunRR.Body.String())
	}

	// 5) Retrying POST /v1/execute with the exact same Idempotency-Key ("idem-gh-1") must succeed (slot was released!).
	retryReq := httptest.NewRequest(http.MethodPost, "/v1/execute", strings.NewReader(execBody))
	retryReq.Header.Set("Authorization", "Bearer "+token)
	retryReq.Header.Set("Content-Type", "application/json")
	retryReq.Header.Set("Idempotency-Key", "idem-gh-1")
	retryRR := httptest.NewRecorder()
	h.router.ServeHTTP(retryRR, retryReq)
	if retryRR.Code != http.StatusOK {
		t.Fatalf("expected 200 on retry with released idempotency key, got %d: %s", retryRR.Code, retryRR.Body.String())
	}
	var retryReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(retryRR.Body.Bytes(), &retryReceipt); err != nil {
		t.Fatalf("decode retry receipt: %v", err)
	}
	if retryReceipt.Status != runtimeStatusCompleted || retryReceipt.Replayed || !strings.Contains(string(retryReceipt.Output), "fused/sdk") {
		t.Fatalf("expected fresh completed execution after released idempotency key, got %+v", retryReceipt)
	}
	if h.providerHits.Load() != 2 {
		t.Fatalf("expected 2 live provider calls (rerun + retry), got %d", h.providerHits.Load())
	}

	// 6) When the connection transitions to reconnect_required, POST /v1/execute returns action_required with reason="reconnect_required".
	h.store.saveOAuthConnection(t, h.bucketID, h.serviceID, h.versionID, "user_42", "github_oauth", "gho_expired", "reconnect_required")
	reconnReq := httptest.NewRequest(http.MethodPost, "/v1/execute", strings.NewReader(execBody))
	reconnReq.Header.Set("Authorization", "Bearer "+token)
	reconnReq.Header.Set("Content-Type", "application/json")
	reconnRR := httptest.NewRecorder()
	h.router.ServeHTTP(reconnRR, reconnReq)
	var reconnReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(reconnRR.Body.Bytes(), &reconnReceipt); err != nil {
		t.Fatalf("decode reconnect receipt: %v", err)
	}
	if reconnReceipt.Status != runtimeStatusActionRequired || reconnReceipt.ActionRequired == nil || reconnReceipt.ActionRequired.Reason != "reconnect_required" || reconnReceipt.Error == nil || reconnReceipt.Error.Code != "reconnect_required" {
		t.Fatalf("expected reconnect_required action_required receipt, got %+v", reconnReceipt)
	}
}

// TestInBandOAuthMCPToolCall verifies that MCP tools/call returns a clickable OAuth authorize_url
// and structured status="action_required" before connect, then status="completed" once connected.
func TestInBandOAuthMCPToolCall(t *testing.T) {
	h := newOAuthRuntimeHarness(t)
	defer h.closeFn()

	token := "fused-tok-mcp-oauth-1"
	h.store.addToken(token, store.ExecutionToken{
		Name:              "mcp-github-token",
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"github:listRepos"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	// 1) Initialize an MCP session.
	initReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"test-agent","version":"1.0"}}}`))
	initReq.Header.Set("Authorization", "Bearer "+token)
	initReq.Header.Set("Content-Type", "application/json")
	initRR := httptest.NewRecorder()
	h.router.ServeHTTP(initRR, initReq)
	if initRR.Code != http.StatusOK {
		t.Fatalf("MCP initialize failed: %d %s", initRR.Code, initRR.Body.String())
	}
	sessionID := initRR.Header().Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("expected Mcp-Session-Id header from initialize")
	}

	// 2) Invoke execute for github:listRepos with host-supplied X-Fused-End-User-Ref and verify in-band action_required result.
	callPayload := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"execute","arguments":{"operation":"github:listRepos","input":{}}}}`
	callReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(callPayload))
	callReq.Header.Set("Authorization", "Bearer "+token)
	callReq.Header.Set("Content-Type", "application/json")
	callReq.Header.Set("Mcp-Session-Id", sessionID)
	callReq.Header.Set("X-Fused-End-User-Ref", "mcp_user_7")
	callReq.Header.Set("X-Fused-Return-URL", "https://chat.example/done")
	callRR := httptest.NewRecorder()
	h.router.ServeHTTP(callRR, callReq)
	if callRR.Code != http.StatusOK {
		t.Fatalf("MCP tools/call status = %d: %s", callRR.Code, callRR.Body.String())
	}

	var rpcResp struct {
		Result struct {
			IsError           bool                   `json:"isError"`
			Content           []struct{ Text string } `json:"content"`
			StructuredContent map[string]any         `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(callRR.Body.Bytes(), &rpcResp); err != nil {
		t.Fatalf("decode MCP tools/call response: %v", err)
	}
	if !rpcResp.Result.IsError {
		t.Fatalf("expected MCP action_required tool result to set isError=true: %s", callRR.Body.String())
	}
	if rpcResp.Result.StructuredContent["status"] != "action_required" {
		t.Fatalf("expected structuredContent.status=action_required, got %+v", rpcResp.Result.StructuredContent)
	}
	actionObj, ok := rpcResp.Result.StructuredContent["action_required"].(map[string]any)
	if !ok {
		t.Fatalf("expected structuredContent.action_required object, got %+v", rpcResp.Result.StructuredContent)
	}
	authURL, _ := actionObj["authorize_url"].(string)
	if !strings.HasPrefix(authURL, "https://auth.example/authorize") || len(rpcResp.Result.Content) == 0 || !strings.Contains(rpcResp.Result.Content[0].Text, authURL) {
		t.Fatalf("expected clickable authorize_url in MCP content and structuredContent, got url=%q text=%+v", authURL, rpcResp.Result.Content)
	}

	// 3) Connect mcp_user_7 and repeat the identical MCP tool call; it should succeed with status="completed".
	h.store.saveOAuthConnection(t, h.bucketID, h.serviceID, h.versionID, "mcp_user_7", "github_oauth", "gho_live_token", "")
	callReq2 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(callPayload))
	callReq2.Header.Set("Authorization", "Bearer "+token)
	callReq2.Header.Set("Content-Type", "application/json")
	callReq2.Header.Set("Mcp-Session-Id", sessionID)
	callReq2.Header.Set("X-Fused-End-User-Ref", "mcp_user_7")
	callReq2.Header.Set("X-Fused-Return-URL", "https://chat.example/done")
	callRR2 := httptest.NewRecorder()
	h.router.ServeHTTP(callRR2, callReq2)
	var rpcResp2 struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(callRR2.Body.Bytes(), &rpcResp2); err != nil {
		t.Fatalf("decode second MCP response: %v", err)
	}
	if rpcResp2.Result.IsError || rpcResp2.Result.StructuredContent["status"] != "completed" {
		t.Fatalf("expected completed MCP call after connect, got %s", callRR2.Body.String())
	}
}

// TestRuntimeConnectSessionsAndStatusEndpoints verifies explicit Execution-Token-authenticated
// POST /v1/connect/sessions and GET /v1/connect/status including scope, actor, and fixed-binding isolation.
func TestRuntimeConnectSessionsAndStatusEndpoints(t *testing.T) {
	h := newOAuthRuntimeHarness(t)
	defer h.closeFn()

	dynamicToken := "fused-tok-connect-dynamic"
	h.store.addToken(dynamicToken, store.ExecutionToken{
		Name:              "connect-dynamic",
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"github:*"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	// 1) Status before connecting reports connected=false, status="not_connected" without leaking internal IDs.
	statusReq := httptest.NewRequest(http.MethodGet, "/v1/connect/status?service=github&end_user_ref=user_99", nil)
	statusReq.Header.Set("Authorization", "Bearer "+dynamicToken)
	statusRR := httptest.NewRecorder()
	h.router.ServeHTTP(statusRR, statusReq)
	if statusRR.Code != http.StatusOK {
		t.Fatalf("connect status before connect = %d: %s", statusRR.Code, statusRR.Body.String())
	}
	if strings.Contains(statusRR.Body.String(), h.bucketID.String()) || strings.Contains(statusRR.Body.String(), "bucket_id") {
		t.Fatalf("connect status leaked bucket metadata: %s", statusRR.Body.String())
	}
	var statusResp RuntimeConnectStatusResponse
	if err := json.Unmarshal(statusRR.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("decode connect status: %v", err)
	}
	if statusResp.Connected || statusResp.Status != "not_connected" || statusResp.Service != "github" || statusResp.EndUserRef != "user_99" {
		t.Fatalf("unexpected initial connect status: %+v", statusResp)
	}

	// 2) Starting an explicit runtime connect session mints an authorize_url using only the Execution Token.
	startReq := httptest.NewRequest(http.MethodPost, "/v1/connect/sessions", strings.NewReader(`{"service":"github","end_user_ref":"user_99","return_url":"https://app.example/done"}`))
	startReq.Header.Set("Authorization", "Bearer "+dynamicToken)
	startReq.Header.Set("Content-Type", "application/json")
	startRR := httptest.NewRecorder()
	h.router.ServeHTTP(startRR, startReq)
	if startRR.Code != http.StatusOK {
		t.Fatalf("connect session start = %d: %s", startRR.Code, startRR.Body.String())
	}
	var startResp RuntimeConnectSessionResponse
	if err := json.Unmarshal(startRR.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("decode connect start response: %v", err)
	}
	if startResp.Service != "github" || startResp.AuthName != "github_oauth" || !strings.HasPrefix(startResp.AuthorizeURL, "https://auth.example/authorize") || startResp.ExpiresAt == "" {
		t.Fatalf("unexpected connect start response: %+v", startResp)
	}

	// 3) After connecting, status reports connected=true, status="connected"; when stale, status="reconnect_required".
	conn := h.store.saveOAuthConnection(t, h.bucketID, h.serviceID, h.versionID, "user_99", "github_oauth", "gho_live_token", "")
	statusRR2 := httptest.NewRecorder()
	h.router.ServeHTTP(statusRR2, statusReq)
	var statusResp2 RuntimeConnectStatusResponse
	if err := json.Unmarshal(statusRR2.Body.Bytes(), &statusResp2); err != nil {
		t.Fatalf("decode connected status: %v", err)
	}
	if !statusResp2.Connected || statusResp2.Status != "connected" || statusResp2.AuthName != "github_oauth" {
		t.Fatalf("expected connected status, got %+v", statusResp2)
	}

	h.store.saveOAuthConnection(t, h.bucketID, h.serviceID, h.versionID, "user_99", "github_oauth", "gho_expired", "reconnect_required")
	statusRR3 := httptest.NewRecorder()
	h.router.ServeHTTP(statusRR3, statusReq)
	var statusResp3 RuntimeConnectStatusResponse
	if err := json.Unmarshal(statusRR3.Body.Bytes(), &statusResp3); err != nil {
		t.Fatalf("decode reconnect status: %v", err)
	}
	if statusResp3.Connected || statusResp3.Status != "reconnect_required" {
		t.Fatalf("expected reconnect_required status, got %+v", statusResp3)
	}

	// 4) Service outside the token's allowlist fails closed with 403 token_operation_forbidden.
	unauthReq := httptest.NewRequest(http.MethodPost, "/v1/connect/sessions", strings.NewReader(`{"service":"other-svc","end_user_ref":"user_99"}`))
	unauthReq.Header.Set("Authorization", "Bearer "+dynamicToken)
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthRR := httptest.NewRecorder()
	h.router.ServeHTTP(unauthRR, unauthReq)
	if unauthRR.Code != http.StatusForbidden || !strings.Contains(unauthRR.Body.String(), "token_operation_forbidden") {
		t.Fatalf("expected 403 token_operation_forbidden for unauthorized service, got %d: %s", unauthRR.Code, unauthRR.Body.String())
	}

	// 5) Verified actor-bound tokens cannot pass arbitrary end_user_ref values to /v1/connect/*.
	actorToken := "fused-tok-actor-verified"
	h.store.addToken(actorToken, store.ExecutionToken{
		Name:                     "actor-bound",
		DefaultBucketID:          &h.bucketID,
		AllowedOperations:        []string{"github:*"},
		AllowedTransports:        []string{auth.ExecutionTransportRuntime},
		BindingMode:              store.ExecutionTokenBindingFixed,
		VerifiedActorFingerprint: "sha256-alice",
	})
	actorReq := httptest.NewRequest(http.MethodGet, "/v1/connect/status?service=github&end_user_ref=bob", nil)
	actorReq.Header.Set("Authorization", "Bearer "+actorToken)
	actorRR := httptest.NewRecorder()
	h.router.ServeHTTP(actorRR, actorReq)
	if actorRR.Code != http.StatusForbidden || !strings.Contains(actorRR.Body.String(), "actor_binding_mismatch") {
		t.Fatalf("expected 403 actor_binding_mismatch for verified actor token, got %d: %s", actorRR.Code, actorRR.Body.String())
	}

	// 6) Fixed-binding tokens are confined strictly to their pinned end_user_ref (cannot probe or connect another user).
	fixedToken := "fused-tok-fixed-user99"
	h.store.addToken(fixedToken, store.ExecutionToken{
		Name:              "fixed-user99",
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"github:*"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime},
		BindingMode:       store.ExecutionTokenBindingFixed,
	}, store.ExecutionTokenBinding{
		ServiceID:        h.serviceID,
		AuthName:         "github_oauth",
		AuthConnectionID: conn.ID,
	})
	crossUserReq := httptest.NewRequest(http.MethodGet, "/v1/connect/status?service=github&end_user_ref=someone_else", nil)
	crossUserReq.Header.Set("Authorization", "Bearer "+fixedToken)
	crossUserRR := httptest.NewRecorder()
	h.router.ServeHTTP(crossUserRR, crossUserReq)
	if crossUserRR.Code != http.StatusForbidden || !strings.Contains(crossUserRR.Body.String(), "token_binding_mismatch") {
		t.Fatalf("expected 403 token_binding_mismatch on cross-user probe, got %d: %s", crossUserRR.Code, crossUserRR.Body.String())
	}

	// Fixed-binding token inspecting its own pinned user (even omitting end_user_ref) succeeds cleanly.
	ownStatusReq := httptest.NewRequest(http.MethodGet, "/v1/connect/status?service=github", nil)
	ownStatusReq.Header.Set("Authorization", "Bearer "+fixedToken)
	ownStatusRR := httptest.NewRecorder()
	h.router.ServeHTTP(ownStatusRR, ownStatusReq)
	if ownStatusRR.Code != http.StatusOK || !strings.Contains(ownStatusRR.Body.String(), `"end_user_ref":"user_99"`) {
		t.Fatalf("expected 200 own pinned status, got %d: %s", ownStatusRR.Code, ownStatusRR.Body.String())
	}

	// 7) MCP-only or A2A-only surface-qualified tokens authorize /v1/connect/* for their owning base service.
	mcpOnlyToken := "fused-tok-github-mcp-only"
	h.store.addToken(mcpOnlyToken, store.ExecutionToken{
		Name:              "github-mcp-only",
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"github/mcp:get_me"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	mcpStatusReq := httptest.NewRequest(http.MethodGet, "/v1/connect/status?service=github&end_user_ref=user_99", nil)
	mcpStatusReq.Header.Set("Authorization", "Bearer "+mcpOnlyToken)
	mcpStatusRR := httptest.NewRecorder()
	h.router.ServeHTTP(mcpStatusRR, mcpStatusReq)
	// Tokens granting only `github/mcp:get_me` must be permitted to inspect OAuth connection status for `github`.
	if mcpStatusRR.Code != http.StatusOK {
		t.Fatalf("expected 200 for MCP-only token connect status, got %d: %s", mcpStatusRR.Code, mcpStatusRR.Body.String())
	}
	mcpStartReq := httptest.NewRequest(http.MethodPost, "/v1/connect/sessions", strings.NewReader(`{"service":"github","end_user_ref":"user_100"}`))
	mcpStartReq.Header.Set("Authorization", "Bearer "+mcpOnlyToken)
	mcpStartReq.Header.Set("Content-Type", "application/json")
	mcpStartRR := httptest.NewRecorder()
	h.router.ServeHTTP(mcpStartRR, mcpStartReq)
	// Tokens granting only `github/mcp:get_me` must be permitted to start an OAuth connect session for `github`.
	if mcpStartRR.Code != http.StatusOK {
		t.Fatalf("expected 200 for MCP-only token connect start, got %d: %s", mcpStartRR.Code, mcpStartRR.Body.String())
	}
}
