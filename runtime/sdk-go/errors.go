package fused

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// Sanitized runtime error codes matching the canonical Fused HTTP runtime wire contract.
const (
	CodeRuntimeError           = "RUNTIME_ERROR"
	CodeRedirectRejected       = "RUNTIME_REDIRECT_REJECTED"
	CodeResponseNotJSON        = "RUNTIME_RESPONSE_NOT_JSON"
	CodeResponseTooLarge       = "RUNTIME_RESPONSE_TOO_LARGE"
	CodeResponseInvalid        = "RUNTIME_RESPONSE_INVALID"
	CodeCancelled              = "RUNTIME_CANCELLED"
	CodeTimeout                = "RUNTIME_TIMEOUT"
	CodeNetworkError           = "RUNTIME_NETWORK_ERROR"
	CodeExecutionPending       = "EXECUTION_PENDING"
	CodeExecutionIndeterminate = "EXECUTION_INDETERMINATE"
	CodeExecutionFailed        = "EXECUTION_FAILED"
	CodeExecutionCancelled     = "EXECUTION_CANCELLED"
	CodeAuthMintUnsupported    = "AUTH_MINT_UNSUPPORTED"
	CodeOIDCAssertionFailed    = "OIDC_ASSERTION_FAILED"
	CodeOIDCAssertionInvalid   = "OIDC_ASSERTION_INVALID"
	CodeOIDCActorTokenInvalid  = "OIDC_ACTOR_TOKEN_INVALID"
	CodeOIDCUnavailable        = "OIDC_ASSERTION_UNAVAILABLE"
	CodeCLIDevAuthForbidden    = "CLI_DEV_AUTH_FORBIDDEN"
	CodeCLIDevAuthFailed       = "CLI_DEV_AUTH_FAILED"
)

// ErrRedirectRejected is returned by the fail-closed HTTP CheckRedirect hook to stop 3xx redirect following.
var ErrRedirectRejected = errors.New(CodeRedirectRejected)

var (
	// Bounded ASCII identifier grammar ensuring error codes and execution IDs never carry raw upstream text.
	safeErrorCodePattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$`)
	safeExecutionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$`)
)

// RuntimeError is the sanitized, fail-closed error returned by the Fused HTTP runtime client.
// Its Error() string returns only the bounded Code so secrets, allowlists, and upstream payloads never leak.
type RuntimeError struct {
	Code        string
	Status      int
	Retryable   bool
	ExecutionID string
}

// Error returns only the sanitized bounded error code without upstream diagnostic messages.
func (e *RuntimeError) Error() string {
	// Guard against nil receivers so formatting a nil typed error never panics.
	if e == nil {
		return CodeRuntimeError
	}
	return sanitizeErrorCode(e.Code, CodeRuntimeError)
}

// Is allows callers to match ErrRedirectRejected with errors.Is alongside errors.As for *RuntimeError.
func (e *RuntimeError) Is(target error) bool {
	// Match the redirect sentinel only when this RuntimeError represents a blocked redirect.
	if e == nil {
		return false
	}
	return target == ErrRedirectRejected && e.Code == CodeRedirectRejected
}

// newRuntimeError builds a sanitized RuntimeError enforcing bounded code and execution ID invariants.
func newRuntimeError(code string, status int, retryable bool, executionID string) *RuntimeError {
	safeExecID := ""
	// Retain execution lineage only when it matches the bounded safe identifier pattern.
	if executionID != "" && safeExecutionIDPattern.MatchString(executionID) {
		safeExecID = executionID
	}
	return &RuntimeError{
		Code:        sanitizeErrorCode(code, CodeRuntimeError),
		Status:      status,
		Retryable:   retryable,
		ExecutionID: safeExecID,
	}
}

// sanitizeErrorCode returns raw if it matches the safe bounded code pattern, otherwise fallback.
func sanitizeErrorCode(raw string, fallback string) string {
	// Accept only bounded ASCII identifiers so raw provider errors or secrets never leak as codes.
	if safeErrorCodePattern.MatchString(raw) {
		return raw
	}
	return fallback
}

// defaultRetryableForStatus classifies HTTP status codes when Engine omits an explicit retryable boolean.
func defaultRetryableForStatus(status int) bool {
	// Timeout, rate-limit, and upstream gateway failures are transient; auth and validation errors are not.
	switch status {
	case 408, 429, 502, 503, 504:
		return true
	default:
		return false
	}
}

