package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// grantMCPStubValidator returns a minted Grant-backed ExecutionTokenIdentity until revoked via InvalidateGrant.
type grantMCPStubValidator struct {
	identity auth.ExecutionTokenIdentity
	revoked  bool
}

// ValidateExecutionToken returns the configured Grant-backed identity unless revoked.
func (v *grantMCPStubValidator) ValidateExecutionToken(_ context.Context, _ string) (auth.ExecutionTokenIdentity, error) {
	// Reject once Grant invalidation has flipped revoked state.
	if v.revoked {
		return auth.ExecutionTokenIdentity{}, auth.ErrExecutionTokenUnauthorized
	}
	return v.identity, nil
}

// TestTokenMCPHandlerInvalidateGrantTerminatesLiveSessions verifies that revoking or tightening a Grant
// immediately terminates every live /mcp session bound to that GrantID and cancels its context.
func TestTokenMCPHandlerInvalidateGrantTerminatesLiveSessions(t *testing.T) {
	grantID := uuid.New()
	otherGrantID := uuid.New()
	now := time.Now().UTC()
	exp := now.Add(10 * time.Minute)

	idA, err := auth.BuildExecutionTokenIdentity(&store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			Name:              "grant-a",
			PrincipalID:       uuid.New(),
			AllowedOperations: []string{"billing:getInvoice"},
			AllowedEvents:     []string{},
			AllowedTransports: []string{auth.ExecutionTransportMCP},
			BindingMode:       store.ExecutionTokenBindingDynamic,
			ExpiresAt:         &exp,
		},
	}, now)
	if err != nil {
		t.Fatalf("BuildExecutionTokenIdentity A: %v", err)
	}
	idA.GrantID = &grantID
	idA.IsMintedJWT = true

	validator := &grantMCPStubValidator{identity: idA}
	handler := NewTokenMCPHandler(validator, nil)
	defer handler.Close()

	// Initialize a live Streamable HTTP /mcp session under Grant A.
	initBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0.0"},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer minted.jwt.token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MCP initialize = %d %s", rec.Code, rec.Body.String())
	}
	sessionID := rec.Header().Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("expected Mcp-Session-Id header on initialized MCP session")
	}

	// Capture session context before invalidation.
	handler.mu.RLock()
	sessCtx := handler.sessions[sessionID].ctx
	handler.mu.RUnlock()

	// Invalidating an unrelated Grant must leave Grant A's session untouched.
	if closed := handler.InvalidateGrant(otherGrantID, 2); closed != 0 {
		t.Fatalf("InvalidateGrant(other) closed = %d, want 0", closed)
	}
	if sessCtx.Err() != nil {
		t.Fatal("unrelated Grant invalidation must not cancel Grant A's session")
	}

	// Invalidating Grant A must immediately close the session and cancel its in-flight context.
	if closed := handler.InvalidateGrant(grantID, 2); closed != 1 {
		t.Fatalf("InvalidateGrant(grantA) closed = %d, want 1", closed)
	}
	if sessCtx.Err() == nil {
		t.Fatal("expected Grant A's MCP session context to be cancelled immediately on InvalidateGrant")
	}
}
