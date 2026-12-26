package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
)

// operationCacheMeta holds the precomputed read cache policy, service/operation execution
// policy overlay, canonical operation key, and reverse clearedBy invalidation targets for
// one pinned Manifest v2 operation.
type operationCacheMeta struct {
	Policy       *sandbox.OperationCachePolicy
	ExecPolicy   *sandbox.ManifestOperationExecutionPolicy
	Invalidates  []string
	OperationKey string
}

// operationCacheBindingKey uniquely identifies one pinned endpoint within a Manifest v2.
func operationCacheBindingKey(serviceID, endpointID string) string {
	return serviceID + "\x00" + endpointID
}

// operationCacheNameFallbackKey indexes pinned operations by (serviceID, serviceVersionID, operationName)
// for lifecycle hook callers when a synthetic pin omits endpointId.
func operationCacheNameFallbackKey(serviceID, serviceVersionID, opName string) string {
	return "opname\x00" + strings.ToLower(strings.TrimSpace(serviceID)) + "\x00" + strings.ToLower(strings.TrimSpace(serviceVersionID)) + "\x00" + strings.TrimSpace(opName)
}

// operationCacheTargetKey matches sandbox's canonical UTF-8-safe (service_id:operation_name) generation key.
func operationCacheTargetKey(serviceID, opName string) string {
	return serviceID + ":" + opName
}

// buildManifestOperationCacheMeta extracts effective cache policies, service/operation execution
// policies, and reverse clearedBy invalidation maps from a verified Manifest v2. Always returns a
// non-nil map when manifest != nil so policy-free manifests are never re-parsed downstream.
func buildManifestOperationCacheMeta(manifest *UnifiedAppManifestV2) map[string]operationCacheMeta {
	// Return nil only when no parsed manifest exists at all.
	if manifest == nil {
		return nil
	}
	// Return a non-nil empty map when the manifest declares zero operations so callers know indexing ran.
	if len(manifest.Operations) == 0 {
		return map[string]operationCacheMeta{}
	}
	servicesByLocalID := make(map[string]ManifestV2ServiceBinding, len(manifest.Services))
	for _, svc := range manifest.Services {
		servicesByLocalID[svc.LocalID] = svc
	}

	// First pass: resolve effective read cache policies, service/operation execution policies,
	// and reverse clearedBy index keyed by (serviceLocalID, clearingOpName) -> target read operation keys.
	policiesByPin := make(map[string]*sandbox.OperationCachePolicy, len(manifest.Operations))
	execPoliciesByPin := make(map[string]*sandbox.ManifestOperationExecutionPolicy, len(manifest.Operations))
	reverseInvalidations := make(map[string][]string)
	for i := range manifest.Operations {
		op := &manifest.Operations[i]
		svc, hasSvc := servicesByLocalID[op.ServiceLocalID]
		var svcPtr *ManifestV2ServiceBinding
		// Pass a pointer only when the service binding exists so policy fallback can safely nil-check.
		if hasSvc {
			svcPtr = &svc
		}
		bindKey := operationCacheBindingKey(op.ServiceID, op.EndpointID)
		// Capture per-service and per-operation execution policies independently of read cache eligibility.
		if execPol := parseManifestOperationExecutionPolicy(svcPtr, op); execPol != nil {
			execPoliciesByPin[bindKey] = execPol
		}
		policy := parseManifestOperationCachePolicy(svcPtr, op)
		// Skip read-cache indexing for operations without an effective cache policy (such as writes or uncached reads).
		if policy == nil {
			continue
		}
		policiesByPin[bindKey] = policy
		targetKey := operationCacheTargetKey(op.ServiceID, op.Operation)
		for _, clearingOp := range policy.ClearedBy {
			trimmed := strings.TrimSpace(clearingOp)
			// Skip blank entries defensively even though plan validation rejects them.
			if trimmed == "" {
				continue
			}
			revKey := op.ServiceLocalID + "\x00" + trimmed
			reverseInvalidations[revKey] = append(reverseInvalidations[revKey], targetKey)
		}
	}

	// Return a non-nil empty map when the manifest declares neither cache nor execution policies.
	if len(policiesByPin) == 0 && len(execPoliciesByPin) == 0 {
		return map[string]operationCacheMeta{}
	}

	// Second pass: populate per-pin metadata for cached reads, clearing writes, and service/op policy overlays.
	out := make(map[string]operationCacheMeta)
	for i := range manifest.Operations {
		op := &manifest.Operations[i]
		bindKey := operationCacheBindingKey(op.ServiceID, op.EndpointID)
		policy := policiesByPin[bindKey]
		execPol := execPoliciesByPin[bindKey]
		revKey := op.ServiceLocalID + "\x00" + op.Operation
		// Deduplicate and sort invalidation targets so lock ordering stays deterministic at runtime.
		invalidates := canonicaljson.NormalizeSortedUniqueStrings(reverseInvalidations[revKey])
		// Omit operations that carry no cache policy, invalidations, or runtime execution policy overlay.
		if policy == nil && execPol == nil && len(invalidates) == 0 {
			continue
		}
		opKey := ""
		// Populate the generation tracking key whenever read caching or write invalidation applies.
		if policy != nil || len(invalidates) > 0 {
			opKey = operationCacheTargetKey(op.ServiceID, op.Operation)
		}
		metaEntry := operationCacheMeta{
			Policy:       policy,
			ExecPolicy:   execPol,
			Invalidates:  invalidates,
			OperationKey: opKey,
		}
		out[bindKey] = metaEntry
		// Record a name-keyed alias as well so connect/webhook lifecycle hooks resolve pins even if endpointId was omitted.
		if strings.TrimSpace(op.Operation) != "" {
			out[operationCacheNameFallbackKey(op.ServiceID, op.ServiceVersionID, op.Operation)] = metaEntry
		}
	}
	return out
}

