package cmd

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

// TestControlResolutionErrorOutcomes verifies only reviewed diagnostic errors
// map to non-policy outcomes while arbitrary errors remain fail-closed.
func TestControlResolutionErrorOutcomes(t *testing.T) {
	// Nil and reviewed diagnostics are admitted; raw errors must stay fail-closed.
	if !diagnosableControlResolution(nil) {
		t.Fatal("nil error must be diagnosable")
	}
	if diagnosableControlResolution(errors.New("raw db error")) {
		t.Fatal("raw errors must not be admitted as diagnosable control resolution errors")
	}
	validationErr := &controlResolutionError{Code: "validation_error", status: http.StatusBadRequest}
	unavailableErr := &controlResolutionError{Code: "dependency_down", Retryable: true, status: http.StatusServiceUnavailable}
	// Each diagnostic class must emit its fixed telemetry outcome string.
	if got := controlResolutionOutcome(nil); got != "allowed" {
		t.Fatalf("nil outcome = %q, want allowed", got)
	}
	if got := controlResolutionOutcome(validationErr); got != "validation_failed" {
		t.Fatalf("validation outcome = %q, want validation_failed", got)
	}
	if got := controlResolutionOutcome(unavailableErr); got != "resolution_unavailable" {
		t.Fatalf("unavailable outcome = %q, want resolution_unavailable", got)
	}
}

// TestWriteControlResolutionErrorRecordsAuditAndFailsClosedOnUnknownErrors checks
// both structured diagnostic serialization and defensive fail-closed handling.
func TestWriteControlResolutionErrorRecordsAuditAndFailsClosedOnUnknownErrors(t *testing.T) {
	workspaceID := uuid.New()
	actor := actorWithGrants(t, workspaceID)
	recorder := &controlAuditRecorderStub{}

	diagnostic := &controlResolutionError{
		Code:        "config_validation_failed",
		Message:     "Configuration validation failed.",
		Category:    "validation",
		Remediation: "Fix configuration and retry.",
		status:      http.StatusBadRequest,
	}
	req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", nil)
	rec := httptest.NewRecorder()
	writeControlResolutionError(rec, req, recorder, actor, nil, "POST /unified-app-config/plan", diagnostic)
	// Reviewed diagnostics return their declared status and record exactly one audit event.
	if rec.Code != http.StatusBadRequest || len(recorder.events) != 1 || recorder.events[0].ReasonCode != "config_validation_failed" {
		t.Fatalf("diagnostic response/audit = %d / %#v", rec.Code, recorder.events)
	}
	var envelope struct {
		Error controlResolutionError `json:"error"`
	}
	// Serialized response must match the shared CLI error envelope.
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Error.Code != "config_validation_failed" {
		t.Fatalf("decoded envelope = %#v, err=%v", envelope, err)
	}

	// Non-diagnostic errors must fall back to a 403 policy denial without leaking raw text.
	fallbackRec := httptest.NewRecorder()
	writeControlResolutionError(fallbackRec, req, recorder, actor, nil, "POST /unified-app-config/plan", errors.New("postgres://secret"))
	if fallbackRec.Code != http.StatusForbidden {
		t.Fatalf("non-diagnostic status = %d, want 403", fallbackRec.Code)
	}
}
