package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
)

const (
	publishedPolicyMinTimeoutMs     = 1
	publishedPolicyMaxTimeoutMs     = 86_400_000
	publishedDefaultRetryMaxElapsed = int64(30_000)
	publishedDefaultRetryBaseDelay  = int64(100)
	publishedDefaultRetryMaxDelay   = int64(2_000)
	publishedDefaultRetryJitter     = int64(50)
)

type resolvedPublishedServiceCtxKey struct{}

type resolvedPublishedServiceHolder struct {
	lookedUp bool
	service  *store.PublishedService
}

// contextWithResolvedPublishedService caches a single-request published-service lookup in ctx
// so policy overlay and cache-plan resolution share one DB query per execution.
func contextWithResolvedPublishedService(ctx context.Context, svc *store.PublishedService) context.Context {
	// Store lookedUp=true even when svc is nil so misses do not trigger a redundant lookup.
	return context.WithValue(ctx, resolvedPublishedServiceCtxKey{}, resolvedPublishedServiceHolder{
		lookedUp: true,
		service:  svc,
	})
}

// resolvedPublishedServiceFromContext reads the single-request published-service lookup result when present.
func resolvedPublishedServiceFromContext(ctx context.Context) (*store.PublishedService, bool) {
	// Absent context values indicate no prior lookup occurred in this execution frame.
	if ctx == nil {
		return nil, false
	}
	holder, ok := ctx.Value(resolvedPublishedServiceCtxKey{}).(resolvedPublishedServiceHolder)
	// Return the cached service pointer (possibly nil) only when a lookup already ran.
	if !ok || !holder.lookedUp {
		return nil, false
	}
	return holder.service, true
}

// NewPublishedServiceCachePolicyResolver returns an OperationCachePolicyResolver backed by
// fused_published_services so published cache(ttl, { stale, clearedBy }) policies enforce on live calls.
func NewPublishedServiceCachePolicyResolver(s store.Store) OperationCachePolicyResolver {
	extStore, _ := s.(store.ServiceExtensionStore)
	return func(ctx context.Context, req TokenNativeExecutionRequest) (*OperationCachePlan, error) {
		var pub *store.PublishedService
		// Reuse any single-request lookup already performed by TokenPhysicalExecutor's policy overlay.
		if cached, ok := resolvedPublishedServiceFromContext(ctx); ok {
			pub = cached
		} else if extStore != nil {
			resolved, err := extStore.ResolvePublishedServiceForParent(
				ctx,
				req.Operation.ServiceID,
				req.Operation.ServiceVersionID,
				req.Operation.ServiceSlug,
			)
			// Absent published extensions leave normal uncached execution untouched.
			if errors.Is(err, store.ErrPublishedServiceNotFound) {
				return nil, nil
			}
			// Fail closed on unexpected database errors rather than silently bypassing cache invalidation.
			if err != nil {
				return nil, fmt.Errorf("resolve published service cache policy: %w", err)
			}
			pub = resolved
		}
		// Skip plan construction when no published service extension applies to this parent version.
		if pub == nil {
			return nil, nil
		}
		return BuildOperationCachePlanFromPublishedService(pub, req, ForceCacheRefreshFromContext(ctx))
	}
}