// parseManifestOperationCachePolicy resolves the effective cache policy for one pinned operation,
// preferring an operation-level override over the service-level compiledPolicy.
func parseManifestOperationCachePolicy(svc *ManifestV2ServiceBinding, op *ManifestV2OperationPin) *sandbox.OperationCachePolicy {
	if op == nil {
		return nil
	}
	var rawCache any
	var hasCache bool
	// Operation-level policy overrides service-level defaults when declared.
	if op.Policy != nil {
		rawCache, hasCache = op.Policy["cache"]
	}
	if !hasCache && svc != nil && svc.CompiledPolicy != nil {
		rawCache, hasCache = svc.CompiledPolicy["cache"]
	}
	if !hasCache || rawCache == nil {
		return nil
	}
	// Only eligible safe reads carry a read cache policy (write ops remain invalidation triggers only).
	if !manifestOpIsCacheableRead(op) {
		return nil
	}
	cfg, ok := rawCache.(map[string]any)
	if !ok || cfg == nil {
		return nil
	}
	ttlMs, err := parseBoundedCacheDurationMs(cfg["ttlMs"], "cache ttlMs")
	if err != nil {
		return nil
	}
	// Parse optional stale-while-revalidate grace period; invalid values default to zero (no stale serving).
	var staleDuration time.Duration
	if rawStale, hasStale := cfg["staleMs"]; hasStale && rawStale != nil {
		if staleMs, staleErr := parseBoundedCacheDurationMs(rawStale, "cache staleMs"); staleErr == nil {
			staleDuration = time.Duration(staleMs) * time.Millisecond
		}
	}
	scope := "tenant"
	// Default scope to tenant unless the manifest specifies a supported isolation level.
	if rawScope, hasScope := cfg["scope"]; hasScope {
		if s, ok := rawScope.(string); ok && (s == "global" || s == "user" || s == "tenant") {
			scope = s
		}
	}
	var keySubset []string
	// Restrict cache key inputs only when a valid string list is declared.
	if rawKey, hasKey := cfg["key"]; hasKey && rawKey != nil {
		if parsed, keyErr := extractCacheStringList(rawKey, "cache key", "must be an array of strings"); keyErr == nil {
			keySubset = parsed
		}
	}
	var clearedBy []string
	// Capture reverse invalidation triggers only from valid operation-name lists.
	if rawCleared, hasCleared := cfg["clearedBy"]; hasCleared && rawCleared != nil {
		if parsed, clearErr := extractCacheStringList(rawCleared, "cache clearedBy", "must be an array of operation names"); clearErr == nil {
			clearedBy = parsed
		}
	}
	contractDigest := strings.TrimSpace(op.ContractDigest)
	// Fall back to the pinned service contract digest when the operation pin omits one.
	if contractDigest == "" && svc != nil {
		contractDigest = strings.TrimSpace(svc.ContractDigest)
	}
	return &sandbox.OperationCachePolicy{
		TTL:            time.Duration(ttlMs) * time.Millisecond,
		Stale:          staleDuration,
		Scope:          scope,
		Key:            keySubset,
		ClearedBy:      clearedBy,
		ContractDigest: contractDigest,
	}
}

