package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
)

// mapTokenValidator is an in-memory ExecutionTokenValidator keyed by raw bearer secret for MCP tests.
type mapTokenValidator struct {
	mu     sync.RWMutex
	tokens map[string]auth.ExecutionTokenIdentity
}

// ValidateExecutionToken returns the matching test identity or ErrExecutionTokenUnauthorized.
func (v *mapTokenValidator) ValidateExecutionToken(_ context.Context, token string) (auth.ExecutionTokenIdentity, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	id, ok := v.tokens[strings.TrimSpace(token)]
	// Reject unknown test tokens with the standard unauthorized sentinel.
	if !ok {
		return auth.ExecutionTokenIdentity{}, auth.ErrExecutionTokenUnauthorized
	}
	return id, nil
}

// postMCPJSON sends one JSON-RPC POST request to handler with optional bearer token, session ID, and headers.
func postMCPJSON(t *testing.T, handler http.Handler, bearer, sessionID string, extraHeaders map[string]string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	// Abort test immediately if test payload cannot serialize.
	if err != nil {
		t.Fatalf("marshal MCP request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://engine.local/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	// Attach Bearer Execution Token only when provided by the test case.
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	// Attach Mcp-Session-Id only when testing stateful session calls.
	if sessionID != "" {
		req.Header.Set(mcpSessionIDHeader, sessionID)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// buildMCPTestRuntime creates a realistic single-runtime MCP fixture with native acme-billing (getInvoice + private createRefund)
// and capability app billing-ops (public refundInvoice).
func buildMCPTestRuntime(t *testing.T, providerURL string, capExec CapabilityEntryExecutor, quota *auth.TokenQuotaLimiter) (*TokenRuntimeExecutor, uuid.UUID) {
	t.Helper()
	svcID := uuid.New()
	svcVerID := uuid.New()
	appFamID := uuid.New()
	appID := uuid.New()

	manifest := json.RawMessage(`{
		"schemaVersion": 1,
		"entries": [
			{
				"name": "refundInvoice",
				"description": "Issue a guarded invoice refund.",
				"idempotency": "on",
				"inputSchema": {
					"type": "object",
					"properties": { "invoiceId": { "type": "string" }, "reason": { "type": "string" } },
					"required": ["invoiceId", "reason"]
				},
				"outputSchema": { "type": "object" },
				"operations": ["acme-billing:getInvoice", "acme-billing:createRefund"]
			},
			{
				"name": "privateHelper",
				"private": true,
				"inputSchema": { "type": "object" }
			}
		]
	}`)

	catalogFixture := &stubFlatCatalogFixture{
		services: []store.WorkspaceService{{ServiceID: svcID, ServiceSlug: "acme-billing"}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {{ID: uuid.New(), ServiceID: svcID, Version: "1.0.0", ServiceVersionID: svcVerID, Status: "active"}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			svcVerID: {ID: svcID, ServiceVersionID: svcVerID, Name: "Acme Billing", BaseURL: providerURL},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			svcVerID: {
				{
					ID:          uuid.New(),
					Name:        "getInvoice",
					Description: "Retrieve an invoice by ID.",
					Method:      "GET",
					Path:        "/invoices/{invoiceId}",
					Parameters:  fusedobject.Parameters{{Name: "invoiceId", In: "path", Required: true, Type: "string"}},
					Responses: fusedobject.Responses{
						"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
					},
					SecurityRequirements: authrouting.Requirements{{}},
				},
				{
					ID:                   uuid.New(),
					Name:                 "createRefund",
					Description:          "Private write operation.",
					Method:               "POST",
					Path:                 "/refunds",
					Responses:            fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}},
					SecurityRequirements: authrouting.Requirements{{}},
				},
			},
		},
		apps: []CapabilityAppSnapshot{{
			AppFamilyID: appFamID,
			Slug:        "billing-ops",
			Versions: []CapabilityAppVersionSnapshot{{
				AppID:   appID,
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle:  &store.UnifiedAppBundle{AppID: appID, Manifest: manifest},
			}},
		}},
	}

	resolver := NewFlatCatalogResolverWithSources(catalogFixture, catalogFixture, catalogFixture, catalogFixture, catalogFixture)
	physical := NewTokenPhysicalExecutor(nil, nil, engine.NewDispatcher(), nil)
	return NewTokenRuntimeExecutor(resolver, physical, capExec, quota), svcID
}

// TestTokenMCPHandlerFullSessionAndCatalogIsolation proves one token runs native + capability operations over POST /mcp,
// hides private internal ops in search_docs, and denies direct calls to private ops with HTTP 403.
func TestTokenMCPHandlerFullSessionAndCatalogIsolation(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"inv_55","status":"paid"}`))
	}))
	defer provider.Close()

	capExec := &stubCapabilityExecutor{
		handler: func(_ context.Context, req CapabilityEntryRequest) (CapabilityEntryResult, error) {
			return CapabilityEntryResult{
				Output:     json.RawMessage(`{"refundId":"rf_55","entry":"` + req.EntryName + `"}`),
				StatusCode: http.StatusOK,
			}, nil
		},
	}

	runtimeExec, _ := buildMCPTestRuntime(t, provider.URL, capExec, auth.NewTokenQuotaLimiter())
	identity := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	validator := &mapTokenValidator{tokens: map[string]auth.ExecutionTokenIdentity{"fused-tok-mcp": identity}}
	handler := NewTokenMCPHandler(validator, runtimeExec)
	defer handler.Close()

	// 1. initialize establishes a tracked session and returns Mcp-Session-Id.
	initRec := postMCPJSON(t, handler, "fused-tok-mcp", "", nil, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if initRec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, body=%s", initRec.Code, initRec.Body.String())
	}
	sessionID := initRec.Header().Get(mcpSessionIDHeader)
	if sessionID == "" || !handler.HasSession(sessionID) {
		t.Fatalf("expected active Mcp-Session-Id header, got %q", sessionID)
	}

	// 2. notifications/initialized returns 202 Accepted.
	notifRec := postMCPJSON(t, handler, "fused-tok-mcp", sessionID, nil, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if notifRec.Code != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want 202", notifRec.Code)
	}

	// 3. ping succeeds on the active session.
	pingRec := postMCPJSON(t, handler, "fused-tok-mcp", sessionID, nil, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "ping",
	})
	if pingRec.Code != http.StatusOK {
		t.Fatalf("ping status = %d, want 200", pingRec.Code)
	}

	// 4. tools/list advertises search_docs and execute without exposing end_user_ref/resource_id tool args.
	listRec := postMCPJSON(t, handler, "fused-tok-mcp", sessionID, nil, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/list",
	})
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), "search_docs") || !strings.Contains(listRec.Body.String(), "execute") {
		t.Fatalf("tools/list = %d / %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), "end_user_ref") || strings.Contains(listRec.Body.String(), "resource_id") {
		t.Fatalf("tools/list must never expose end_user_ref/resource_id in model tool schemas: %s", listRec.Body.String())
	}

	// 5. search_docs returns ONLY acme-billing:getInvoice and billing-ops:refundInvoice (NEVER createRefund or privateHelper).
	searchRec := postMCPJSON(t, handler, "fused-tok-mcp", sessionID, nil, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params":  map[string]any{"name": "search_docs", "arguments": map[string]any{}},
	})
	if searchRec.Code != http.StatusOK {
		t.Fatalf("search_docs status = %d, body=%s", searchRec.Code, searchRec.Body.String())
	}
	searchBody := searchRec.Body.String()
	if !strings.Contains(searchBody, "acme-billing:getInvoice") || !strings.Contains(searchBody, "billing-ops:refundInvoice") {
		t.Fatalf("search_docs missing allowed operations: %s", searchBody)
	}
	if strings.Contains(searchBody, "createRefund") || strings.Contains(searchBody, "privateHelper") {
		t.Fatalf("search_docs leaked private internal operation: %s", searchBody)
	}

	// 6. execute runs native acme-billing:getInvoice directly through Go Dispatcher.
	nativeRec := postMCPJSON(t, handler, "fused-tok-mcp", sessionID, nil, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "execute",
			"arguments": map[string]any{
				"operation": "acme-billing:getInvoice",
				"input":     map[string]any{"invoiceId": "inv_55"},
			},
		},
	})
	if nativeRec.Code != http.StatusOK || !strings.Contains(nativeRec.Body.String(), `"inv_55"`) {
		t.Fatalf("MCP native execute = %d / %s", nativeRec.Code, nativeRec.Body.String())
	}

	// 7. execute runs capability billing-ops:refundInvoice via CapabilityEntryExecutor.
	capRec := postMCPJSON(t, handler, "fused-tok-mcp", sessionID, nil, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "execute",
			"arguments": map[string]any{
				"operation": "billing-ops:refundInvoice",
				"input":     map[string]any{"invoiceId": "inv_55", "reason": "duplicate"},
			},
		},
	})
	if capRec.Code != http.StatusOK || !strings.Contains(capRec.Body.String(), `"rf_55"`) {
		t.Fatalf("MCP capability execute = %d / %s", capRec.Code, capRec.Body.String())
	}

	// 8. Direct execute call to private internal acme-billing:createRefund fails with HTTP 403 token_operation_forbidden.
	deniedRec := postMCPJSON(t, handler, "fused-tok-mcp", sessionID, nil, map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "execute",
			"arguments": map[string]any{
				"operation": "acme-billing:createRefund",
				"input":     map[string]any{"invoiceId": "inv_55"},
			},
		},
	})
	if deniedRec.Code != http.StatusForbidden || !strings.Contains(deniedRec.Body.String(), "token_operation_forbidden") {
		t.Fatalf("private op direct call = %d / %s, want 403 token_operation_forbidden", deniedRec.Code, deniedRec.Body.String())
	}
}

// TestTokenMCPHandlerSecurityAndHeaderBindingEnforcement verifies auth boundaries, transport checks,
// cross-origin rejection, model-arg identity rejection, and fixed-vs-dynamic header selector handling.
func TestTokenMCPHandlerSecurityAndHeaderBindingEnforcement(t *testing.T) {
	var seenSelectors []TokenExecutionSelector
	capExec := &stubCapabilityExecutor{
		handler: func(_ context.Context, req CapabilityEntryRequest) (CapabilityEntryResult, error) {
			seenSelectors = append(seenSelectors, req.Selector)
			return CapabilityEntryResult{Output: json.RawMessage(`{"ok":true}`), StatusCode: http.StatusOK}, nil
		},
	}
	runtimeExec, _ := buildMCPTestRuntime(t, "http://127.0.0.1:1", capExec, auth.NewTokenQuotaLimiter())

	runtimeOnly := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime},
	})
	dynamicMCP := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	fixedMCP := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingFixed,
	})

	validator := &mapTokenValidator{tokens: map[string]auth.ExecutionTokenIdentity{
		"tok-runtime-only": runtimeOnly,
		"tok-dynamic-mcp":  dynamicMCP,
		"tok-fixed-mcp":    fixedMCP,
	}}
	handler := NewTokenMCPHandler(validator, runtimeExec)
	defer handler.Close()

	// 1. Missing Authorization header (even with X-API-Key) fails with 401.
	noAuth := postMCPJSON(t, handler, "", "", map[string]string{"X-API-Key": "fsk_control_key"}, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if noAuth.Code != http.StatusUnauthorized {
		t.Fatalf("X-API-Key only status = %d, want 401", noAuth.Code)
	}

	// 2. Cross-origin browser request fails with 403 mcp_origin_forbidden.
	crossOrigin := postMCPJSON(t, handler, "tok-dynamic-mcp", "", map[string]string{"Origin": "https://evil.example"}, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if crossOrigin.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", crossOrigin.Code)
	}

	// 3. Token lacking "mcp" transport fails with 403 token_transport_forbidden.
	badTransport := postMCPJSON(t, handler, "tok-runtime-only", "", nil, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if badTransport.Code != http.StatusForbidden || !strings.Contains(badTransport.Body.String(), "token_transport_forbidden") {
		t.Fatalf("runtime-only token on /mcp = %d / %s, want 403 token_transport_forbidden", badTransport.Code, badTransport.Body.String())
	}

	// 4. Model-supplied end_user_ref inside tool arguments is rejected with 400.
	spoofArg := postMCPJSON(t, handler, "tok-dynamic-mcp", "", nil, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "execute",
			"arguments": map[string]any{
				"operation":    "billing-ops:refundInvoice",
				"end_user_ref": "spoofed_user",
			},
		},
	})
	if spoofArg.Code != http.StatusBadRequest {
		t.Fatalf("model-supplied end_user_ref status = %d, want 400", spoofArg.Code)
	}

	// 5. Dynamic token forwards validated X-Fused-End-User-Ref / X-Fused-Resource-ID headers.
	resID := uuid.NewString()
	dynCall := postMCPJSON(t, handler, "tok-dynamic-mcp", "", map[string]string{
		"X-Fused-End-User-Ref": "cust_42",
		"X-Fused-Resource-ID":  resID,
	}, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "execute",
			"arguments": map[string]any{"operation": "billing-ops:refundInvoice"},
		},
	})
	if dynCall.Code != http.StatusOK {
		t.Fatalf("dynamic MCP execute = %d / %s", dynCall.Code, dynCall.Body.String())
	}

	// 6. Fixed token strips X-Fused-End-User-Ref / X-Fused-Resource-ID headers unconditionally.
	fixedCall := postMCPJSON(t, handler, "tok-fixed-mcp", "", map[string]string{
		"X-Fused-End-User-Ref": "cust_attacker",
		"X-Fused-Resource-ID":  uuid.NewString(),
	}, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "execute",
			"arguments": map[string]any{"operation": "billing-ops:refundInvoice"},
		},
	})
	if fixedCall.Code != http.StatusOK {
		t.Fatalf("fixed MCP execute = %d / %s", fixedCall.Code, fixedCall.Body.String())
	}
	if len(seenSelectors) != 2 || seenSelectors[0].EndUserRef != "cust_42" || seenSelectors[0].ResourceID != resID ||
		seenSelectors[1].EndUserRef != "" || seenSelectors[1].ResourceID != "" {
		t.Fatalf("unexpected selectors passed to executor: %+v", seenSelectors)
	}
}

// TestTokenMCPHandlerParentRevocationAndEffectiveExpiryTerminatesChildSessions proves parent revocation
// immediately terminates active child sessions (including cancelling in-flight tool calls) and sessions close at min(ExpiresAt, ParentExpiresAt).
func TestTokenMCPHandlerParentRevocationAndEffectiveExpiryTerminatesChildSessions(t *testing.T) {
	now := time.Now().UTC()
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	inFlightStarted := make(chan struct{})
	inFlightCancelled := make(chan struct{})
	capExec := &stubCapabilityExecutor{
		handler: func(ctx context.Context, _ CapabilityEntryRequest) (CapabilityEntryResult, error) {
			close(inFlightStarted)
			<-ctx.Done()
			close(inFlightCancelled)
			return CapabilityEntryResult{}, ctx.Err()
		},
	}

	runtimeExec, _ := buildMCPTestRuntime(t, "http://127.0.0.1:1", capExec, auth.NewTokenQuotaLimiter())

	parentID := uuid.New()
	childID := uuid.New()
	parentExp := now.Add(10 * time.Minute)
	childExp := now.Add(30 * time.Minute) // Parent expires earlier -> effective expiry must be min = parentExp!

	parentIdentity := buildTestIdentity(t, store.ExecutionToken{
		ID:                parentID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
		ExpiresAt:         &parentExp,
	})
	childIdentity := buildTestIdentity(t, store.ExecutionToken{
		ID:                childID,
		ParentTokenID:     &parentID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
		ExpiresAt:         &childExp,
	})
	childIdentity.ParentExpiresAt = &parentExp

	validator := &mapTokenValidator{tokens: map[string]auth.ExecutionTokenIdentity{
		"tok-parent": parentIdentity,
		"tok-child":  childIdentity,
	}}
	handler := NewTokenMCPHandlerWithClock(validator, runtimeExec, clock)
	defer handler.Close()

	// Initialize sessions for both parent and child tokens.
	parentInit := postMCPJSON(t, handler, "tok-parent", "", nil, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	childInit := postMCPJSON(t, handler, "tok-child", "", nil, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	parentSession := parentInit.Header().Get(mcpSessionIDHeader)
	childSession := childInit.Header().Get(mcpSessionIDHeader)
	if handler.ActiveSessionCount() != 2 {
		t.Fatalf("active sessions = %d, want 2", handler.ActiveSessionCount())
	}

	// Start an in-flight tool call on the child session.
	doneCall := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		doneCall <- postMCPJSON(t, handler, "tok-child", childSession, nil, map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params":  map[string]any{"name": "execute", "arguments": map[string]any{"operation": "billing-ops:refundInvoice"}},
		})
	}()
	<-inFlightStarted

	// Parent revocation terminates BOTH parent and child sessions immediately and cancels the in-flight child call!
	terminated := handler.InvalidateToken(parentID)
	if terminated != 2 {
		t.Fatalf("InvalidateToken(parentID) = %d, want 2", terminated)
	}
	select {
	case <-inFlightCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("parent revocation did not immediately cancel in-flight child MCP tool call")
	}
	<-doneCall

	if handler.HasSession(parentSession) || handler.HasSession(childSession) {
		t.Fatalf("sessions survived parent revocation")
	}

	// Verify effective min(ExpiresAt, ParentExpiresAt) closes child session once parent deadline passes.
	childInit2 := postMCPJSON(t, handler, "tok-child", "", nil, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "initialize"})
	childSession2 := childInit2.Header().Get(mcpSessionIDHeader)
	if !handler.HasSession(childSession2) {
		t.Fatal("expected second child session active before parent expiry")
	}
	clockMu.Lock()
	now = parentExp.Add(time.Second) // Past parentExp (10m), still well before childExp (30m).
	clockMu.Unlock()
	if handler.HasSession(childSession2) {
		t.Fatal("child session must close once min(ExpiresAt, ParentExpiresAt) elapses")
	}
	expiredPing := postMCPJSON(t, handler, "tok-child", childSession2, nil, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "ping"})
	if expiredPing.Code != http.StatusUnauthorized {
		t.Fatalf("request past parent expiry status = %d, want 401", expiredPing.Code)
	}
}

// TestTokenMCPHandlerSharedParentQuota verifies sibling substitute tokens on /mcp share their parent's RPM ceiling.
func TestTokenMCPHandlerSharedParentQuota(t *testing.T) {
	capExec := &stubCapabilityExecutor{}
	runtimeExec, _ := buildMCPTestRuntime(t, "http://127.0.0.1:1", capExec, auth.NewTokenQuotaLimiter())

	parentID := uuid.New()
	parentRPM := 2
	subA := buildTestIdentity(t, store.ExecutionToken{
		ID:                uuid.New(),
		ParentTokenID:     &parentID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
	})
	subA.ParentRateLimitRPM = &parentRPM
	subB := buildTestIdentity(t, store.ExecutionToken{
		ID:                uuid.New(),
		ParentTokenID:     &parentID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
	})
	subB.ParentRateLimitRPM = &parentRPM

	validator := &mapTokenValidator{tokens: map[string]auth.ExecutionTokenIdentity{"sub-a": subA, "sub-b": subB}}
	handler := NewTokenMCPHandler(validator, runtimeExec)
	defer handler.Close()

	callBody := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "execute", "arguments": map[string]any{"operation": "billing-ops:refundInvoice"}},
	}
	if rec := postMCPJSON(t, handler, "sub-a", "", nil, callBody); rec.Code != http.StatusOK {
		t.Fatalf("call 1 status = %d", rec.Code)
	}
	if rec := postMCPJSON(t, handler, "sub-b", "", nil, callBody); rec.Code != http.StatusOK {
		t.Fatalf("call 2 status = %d", rec.Code)
	}
	rec3 := postMCPJSON(t, handler, "sub-a", "", nil, callBody)
	// Confirm third call across sibling substitutes hits shared parent RPM limit.
	if rec3.Code != http.StatusTooManyRequests || !strings.Contains(rec3.Body.String(), "rate_limit_exceeded") {
		t.Fatalf("call 3 status/body = %d / %s, want 429 rate_limit_exceeded", rec3.Code, rec3.Body.String())
	}
}

// fencedValidatorStub lets concurrency tests hook the 2nd (post-register) ValidateExecutionToken call deterministically.
type fencedValidatorStub struct {
	mu          sync.Mutex
	calls       int
	identity    auth.ExecutionTokenIdentity
	onSecondHit func() error
}

// ValidateExecutionToken serves the initial authentication and invokes onSecondHit during the post-register fence.
func (v *fencedValidatorStub) ValidateExecutionToken(_ context.Context, _ string) (auth.ExecutionTokenIdentity, error) {
	v.mu.Lock()
	v.calls++
	callNum := v.calls
	fn := v.onSecondHit
	id := v.identity
	v.mu.Unlock()
	// Invoke deterministic race hook on the post-register validation call inside handleInitialize.
	if callNum == 2 && fn != nil {
		if err := fn(); err != nil {
			return auth.ExecutionTokenIdentity{}, err
		}
	}
	return id, nil
}

// TestTokenMCPHandlerInitializePostRegisterRevocationFence covers Finding #1:
// proves both racing interleavings during `initialize` (token revoked before post-insert validation,
// AND InvalidateToken(parentID) evicting the session concurrently during post-insert validation)
// fail closed with 401, omit Mcp-Session-Id, and leave zero active sessions.
func TestTokenMCPHandlerInitializePostRegisterRevocationFence(t *testing.T) {
	runtimeExec, _ := buildMCPTestRuntime(t, "http://127.0.0.1:1", &stubCapabilityExecutor{}, auth.NewTokenQuotaLimiter())
	parentID := uuid.New()
	childIdentity := buildTestIdentity(t, store.ExecutionToken{
		ID:                uuid.New(),
		ParentTokenID:     &parentID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
	})

	// Case A: Token revocation completes before post-register validation sees it -> validator fails on call #2.
	valA := &fencedValidatorStub{
		identity: childIdentity,
		onSecondHit: func() error {
			return auth.ErrExecutionTokenUnauthorized
		},
	}
	handlerA := NewTokenMCPHandler(valA, runtimeExec)
	defer handlerA.Close()
	recA := postMCPJSON(t, handlerA, "tok-child-a", "", nil, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	// Verify post-register fence returned 401, omitted Mcp-Session-Id, and cleaned up the session.
	if recA.Code != http.StatusUnauthorized || recA.Header().Get(mcpSessionIDHeader) != "" || handlerA.ActiveSessionCount() != 0 {
		t.Fatalf("case A race = code:%d sid:%q active:%d, want 401 / empty / 0", recA.Code, recA.Header().Get(mcpSessionIDHeader), handlerA.ActiveSessionCount())
	}

	// Case B: Parent InvalidateToken races AFTER session insertion while call #2 is executing (even if validator still returned cached identity).
	var handlerB *TokenMCPHandler
	inFence := make(chan struct{})
	resumeFence := make(chan struct{})
	valB := &fencedValidatorStub{
		identity: childIdentity,
		onSecondHit: func() error {
			close(inFence)
			<-resumeFence
			return nil
		},
	}
	handlerB = NewTokenMCPHandler(valB, runtimeExec)
	defer handlerB.Close()

	resCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		resCh <- postMCPJSON(t, handlerB, "tok-child-b", "", nil, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "initialize"})
	}()
	// Wait until sess is inserted into handlerB.sessions and handleInitialize is paused inside the fence.
	<-inFence
	evicted := handlerB.InvalidateToken(parentID)
	close(resumeFence)
	recB := <-resCh
	// Confirm racing InvalidateToken evicted the session and handleInitialize aborted with 401 and no Mcp-Session-Id.
	if evicted != 1 || recB.Code != http.StatusUnauthorized || recB.Header().Get(mcpSessionIDHeader) != "" || handlerB.ActiveSessionCount() != 0 {
		t.Fatalf("case B race = evicted:%d code:%d sid:%q active:%d, want 1 / 401 / empty / 0", evicted, recB.Code, recB.Header().Get(mcpSessionIDHeader), handlerB.ActiveSessionCount())
	}
}

// TestTokenMCPHandlerHardeningQuotaAndSessionBounds covers Findings #10, #13, and #14:
//   - Selector hardening (unknown keys, case-variant identity keys, non-string values, duplicate/nil-UUID/control headers).
//   - Idempotency-Key validation (duplicate headers, non-string, whitespace/control chars, header vs arg conflict).
//   - Error mappings (ErrTokenBucketConflict -> 409, ErrTokenBindingModeInvalid -> 400) + no-store/nosniff error headers.
//   - Shared quota charged on search_docs calls.
//   - Bounded session cap (503) and idle timeout reclamation.
func TestTokenMCPHandlerHardeningQuotaAndSessionBounds(t *testing.T) {
	now := time.Now().UTC()
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	runtimeExec, svcID := buildMCPTestRuntime(t, "http://127.0.0.1:1", &stubCapabilityExecutor{}, auth.NewTokenQuotaLimiter())
	dynID := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"billing-ops:refundInvoice", "acme-billing:getInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	conflictID := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
		ServiceBuckets: map[string]uuid.UUID{
			"acme-billing": uuid.New(),
			svcID.String(): uuid.New(),
		},
	})
	badModeID := dynID
	badModeID.BindingMode = store.ExecutionTokenBindingMode("bogus")

	parentID := uuid.New()
	searchRPM := 1
	searchLimitedID := buildTestIdentity(t, store.ExecutionToken{
		ID:                uuid.New(),
		ParentTokenID:     &parentID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{auth.ExecutionTransportMCP},
	})
	searchLimitedID.ParentRateLimitRPM = &searchRPM

	validator := &mapTokenValidator{tokens: map[string]auth.ExecutionTokenIdentity{
		"tok-dyn":            dynID,
		"tok-conflict":       conflictID,
		"tok-bad-mode":       badModeID,
		"tok-search-limited": searchLimitedID,
	}}
	handler := NewTokenMCPHandlerWithClock(validator, runtimeExec, clock)
	handler.SetSessionLimits(2, 5*time.Minute)
	defer handler.Close()

	// 1. Verify error responses carry Cache-Control: no-store and X-Content-Type-Options: nosniff (Finding #14).
	unauthRec := postMCPJSON(t, handler, "", "", nil, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	// Assert security headers on MCP error envelope.
	if unauthRec.Header().Get("Cache-Control") != "no-store" || unauthRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers on MCP error: Cache-Control=%q XCTO=%q", unauthRec.Header().Get("Cache-Control"), unauthRec.Header().Get("X-Content-Type-Options"))
	}

	// 2. Reject unknown selector keys, case-variant identity keys, and non-string selector values (Finding #10).
	badSelectorPayloads := []map[string]any{
		{"operation": "billing-ops:refundInvoice", "selector": map[string]any{"bucket": "prod"}},
		{"operation": "billing-ops:refundInvoice", "selector": map[string]any{"END_USER_REF": "cust_1"}},
		{"operation": "billing-ops:refundInvoice", "ResourceId": uuid.NewString()},
		{"operation": "billing-ops:refundInvoice", "selector": map[string]any{"auth_type": 123}},
		{"operation": "billing-ops:refundInvoice", "idempotency_key": 42},
		{"operation": "billing-ops:refundInvoice", "idempotency_key": "has space"},
	}
	for i, args := range badSelectorPayloads {
		rec := postMCPJSON(t, handler, "tok-dyn", "", nil, map[string]any{
			"jsonrpc": "2.0", "id": 100 + i, "method": "tools/call",
			"params": map[string]any{"name": "execute", "arguments": args},
		})
		// Every malformed selector or idempotency_key payload must return HTTP 400.
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad payload #%d (%v) status = %d, want 400", i, args, rec.Code)
		}
	}

	// 3. Reject duplicate headers, uuid.Nil X-Fused-Resource-ID, control chars, and conflicting Idempotency-Key (Finding #10).
	sendRawHeaders := func(hdr http.Header, args map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 200, "method": "tools/call",
			"params": map[string]any{"name": "execute", "arguments": args},
		})
		req := httptest.NewRequest(http.MethodPost, "http://engine.local/mcp", bytes.NewReader(raw))
		req.Header = hdr.Clone()
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok-dyn")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	dupEndUser := http.Header{}
	dupEndUser.Add("X-Fused-End-User-Ref", "u1")
	dupEndUser.Add("X-Fused-End-User-Ref", "u2")
	// Duplicate X-Fused-End-User-Ref must fail closed with 400.
	if rec := sendRawHeaders(dupEndUser, map[string]any{"operation": "billing-ops:refundInvoice"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate X-Fused-End-User-Ref = %d, want 400", rec.Code)
	}
	nilResHdr := http.Header{}
	nilResHdr.Add("X-Fused-Resource-ID", uuid.Nil.String())
	// Zero UUID in X-Fused-Resource-ID must fail closed with 400.
	if rec := sendRawHeaders(nilResHdr, map[string]any{"operation": "billing-ops:refundInvoice"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("uuid.Nil X-Fused-Resource-ID = %d, want 400", rec.Code)
	}
	ctrlHdr := http.Header{}
	ctrlHdr.Add("X-Fused-End-User-Ref", "cust\x00bad")
	// Control characters in X-Fused-End-User-Ref must fail closed with 400.
	if rec := sendRawHeaders(ctrlHdr, map[string]any{"operation": "billing-ops:refundInvoice"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("control-char X-Fused-End-User-Ref = %d, want 400", rec.Code)
	}
	dupIdemHdr := http.Header{}
	dupIdemHdr.Add("Idempotency-Key", "k1")
	dupIdemHdr.Add("Idempotency-Key", "k2")
	// Duplicate Idempotency-Key HTTP headers must fail closed with 400.
	if rec := sendRawHeaders(dupIdemHdr, map[string]any{"operation": "billing-ops:refundInvoice"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate Idempotency-Key = %d, want 400", rec.Code)
	}
	conflictIdemHdr := http.Header{}
	conflictIdemHdr.Add("Idempotency-Key", "k-header")
	// Conflicting header vs argument idempotency_key must fail closed with 400.
	if rec := sendRawHeaders(conflictIdemHdr, map[string]any{"operation": "billing-ops:refundInvoice", "idempotency_key": "k-arg"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("conflicting Idempotency-Key = %d, want 400", rec.Code)
	}

	// 4. Error mapping: ErrTokenBucketConflict -> 409 bucket_conflict, ErrTokenBindingModeInvalid -> 400 invalid_binding_mode.
	conflictRec := postMCPJSON(t, handler, "tok-conflict", "", nil, map[string]any{
		"jsonrpc": "2.0", "id": 300, "method": "tools/call",
		"params": map[string]any{"name": "execute", "arguments": map[string]any{"operation": "acme-billing:getInvoice"}},
	})
	// Confirm bucket conflict maps cleanly to 409 bucket_conflict.
	if conflictRec.Code != http.StatusConflict || !strings.Contains(conflictRec.Body.String(), "bucket_conflict") {
		t.Fatalf("bucket conflict = %d / %s, want 409 bucket_conflict", conflictRec.Code, conflictRec.Body.String())
	}
	badModeRec := postMCPJSON(t, handler, "tok-bad-mode", "", nil, map[string]any{
		"jsonrpc": "2.0", "id": 301, "method": "tools/call",
		"params": map[string]any{"name": "execute", "arguments": map[string]any{"operation": "billing-ops:refundInvoice"}},
	})
	// Confirm invalid binding mode maps cleanly to 400 invalid_binding_mode.
	if badModeRec.Code != http.StatusBadRequest || !strings.Contains(badModeRec.Body.String(), "invalid_binding_mode") {
		t.Fatalf("invalid binding mode = %d / %s, want 400 invalid_binding_mode", badModeRec.Code, badModeRec.Body.String())
	}

	// 5. Finding #13: search_docs charges shared parent+child TokenQuotaLimiter.
	searchBody := map[string]any{
		"jsonrpc": "2.0", "id": 400, "method": "tools/call",
		"params": map[string]any{"name": "search_docs", "arguments": map[string]any{}},
	}
	// First search_docs call consumes the single allowed RPM slot.
	if rec := postMCPJSON(t, handler, "tok-search-limited", "", nil, searchBody); rec.Code != http.StatusOK {
		t.Fatalf("first search_docs = %d / %s, want 200", rec.Code, rec.Body.String())
	}
	// Second search_docs call exceeds shared parent RPM=1 and fails with 429 rate_limit_exceeded.
	if rec := postMCPJSON(t, handler, "tok-search-limited", "", nil, searchBody); rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "rate_limit_exceeded") {
		t.Fatalf("second search_docs = %d / %s, want 429 rate_limit_exceeded", rec.Code, rec.Body.String())
	}

	// 6. Finding #10: Bounded session cap (2) and idle timeout (5m) reclamation.
	s1 := postMCPJSON(t, handler, "tok-dyn", "", nil, map[string]any{"jsonrpc": "2.0", "id": 500, "method": "initialize"})
	s2 := postMCPJSON(t, handler, "tok-dyn", "", nil, map[string]any{"jsonrpc": "2.0", "id": 501, "method": "initialize"})
	// First two sessions fill the configured cap of 2.
	if s1.Code != http.StatusOK || s2.Code != http.StatusOK {
		t.Fatalf("initial sessions failed: %d / %d", s1.Code, s2.Code)
	}
	s3 := postMCPJSON(t, handler, "tok-dyn", "", nil, map[string]any{"jsonrpc": "2.0", "id": 502, "method": "initialize"})
	// Third session exceeds cap and fails closed with 503 session_capacity_exceeded.
	if s3.Code != http.StatusServiceUnavailable || !strings.Contains(s3.Body.String(), "session_capacity_exceeded") {
		t.Fatalf("cap exceeded = %d / %s, want 503 session_capacity_exceeded", s3.Code, s3.Body.String())
	}
	// Advance clock past 5m idle timeout so stale sessions reclaim automatically and a fresh initialize succeeds.
	clockMu.Lock()
	now = now.Add(6 * time.Minute)
	clockMu.Unlock()
	stalePing := postMCPJSON(t, handler, "tok-dyn", s1.Header().Get(mcpSessionIDHeader), nil, map[string]any{"jsonrpc": "2.0", "id": 503, "method": "ping"})
	// Stale idle session must be rejected with 404 session_not_found.
	if stalePing.Code != http.StatusNotFound {
		t.Fatalf("idle session ping = %d, want 404", stalePing.Code)
	}
	s4 := postMCPJSON(t, handler, "tok-dyn", "", nil, map[string]any{"jsonrpc": "2.0", "id": 504, "method": "initialize"})
	// Fresh session succeeds once idle sessions were swept.
	if s4.Code != http.StatusOK || handler.ActiveSessionCount() != 1 {
		t.Fatalf("post-idle initialize = %d, active=%d, want 200 / 1", s4.Code, handler.ActiveSessionCount())
	}
}