// BuildOperationCachePlanFromPublishedService lowers a persisted PublishedService's cache_policy
// and operation_policies into an OperationCachePlan (including reverse clearedBy write invalidations).
func BuildOperationCachePlanFromPublishedService(
	pub *store.PublishedService,
	req TokenNativeExecutionRequest,
	forceRefresh bool,
) (*OperationCachePlan, error) {
	// Absent published service or endpoint metadata produces no cache plan.
	if pub == nil || req.Operation.Endpoint == nil {
		return nil, nil
	}
	endpointName := strings.TrimSpace(req.Operation.Endpoint.Name)
	activityName := strings.TrimSpace(req.Operation.Activity)
	contractDigest, err := computePublishedCacheContractDigest(pub, req.Operation.ServiceVersionID, req.Operation.Endpoint.ID)
	// Fail closed if the cache contract digest cannot be derived deterministically.
	if err != nil {
		return nil, err
	}

	var readPolicy *OperationCachePolicy
	var opKey string
	// Prefer an explicit per-operation cache policy over the service-level default cache_policy.
	if matchedKey, opPol, found := matchPublishedOperationPolicy(pub.OperationPolicies, endpointName, activityName); found {
		if rawCache, ok := opPol["cache"].(map[string]any); ok && len(rawCache) > 0 {
			parsed, parseErr := parsePublishedOperationCachePolicy(rawCache, contractDigest)
			// Reject malformed persisted cache policies fail-closed rather than serving corrupt TTLs or scopes.
			if parseErr != nil {
				return nil, parseErr
			}
			readPolicy = parsed
			opKey = canonicalPublishedOpCacheKey(req.Operation.ServiceID, matchedKey)
		}
	}
	// Fall back to the service-level default cache_policy when no per-operation cache override matched.
	if readPolicy == nil && len(pub.CachePolicy) > 0 {
		parsed, parseErr := parsePublishedOperationCachePolicy(pub.CachePolicy, contractDigest)
		// Reject malformed service-level cache policies fail-closed.
		if parseErr != nil {
			return nil, parseErr
		}
		readPolicy = parsed
		opKey = canonicalPublishedServiceDefaultCacheKey(req.Operation.ServiceID)
	}

	invalidates := collectPublishedClearedByTargets(pub, req.Operation.ServiceID, endpointName, activityName)
	// Fast-path return nil when neither read caching nor write invalidation applies to this operation.
	if readPolicy == nil && len(invalidates) == 0 && !forceRefresh {
		return nil, nil
	}
	return &OperationCachePlan{
		Policy:       readPolicy,
		Invalidates:  invalidates,
		ForceRefresh: forceRefresh,
		OperationKey: opKey,
	}, nil
}

// ApplyPublishedServiceExecutionOverlay merges published service defaults and per-operation overrides
// (default_headers, timeout_ms, retry_config) onto a shallow clone of metadata without mutating snapshots.
func ApplyPublishedServiceExecutionOverlay(
	metadata *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
	pub *store.PublishedService,
	idempotencyKey string,
) (*fusedobject.ServiceMetadata, error) {
	// Skip overlay when either service metadata or published extension is absent.
	if metadata == nil || pub == nil {
		return metadata, nil
	}
	overridden := *metadata

	var opPol map[string]any
	// Locate optional per-operation policy overrides matching the executed endpoint name.
	if endpoint != nil {
		_, opPol, _ = matchPublishedOperationPolicy(pub.OperationPolicies, endpoint.Name, "")
	}

	mergedHeaders, err := mergeAndValidatePublishedHeaders(overridden.DefaultHeaders, pub.DefaultHeaders, opPol)
	// Fail closed if any merged published header violates RFC 9110 or protected-header rules.
	if err != nil {
		return nil, err
	}
	overridden.DefaultHeaders = fusedobject.DefaultHeaders(mergedHeaders)

	resolvedTimeout, err := resolvePublishedTimeoutMs(overridden.TimeoutMs, pub.TimeoutMs, opPol)
	// Fail closed if any published timeout exceeds the bounded execution policy ceiling.
	if err != nil {
		return nil, err
	}
	overridden.TimeoutMs = resolvedTimeout

	resolvedRetry, err := resolvePublishedRetryConfig(overridden.RetryConfig, pub.RetryConfig, opPol, endpoint, resolvedTimeout, mergedHeaders, idempotencyKey)
	// Fail closed if any published retry policy is invalid or attempts unsafe retries without an idempotency key.
	if err != nil {
		return nil, err
	}
	overridden.RetryConfig = resolvedRetry

	return &overridden, nil
}