// manifestOpIsCacheableRead mirrors plan-time eligibility for safe HTTP GET/HEAD and GraphQL query operations.
func manifestOpIsCacheableRead(op *ManifestV2OperationPin) bool {
	// Missing operation metadata cannot prove read safety.
	if op == nil {
		return false
	}
	protocol := strings.ToLower(strings.TrimSpace(op.Protocol))
	// GraphQL queries travel over HTTP POST so eligibility inspects operationKind rather than HTTP method.
	if protocol == "graphql" {
		kind, _ := op.ProtocolMeta["operationKind"].(string)
		// Accept the alternate "kind" key emitted by older manifest projections.
		if kind == "" {
			kind, _ = op.ProtocolMeta["kind"].(string)
		}
		return strings.EqualFold(strings.TrimSpace(kind), "query")
	}
	method, _ := op.ProtocolMeta["method"].(string)
	method = strings.ToUpper(strings.TrimSpace(method))
	return method == "GET" || method == "HEAD"
}

// attachOperationCacheMeta attaches verified cache policy, invalidation targets, operation key,
// force-refresh intent, encryption key, and execution policy overlay onto ctx for one pinned physical call.
func attachOperationCacheMeta(
	ctx context.Context,
	meta map[string]operationCacheMeta,
	binding sandbox.ExactOperationBinding,
	forceRefresh bool,
	masterKey []byte,
) context.Context {
	return attachOperationExecutionMeta(ctx, uuid.Nil, meta, binding, forceRefresh, masterKey)
}

// attachOperationExecutionMeta attaches both operation-cache metadata and app-scoped Manifest v2
// service/operation execution policies onto ctx for one pinned physical call.
func attachOperationExecutionMeta(
	ctx context.Context,
	appID uuid.UUID,
	meta map[string]operationCacheMeta,
	binding sandbox.ExactOperationBinding,
	forceRefresh bool,
	masterKey []byte,
) context.Context {
	if len(meta) == 0 {
		// Avoid context lookups and allocations when this manifest declares no cache or execution policies.
		return ctx
	}
	entry, ok := meta[operationCacheBindingKey(binding.ServiceID.String(), binding.EndpointID.String())]
	// Leave contexts untouched for operations that carry no cache or runtime execution policy metadata.
	if !ok {
		return ctx
	}
	return applyOperationCacheMetaEntry(ctx, appID, entry, forceRefresh, masterKey)
}

// attachManifestPinExecutionMeta attaches Manifest v2 cache and service/operation execution policies
// for a lifecycle hook ManifestV2OperationPin, matching either exact endpointId or (service, version, operation).
func attachManifestPinExecutionMeta(
	ctx context.Context,
	appID uuid.UUID,
	meta map[string]operationCacheMeta,
	pin ManifestV2OperationPin,
	masterKey []byte,
) context.Context {
	// Fast-return unchanged context when the manifest carries zero policy entries.
	if len(meta) == 0 {
		return ctx
	}
	entry, ok := meta[operationCacheBindingKey(pin.ServiceID, pin.EndpointID)]
	// Fall back to (serviceID, serviceVersionID, operationName) when endpointId was omitted on a synthetic pin.
	if !ok && strings.TrimSpace(pin.Operation) != "" {
		entry, ok = meta[operationCacheNameFallbackKey(pin.ServiceID, pin.ServiceVersionID, pin.Operation)]
	}
	// Leave contexts untouched when no policy entry exists for this approved hook operation.
	if !ok {
		return ctx
	}
	return applyOperationCacheMetaEntry(ctx, appID, entry, false, masterKey)
}

// applyOperationCacheMetaEntry attaches every populated cache and execution policy attribute from entry onto ctx.
func applyOperationCacheMetaEntry(
	ctx context.Context,
	appID uuid.UUID,
	entry operationCacheMeta,
	forceRefresh bool,
	masterKey []byte,
) context.Context {
	// Attach read cache policy only when this operation is an eligible cached read.
	if entry.Policy != nil {
		ctx = sandbox.ContextWithOperationCachePolicy(ctx, entry.Policy)
	}
	// Attach reverse clearedBy invalidation targets only for write operations that clear reads.
	if len(entry.Invalidates) > 0 {
		ctx = sandbox.ContextWithOperationCacheInvalidations(ctx, entry.Invalidates)
	}
	// Attach generation key only when read caching or write invalidation applies.
	if entry.OperationKey != "" {
		ctx = sandbox.ContextWithOperationCacheKey(ctx, entry.OperationKey)
	}
	// Propagate explicit live-refresh bypass only when requested.
	if forceRefresh {
		ctx = sandbox.ContextWithForceCacheRefresh(ctx, true)
	}
	// Attach master key bytes only when available for encrypted cache storage.
	if len(masterKey) > 0 {
		ctx = sandbox.ContextWithOperationCacheMasterKey(ctx, masterKey)
	}
	// Scope the compiled Manifest v2 service/operation execution policy strictly to appID.
	if entry.ExecPolicy != nil {
		polCopy := *entry.ExecPolicy
		polCopy.AppID = appID
		ctx = sandbox.ContextWithManifestOperationExecutionPolicy(ctx, &polCopy)
	}
	return ctx
}

