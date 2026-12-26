package api

import (
	"context"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
)

// operationCacheMeta holds the precomputed read cache policy, canonical operation key,
// and reverse clearedBy invalidation targets for one pinned Manifest v2 operation.
type operationCacheMeta struct {
	Policy       *sandbox.OperationCachePolicy
	Invalidates  []string
	OperationKey string
}

// operationCacheBindingKey uniquely identifies one pinned endpoint within a Manifest v2.
func operationCacheBindingKey(serviceID, endpointID string) string {
	return serviceID + "\x00" + endpointID
}

// operationCacheTargetKey matches sandbox's canonical UTF-8-safe (service_id:operation_name) generation key.
func operationCacheTargetKey(serviceID, opName string) string {
	return serviceID + ":" + opName
}

// buildManifestOperationCacheMeta extracts effective cache policies and reverse clearedBy
// invalidation maps from a verified Manifest v2. clearedBy is strictly invalidation-only
// and never grants execution authority to target operations.
func buildManifestOperationCacheMeta(manifest *UnifiedAppManifestV2) map[string]operationCacheMeta {
	if manifest == nil || len(manifest.Operations) == 0 {
		// Nothing to index when the manifest is absent or declares no pinned operations.
		return nil
	}
	servicesByLocalID := make(map[string]ManifestV2ServiceBinding, len(manifest.Services))
	for _, svc := range manifest.Services {
		servicesByLocalID[svc.LocalID] = svc
	}

	// First pass: resolve effective read cache policies and build reverse clearedBy index
	// keyed by (serviceLocalID, clearingOpName) -> target read operation keys.
	policiesByPin := make(map[string]*sandbox.OperationCachePolicy, len(manifest.Operations))
	reverseInvalidations := make(map[string][]string)
	for i := range manifest.Operations {
		op := &manifest.Operations[i]
		svc, hasSvc := servicesByLocalID[op.ServiceLocalID]
		var svcPtr *ManifestV2ServiceBinding
		// Pass a pointer only when the service binding exists so policy fallback can safely nil-check.
		if hasSvc {
			svcPtr = &svc
		}
		policy := parseManifestOperationCachePolicy(svcPtr, op)
		// Skip operations without an effective cache policy (such as writes or uncached reads).
		if policy == nil {
			continue
		}
		bindKey := operationCacheBindingKey(op.ServiceID, op.EndpointID)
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

	// Skip allocating the metadata map when the manifest declares no cache policy at all.
	if len(policiesByPin) == 0 {
		return nil
	}

	// Second pass: populate per-pin metadata for cached reads and clearing writes.
	out := make(map[string]operationCacheMeta)
	for i := range manifest.Operations {
		op := &manifest.Operations[i]
		bindKey := operationCacheBindingKey(op.ServiceID, op.EndpointID)
		policy := policiesByPin[bindKey]
		revKey := op.ServiceLocalID + "\x00" + op.Operation
		// Deduplicate and sort invalidation targets so lock ordering stays deterministic at runtime.
		invalidates := canonicaljson.NormalizeSortedUniqueStrings(reverseInvalidations[revKey])
		// Omit operations that neither cache reads nor invalidate any cached read.
		if policy == nil && len(invalidates) == 0 {
			continue
		}
		out[bindKey] = operationCacheMeta{
			Policy:       policy,
			Invalidates:  invalidates,
			OperationKey: operationCacheTargetKey(op.ServiceID, op.Operation),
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
// force-refresh intent, and encryption key onto ctx for one pinned physical call.
func attachOperationCacheMeta(
	ctx context.Context,
	meta map[string]operationCacheMeta,
	binding sandbox.ExactOperationBinding,
	forceRefresh bool,
	masterKey []byte,
) context.Context {
	if len(meta) == 0 {
		// Avoid context lookups and allocations when this manifest uses no operation cache.
		return ctx
	}
	entry, ok := meta[operationCacheBindingKey(binding.ServiceID.String(), binding.EndpointID.String())]
	// Leave contexts untouched for operations that neither cache reads nor trigger invalidations.
	if !ok {
		return ctx
	}
	// Attach each cache attribute only when populated to keep contexts minimal.
	if entry.Policy != nil {
		ctx = sandbox.ContextWithOperationCachePolicy(ctx, entry.Policy)
	}
	if len(entry.Invalidates) > 0 {
		ctx = sandbox.ContextWithOperationCacheInvalidations(ctx, entry.Invalidates)
	}
	if entry.OperationKey != "" {
		ctx = sandbox.ContextWithOperationCacheKey(ctx, entry.OperationKey)
	}
	if forceRefresh {
		ctx = sandbox.ContextWithForceCacheRefresh(ctx, true)
	}
	if len(masterKey) > 0 {
		ctx = sandbox.ContextWithOperationCacheMasterKey(ctx, masterKey)
	}
	return ctx
}

// resolvedEntryCacheMeta safely extracts precomputed cache metadata from a resolved entry.
func resolvedEntryCacheMeta(entry *resolvedUnifiedAppEntry) map[string]operationCacheMeta {
	if entry == nil {
		return nil
	}
	return entry.CacheMeta
}