// mergeAndValidatePublishedHeaders layers base metadata, published service, and per-operation headers
// case-insensitively while enforcing full static-header parity (protected/smuggling names, templates,
// inline secrets, and within-layer duplicates) as runtime defense-in-depth.
func mergeAndValidatePublishedHeaders(
	base fusedobject.DefaultHeaders,
	serviceHeaders map[string]string,
	opPol map[string]any,
) (map[string]string, error) {
	// Validate published service default_headers before merging so higher layers cannot mask invalid entries.
	if len(serviceHeaders) > 0 {
		if err := store.ValidatePublishedStaticHeaders(serviceHeaders, "published default_headers"); err != nil {
			return nil, err
		}
	}
	opHeaders, err := extractPublishedHeaderMap(opPol)
	// Reject malformed, duplicate, smuggling, templated, or secret-bearing per-operation headers fail-closed.
	if err != nil {
		return nil, err
	}
	// Preserve nil base headers unchanged when neither published layer supplies headers.
	if len(serviceHeaders) == 0 && len(opHeaders) == 0 {
		return map[string]string(base), nil
	}
	merged := models.MergeDefaultHeaders(map[string]string(base), serviceHeaders)
	merged = models.MergeDefaultHeaders(merged, opHeaders)
	for key, value := range merged {
		// Defense-in-depth: re-validate every effective merged header against static-header security invariants.
		if err := store.ValidatePublishedStaticHeader(key, value); err != nil {
			return nil, fmt.Errorf("invalid published default header %q: %w", key, err)
		}
	}
	return merged, nil
}

// extractPublishedHeaderMap extracts optional per-operation defaultHeaders from a decoded policy map,
// rejecting non-string values, case-insensitive duplicate keys, and unsafe static headers fail-closed.
func extractPublishedHeaderMap(opPol map[string]any) (map[string]string, error) {
	// Return nil cleanly when no per-operation header override is configured.
	if len(opPol) == 0 {
		return nil, nil
	}
	raw, exists := opPol["defaultHeaders"]
	// Treat omitted or explicit null defaultHeaders as no override.
	if !exists || raw == nil {
		return nil, nil
	}
	// Support both typed map[string]string and JSON-decoded map[string]any representations.
	switch typed := raw.(type) {
	case map[string]string:
		// Validate duplicate casings, smuggling names, placeholders, and inline secrets on typed maps.
		if err := store.ValidatePublishedStaticHeaders(typed, "published operation defaultHeaders"); err != nil {
			return nil, err
		}
		return typed, nil
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for k := range typed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]string, len(keys))
		seen := make(map[string]string, len(keys))
		for _, k := range keys {
			str, ok := typed[k].(string)
			// Reject non-string header values fail-closed.
			if !ok {
				return nil, fmt.Errorf("published operation header %q must be a string", k)
			}
			lower := strings.ToLower(strings.TrimSpace(k))
			// Reject case-insensitive duplicate keys within the same operation defaultHeaders map.
			if prev, dup := seen[lower]; dup {
				return nil, fmt.Errorf("published operation defaultHeaders contains duplicate header %q (conflicts with %q)", k, prev)
			}
			seen[lower] = k
			// Enforce static header security parity before returning per-operation overrides.
			if err := store.ValidatePublishedStaticHeader(k, str); err != nil {
				return nil, fmt.Errorf("invalid published operation header %q: %w", k, err)
			}
			out[k] = str
		}
		return out, nil
	default:
		return nil, errors.New("published operation defaultHeaders must be a string map")
	}
}

// resolvePublishedTimeoutMs resolves effective timeout_ms across base metadata, published service, and operation override.
func resolvePublishedTimeoutMs(base, serviceTimeout *int, opPol map[string]any) (*int, error) {
	effective := base
	// Published service timeout overrides base snapshot timeout when present.
	if serviceTimeout != nil {
		// Enforce bounded timeout ceiling matching database and retrypolicy invariants.
		if *serviceTimeout < publishedPolicyMinTimeoutMs || *serviceTimeout > publishedPolicyMaxTimeoutMs {
			return nil, fmt.Errorf("published service timeout_ms %d out of range", *serviceTimeout)
		}
		val := *serviceTimeout
		effective = &val
	}
	// Per-operation timeoutMs overrides service-level timeout when present.
	if len(opPol) > 0 {
		if rawTimeout, exists := opPol["timeoutMs"]; exists && rawTimeout != nil {
			ms, ok := extractPolicyInt(rawTimeout)
			// Reject non-integer or out-of-range per-operation timeouts fail-closed.
			if !ok || ms < publishedPolicyMinTimeoutMs || ms > publishedPolicyMaxTimeoutMs {
				return nil, fmt.Errorf("published operation timeoutMs out of range")
			}
			effective = &ms
		}
	}
	return effective, nil
}