// resolvedEntryCacheMeta safely extracts precomputed cache and execution policy metadata from a resolved entry.
func resolvedEntryCacheMeta(entry *resolvedUnifiedAppEntry) map[string]operationCacheMeta {
	// Guard nil entry pointers safely.
	if entry == nil {
		return nil
	}
	return entry.CacheMeta
}

// ensureManifestOperationMeta returns existing whenever non-nil (including empty maps on policy-free
// manifests), parsing bundle.Manifest only when callers constructed a struct literal with nil CacheMeta.
func ensureManifestOperationMeta(existing map[string]operationCacheMeta, bundle *store.UnifiedAppBundle) map[string]operationCacheMeta {
	// Reuse precomputed metadata (even when empty) whenever entry resolution already indexed the manifest.
	if existing != nil || bundle == nil || len(bundle.Manifest) == 0 {
		return existing
	}
	manifest, err := ParseUnifiedAppManifestV2(bundle.Manifest)
	// Leave metadata nil on malformed raw bytes; bundle verification guards admission separately.
	if err != nil {
		return existing
	}
	return buildManifestOperationCacheMeta(manifest)
}

// manifestServiceBucketRefForBinding returns any per-service BucketRef pinned to binding so step
// checkpoint fingerprints isolate distinct per-service credential containers.
func manifestServiceBucketRefForBinding(meta map[string]operationCacheMeta, binding sandbox.ExactOperationBinding) string {
	// Return empty string when no policy metadata exists for this manifest.
	if len(meta) == 0 {
		return ""
	}
	entry, ok := meta[operationCacheBindingKey(binding.ServiceID.String(), binding.EndpointID.String())]
	// Only operations with a non-empty per-service BucketRef alter default bucket routing.
	if !ok || entry.ExecPolicy == nil {
		return ""
	}
	return strings.TrimSpace(entry.ExecPolicy.BucketRef)
}

// parseManifestOperationExecutionPolicy merges service-level DefaultHeaders, DynamicHeaders,
// AuthPolicy, BucketRef, and CompiledPolicy with per-operation Policy overrides for one pinned operation.
func parseManifestOperationExecutionPolicy(
	svc *ManifestV2ServiceBinding,
	op *ManifestV2OperationPin,
) *sandbox.ManifestOperationExecutionPolicy {
	// Without an operation pin there is no concrete target to attach policy metadata to.
	if op == nil {
		return nil
	}
	var out sandbox.ManifestOperationExecutionPolicy
	out.ServiceLocalID = op.ServiceLocalID

	if svc != nil {
		// Copy authored static service default headers onto a fresh map.
		if len(svc.DefaultHeaders) > 0 {
			out.DefaultHeaders = models.MergeDefaultHeaders(nil, svc.DefaultHeaders)
		}
		// Copy templated dynamic headers onto a fresh map for Go-side bucket/resource interpolation.
		if len(svc.DynamicHeaders) > 0 {
			out.DynamicHeaders = make(map[string]string, len(svc.DynamicHeaders))
			for k, v := range svc.DynamicHeaders {
				out.DynamicHeaders[k] = v
			}
		}
		cands, invalidReason := extractManifestAuthPolicy(svc.AuthPolicy)
		out.AuthPolicyCandidates = cands
		out.AuthPolicyInvalid = invalidReason
		// Populate single-scheme convenience fields when AuthPolicy pins one candidate.
		if len(cands) == 1 {
			out.AuthType = cands[0].AuthType
			out.AuthScheme = cands[0].AuthScheme
			out.AuthName = cands[0].AuthName
		}
		out.BucketRef = strings.TrimSpace(svc.BucketRef)
		applyManifestPolicyMap(&out, svc.CompiledPolicy)
	}

	// Per-operation Policy (such as `.use(retry(...), timeout(...))`) overrides service-level CompiledPolicy.
	if len(op.Policy) > 0 {
		// Support optional per-operation static defaultHeaders overrides if present on op.Policy.
		if opHeaders := extractManifestStringMap(op.Policy["defaultHeaders"]); len(opHeaders) > 0 {
			out.DefaultHeaders = models.MergeDefaultHeaders(out.DefaultHeaders, opHeaders)
		}
		applyManifestPolicyMap(&out, op.Policy)
	}

	// Return nil when no runtime execution overlay dimension or validation failure was declared so plain calls pay zero overhead.
	if len(out.DefaultHeaders) == 0 &&
		len(out.DynamicHeaders) == 0 &&
		len(out.AuthPolicyCandidates) == 0 &&
		out.AuthPolicyInvalid == "" &&
		out.AuthType == "" &&
		out.AuthName == "" &&
		out.BucketRef == "" &&
		out.TimeoutMs == nil &&
		!out.HasRetryOverride &&
		out.RetryAttempts == nil &&
		out.RetryConfig == nil {
		return nil
	}
	return &out
}

