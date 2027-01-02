package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
)

type executionTransportContextKey struct{}

// contextWithExecutionTransport attaches one server-owned low-cardinality
// execution ingress label to receipts emitted below it.
func contextWithExecutionTransport(ctx context.Context, transport string) context.Context {
	return context.WithValue(ctx, executionTransportContextKey{}, transport)
}

// ContextWithRESTExecutionTransport marks an in-process REST execution without
// exposing the generic transport setter outside the sandbox package.
func ContextWithRESTExecutionTransport(ctx context.Context) context.Context {
	return contextWithExecutionTransport(ctx, models.EngineExecutionTransportREST)
}

// ContextWithMCPExecutionTransport marks only Engine-owned MCP adapter calls.
func ContextWithMCPExecutionTransport(ctx context.Context) context.Context {
	return contextWithExecutionTransport(ctx, models.EngineExecutionTransportMCP)
}

// ExecutionTransportFromContext returns the tagged ingress transport or defaults to REST.
func ExecutionTransportFromContext(ctx context.Context) string {
	// Preserve explicit transport labels attached by HTTP or MCP handlers.
	if transport, ok := ctx.Value(executionTransportContextKey{}).(string); ok && transport != "" {
		return transport
	}
	return models.EngineExecutionTransportREST
}

// providerStatusClass maps an HTTP status or transport error into a bounded status class label.
func providerStatusClass(status int, execErr error) string {
	// Numeric HTTP status codes bucket cleanly into 2xx/4xx/5xx classes.
	if status > 0 {
		return fmt.Sprintf("%dxx", status/100)
	}
	// Missing status with an error implies a transport/network failure before a response arrived.
	if execErr != nil {
		return "network"
	}
	return "none"
}

// classifyExecutionFailure maps execution evidence to bounded durable and OTEL dimensions without retaining raw errors.
func classifyExecutionFailure(execErr error, status int) (string, string) {
	// Preserve explicit contract-compatibility rejection codes.
	if _, incompatible := fusedobject.ExecutionContractCompatibilityDetails(execErr); incompatible {
		return "contract", fusedobject.ExecutionCapabilityRequiredCode
	}
	// Preserve typed caller pagination-policy decisions rather than collapsing to network failure.
	if code, ok := paginationIntentFailureCode(execErr); ok {
		return "pagination", code
	}
	// Preserve dispatcher pagination execution failure codes.
	if code := engine.PaginationFailureCode(execErr); code != "" {
		return "pagination", code
	}
	// Distinguish deadline expiry from caller cancellation.
	if errors.Is(execErr, context.DeadlineExceeded) {
		return "timeout", "deadline_exceeded"
	}
	if errors.Is(execErr, context.Canceled) {
		return "engine", "cancelled"
	}
	// Classify Go HTTP client transport errors as network failures.
	if isTransportExecutionFailure(execErr) {
		return "network", "request_failed"
	}
	// Provider HTTP 4xx/5xx responses classify from status code alone.
	if status >= http.StatusBadRequest {
		return classifyExecutionFailureByStatus("", status)
	}
	// Absence of both error and HTTP failure implies success.
	if execErr == nil {
		return "", ""
	}
	return classifyExecutionFailureByStatus(execErr.Error(), status)
}

// paginationIntentFailureCode maps only the closed Engine reason vocabulary into durable and OTEL-safe codes.
func paginationIntentFailureCode(execErr error) (string, bool) {
	var validationErr *engine.PaginationIntentValidationError
	// Untyped failures continue through the status and transport classifiers.
	if !errors.As(execErr, &validationErr) {
		return "", false
	}
	// A typed nil defaults to a bounded code rather than panicking or leaking text.
	if validationErr == nil {
		return "intent_invalid", true
	}
	// Explicit mapping prevents future reason variants from becoming unbounded telemetry dimensions.
	switch validationErr.Reason {
	case engine.PaginationIntentInvalidValue:
		return "intent_invalid_value", true
	case engine.PaginationIntentNotSupported:
		return "intent_not_supported", true
	case engine.PaginationIntentBoundNotLower:
		return "intent_bound_not_lower", true
	default:
		return "intent_invalid", true
	}
}