// resolvePublishedRetryConfig layers published service and per-operation retry policies onto base metadata.
func resolvePublishedRetryConfig(
	base *fusedobject.RetryConfig,
	serviceRetry *retrypolicy.Config,
	opPol map[string]any,
	endpoint *fusedobject.Endpoint,
	timeoutMs *int,
	mergedHeaders map[string]string,
	idempotencyKey string,
) (*fusedobject.RetryConfig, error) {
	effective := base
	// Published service retry_config replaces base retry_config when present.
	if serviceRetry != nil {
		// Re-validate persisted retry_config at runtime fail-closed.
		if err := retrypolicy.Validate(serviceRetry); err != nil {
			return nil, fmt.Errorf("invalid published service retry_config: %w", err)
		}
		cloned := *serviceRetry
		cloned.Rules = append([]retrypolicy.Rule(nil), serviceRetry.Rules...)
		effective = &cloned
	}
	// Apply optional per-operation retryConfig or shorthand retry({ attempts }) override.
	if len(opPol) == 0 {
		return effective, nil
	}
	if rawRetryCfg, exists := opPol["retryConfig"]; exists && rawRetryCfg != nil {
		encoded, err := json.Marshal(rawRetryCfg)
		// Reject unserializable per-operation retryConfig fail-closed.
		if err != nil {
			return nil, fmt.Errorf("invalid published operation retryConfig: %w", err)
		}
		var cfg retrypolicy.Config
		// UnmarshalJSON enforces strict retrypolicy v3 validation automatically.
		if err := json.Unmarshal(encoded, &cfg); err != nil {
			return nil, fmt.Errorf("invalid published operation retryConfig: %w", err)
		}
		return &cfg, nil
	}
	if rawRetry, exists := opPol["retry"]; exists && rawRetry != nil {
		retryMap, ok := rawRetry.(map[string]any)
		// Reject malformed non-object retry overrides fail-closed.
		if !ok {
			return nil, errors.New("published operation retry must be an object")
		}
		attempts, okAttempts := extractPolicyInt(retryMap["attempts"])
		// Reject negative or non-integer retry counts fail-closed.
		if !okAttempts || attempts < 0 {
			return nil, errors.New("published operation retry.attempts must be a non-negative integer")
		}
		return compilePublishedShorthandRetry(endpoint, attempts, timeoutMs, mergedHeaders, idempotencyKey)
	}
	return effective, nil
}