// applyManifestPolicyMap extracts timeout and retry overrides from a Manifest v2 compiledPolicy or op.policy object.
func applyManifestPolicyMap(dst *sandbox.ManifestOperationExecutionPolicy, raw map[string]any) {
	// Skip absent policy maps without clearing lower-layer service defaults.
	if dst == nil || len(raw) == 0 {
		return
	}
	// Apply timeoutMs or timeout.{durationMs,timeoutMs} when declared in this layer.
	if timeoutMs, ok := extractManifestPolicyTimeoutMs(raw); ok {
		dst.TimeoutMs = &timeoutMs
	}
	// Prefer explicit `retry` ({ attempts: n } or numeric n) over `retryConfig` within the same map
	// because Pass 2 analysis seeds op.policy from svc.compiledPolicy before writing op.policy.retry.
	if attempts, hasRetry := extractManifestPolicyRetryAttempts(raw); hasRetry {
		dst.HasRetryOverride = true
		dst.RetryAttempts = &attempts
		dst.RetryConfig = nil
		return
	}
	// Fall back to explicit retrypolicy v3 `retryConfig` when no shorthand `retry` override was declared in this layer.
	if retryCfg, hasCfg := extractManifestPolicyRetryConfig(raw); hasCfg {
		dst.HasRetryOverride = true
		dst.RetryAttempts = nil
		dst.RetryConfig = retryCfg
	}
}

// extractManifestPolicyTimeoutMs parses `timeoutMs: <number>` or `timeout: { durationMs: <number> }` / `<number>`.
func extractManifestPolicyTimeoutMs(raw map[string]any) (int, bool) {
	// Check canonical compiled `timeoutMs` first.
	if v, has := raw["timeoutMs"]; has && v != nil {
		if ms, ok := parseManifestInt(v); ok {
			return ms, true
		}
	}
	// Support nested `timeout: { durationMs }` / `timeout: { timeoutMs }` or numeric `timeout`.
	if v, has := raw["timeout"]; has && v != nil {
		if ms, ok := parseManifestInt(v); ok {
			return ms, true
		}
		if obj, ok := v.(map[string]any); ok {
			if dur, hasDur := obj["durationMs"]; hasDur && dur != nil {
				if ms, ok := parseManifestInt(dur); ok {
					return ms, true
				}
			}
			if dur, hasDur := obj["timeoutMs"]; hasDur && dur != nil {
				if ms, ok := parseManifestInt(dur); ok {
					return ms, true
				}
			}
		}
	}
	return 0, false
}

// extractManifestPolicyRetryAttempts parses `retry: { attempts: <int> }` or `retry: <int>`.
func extractManifestPolicyRetryAttempts(raw map[string]any) (int, bool) {
	v, has := raw["retry"]
	// Leave lower-layer retry settings intact when `retry` is omitted.
	if !has || v == nil {
		return 0, false
	}
	if n, ok := parseManifestInt(v); ok {
		return n, true
	}
	if obj, ok := v.(map[string]any); ok {
		if att, hasAtt := obj["attempts"]; hasAtt && att != nil {
			if n, ok := parseManifestInt(att); ok {
				return n, true
			}
		}
	}
	return 0, false
}

// extractManifestPolicyRetryConfig decodes an explicit `retryConfig` object through retrypolicy.Config.
func extractManifestPolicyRetryConfig(raw map[string]any) (*retrypolicy.Config, bool) {
	v, has := raw["retryConfig"]
	// Absence means this policy layer declared no explicit retrypolicy v3 structure.
	if !has || v == nil {
		return nil, false
	}
	// Copy pointer-typed configs defensively so callers cannot mutate shared manifest maps.
	if typed, ok := v.(*retrypolicy.Config); ok && typed != nil {
		copied := *typed
		return &copied, true
	}
	// Accept value-typed configs constructed directly by in-process fixtures.
	if typed, ok := v.(retrypolicy.Config); ok {
		copied := typed
		return &copied, true
	}
	encoded, err := json.Marshal(v)
	// Ignore unmarshalable values rather than panicking during manifest indexing.
	if err != nil {
		return nil, false
	}
	var cfg retrypolicy.Config
	// retrypolicy.Config.UnmarshalJSON runs strictjson + retrypolicy.Validate automatically.
	if err := json.Unmarshal(encoded, &cfg); err != nil {
		return nil, false
	}
	return &cfg, true
}