// decodeStrictJSONObject parses a raw JSON payload as a non-null JSON object map.
func decodeStrictJSONObject(raw []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	// Reject non-object JSON values (including null, arrays, and primitives) before unmarshalling.
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var obj map[string]json.RawMessage
	// Fail closed on malformed JSON or trailing garbage tokens.
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

// decodeStrictJSONString decodes a JSON string token without coercing non-string values.
func decodeStrictJSONString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	// Require a JSON string literal delimited by double quotes.
	if len(trimmed) < 2 || trimmed[0] != '"' {
		return "", false
	}
	var value string
	// Reject invalid JSON string escapes or malformed tokens.
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return "", false
	}
	return value, true
}

// decodeStrictJSONBool decodes a JSON boolean token strictly (accepting only true or false).
func decodeStrictJSONBool(raw json.RawMessage) (bool, bool) {
	trimmed := bytes.TrimSpace(raw)
	// Match exact RFC 8259 boolean literals without numeric or string coercion.
	if bytes.Equal(trimmed, []byte("true")) {
		return true, true
	}
	if bytes.Equal(trimmed, []byte("false")) {
		return false, true
	}
	return false, false
}

// extractErrorMetadata parses sanitized code, retryability, and execution lineage from a non-2xx JSON body.
func extractErrorMetadata(body []byte, fallbackCode string, defaultRetryable bool) (string, bool, string) {
	// Return status-derived metadata immediately when the error response body is empty or whitespace.
	if strings.TrimSpace(string(body)) == "" {
		return fallbackCode, defaultRetryable, ""
	}
	root, ok := decodeStrictJSONObject(body)
	// Ignore non-object or malformed JSON error bodies rather than surfacing raw text.
	if !ok {
		return fallbackCode, defaultRetryable, ""
	}
	var nested map[string]json.RawMessage
	// Inspect Engine's nested `{ "error": { ... } }` envelope when present as a JSON object.
	if rawNested, exists := root["error"]; exists {
		nested, _ = decodeStrictJSONObject(rawNested)
	}

	code := extractErrorCode(nested, root, fallbackCode)
	retryable := extractErrorRetryable(nested, root, defaultRetryable)
	execID := extractErrorExecutionID(nested, root)
	return code, retryable, execID
}

// extractErrorCode resolves nested error.code, then top-level code, then fallbackCode.
func extractErrorCode(nested map[string]json.RawMessage, root map[string]json.RawMessage, fallbackCode string) string {
	// Prefer Engine's nested error.code field when present and string-typed.
	if nested != nil {
		if raw, exists := nested["code"]; exists {
			if s, ok := decodeStrictJSONString(raw); ok {
				return sanitizeErrorCode(s, fallbackCode)
			}
			// Reject explicitly defined non-string nested error codes by falling back immediately.
			if !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return fallbackCode
			}
		}
	}
	// Fall back to top-level code for unnested error envelopes.
	if raw, exists := root["code"]; exists {
		if s, ok := decodeStrictJSONString(raw); ok {
			return sanitizeErrorCode(s, fallbackCode)
		}
	}
	return fallbackCode
}

// extractErrorRetryable resolves explicit boolean retryability from nested error, then root, else default.
func extractErrorRetryable(nested map[string]json.RawMessage, root map[string]json.RawMessage, defaultRetryable bool) bool {
	// Honor nested error.retryable when explicitly provided as a JSON boolean.
	if nested != nil {
		if raw, exists := nested["retryable"]; exists {
			if b, ok := decodeStrictJSONBool(raw); ok {
				return b
			}
		}
	}
	// Fall back to top-level retryable when explicitly provided as a JSON boolean.
	if raw, exists := root["retryable"]; exists {
		if b, ok := decodeStrictJSONBool(raw); ok {
			return b
		}
	}
	return defaultRetryable
}

// extractErrorExecutionID resolves bounded safe execution lineage from nested or top-level error fields.
func extractErrorExecutionID(nested map[string]json.RawMessage, root map[string]json.RawMessage) string {
	// Search nested camelCase/snake_case before top-level camelCase/snake_case.
	for _, source := range []map[string]json.RawMessage{nested, root} {
		// Skip absent nested objects cleanly.
		if source == nil {
			continue
		}
		for _, key := range []string{"executionId", "execution_id"} {
			raw, exists := source[key]
			// Continue until a defined non-null execution identifier is located.
			if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				continue
			}
			if s, ok := decodeStrictJSONString(raw); ok && safeExecutionIDPattern.MatchString(s) {
				return s
			}
			return ""
		}
	}
	return ""
}