// compilePublishedShorthandRetry lowers per-operation retry(n) into a validated retrypolicy v3 config
// while enforcing idempotency-key safety for unsafe HTTP methods and write/mutation operations.
func compilePublishedShorthandRetry(
	endpoint *fusedobject.Endpoint,
	retries int,
	timeoutMs *int,
	mergedHeaders map[string]string,
	idempotencyKey string,
) (*retrypolicy.Config, error) {
	// retry(0) intentionally disables retries for this operation.
	if retries == 0 {
		return nil, nil
	}
	method := ""
	kind := retrypolicy.OperationKind("")
	// Extract normalized HTTP method and operation kind from the resolved endpoint snapshot.
	if endpoint != nil {
		method = strings.ToUpper(strings.TrimSpace(endpoint.Method))
		kind = retrypolicy.OperationKind(strings.ToLower(strings.TrimSpace(endpoint.OperationKind)))
	}
	maxAttempts := min(retries+1, retrypolicy.MaxV3Attempts)
	idempotencyPred := retrypolicy.IdempotencyKeyPredicate{Requirement: retrypolicy.IdempotencyKeyAny}
	// Unsafe methods and mutations require explicit idempotency key proof before enabling retries.
	if publishedOperationNeedsIdempotencyKey(method, kind) {
		keyHeader, hasKey := resolvePublishedIdempotencyHeader(mergedHeaders, idempotencyKey)
		// Reject unsafe retries when neither a request idempotency key nor a default Idempotency-Key header exists.
		if !hasKey {
			return nil, fmt.Errorf("cannot enable retry(%d) for unsafe operation %q (%q) without Idempotency-Key", retries, method, kind)
		}
		idempotencyPred = retrypolicy.IdempotencyKeyPredicate{
			Requirement: retrypolicy.IdempotencyKeyRequired,
			Header:      keyHeader,
		}
	}

	predicates := retrypolicy.Predicates{
		Statuses: []retrypolicy.StatusRange{
			{Min: http.StatusTooManyRequests, Max: http.StatusTooManyRequests},
			{Min: http.StatusInternalServerError, Max: 599},
		},
		BodyReplayability: retrypolicy.BodyReplayable,
		IdempotencyKey:    idempotencyPred,
	}
	// Narrow rule predicates to the concrete endpoint HTTP method when known.
	if method != "" {
		predicates.Methods = []string{method}
	}
	// Narrow rule predicates to the concrete operation kind when valid.
	if kind != "" && retrypolicy.ValidOperationKind(kind) {
		predicates.OperationKinds = []retrypolicy.OperationKind{kind}
	}

	maxElapsedMs := publishedDefaultRetryMaxElapsed
	// Align retry elapsed budget with the effective timeout when configured.
	if timeoutMs != nil {
		maxElapsedMs = int64(*timeoutMs)
	}
	baseDelayMs := min(publishedDefaultRetryBaseDelay, maxElapsedMs)
	maxDelayMs := min(publishedDefaultRetryMaxDelay, maxElapsedMs)
	jitterMs := min(publishedDefaultRetryJitter, maxDelayMs)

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
	// Verify the compiled rule against canonical retrypolicy v3 invariants before dispatch.
	if err := retrypolicy.Validate(cfg); err != nil {
		return nil, fmt.Errorf("compiled published retry policy failed validation: %w", err)
	}
	return cfg, nil
}

// publishedOperationNeedsIdempotencyKey matches retrypolicy v3's fail-closed unsafe method and mutation rules.
func publishedOperationNeedsIdempotencyKey(method string, kind retrypolicy.OperationKind) bool {
	// Write and mutation kinds always require an idempotency key regardless of HTTP verb.
	if kind == retrypolicy.OperationWrite || kind == retrypolicy.OperationMutation {
		return true
	}
	// Unscoped rules without method or kind fail closed.
	if method == "" && kind == "" {
		return true
	}
	// Known safe operation kinds with no HTTP verb defer safely.
	if method == "" {
		return false
	}
	return retrypolicy.MethodRequiresIdempotencyKey(method)
}

// resolvePublishedIdempotencyHeader returns the winning idempotency header name when a non-empty key is available.
func resolvePublishedIdempotencyHeader(mergedHeaders map[string]string, runtimeKey string) (string, bool) {
	// A caller-supplied runtime idempotencyKey is injected as Idempotency-Key by paramsWithExecutionHeaders.
	if strings.TrimSpace(runtimeKey) != "" {
		return idempotencyHeaderName, true
	}
	for k, v := range mergedHeaders {
		// Accept a non-empty static Idempotency-Key default header case-insensitively.
		if strings.EqualFold(k, idempotencyHeaderName) && strings.TrimSpace(v) != "" {
			return k, true
		}
	}
	return "", false
}