// extractManifestAuthPolicy parses a Manifest v2 service AuthPolicy into ordered allowed scheme
// candidates or returns a non-empty validation error reason so malformed/unrecognized shapes fail closed.
func extractManifestAuthPolicy(authPolicy map[string]any) ([]sandbox.ManifestAuthPolicyCandidate, string) {
	// Omitted authPolicy leaves service/operation auth routing on standard contract defaults.
	if len(authPolicy) == 0 {
		return nil, ""
	}

	// 1. Canonical mode shorthand (`{ mode: "none" | "oauth" | "oauth2" | "bearer" | "basic" | "apiKey" | "api_key" | "oidc" | "openIdConnect" | "mtls" | "mutualTLS" }`).
	// Checked before other shapes so invalid or conflicting mode declarations cannot be shadowed.
	if rawModeVal, hasMode := authPolicy["mode"]; hasMode {
		rawMode, isStr := rawModeVal.(string)
		mode := strings.TrimSpace(rawMode)
		// Non-string or blank mode values fail closed rather than silently loosening auth routing.
		if !isStr || mode == "" {
			return nil, "service authPolicy mode must be a non-empty string"
		}
		// Explicit `mode: "none"` leaves auth unconstrained only when it is the sole field in authPolicy.
		if strings.EqualFold(mode, "none") {
			// Reject any extra key alongside `mode: "none"` (unknown keys, snake_case variants, or explicit nil) fail-closed.
			if len(authPolicy) > 1 {
				return nil, `service authPolicy mode "none" cannot be combined with other fields`
			}
			return nil, ""
		}
		// Validate against the shared Engine auth family allowlist so unknown modes and bare "http" fail closed.
		if !isValidManifestAuthFamily(mode, "") {
			return nil, fmt.Sprintf("unsupported service authPolicy mode %q", mode)
		}
		var authName, location, keyName string
		// Enforce a closed key allowlist alongside `mode`, rejecting unknown keys, non-string/blank/nil values, and conflicting aliases.
		for k, v := range authPolicy {
			// Skip the already-validated primary mode key.
			if k == "mode" {
				continue
			}
			// Determine which optional selector group this key belongs to, failing closed on any unrecognized key (even if nil).
			switch k {
			case "name", "authName", "ref":
				rawVal, ok := v.(string)
				trimmed := strings.TrimSpace(rawVal)
				// Reject nil, non-string, or blank optional auth name values fail-closed.
				if !ok || trimmed == "" {
					return nil, fmt.Sprintf("service authPolicy %q must be a non-empty string", k)
				}
				// Reject contradictory values when multiple auth name aliases are present.
				if authName != "" && authName != trimmed {
					return nil, "service authPolicy contains conflicting auth name fields"
				}
				authName = trimmed
			case "location", "in":
				rawVal, ok := v.(string)
				trimmed := strings.TrimSpace(rawVal)
				// Reject nil, non-string, or blank optional location values fail-closed.
				if !ok || trimmed == "" {
					return nil, fmt.Sprintf("service authPolicy %q must be a non-empty string", k)
				}
				// Reject contradictory values when multiple location aliases are present.
				if location != "" && location != trimmed {
					return nil, "service authPolicy contains conflicting location fields"
				}
				location = trimmed
			case "key_name", "keyName", "paramName":
				rawVal, ok := v.(string)
				trimmed := strings.TrimSpace(rawVal)
				// Reject nil, non-string, or blank optional key name values fail-closed.
				if !ok || trimmed == "" {
					return nil, fmt.Sprintf("service authPolicy %q must be a non-empty string", k)
				}
				// Reject contradictory values when multiple key name aliases are present.
				if keyName != "" && keyName != trimmed {
					return nil, "service authPolicy contains conflicting key name fields"
				}
				keyName = trimmed
			default:
				return nil, fmt.Sprintf("unsupported service authPolicy field %q alongside mode", k)
			}
		}
		return []sandbox.ManifestAuthPolicyCandidate{{
			AuthType: authrouting.CanonicalType(mode, ""),
			AuthName: authName,
			Location: location,
			KeyName:  keyName,
		}}, ""
	}

	// 2. Lowered TypeScript `LoweredAuthPolicy` shape (`{ authConfigs: [...], securityRequirements?: [...] }`).
	if rawConfigs, hasConfigs := authPolicy["authConfigs"]; hasConfigs {
		configs, ok := extractStrictManifestObjectSlice(rawConfigs)
		// Reject empty or non-object authConfigs arrays fail-closed.
		if !ok || len(configs) == 0 {
			return nil, "service authPolicy authConfigs must be a non-empty array of scheme objects"
		}
		allCands := make([]sandbox.ManifestAuthPolicyCandidate, 0, len(configs))
		byName := make(map[string]sandbox.ManifestAuthPolicyCandidate, len(configs))
		for _, cfg := range configs {
			rawType := firstManifestString(cfg, "type")
			rawScheme := firstManifestString(cfg, "scheme")
			rawName := firstManifestString(cfg, "name")
			rawLoc := firstManifestString(cfg, "location", "in")
			rawKey := firstManifestString(cfg, "key_name", "keyName", "paramName")
			// Reject empty types, unschemed "http", and unrecognized auth types fail-closed.
			if rawType == "" || !isValidManifestAuthFamily(rawType, rawScheme) {
				return nil, fmt.Sprintf("unsupported or incomplete service authPolicy scheme (type=%q, scheme=%q)", rawType, rawScheme)
			}
			cand := sandbox.ManifestAuthPolicyCandidate{
				AuthType:        rawType,
				AuthScheme:      rawScheme,
				AuthName:        rawName,
				Location:        rawLoc,
				KeyName:         rawKey,
				NameIsSynthetic: isCompilerSyntheticAuthSchemeName(rawName),
			}
			allCands = append(allCands, cand)
			// Index named schemes so optional securityRequirements tuples can validate and select them.
			if rawName != "" {
				byName[rawName] = cand
			}
		}

		rawReqs, hasReqs := authPolicy["securityRequirements"]
		// Without explicit securityRequirements, all lowered authConfigs form an OR allowlist.
		if !hasReqs || rawReqs == nil {
			return allCands, ""
		}
		reqs, reqOK := extractStrictManifestObjectSlice(rawReqs)
		// Reject malformed or empty securityRequirements matrices fail-closed.
		if !reqOK || len(reqs) == 0 {
			return nil, "service authPolicy securityRequirements must be a non-empty array of requirement objects"
		}
		selected := make([]sandbox.ManifestAuthPolicyCandidate, 0, len(allCands))
		seen := make(map[string]struct{}, len(allCands))
		for _, reqObj := range reqs {
			schemes, sOK := extractStrictManifestObjectSlice(reqObj["schemes"])
			// Every OR-branch in an AuthPolicy security matrix must reference at least one declared scheme.
			if !sOK || len(schemes) == 0 {
				return nil, "service authPolicy securityRequirements entry must declare at least one scheme"
			}
			for _, sEntry := range schemes {
				schemeName := firstManifestString(sEntry, "scheme")
				cand, exists := byName[schemeName]
				// Fail closed on dangling securityRequirement scheme references.
				if schemeName == "" || !exists {
					return nil, fmt.Sprintf("service authPolicy securityRequirements references unknown scheme %q", schemeName)
				}
				// Preserve first-seen ordering across OR alternatives without duplicates.
				if _, dup := seen[schemeName]; !dup {
					seen[schemeName] = struct{}{}
					selected = append(selected, cand)
				}
			}
		}
		return selected, ""
	}

	// 3. Direct selector shape (`type`/`authType`, optional `scheme`, `name`/`authName`/`ref`).
	rawType := firstManifestString(authPolicy, "type", "authType")
	rawScheme := firstManifestString(authPolicy, "scheme")
	rawName := firstManifestString(authPolicy, "name", "authName", "ref")
	rawLoc := firstManifestString(authPolicy, "location", "in")
	rawKey := firstManifestString(authPolicy, "key_name", "keyName", "paramName")
	// Validate direct selector fields whenever either type or name is present.
	if rawType != "" || rawName != "" {
		// Reject unschemed "http" or unrecognized auth types fail-closed rather than degrading to a no-op.
		if rawType != "" && !isValidManifestAuthFamily(rawType, rawScheme) {
			return nil, fmt.Sprintf("unsupported or incomplete service authPolicy (type=%q, scheme=%q)", rawType, rawScheme)
		}
		return []sandbox.ManifestAuthPolicyCandidate{{
			AuthType:   rawType,
			AuthScheme: rawScheme,
			AuthName:   rawName,
			Location:   rawLoc,
			KeyName:    rawKey,
		}}, ""
	}

	// 4. Any other non-empty authPolicy object is unrecognized and must fail closed.
	return nil, "service authPolicy has unrecognized shape"
}

