package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// mcpIdempotencyCaptureAdapter records forwarded MCP idempotency keys and simulates
// Unified App fence responses across /mcp/call invocations.
type mcpIdempotencyCaptureAdapter struct {
	seenKeys []string
	nextErr  error
	nextBody json.RawMessage
}

// ListUnifiedAppMCPOperations satisfies MCPCapabilityAdapter for bridge unit tests.
func (a *mcpIdempotencyCaptureAdapter) ListUnifiedAppMCPOperations(context.Context, auth.RuntimeIdentity) ([]MCPUnifiedAppOperation, error) {
	return nil, nil
}

// ExecuteUnifiedAppMCPOperation captures MCPIdempotencyKeyFromContext(ctx) and returns the programmed result.
func (a *mcpIdempotencyCaptureAdapter) ExecuteUnifiedAppMCPOperation(
	ctx context.Context,
	_ auth.RuntimeIdentity,
	_ string,
	_ json.RawMessage,
	_ *engine.PaginationIntent,
) (json.RawMessage, error) {
	a.seenKeys = append(a.seenKeys, MCPIdempotencyKeyFromContext(ctx))
	// Return any configured simulated fence error directly to exercise mapUnifiedAppMCPCallError.
	if a.nextErr != nil {
		return nil, a.nextErr
	}
	return a.nextBody, nil
}

// TestExecuteUnifiedAppMCPBridgeIdempotencyForwarding verifies that /mcp/call decodes
// idempotency_key from JSON, rejects explicit empty keys, forwards non-empty keys via
// WithMCPIdempotencyKey, and maps Phase 4 fence errors onto deterministic MCP statuses and codes.
func TestExecuteUnifiedAppMCPBridgeIdempotencyForwarding(t *testing.T) {
	appID := uuid.New()
	familyID := uuid.New()
	accountID := uuid.New()
	tokenID := uuid.New()
	principalID := uuid.New()
	sessionID := uuid.NewString()

	originalValidator, originalResolver := globalTokenValidator, globalMCPRouteResolver
	globalMCPRouteResolver = &mcpRouteResolverStub{target: &store.MCPRouteTarget{
		AppFamilyID: familyID,
		AppID:       appID,
		Stable:      true,
	}}
	globalTokenValidator = mcpTestTokenValidator{fn: func(_ context.Context, id uuid.UUID, _ string) (auth.RuntimeIdentity, error) {
		return auth.RuntimeIdentity{
			AccountID:   accountID,
			AppFamilyID: familyID,
			AppID:       id,
			TokenID:     tokenID,
			PrincipalID: principalID,
			AppVersion:  "1.0.0",
			Kind:        store.AppKindUnifiedApp,
			HostedMCP:   true,
			Status:      store.AppStatusActive,
			TokenPolicy: store.AppTokenPolicy{AllowAll: true},
		}, nil
	}}
	t.Cleanup(func() {
		globalTokenValidator = originalValidator
		globalMCPRouteResolver = originalResolver
	})

	fixture := newFixtureFromOperations(context.Background(), []FixtureOperation{{
		OperationID: "escalateRequired",
		Kind:        "function",
		Description: "Escalate incident",
	}})
	mcpSessions.Lock()
	mcpSessions.m[sessionID] = &mcpSession{
		appID:           appID.String(),
		sessionID:       sessionID,
		tokenID:         tokenID,
		principalID:     principalID,
		token:           "fsk_mcp_bridge_test",
		pendingRequests: make(map[string]struct{}),
		fixture:         fixture,
	}
	mcpSessions.Unlock()
	t.Cleanup(func() {
		mcpSessions.Lock()
		delete(mcpSessions.m, sessionID)
		mcpSessions.Unlock()
	})

	adapter := &mcpIdempotencyCaptureAdapter{nextBody: json.RawMessage(`{"status":"succeeded","output":{"ok":true}}`)}
	SetMCPCapabilityAdapter(adapter)
	t.Cleanup(func() { SetMCPCapabilityAdapter(nil) })

	// sendCall dispatches one POST /mcp/call payload authenticated by the test session.
	sendCall := func(rawJSON string) (int, mcpCallResponse) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/mcp/call", bytes.NewBufferString(rawJSON))
		req.Header.Set("Authorization", "Bearer "+sessionID)
		rec := httptest.NewRecorder()
		mcpCallHandler(rec, req)
		var resp mcpCallResponse
		// Fail immediately if the bridge emits malformed JSON.
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode mcpCallResponse: %v (%s)", err, rec.Body.String())
		}
		return rec.Code, resp
	}

	// 1. Explicitly empty idempotency_key string must fail 400 before invoking the adapter.
	stEmpty, respEmpty := sendCall(`{"operation_id":"escalateRequired","params":{},"idempotency_key":""}`)
	if stEmpty != http.StatusBadRequest || respEmpty.Code != "invalid_request" || len(adapter.seenKeys) != 0 {
		t.Fatalf("expected 400 invalid_request without adapter invocation, got status=%d resp=%+v seen=%v", stEmpty, respEmpty, adapter.seenKeys)
	}

	// 2. Omitted idempotency_key forwards "" and maps idempotency_key_required to HTTP 400.
	adapter.nextErr = &MCPUnifiedAppCallError{
		Status:            http.StatusBadRequest,
		Code:              "idempotency_key_required",
		Message:           "Idempotency-Key is required for this operation",
		RecoveryAction:    "correct_execute_arguments",
		ExecuteRequest:    "correct_arguments",
		ProviderExecution: "not_started",
	}
	stReq, respReq := sendCall(`{"operation_id":"escalateRequired","params":{"issueKey":"SUP-1"}}`)
	if stReq != http.StatusBadRequest || respReq.Code != "idempotency_key_required" || len(adapter.seenKeys) != 1 || adapter.seenKeys[0] != "" {
		t.Fatalf("expected 400 idempotency_key_required on omitted key, got status=%d resp=%+v seen=%v", stReq, respReq, adapter.seenKeys)
	}

	// 3. Explicit idempotency_key is threaded intact into ExecuteUnifiedAppMCPOperation.
	adapter.nextErr = nil
	stOK, respOK := sendCall(`{"operation_id":"escalateRequired","params":{"issueKey":"SUP-1"},"idempotency_key":"mcp-idem-001"}`)
	if stOK != http.StatusOK || len(respOK.Result) == 0 || len(adapter.seenKeys) != 2 || adapter.seenKeys[1] != "mcp-idem-001" {
		t.Fatalf("expected 200 with forwarded key mcp-idem-001, got status=%d resp=%+v seen=%v", stOK, respOK, adapter.seenKeys)
	}

	// 4. Unresolved fence conflict maps onto HTTP 409 idempotency_unresolved with automatic_replay=false.
	adapter.nextErr = &MCPUnifiedAppCallError{
		Status:            http.StatusConflict,
		Code:              "idempotency_unresolved",
		Message:           "provider outcome is unresolved",
		RecoveryAction:    "do_not_replay",
		ExecuteRequest:    "do_not_replay",
		ProviderExecution: "not_started",
	}
	stUnres, respUnres := sendCall(`{"operation_id":"escalateRequired","params":{"issueKey":"SUP-1"},"idempotency_key":"mcp-idem-001"}`)
	if stUnres != http.StatusConflict || respUnres.Code != "idempotency_unresolved" || respUnres.RecoveryAction != "do_not_replay" || respUnres.AutomaticReplay == nil || *respUnres.AutomaticReplay {
		t.Fatalf("expected 409 idempotency_unresolved with automatic_replay=false, got status=%d resp=%+v", stUnres, respUnres)
	}
}