// parsePublishedOperationCachePolicy converts a persisted cache policy JSON map into OperationCachePolicy.
func parsePublishedOperationCachePolicy(raw map[string]any, contractDigest string) (*OperationCachePolicy, error) {
	ttlMs, ok := extractPolicyInt(raw["ttlMs"])
	// Require positive bounded ttlMs matching the 24h ceiling.
	if !ok || ttlMs < publishedPolicyMinTimeoutMs || ttlMs > publishedPolicyMaxTimeoutMs {
		return nil, errors.New("published cache policy requires bounded positive ttlMs")
	}
	var stale time.Duration
	// Decode optional stale-while-revalidate duration in milliseconds.
	if rawStale, exists := raw["staleMs"]; exists && rawStale != nil {
		staleMs, okStale := extractPolicyInt(rawStale)
		// Reject negative or unbounded stale windows fail-closed.
		if !okStale || staleMs < 0 || staleMs > publishedPolicyMaxTimeoutMs {
			return nil, errors.New("published cache policy staleMs is out of bounds")
		}
		stale = time.Duration(staleMs) * time.Millisecond
	}
	scope := "global"
	// Adopt explicit scope when supplied and verify it belongs to the closed cache isolation set.
	if rawScope, exists := raw["scope"]; exists && rawScope != nil {
		scopeStr, okScope := rawScope.(string)
		// Reject unknown scope names fail-closed.
		if !okScope {
			return nil, errors.New("published cache policy scope must be a string")
		}
		normalized, valid := normalizeOperationCacheScope(scopeStr)
		if !valid {
			return nil, fmt.Errorf("unsupported published cache policy scope %q", scopeStr)
		}
		scope = normalized
	}
	keys, err := extractPolicyStringSlice(raw["key"])
	if err != nil {
		return nil, err
	}
	clearedBy, err := extractPolicyStringSlice(raw["clearedBy"])
	if err != nil {
		return nil, err
	}
	return &OperationCachePolicy{
		TTL:            time.Duration(ttlMs) * time.Millisecond,
		Stale:          stale,
		Scope:          scope,
		Key:            keys,
		ClearedBy:      clearedBy,
		ContractDigest: contractDigest,
	}, nil
}