// isValidManifestAuthFamily validates rawType (+ rawScheme) against recognized Engine auth families,
// rejecting unschemed or unknown HTTP schemes.
func isValidManifestAuthFamily(rawType, rawScheme string) bool {
	trimmedType := strings.TrimSpace(rawType)
	trimmedScheme := strings.ToLower(strings.TrimSpace(rawScheme))
	// OpenAPI "http" requires an explicit known HTTP auth scheme ("bearer", "basic", or "digest").
	if strings.EqualFold(trimmedType, "http") {
		return trimmedScheme == "bearer" || trimmedScheme == "basic" || trimmedScheme == "digest"
	}
	// Accept only canonical Engine auth families supported by runtime auth routing.
	switch authrouting.CanonicalType(trimmedType, trimmedScheme) {
	case "oauth", "oidc", "bearer", "basic", "digest", "api_key", "mtls", "oauth1":
		return true
	default:
		return false
	}
}

// isCompilerSyntheticAuthSchemeName recognizes default scheme names synthesized by TypeScript
// `lowerAuthPolicy` (`<kind>_<nonNegativeIndex>` such as `oauth2_0` or shorthand kind keys such as `bearer`).
func isCompilerSyntheticAuthSchemeName(name string) bool {
	trimmed := strings.TrimSpace(name)
	// Blank names are never synthetic identifiers.
	if trimmed == "" {
		return false
	}
	// Recognize keyed shorthand names emitted by `expandKeyedAuthEntry` (e.g. `{ bearer: true }`, `{ oauth2: {...} }`).
	switch trimmed {
	case "bearer", "basic", "apiKey", "oauth2", "oidc", "mtls":
		return true
	}
	idx := strings.LastIndexByte(trimmed, '_')
	// Check `<kind>_<nonNegativeInt>` emitted by `defaultSchemeName(raw, index)`.
	if idx <= 0 || idx == len(trimmed)-1 {
		return false
	}
	prefix := trimmed[:idx]
	suffix := trimmed[idx+1:]
	n, err := strconv.Atoi(suffix)
	// Require a clean non-negative integer suffix.
	if err != nil || n < 0 || strconv.Itoa(n) != suffix {
		return false
	}
	// Match only known compiler-synthesized prefixes so real authored names like "custom_0" stay concrete.
	switch prefix {
	case "bearer", "basic", "apiKey", "oauth2", "oidc", "mtls", "http", "openIdConnect", "mutualTLS":
		return true
	default:
		return false
	}
}

