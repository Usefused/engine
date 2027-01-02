package cmd

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
)

// controlResolutionError is a reviewed response contract, not a wrapper around
// raw database errors or request bodies. Only its stable code enters auditing.
type controlResolutionError struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Category    string `json:"category"`
	Retryable   bool   `json:"retryable"`
	Remediation string `json:"remediation"`
	Details     struct {
		ServerDetail string `json:"server_detail,omitempty"`
	} `json:"details"`
	status int
}

// Error keeps accidental logging bounded even when the HTTP detail names input keys.
func (e *controlResolutionError) Error() string { return e.Code }

// diagnosableControlResolution admits only explicitly reviewed failures to the
// diagnostic path; unknown errors remain ordinary fail-closed policy denials.
func diagnosableControlResolution(err error) bool {
	var diagnostic *controlResolutionError
	return err == nil || errors.As(err, &diagnostic)
}

// controlResolutionOutcome supplies only fixed outcome values to the existing span.
func controlResolutionOutcome(err error) string {
	var diagnostic *controlResolutionError
	// Successful resolution keeps the canonical authorization outcome unchanged.
	if !errors.As(err, &diagnostic) {
		return "allowed"
	}
	// Dependency outages must not be counted as caller validation errors.
	if diagnostic.Retryable {
		return "resolution_unavailable"
	}
	return "validation_failed"
}

// writeControlResolutionError records one failed control operation with no input
// names in audit or telemetry, then returns the bounded client diagnostic.
func writeControlResolutionError(w http.ResponseWriter, r *http.Request, recorder accesscontrol.AuditRecorder, actor accesscontrol.Actor, requirements []accesscontrol.Requirement, policy string, err error) {
	var diagnostic *controlResolutionError
	// Defensive admission ensures unexpected errors never gain a response body.
	if !errors.As(err, &diagnostic) {
		writeControlAuthorizationError(w, r, accesscontrol.ErrPolicyDenied)
		return
	}
	_ = recordControlAudit(r.Context(), recorder, newControlAuditEvent(r, actor, controlAuditAction(r.Method), policy, requirements, accesscontrol.AuditFailed, diagnostic.status, diagnostic.Code))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(diagnostic.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": diagnostic})
}