// collectPublishedClearedByTargets scans published operation and service cache policies to find every
// cached read generation bucket invalidated by executing the current write operation.
func collectPublishedClearedByTargets(
	pub *store.PublishedService,
	serviceID uuid.UUID,
	endpointName, activityName string,
) []string {
	targetSet := make(map[string]struct{})
	// Check per-operation cache policies for clearedBy edges matching the current operation.
	for opName, opPol := range pub.OperationPolicies {
		rawCache, ok := opPol["cache"].(map[string]any)
		// Skip per-operation policies that do not configure read caching.
		if !ok || len(rawCache) == 0 {
			continue
		}
		deps, err := extractPolicyStringSlice(rawCache["clearedBy"])
		// Skip malformed or empty clearedBy lists defensively.
		if err != nil || len(deps) == 0 {
			continue
		}
		if matchesAnyClearedByEntry(deps, endpointName, activityName) {
			targetSet[canonicalPublishedOpCacheKey(serviceID, opName)] = struct{}{}
		}
	}
	// Check the service-level default cache policy for clearedBy edges matching the current operation.
	if len(pub.CachePolicy) > 0 {
		if deps, err := extractPolicyStringSlice(pub.CachePolicy["clearedBy"]); err == nil && len(deps) > 0 {
			if matchesAnyClearedByEntry(deps, endpointName, activityName) {
				targetSet[canonicalPublishedServiceDefaultCacheKey(serviceID)] = struct{}{}
			}
		}
	}
	// Return nil cleanly when no cached target depends on this operation.
	if len(targetSet) == 0 {
		return nil
	}
	out := make([]string, 0, len(targetSet))
	for key := range targetSet {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// computePublishedCacheContractDigest derives a deterministic non-zero digest spanning the published
// service release and parent endpoint identity so new releases never serve stale cache entries.
func computePublishedCacheContractDigest(pub *store.PublishedService, serviceVersionID, endpointID uuid.UUID) (string, error) {
	return canonicaljson.SHA256Hex(map[string]any{
		"service_ref":        pub.ServiceRef,
		"version":            pub.Version,
		"source_hash":        pub.SourceHash,
		"service_version_id": serviceVersionID.String(),
		"endpoint_id":        endpointID.String(),
	})
}

// canonicalPublishedOpCacheKey produces a stable generation bucket key for one per-operation cached read.
func canonicalPublishedOpCacheKey(serviceID uuid.UUID, opName string) string {
	return serviceID.String() + ":op:" + normalizePublishedOpIdentifier(opName)
}

// canonicalPublishedServiceDefaultCacheKey produces a stable generation bucket key for reads inheriting service-level cache_policy.
func canonicalPublishedServiceDefaultCacheKey(serviceID uuid.UUID) string {
	return serviceID.String() + ":service_default"
}

// matchPublishedOperationPolicy matches an executed endpoint/activity against published operation_policies keys
// in strict 3-tier order: exact -> case-insensitive -> alphanumeric-folded lowercase identifier.
func matchPublishedOperationPolicy(
	policies map[string]map[string]any,
	endpointName, activityName string,
) (string, map[string]any, bool) {
	// Skip lookup cleanly when the published service defines no per-operation policies.
	if len(policies) == 0 {
		return "", nil, false
	}
	candidates := nonEmptyStrings(endpointName, activityName)
	// Empty operation names cannot match any operation policy key.
	if len(candidates) == 0 {
		return "", nil, false
	}
	keys := make([]string, 0, len(policies))
	for k := range policies {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Tier 1: exact string match.
	for _, cand := range candidates {
		if pol, ok := policies[cand]; ok {
			return cand, pol, true
		}
	}
	// Tier 2: case-insensitive match.
	for _, cand := range candidates {
		for _, k := range keys {
			if strings.EqualFold(k, cand) {
				return k, policies[k], true
			}
		}
	}
	// Tier 3: alphanumeric-folded lowercase identifier match (e.g. getInvoice <-> get_invoice).
	for _, cand := range candidates {
		normCand := normalizePublishedOpIdentifier(cand)
		for _, k := range keys {
			if normCand != "" && normalizePublishedOpIdentifier(k) == normCand {
				return k, policies[k], true
			}
		}
	}
	return "", nil, false
}

// matchesAnyClearedByEntry reports whether any clearedBy operation entry refers to the executed operation.
func matchesAnyClearedByEntry(clearedBy []string, endpointName, activityName string) bool {
	candidates := nonEmptyStrings(endpointName, activityName)
	for _, rawDep := range clearedBy {
		dep := strings.TrimSpace(rawDep)
		// Strip optional "<service>:" prefix when clearedBy uses a qualified flat-catalog operation ID.
		if _, after, hasColon := strings.Cut(dep, ":"); hasColon && after != "" {
			dep = strings.TrimSpace(after)
		}
		normDep := normalizePublishedOpIdentifier(dep)
		for _, cand := range candidates {
			// Match exact, case-insensitive, or normalized identifier spellings.
			if dep == cand || strings.EqualFold(dep, cand) || (normDep != "" && normDep == normalizePublishedOpIdentifier(cand)) {
				return true
			}
		}
	}
	return false
}

// normalizePublishedOpIdentifier folds ASCII letters and digits to lowercase for cross-casing matching.
func normalizePublishedOpIdentifier(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		// Lowercase ASCII uppercase bytes while discarding separators like '_' or '-'.
		if ch >= 'A' && ch <= 'Z' {
			b.WriteByte(ch + ('a' - 'A'))
		} else if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// nonEmptyStrings returns trimmed non-empty strings from inputs in declaration order.
func nonEmptyStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, val := range values {
		trimmed := strings.TrimSpace(val)
		// Exclude blank strings so matching never matches empty keys.
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// extractPolicyInt decodes exact integer values from JSON-decoded policy maps.
func extractPolicyInt(raw any) (int, bool) {
	// Dispatch by Go numeric type produced by encoding/json or in-memory fixtures.
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		// Reject NaN, Infinity, or fractional numbers so millisecond timers stay exact.
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case json.Number:
		parsed, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}

// extractPolicyStringSlice decodes an optional []string or []any string list from a policy map.
func extractPolicyStringSlice(raw any) ([]string, error) {
	// Treat absent or null slices as empty.
	if raw == nil {
		return nil, nil
	}
	// Accept typed []string alongside JSON-decoded []any arrays.
	switch typed := raw.(type) {
	case []string:
		out := make([]string, 0, len(typed))
		for _, s := range typed {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				return nil, errors.New("published cache policy string list contains blank entry")
			}
			out = append(out, trimmed)
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, errors.New("published cache policy string list must contain non-empty strings")
			}
			out = append(out, strings.TrimSpace(s))
		}
		return out, nil
	default:
		return nil, errors.New("published cache policy list field must be a string array")
	}
}
