package sandbox

import (
	"context"
	"strings"

	"github.com/Usefused/engine/internal/engine"
)

const (
	idempotencyHeaderName     = "Idempotency-Key"
	requestBodyHashHeaderName = "X-Fused-Request-Body-Hash"
	// SyntheticStepKeyPrefix re-exports the shared Engine prefix so sandbox callers
	// and retry_v3 enforce a single definition of internal step checkpoint keys.
	SyntheticStepKeyPrefix = engine.SyntheticStepKeyPrefix
)

type executionIdentityContextKey struct{}
type providerIdempotencyContextKey struct{}

type executionIdentity struct {
	idempotencyKey  string
	requestBodyHash string
}

// IsSyntheticStepKey delegates to engine.IsSyntheticStepKey so sandbox and retry
// enforcement share one authoritative synthetic-key predicate.
func IsSyntheticStepKey(key string) bool {
	return engine.IsSyntheticStepKey(key)
}

// normalizeProviderIdempotencyKey trims an explicit provider key and drops any
// Engine-internal synthetic step checkpoint key so it cannot reach providers or retry logic.
func normalizeProviderIdempotencyKey(key string) string {
	trimmed := strings.TrimSpace(key)
	// Reject synthetic checkpoint identities before they can be forwarded or unlock retries.
	if IsSyntheticStepKey(trimmed) {
		return ""
	}
	return trimmed
}

// contextWithExecutionIdentity records the local checkpoint/idempotency identity
// and request body hash used strictly by Engine's durable stores.
func contextWithExecutionIdentity(ctx context.Context, idempotencyKey, requestBodyHash string) context.Context {
	id := executionIdentity{
		idempotencyKey:  strings.TrimSpace(idempotencyKey),
		requestBodyHash: strings.TrimSpace(requestBodyHash),
	}
	// Skip wrapping ctx when both local identity fields are empty to avoid unnecessary context allocations.
	if id.idempotencyKey == "" && id.requestBodyHash == "" {
		return ctx
	}
	return context.WithValue(ctx, executionIdentityContextKey{}, id)
}

// contextWithProviderIdempotencyKey attaches an explicit non-synthetic key
// eligible for outbound Idempotency-Key forwarding and retry safety.
func contextWithProviderIdempotencyKey(ctx context.Context, providerKey string) context.Context {
	trimmed := normalizeProviderIdempotencyKey(providerKey)
	// Never promote empty or Engine-synthesized step keys into provider idempotency identity.
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, providerIdempotencyContextKey{}, trimmed)
}

// providerIdempotencyKeyFromContext returns only an explicit non-synthetic provider key.
func providerIdempotencyKeyFromContext(ctx context.Context) string {
	key, _ := ctx.Value(providerIdempotencyContextKey{}).(string)
	// Defend against any context mutation introducing a synthetic step key.
	return normalizeProviderIdempotencyKey(key)
}

func idempotencyKeyFromContext(ctx context.Context) string {
	id, _ := ctx.Value(executionIdentityContextKey{}).(executionIdentity)
	return id.idempotencyKey
}

func requestBodyHashFromContext(ctx context.Context) string {
	id, _ := ctx.Value(executionIdentityContextKey{}).(executionIdentity)
	return id.requestBodyHash
}

// headerValueContainsSyntheticKey reports whether a pre-populated header value
// contains any Engine-internal synthetic step checkpoint key.
func headerValueContainsSyntheticKey(val any) bool {
	switch typed := val.(type) {
	case string:
		return IsSyntheticStepKey(typed)
	case []string:
		for _, item := range typed {
			if IsSyntheticStepKey(item) {
				return true
			}
		}
	case []any:
		for _, item := range typed {
			if text, ok := item.(string); ok && IsSyntheticStepKey(text) {
				return true
			}
		}
	}
	return false
}

// hasSyntheticIdempotencyHeader reports whether params["_headers"] already holds
// a synthetic Idempotency-Key value under any header casing.
func hasSyntheticIdempotencyHeader(headers map[string]any) bool {
	for existing, val := range headers {
		if strings.EqualFold(existing, idempotencyHeaderName) && headerValueContainsSyntheticKey(val) {
			return true
		}
	}
	return false
}

// paramsWithExecutionHeaders copies caller input so retries hash the same authored parameters.
// Synthetic step checkpoint keys are never injected as outbound Idempotency-Key headers and
// are stripped even when pre-populated in params["_headers"].
func paramsWithExecutionHeaders(params map[string]any, idempotencyKey, requestBodyHash string) map[string]any {
	// Never send an Engine-internal step key to an external provider.
	idempotencyKey = normalizeProviderIdempotencyKey(idempotencyKey)
	existing := existingHeaders(params)
	stripSynthetic := hasSyntheticIdempotencyHeader(existing)
	// Unkeyed requests without spoofed synthetic headers need no allocation or header copy.
	if idempotencyKey == "" && requestBodyHash == "" && !stripSynthetic {
		return params
	}
	out := make(map[string]any, len(params)+1)
	for key, value := range params {
		out[key] = value
	}
	headers := make(map[string]any, len(existing))
	for key, value := range existing {
		// Drop any pre-populated synthetic Idempotency-Key header regardless of casing.
		if strings.EqualFold(key, idempotencyHeaderName) && headerValueContainsSyntheticKey(value) {
			continue
		}
		headers[key] = value
	}
	setHeaderIfMissing(headers, idempotencyHeaderName, idempotencyKey)
	setHeaderIfMissing(headers, requestBodyHashHeaderName, requestBodyHash)
	out["_headers"] = headers
	return out
}

func existingHeaders(params map[string]any) map[string]any {
	if headers, ok := params["_headers"].(map[string]any); ok {
		return headers
	}
	if headers, ok := params["_headers"].(map[string]string); ok {
		out := make(map[string]any, len(headers))
		for k, v := range headers {
			out[k] = v
		}
		return out
	}
	return map[string]any{}
}

func setHeaderIfMissing(headers map[string]any, key, value string) {
	if value == "" || hasHeader(headers, key) {
		return
	}
	headers[key] = value
}

func hasHeader(headers map[string]any, key string) bool {
	for existing := range headers {
		if strings.EqualFold(existing, key) {
			return true
		}
	}
	return false
}
