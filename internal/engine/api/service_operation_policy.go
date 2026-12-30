package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
)

const (
	// Operator bounds mirror fused_workspace_execution_policies, fused_published_services, and retrypolicy v3.
	minPolicyTimeoutMs      = 1
	defaultRetryMaxElapsed  = int64(30_000)
	defaultRetryBaseDelayMs = int64(100)
	defaultRetryMaxDelayMs  = int64(2_000)
	defaultRetryJitterMs    = int64(50)
	idempotencyKeyHeader    = "Idempotency-Key"
)

// PolicyLayerInput represents one service operation policy inheritance layer passed
// in precedence order from lowest (parent service defaults) to highest (operation override).
type PolicyLayerInput struct {
	DefaultHeaders map[string]string
	Retry          *int
	RetryConfig    *retrypolicy.Config
	TimeoutMs      *int
	Source         string
}

// ResolvedOperationPolicy holds the compiled runtime policy for one service operation
// together with per-field source provenance for plan diffs.
type ResolvedOperationPolicy struct {
	DefaultHeaders map[string]string
	RetryConfig    *retrypolicy.Config
	TimeoutMs      *int
	Sources        map[string]string
}

// CompileOperationPolicy merges ordered service policy layers, enforces operator bounds,
// validates all default headers, and compiles retry(n) into retrypolicy v3 while preserving
// strict idempotency safety for unsafe methods and write/mutation operations.
func CompileOperationPolicy(method, operationKind string, layers ...PolicyLayerInput) (*ResolvedOperationPolicy, error) {
	normalizedMethod := strings.ToUpper(strings.TrimSpace(method))
	normalizedKind, err := normalizePolicyOperationKind(operationKind)
	// Reject unrecognized operation kinds before merging layers.
	if err != nil {
		return nil, err
	}

	resolved := &ResolvedOperationPolicy{
		Sources: make(map[string]string),
	}
	var mergedHeaders map[string]string
	canonicalHeaderKeys := make(map[string]string)
	var selectedRetry *int
	var selectedRetryConfig *retrypolicy.Config

	for idx, layer := range layers {
		source := strings.TrimSpace(layer.Source)
		// Guarantee non-empty provenance labels even when callers omit a layer name.
		if source == "" {
			source = fmt.Sprintf("layer[%d]", idx)
		}
		// Validate and merge every header layer fail-closed so higher layers cannot mask invalid lower headers.
		if err := applyPolicyLayerHeaders(layer.DefaultHeaders, source, &mergedHeaders, canonicalHeaderKeys, resolved.Sources); err != nil {
			return nil, err
		}
		// Reject ambiguous single layers carrying both shorthand retry(n) and an explicit retrypolicy config.
		if layer.Retry != nil && layer.RetryConfig != nil {
			return nil, fmt.Errorf("policy %s: cannot specify both retry count and retry_config in the same layer", source)
		}
		// A published retrypolicy v3 config replaces any lower-layer shorthand retry(n).
		if layer.RetryConfig != nil {
			// Enforce canonical retrypolicy v3 bounds on every layer.
			if err := retrypolicy.Validate(layer.RetryConfig); err != nil {
				return nil, fmt.Errorf("policy %s: invalid retry_config: %w", source, err)
			}
			cfgCopy := *layer.RetryConfig
			selectedRetryConfig = &cfgCopy
			selectedRetry = nil
			resolved.Sources["retry"] = source
		}
		// A shorthand retry(n) overrides any lower-layer retry count or explicit retry_config.
		if layer.Retry != nil {
			// Negative retry counts have no valid execution semantics.
			if *layer.Retry < 0 {
				return nil, fmt.Errorf("policy %s: retry count must be >= 0, got %d", source, *layer.Retry)
			}
			val := *layer.Retry
			selectedRetry = &val
			selectedRetryConfig = nil
			resolved.Sources["retry"] = source
		}
		// Apply bounded per-layer timeout override when specified.
		if layer.TimeoutMs != nil {
			// Enforce operator timeout bounds matching the database CHECK constraint and retrypolicy v3.
			if *layer.TimeoutMs < minPolicyTimeoutMs || int64(*layer.TimeoutMs) > retrypolicy.MaxV3ElapsedMs {
				return nil, fmt.Errorf("policy %s: timeout_ms must be between %d and %d, got %d", source, minPolicyTimeoutMs, retrypolicy.MaxV3ElapsedMs, *layer.TimeoutMs)
			}
			val := *layer.TimeoutMs
			resolved.TimeoutMs = &val
			resolved.Sources["timeout"] = source
		}
	}

	resolved.DefaultHeaders = mergedHeaders
	// Prefer a validated explicit RetryConfig from the winning layer; otherwise compile shorthand retry(n).
	if selectedRetryConfig != nil {
		resolved.RetryConfig = selectedRetryConfig
	} else {
		retryConfig, err := compileRetryConfig(normalizedMethod, normalizedKind, selectedRetry, resolved.TimeoutMs, mergedHeaders, canonicalHeaderKeys)
		// Propagate idempotency safety or retrypolicy validation failures fail-closed.
		if err != nil {
			return nil, err
		}
		resolved.RetryConfig = retryConfig
	}
	return resolved, nil
}

