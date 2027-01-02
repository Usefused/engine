package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// TestUnifiedAppApplyPersistenceErrorPreservesQuotaIdentity verifies commit-time Capability App family limits map to entitlement errors.
func TestUnifiedAppApplyPersistenceErrorPreservesQuotaIdentity(t *testing.T) {
	err := appApplyPersistenceError(context.Background(), store.ErrUnifiedAppFamilyLimitExceeded, uuid.New())
	httpErr, ok := err.(workspaceConfigHTTPError)
	// Commit-time admission must expose the entitlement category and stable public code.
	if !ok || httpErr.status != http.StatusForbidden || httpErr.code != "unified_app_family_limit_exceeded" || httpErr.category != "entitlement" {
		t.Fatalf("unified app persistence quota error = %#v", err)
	}
	recorder := httptest.NewRecorder()
	writeSDKConfigError(recorder, err)
	var response workspaceConfigErrorResponse
	// HTTP serialization must preserve entitlement identity rather than degrading to RBAC denial.
	if decodeErr := json.Unmarshal(recorder.Body.Bytes(), &response); decodeErr != nil {
		t.Fatalf("decode quota response: %v", decodeErr)
	}
	if response.Error.Code != "unified_app_family_limit_exceeded" || response.Error.Category != "entitlement" || response.Error.Remediation == "" {
		t.Fatalf("unexpected quota envelope: %#v", response.Error)
	}
}

// TestAppApplyPersistenceErrorMapsImmutabilityConflicts ensures version conflicts produce actionable 409 responses.
func TestAppApplyPersistenceErrorMapsImmutabilityConflicts(t *testing.T) {
	for _, sentinel := range []error{store.ErrAppVersionImmutable, store.ErrAppTombstoneExists, store.ErrAppOwnerMismatch} {
		err := appApplyPersistenceError(context.Background(), sentinel, uuid.New())
		httpErr, ok := err.(workspaceConfigHTTPError)
		// Every immutable app conflict must remain a 409 Conflict without exposing database internals.
		if !ok || httpErr.status != http.StatusConflict {
			t.Fatalf("sentinel %v -> %#v, want 409", sentinel, err)
		}
	}
}