// extractStrictManifestObjectSlice converts `[]map[string]any` or `[]any` to `[]map[string]any`,
// returning false if raw is not a slice or any element is not a map object.
func extractStrictManifestObjectSlice(raw any) ([]map[string]any, bool) {
	// Direct Go slice-of-maps passes through when every element is non-nil.
	if typed, ok := raw.([]map[string]any); ok {
		for _, item := range typed {
			if item == nil {
				return nil, false
			}
		}
		return typed, true
	}
	items, ok := raw.([]any)
	// Reject non-array values fail-closed.
	if !ok {
		return nil, false
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		obj, isObj := item.(map[string]any)
		// Reject non-object elements inside the slice fail-closed.
		if !isObj || obj == nil {
			return nil, false
		}
		out = append(out, obj)
	}
	return out, true
}

// firstManifestString returns the first non-empty trimmed string value among keys in m.
func firstManifestString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		// Return the first non-blank string value matching any candidate key alias.
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// extractManifestStringMap normalizes `map[string]string` or `map[string]any` into a fresh `map[string]string`.
func extractManifestStringMap(raw any) map[string]string {
	// Clone typed string maps defensively so per-call header merges never alias cached manifest data.
	if typed, ok := raw.(map[string]string); ok && len(typed) > 0 {
		out := make(map[string]string, len(typed))
		for k, v := range typed {
			out[k] = v
		}
		return out
	}
	obj, ok := raw.(map[string]any)
	// Non-object values cannot supply string headers.
	if !ok || len(obj) == 0 {
		return nil
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		// Copy only string-valued entries; non-string map values are ignored at indexing time.
		if s, isStr := v.(string); isStr {
			out[k] = s
		}
	}
	return out
}

// parseManifestInt converts JSON numeric representations (int, int64, float64, json.Number) to an exact int.
func parseManifestInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		// Reject NaN, Inf, fractional numbers, and values overflowing 32-bit safe int bounds.
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v > float64(math.MaxInt32) || v < float64(math.MinInt32) {
			return 0, false
		}
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		// Reject non-integer JSON numbers and values overflowing signed 32-bit bounds.
		if err != nil || n > math.MaxInt32 || n < math.MinInt32 {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}