// applyPolicyLayerHeaders validates and merges one layer's headers in sorted
// key order, rejecting within-layer duplicates, smuggling headers, templates, and secrets
// while preserving cross-layer case-insensitive overrides and per-header provenance.
func applyPolicyLayerHeaders(
	headers map[string]string,
	source string,
	merged *map[string]string,
	canonicalKeys map[string]string,
	sources map[string]string,
) error {
	// Validate the entire layer before ApplyCanonicalHeaders so within-layer duplicate casings,
	// auth-smuggling names, placeholders, and inline secrets fail closed instead of collapsing.
	if len(headers) > 0 {
		if err := store.ValidatePublishedStaticHeaders(headers, "default_headers"); err != nil {
			return fmt.Errorf("policy %s: %w", source, err)
		}
	}
	// Delegate sorted cross-layer case-insensitive replacement so precedence matches models.MergeDefaultHeaders.
	return models.ApplyCanonicalHeaders(
		merged,
		canonicalKeys,
		headers,
		nil,
		func(lower, _, _ string) {
			sources["headers."+lower] = source
		},
	)
}

// normalizePolicyOperationKind trims, lowercases, and validates an optional
// operation kind against the closed retrypolicy v3 enum.
func normalizePolicyOperationKind(raw string) (retrypolicy.OperationKind, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	// Empty operation kind delegates safety classification to the HTTP method.
	if trimmed == "" {
		return "", nil
	}
	kind := retrypolicy.OperationKind(trimmed)
	// Reject values outside retrypolicy v3's closed enum before compiling predicates.
	if !retrypolicy.ValidOperationKind(kind) {
		return "", fmt.Errorf("unsupported operation kind %q", raw)
	}
	return kind, nil
}