// isTransportExecutionFailure reports whether execErr wraps a net/url transport error.
func isTransportExecutionFailure(execErr error) bool {
	var transport *url.Error
	return errors.As(execErr, &transport)
}

// executionFailed reports whether an execution produced an error or HTTP >= 400 status.
func executionFailed(execErr error, status int) bool {
	return execErr != nil || status >= http.StatusBadRequest
}

// executionFailureReason maps failures into bounded, secret-free telemetry codes.
func executionFailureReason(execErr error, status int) string {
	return executionFailureDescription(execErr, status)
}

// classifyExecutionFailureByStatus maps HTTP status and bounded sentinel text into (category, code).
func classifyExecutionFailureByStatus(message string, status int) (string, string) {
	message = strings.ToLower(message)
	// Evaluate explicit HTTP status classes before falling back to bounded message categories.
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "auth", "provider_auth"
	case status == http.StatusTooManyRequests:
		return "rate_limit", "provider_rate_limit"
	case status >= http.StatusInternalServerError:
		return "provider", "provider_error"
	case strings.Contains(message, "scopeerror") || strings.Contains(message, "unauthorized access"):
		return "policy", "scope_denied"
	case strings.Contains(message, "credential") || strings.Contains(message, "auth"):
		return "auth", "credential_error"
	case status >= http.StatusBadRequest:
		return "validation", "provider_rejected"
	default:
		return "network", "request_failed"
	}
}

// attachExecutionTimings populates bounded timing, auth, pagination, and rate-limit receipt metadata.
func attachExecutionTimings(ctx context.Context, event *models.EngineExecutionEvent) {
	timings, ok := engine.ExecutionTimingsFromContext(ctx)
	// Leave timing fields zeroed when no collector is attached to ctx.
	if !ok {
		return
	}
	snapshot := timings.SnapshotMilliseconds()
	pagination := timings.PaginationSummary()
	authSummary := timings.AuthSummary()
	rateLimit := timings.RateLimitSummary()
	event.AuthSchemeNames = authSummary.SchemeNames
	event.AuthSchemeTypes = authSummary.SchemeTypes
	event.AuthSchemeCount = authSummary.SchemeCount
	event.AuthSelectionOutcome = authSummary.Outcome
	event.PaginationType = pagination.Type
	event.PaginationPageCount = pagination.PageCount
	event.PaginationItemCount = pagination.ItemCount
	event.PaginationByteCount = pagination.ByteCount
	event.PaginationStopReason = pagination.StopReason
	event.RateLimitDecision = rateLimit.Decision
	event.RateLimitPolicyCount = rateLimit.PolicyCount
	event.RateLimitScopeKinds = rateLimit.ScopeKinds
	event.RateLimitUnits = rateLimit.Units
	event.RateLimitUnitTotals = rateLimit.UnitTotals
	event.RateLimitRetryOutcome = rateLimit.RetryOutcome
	event.RateLimitHeaderOutcome = rateLimit.HeaderOutcome
	// Skip JSON encoding when no timing spans were captured.
	if len(snapshot) == 0 {
		return
	}
	// Populate provider latency explicitly when captured by the dispatcher.
	if providerMs, ok := snapshot["provider_total"]; ok {
		value := int64(providerMs)
		event.ProviderLatencyMs = &value
	}
	// Populate attempt count when multiple retries occurred.
	if attempts := timings.Count("provider_attempt_count"); attempts > 0 {
		event.AttemptCount = int(attempts)
	}
	// Encode the bounded millisecond map for receipt analytics.
	if encoded, err := json.Marshal(snapshot); err == nil {
		event.Timings = encoded
	}
}

// hashExecutionValue returns the lowercase hex SHA-256 digest of a non-empty value.
func hashExecutionValue(value string) string {
	// Empty values stay empty so receipts distinguish omitted keys from hashed keys.
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
