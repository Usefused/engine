package sandbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

type mcpUnifiedAppFixture struct {
	listed      int
	executed    int
	operation   string
	input       json.RawMessage
	pagination  *engine.PaginationIntent
	authContext map[string]any
	ops         []MCPUnifiedAppOperation
	execErr     error
	listErr     error
}

// ListUnifiedAppMCPOperations returns the fixture's token-filtered public exports.
func (fixture *mcpUnifiedAppFixture) ListUnifiedAppMCPOperations(_ context.Context, identity auth.RuntimeIdentity) ([]MCPUnifiedAppOperation, error) {
	fixture.listed++
	// Surface injected listing errors before inspecting fixture operations.
	if fixture.listErr != nil {
		return nil, fixture.listErr
	}
	// Apply the caller's token policy when custom operations are supplied.
	if len(fixture.ops) > 0 {
		out := make([]MCPUnifiedAppOperation, 0, len(fixture.ops))
		for _, op := range fixture.ops {
			// Mirror production catalogue filtering so unauthorized exports remain hidden.
			if identity.AllowsOperation(op.OperationID) {
				out = append(out, op)
			}
		}
		return out, nil
	}
	return []MCPUnifiedAppOperation{{
		OperationID: "orders.summarize",
		Kind:        "function",
		Description: "Summarize orders",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`),
	}}, nil
}

// ExecuteUnifiedAppMCPOperation records the invoked export, input, pagination intent, and forwarded MCP auth context.
func (fixture *mcpUnifiedAppFixture) ExecuteUnifiedAppMCPOperation(ctx context.Context, _ auth.RuntimeIdentity, operation string, input json.RawMessage, pagination *engine.PaginationIntent) (json.RawMessage, error) {
	fixture.executed++
	fixture.operation = operation
	fixture.input = append(json.RawMessage(nil), input...)
	fixture.pagination = pagination
	fixture.authContext = MCPAuthContextFromContext(ctx)
	// Propagate injected adapter failures to verify /mcp/call error mapping.
	if fixture.execErr != nil {
		return nil, fixture.execErr
	}
	return json.RawMessage(`{"operation":"` + operation + `","executionId":"11111111-1111-4111-8111-111111111111","status":"succeeded","output":{"customerId":"cus_123"}}`), nil
}

// TestMCPExecuteToolRemovesSingletonExecuteBranch verifies HostedMCP Unified Apps
// do not inject a hardcoded "operation": {"const": "execute"} schema branch.
func TestMCPExecuteToolRemovesSingletonExecuteBranch(t *testing.T) {
	fixture := &mcpUnifiedAppFixture{}
	SetMCPCapabilityAdapter(fixture)
	defer SetMCPCapabilityAdapter(nil)
	appID := uuid.New()
	admission := &mcpModernAdmission{
		target:   &store.MCPRouteTarget{AppID: appID},
		identity: auth.RuntimeIdentity{AppID: appID, Kind: store.AppKindUnifiedApp, HostedMCP: true, TokenPolicy: store.AppTokenPolicy{AllowAll: true}},
		server:   FixtureServerMetadata{Name: "support", Title: "support", Version: "1.0.0", Description: "Support app"},
	}
	base := map[string]any{"name": "execute", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"script": map[string]any{"type": "string"}}, "required": []string{"script"}}}
	catalogue := map[string]any{"tools": []any{base}}
	if err := appendMCPHostedCapabilityTools(context.Background(), catalogue, admission); err != nil {
		t.Fatal(err)
	}
	// The tool schema must remain free of the removed singleton oneOf execute branch.
	if len(catalogue["tools"].([]any)) != 1 || fixture.listed != 1 || base["inputSchema"].(map[string]any)["oneOf"] != nil {
		t.Fatalf("catalogue = %#v, list calls = %d", catalogue, fixture.listed)
	}
	desc, _ := base["description"].(string)
	if !strings.Contains(desc, "search_docs") {
		t.Fatalf("expected execute description to direct callers to search_docs, got %q", desc)
	}
}

// assertMCPUnifiedAppResult checks that MCP projected the durable envelope and exact input.
func assertMCPUnifiedAppResult(t *testing.T, response []byte, fixture *mcpUnifiedAppFixture) {
	t.Helper()
	var envelope struct {
		Result struct {
			StructuredContent struct {
				ExecutionID string `json:"executionId"`
				Status      string `json:"status"`
				Output      struct {
					CustomerID string `json:"customerId"`
				} `json:"output"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		t.Fatal(err)
	}
	// The authored branch returns the same result identity and typed output as REST.
	if fixture.executed != 1 || string(fixture.input) != `{"name":"Jane"}` || envelope.Result.StructuredContent.ExecutionID == "" || envelope.Result.StructuredContent.Status != "succeeded" || envelope.Result.StructuredContent.Output.CustomerID != "cus_123" {
		t.Fatalf("response=%s calls=%d input=%s", response, fixture.executed, fixture.input)
	}
}

// TestMCPExecuteToolSkipsUnoptedSDK keeps ordinary SDK versions off the Unified App adapter.
func TestMCPExecuteToolSkipsUnoptedSDK(t *testing.T) {
	fixture := &mcpUnifiedAppFixture{}
	SetMCPCapabilityAdapter(fixture)
	defer SetMCPCapabilityAdapter(nil)
	appID := uuid.New()
	admission := &mcpModernAdmission{target: &store.MCPRouteTarget{AppID: appID}, identity: auth.RuntimeIdentity{AppID: appID, Kind: store.AppKindSDK}}
	catalogue := map[string]any{"tools": []any{}}
	if err := appendMCPHostedCapabilityTools(context.Background(), catalogue, admission); err != nil {
		t.Fatal(err)
	}
	if fixture.listed != 0 || fixture.executed != 0 {
		t.Fatalf("unopted adapter calls list=%d execute=%d", fixture.listed, fixture.executed)
	}
}

// mcpTestTokenValidator returns a caller-configured identity or error per invocation.
type mcpTestTokenValidator struct {
	fn func(ctx context.Context, appID uuid.UUID, token string) (auth.RuntimeIdentity, error)
}

// Validate delegates test token validation to the configured callback.
func (v mcpTestTokenValidator) Validate(ctx context.Context, appID uuid.UUID, token string) (auth.RuntimeIdentity, error) {
	return v.fn(ctx, appID, token)
}

// mcpTestRouteResolver returns a caller-configured active target per route UUID.
type mcpTestRouteResolver struct {
	fn func(ctx context.Context, routeID uuid.UUID) (*store.MCPRouteTarget, error)
}

// ResolveMCPRoute delegates test route resolution to the configured callback.
func (r mcpTestRouteResolver) ResolveMCPRoute(ctx context.Context, routeID uuid.UUID) (*store.MCPRouteTarget, error) {
	return r.fn(ctx, routeID)
}

// TestMCPCallUnifiedAppEnforcesAuthPromotionAndPagination verifies /mcp/call
// re-validates tokens and active target on every call, executes mixed native+function
// exports, denies private/forbidden ops, and rejects pagination on function/non-read ops.
func TestMCPCallUnifiedAppEnforcesAuthPromotionAndPagination(t *testing.T) {
	appID := uuid.New()
	promotedAppID := uuid.New()
	tokenID := uuid.New()
	principalID := uuid.New()
	activeTarget := appID
	revoked := false
	policy := store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"jira.getIssue", "jira.createIssue", "orders.summarize"}}

	oldValidator, oldResolver := globalTokenValidator, globalMCPRouteResolver
	t.Cleanup(func() { globalTokenValidator, globalMCPRouteResolver = oldValidator, oldResolver })
	globalTokenValidator = mcpTestTokenValidator{fn: func(_ context.Context, id uuid.UUID, tok string) (auth.RuntimeIdentity, error) {
		// Reject revoked, mismatched-token, or cross-app calls to simulate live re-validation.
		if revoked || tok != "live-tok" || id != appID {
			return auth.RuntimeIdentity{}, auth.ErrUnauthorized
		}
		return auth.RuntimeIdentity{
			AppID: appID, TokenID: tokenID, PrincipalID: principalID, Kind: store.AppKindUnifiedApp,
			HostedMCP: true, Status: store.AppStatusActive, TokenPolicy: policy,
		}, nil
	}}
	var resolvedRouteID uuid.UUID
	globalMCPRouteResolver = mcpTestRouteResolver{fn: func(_ context.Context, routeID uuid.UUID) (*store.MCPRouteTarget, error) {
		resolvedRouteID = routeID
		// Mirror ResolveMCPRoute SQL semantics: superseded Unified App version IDs fail with ErrAppNotFound.
		if routeID != activeTarget {
			return nil, store.ErrAppNotFound
		}
		return &store.MCPRouteTarget{AppID: activeTarget}, nil
	}}

	adapter := &mcpUnifiedAppFixture{}
	SetMCPCapabilityAdapter(adapter)
	defer SetMCPCapabilityAdapter(nil)

	fixture := newFixtureFromOperations(context.Background(), []FixtureOperation{
		{
			Kind: "native", OperationID: "jira.getIssue", Name: "jira.getIssue", Method: "GET", Path: "/issues/{id}",
			Pagination: FixturePagination{Supported: true, CallerBoundSupported: true, EngineMaxPages: 5},
		},
		{
			Kind: "native", OperationID: "jira.createIssue", Name: "jira.createIssue", Method: "POST", Path: "/issues",
			Pagination: FixturePagination{Supported: false, CallerBoundSupported: false},
		},
		{
			Kind: "function", OperationID: "orders.summarize", Name: "orders.summarize",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pagination:  FixturePagination{Supported: false, CallerBoundSupported: false},
		},
	})
	sessionID := uuid.NewString()
	mcpSessions.Lock()
	// Record handshake auth context to verify /mcp/call forwards connected-auth selectors to the Unified App adapter.
	authCtxHolder := map[string]any{"fused_end_user_ref": "user-42", "fused_resource_id": "11111111-1111-4111-8111-111111111111"}
	mcpSessions.m[sessionID] = &mcpSession{
		appID: appID.String(), sessionID: sessionID, tokenID: tokenID, principalID: principalID, token: "live-tok",
		authContext: authCtxHolder, pendingRequests: make(map[string]struct{}), fixture: fixture,
	}
	mcpSessions.Unlock()
	t.Cleanup(func() {
		mcpSessions.Lock()
		delete(mcpSessions.m, sessionID)
		mcpSessions.Unlock()
	})

	// callBridge posts one authenticated bridge request directly to mcpCallHandler.
	callBridge := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp/call", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+sessionID)
		rec := httptest.NewRecorder()
		mcpCallHandler(rec, req)
		return rec
	}

	// Native read export accepts bounded pagination and executes through the shared adapter.
	if rec := callBridge(`{"operation_id":"jira.getIssue","params":{},"pagination":{"maxPages":2}}`); rec.Code != http.StatusOK || adapter.operation != "jira.getIssue" || adapter.pagination == nil || adapter.pagination.MaxPages != 2 {
		t.Fatalf("native read call = %d %s (op=%q pag=%v)", rec.Code, rec.Body.String(), adapter.operation, adapter.pagination)
	}
	// Function export succeeds without pagination and rejects pagination controls.
	if rec := callBridge(`{"operation_id":"orders.summarize","params":{"limit":5}}`); rec.Code != http.StatusOK || adapter.operation != "orders.summarize" || adapter.pagination != nil {
		t.Fatalf("function call = %d %s (op=%q pag=%v)", rec.Code, rec.Body.String(), adapter.operation, adapter.pagination)
	}
	if rec := callBridge(`{"operation_id":"orders.summarize","params":{},"pagination":{"maxPages":1}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("function with pagination = %d %s, want 400", rec.Code, rec.Body.String())
	}
	// Native write export rejects pagination controls.
	if rec := callBridge(`{"operation_id":"jira.createIssue","params":{},"pagination":{"maxPages":1}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("native write with pagination = %d %s, want 400", rec.Code, rec.Body.String())
	}
	// Private operations absent from the session fixture return 404 without invoking the adapter.
	prevExec := adapter.executed
	if rec := callBridge(`{"operation_id":"slack.postMessage","params":{}}`); rec.Code != http.StatusNotFound || adapter.executed != prevExec {
		t.Fatalf("private op call = %d %s (executed=%d)", rec.Code, rec.Body.String(), adapter.executed)
	}
	// Revoked token policy rejects even an operation present in the session fixture with 403.
	policy.AllowedOperations = []string{"jira.getIssue"}
	if rec := callBridge(`{"operation_id":"orders.summarize","params":{}}`); rec.Code != http.StatusForbidden || adapter.executed != prevExec {
		t.Fatalf("disallowed op call = %d %s (executed=%d)", rec.Code, rec.Body.String(), adapter.executed)
	}
	// Verify authContext forwarding via typed context helper on Unified App /mcp/call.
	if seen := adapter.authContext; seen["fused_end_user_ref"] != "user-42" || seen["fused_resource_id"] != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("forwarded MCP authContext = %#v, want handshake selectors", seen)
	}
	// Verify route resolution was queried with the exact session appID.
	if resolvedRouteID != appID {
		t.Fatalf("ResolveMCPRoute called with %s, want %s", resolvedRouteID, appID)
	}
	// Post-promotion target mismatch rejects superseded appID with 401.
	activeTarget = promotedAppID
	if rec := callBridge(`{"operation_id":"jira.getIssue","params":{}}`); rec.Code != http.StatusUnauthorized || adapter.executed != prevExec {
		t.Fatalf("post-promotion call = %d %s (executed=%d)", rec.Code, rec.Body.String(), adapter.executed)
	}
	if resolvedRouteID != appID {
		t.Fatalf("post-promotion ResolveMCPRoute called with %s, want %s", resolvedRouteID, appID)
	}
	// Revoked bearer token forces reconnect with 401.
	activeTarget = appID
	revoked = true
	if rec := callBridge(`{"operation_id":"jira.getIssue","params":{}}`); rec.Code != http.StatusUnauthorized || adapter.executed != prevExec {
		t.Fatalf("revoked token call = %d %s (executed=%d)", rec.Code, rec.Body.String(), adapter.executed)
	}
}