// compileRetryConfig maps retry(0) to nil (since retrypolicy v3 forbids MaxAttempts < 2)
// and retry(n >= 1) to a validated v3 config capped at 16 attempts while enforcing
// idempotency safety for unsafe HTTP methods and write/mutation operations.
func compileRetryConfig(
	method string,
	kind retrypolicy.OperationKind,
	retries *int,
	timeoutMs *int,
	mergedHeaders map[string]string,
	canonicalKeys map[string]string,
) (*retrypolicy.Config, error) {
	// Nil or zero retries intentionally disable retries and bypass unsafe-method checks.
	if retries == nil || *retries == 0 {
		return nil, nil
	}
	// Cap total attempts at retrypolicy v3's operator ceiling.
	maxAttempts := min(*retries+1, retrypolicy.MaxV3Attempts)

	idempotencyPredicate := retrypolicy.IdempotencyKeyPredicate{
		Requirement: retrypolicy.IdempotencyKeyAny,
	}
	// Unsafe methods and write/mutation operations may only retry with explicit idempotency key proof.
	if operationRequiresIdempotencyKey(method, kind) {
		keyName, ok := resolveNonEmptyHeader(mergedHeaders, canonicalKeys, idempotencyKeyHeader)
		// Reject unsafe retries when no non-empty idempotency header is configured.
		if !ok {
			return nil, fmt.Errorf("cannot enable retry(%d) for unsafe operation %q (%q) without a non-empty %s header", *retries, method, kind, idempotencyKeyHeader)
		}
		idempotencyPredicate = retrypolicy.IdempotencyKeyPredicate{
			Requirement: retrypolicy.IdempotencyKeyRequired,
			Header:      keyName,
		}
	}

	predicates := buildRetryPredicates(method, kind, idempotencyPredicate)
	maxElapsedMs := defaultRetryMaxElapsed
	// Align total retry elapsed budget with the resolved request timeout when present.
	if timeoutMs != nil {
		maxElapsedMs = int64(*timeoutMs)
	}
	baseDelayMs := min(defaultRetryBaseDelayMs, maxElapsedMs)
	maxDelayMs := min(defaultRetryMaxDelayMs, maxElapsedMs)
	jitterMs := min(defaultRetryJitterMs, maxDelayMs)

	cfg := &retrypolicy.Config{
		Version: retrypolicy.Version,
		Rules: []retrypolicy.Rule{{
			Predicates: predicates,
			Action: retrypolicy.Action{
				MaxAttempts:  maxAttempts,
				MaxElapsedMs: maxElapsedMs,
				Backoff: retrypolicy.Backoff{
					Strategy:    retrypolicy.BackoffExponential,
					BaseDelayMs: baseDelayMs,
					MaxDelayMs:  maxDelayMs,
					JitterMs:    jitterMs,
				},
				RetryAfterHeaders: []retrypolicy.RetryAfterHeader{{
					Name:       "Retry-After",
					Formats:    []retrypolicy.RetryAfterFormat{retrypolicy.RetryAfterDeltaSeconds, retrypolicy.RetryAfterHTTPDate},
					MaxDelayMs: maxDelayMs,
				}},
			},
		}},
	}
	// Re-verify the compiled rule through the canonical Engine boundary validator.
	if err := retrypolicy.Validate(cfg); err != nil {
		return nil, fmt.Errorf("compiled retry policy failed validation: %w", err)
	}
	return cfg, nil
}

// buildRetryPredicates scopes the compiled rule to the target method/kind and
// transient HTTP statuses while keeping body replayability mandatory.
func buildRetryPredicates(method string, kind retrypolicy.OperationKind, idempotency retrypolicy.IdempotencyKeyPredicate) retrypolicy.Predicates {
	predicates := retrypolicy.Predicates{
		Statuses: []retrypolicy.StatusRange{
			{Min: http.StatusTooManyRequests, Max: http.StatusTooManyRequests},
			{Min: http.StatusInternalServerError, Max: 599},
		},
		BodyReplayability: retrypolicy.BodyReplayable,
		IdempotencyKey:    idempotency,
	}
	// Attach method when known so the rule does not widen into an unrestricted wildcard.
	if method != "" {
		predicates.Methods = []string{method}
	}
	// Attach operation kind when declared so GraphQL mutations over GET remain guarded.
	if kind != "" {
		predicates.OperationKinds = []retrypolicy.OperationKind{kind}
	}
	return predicates
}

// operationRequiresIdempotencyKey matches both retrypolicy v3 validation and
// Engine runtime replay guards: mutations, writes, wildcard operations, and
// non-idempotent HTTP methods (POST, PATCH, extensions) require an idempotency key.
func operationRequiresIdempotencyKey(method string, kind retrypolicy.OperationKind) bool {
	// Write and mutation kinds are explicitly unsafe regardless of HTTP verb.
	if kind == retrypolicy.OperationWrite || kind == retrypolicy.OperationMutation {
		return true
	}
	// Unscoped rules with neither method nor kind match POST/PATCH and must require a key.
	if method == "" && kind == "" {
		return true
	}
	// When only a safe operation kind is specified, defer method checks since no HTTP verb is known.
	if method == "" {
		return false
	}
	return retrypolicy.MethodRequiresIdempotencyKey(method)
}

// resolveNonEmptyHeader looks up a header case-insensitively and returns its
// winning casing only when its trimmed value is non-empty.
func resolveNonEmptyHeader(headers map[string]string, canonicalKeys map[string]string, target string) (string, bool) {
	actualKey, exists := canonicalKeys[strings.ToLower(target)]
	// Absent headers cannot prove idempotency.
	if !exists {
		return "", false
	}
	// Whitespace-only values are treated as unset because providers reject or ignore blank keys.
	if strings.TrimSpace(headers[actualKey]) == "" {
		return "", false
	}
	return actualKey, true
}
