package sandbox

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	// DefaultOperationCacheMaxEntryBytes caps a single cached response body at 1 MiB (matching canonicaljson/replay limits).
	DefaultOperationCacheMaxEntryBytes = 1 << 20
	// DefaultOperationCacheMaxMemoryBytes caps per-process memory cache usage at 64 MiB.
	DefaultOperationCacheMaxMemoryBytes = 64 << 20
	// DefaultOperationCacheRefreshLeaseTTL bounds single-flight stale-while-revalidate lease duration.
	DefaultOperationCacheRefreshLeaseTTL = 30 * time.Second
)

// OperationCacheInvalidationEvent propagates an authoritative generation bump to peer replicas.
type OperationCacheInvalidationEvent struct {
	ConnectionScopeKey string `json:"connection_scope_key"`
	OperationKey       string `json:"operation_key"`
	NewGeneration      int64  `json:"new_generation"`
}

// OperationCacheConfig configures a bounded per-process operation cache coordinator.
type OperationCacheConfig struct {
	MaxEntryBytes       int
	MaxMemoryBytes      int
	RefreshLeaseTTL     time.Duration
	NowFunc             func() time.Time
	MasterKey           []byte
	Store               store.OperationCacheStore
	PublishInvalidation func(OperationCacheInvalidationEvent)
	OwnerID             string
}

// OperationCachePolicy defines validated cache freshness, scope, key subset, and clearedBy rules
// for one read operation. It never expands authorization or grant requirements.
type OperationCachePolicy struct {
	TTL            time.Duration
	Stale          time.Duration
	Scope          string
	Key            []string
	ClearedBy      []string
	ContractDigest string
}

// OperationCacheRequestContext groups per-call cache policy, reverse invalidation targets, and refresh flags.
type OperationCacheRequestContext struct {
	Policy       *OperationCachePolicy
	Invalidates  []string
	ForceRefresh bool
	OperationKey string
}

// OperationCacheKeyInput supplies all server-verified dimensions hashed into cache and scope keys.
// Raw secrets and tokens are hashed strictly in memory and never stored in keys or cache entries.
type OperationCacheKeyInput struct {
	AccountID       uuid.UUID
	AppFamilyID     uuid.UUID
	AppID           uuid.UUID
	ServiceID       uuid.UUID
	EndpointID      uuid.UUID
	ContractDigest  string
	Policy          *OperationCachePolicy
	Identity        auth.RuntimeIdentity
	CallerPrincipal string
	AuthConfigs     fusedobject.AuthConfigs
	Credentials     map[string]any
	BucketValues    []store.BucketValue
	Environment     string
	Params          map[string]any
	Pagination      *engine.PaginationIntent
}

type operationCacheMemEntry struct {
	keyDigest    string
	connScopeKey string
	opKey        string
	policyDigest string
	generation   int64
	status       int
	mediaType    string
	body         []byte
	byteCount    int
	freshUntil   time.Time
	staleUntil   time.Time
}

type operationCacheFlight struct {
	done        chan struct{}
	status      int
	mediaType   string
	environment string
	body        []byte
	cacheable   bool
	err         error
}

// OperationCache maintains a bounded per-process LRU memory cache, in-process miss coalescing,
// local invalidation blocking on DB failure, and optional NATS invalidation hooks.
// It is intentionally independent of sandbox/cache.go (metadata) and fused_app_requests (dedup).
type OperationCache struct {
	maxEntryBytes   int
	maxMemoryBytes  int
	refreshLeaseTTL time.Duration
	nowFunc         func() time.Time
	ownerID         string

	storeMu   sync.RWMutex
	store     store.OperationCacheStore
	masterKey []byte
	publish   func(OperationCacheInvalidationEvent)

	mu            sync.Mutex
	usedBytes     int
	entries       map[string]*list.Element
	lru           *list.List
	byScopeOp     map[string]map[string]struct{}
	genFloors     map[string]int64
	blockedScopes map[string]struct{}

	flightMu sync.Mutex
	inflight map[string]*operationCacheFlight

	refreshWG sync.WaitGroup
}

var (
	globalOperationCacheMu sync.RWMutex
	globalOperationCache   *OperationCache
)

// NewOperationCache builds an isolated, thread-safe operation cache coordinator with safe defaults.
func NewOperationCache(cfg OperationCacheConfig) *OperationCache {
	maxEntry := cfg.MaxEntryBytes
	// Default max entry size to 1 MiB when unset or non-positive.
	if maxEntry <= 0 {
		maxEntry = DefaultOperationCacheMaxEntryBytes
	}
	maxMem := cfg.MaxMemoryBytes
	// Default total per-process memory budget to 64 MiB when unset or non-positive.
	if maxMem <= 0 {
		maxMem = DefaultOperationCacheMaxMemoryBytes
	}
	leaseTTL := cfg.RefreshLeaseTTL
	// Default stale-refresh lease TTL so hung refreshes self-expire.
	if leaseTTL <= 0 {
		leaseTTL = DefaultOperationCacheRefreshLeaseTTL
	}
	nowFunc := cfg.NowFunc
	// Use wall clock when no fake clock is injected by tests.
	if nowFunc == nil {
		nowFunc = time.Now
	}
	owner := strings.TrimSpace(cfg.OwnerID)
	// Assign a unique replica owner ID when none is supplied so lease ownership stays distinct.
	if owner == "" {
		owner = "engine-" + uuid.NewString()
	}
	var keyCopy []byte
	// Clone masterKey so external buffer mutation cannot corrupt encryption state.
	if len(cfg.MasterKey) > 0 {
		keyCopy = append([]byte(nil), cfg.MasterKey...)
	}
	return &OperationCache{
		maxEntryBytes:   maxEntry,
		maxMemoryBytes:  maxMem,
		refreshLeaseTTL: leaseTTL,
		nowFunc:         nowFunc,
		ownerID:         owner,
		store:           cfg.Store,
		masterKey:       keyCopy,
		publish:         cfg.PublishInvalidation,
		entries:         make(map[string]*list.Element),
		lru:             list.New(),
		byScopeOp:       make(map[string]map[string]struct{}),
		genFloors:       make(map[string]int64),
		blockedScopes:   make(map[string]struct{}),
		inflight:        make(map[string]*operationCacheFlight),
	}
}

// SetOperationCache configures the process-default OperationCache used when ctx carries no override.
func SetOperationCache(oc *OperationCache) {
	globalOperationCacheMu.Lock()
	globalOperationCache = oc
	globalOperationCacheMu.Unlock()
}

// ResetOperationCache clears the process-default OperationCache for test isolation.
func ResetOperationCache() {
	SetOperationCache(nil)
}

// SetStore updates the backing durable OperationCacheStore on an existing coordinator.
func (oc *OperationCache) SetStore(s store.OperationCacheStore) {
	oc.storeMu.Lock()
	oc.store = s
	oc.storeMu.Unlock()
}

// SetMasterKey updates the encryption master key used for durable cache reads and writes.
func (oc *OperationCache) SetMasterKey(masterKey []byte) {
	oc.storeMu.Lock()
	// Clone key bytes to avoid aliasing caller-owned memory.
	if len(masterKey) > 0 {
		oc.masterKey = append([]byte(nil), masterKey...)
	} else {
		oc.masterKey = nil
	}
	oc.storeMu.Unlock()
}

// now returns the current timestamp from the configured clock in UTC.
func (oc *OperationCache) now() time.Time {
	return oc.nowFunc().UTC()
}

// MaxEntryBytes returns the maximum response body size eligible for caching.
func (oc *OperationCache) MaxEntryBytes() int {
	return oc.maxEntryBytes
}

// MemoryBytes returns the total response byte count currently held in the local LRU cache.
func (oc *OperationCache) MemoryBytes() int {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	return oc.usedBytes
}

// MemoryEntries returns the number of entries currently held in the local LRU cache.
func (oc *OperationCache) MemoryEntries() int {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	return len(oc.entries)
}

// WaitPendingRefreshes blocks until all in-flight stale-while-revalidate refreshes complete.
func (oc *OperationCache) WaitPendingRefreshes() {
	oc.refreshWG.Wait()
}

// scopeOpKey joins connection scope and operation key with a separator unreachable in hex digests.
func scopeOpKey(connScopeKey, opKey string) string {
	return connScopeKey + "\x00" + opKey
}

// getMem looks up keyDigest in the bounded LRU cache and promotes hits to most-recently-used.
func (oc *OperationCache) getMem(keyDigest string) (operationCacheMemEntry, bool) {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	elem, ok := oc.entries[keyDigest]
	if !ok {
		return operationCacheMemEntry{}, false
	}
	oc.lru.MoveToFront(elem)
	entry := elem.Value.(operationCacheMemEntry)
	// Return a cloned slice so callers cannot mutate cached bytes in place.
	entry.body = append([]byte(nil), entry.body...)
	return entry, true
}

// setMem inserts or replaces a bounded cache entry, evicting oldest entries when over budget.
func (oc *OperationCache) setMem(entry operationCacheMemEntry) {
	// Derive byteCount from the actual payload before checking entry and total memory bounds.
	entry.byteCount = len(entry.body)
	// Skip empty payloads or entries exceeding either the per-entry or total memory budget.
	if entry.byteCount == 0 || entry.byteCount > oc.maxEntryBytes || entry.byteCount > oc.maxMemoryBytes {
		return
	}
	entry.body = append([]byte(nil), entry.body...)
	soKey := scopeOpKey(entry.connScopeKey, entry.opKey)

	oc.mu.Lock()
	defer oc.mu.Unlock()
	// Refuse to cache an entry older than an already-observed invalidation generation floor.
	if floor := oc.genFloors[soKey]; floor > 0 && entry.generation < floor {
		return
	}
	// Replace an existing entry cleanly before adding the updated size back into usedBytes.
	if existing, exists := oc.entries[entry.keyDigest]; exists {
		oc.removeElementLocked(existing)
	}
	// Evict least-recently-used entries until the new entry fits within MaxMemoryBytes.
	for oc.usedBytes+entry.byteCount > oc.maxMemoryBytes && oc.lru.Len() > 0 {
		oc.removeElementLocked(oc.lru.Back())
	}
	elem := oc.lru.PushFront(entry)
	oc.entries[entry.keyDigest] = elem
	oc.usedBytes += entry.byteCount
	index := oc.byScopeOp[soKey]
	if index == nil {
		index = make(map[string]struct{})
		oc.byScopeOp[soKey] = index
	}
	index[entry.keyDigest] = struct{}{}
}

// removeElementLocked removes one LRU node and updates usedBytes and the secondary scope index.
func (oc *OperationCache) removeElementLocked(elem *list.Element) {
	if elem == nil {
		return
	}
	entry := elem.Value.(operationCacheMemEntry)
	oc.lru.Remove(elem)
	delete(oc.entries, entry.keyDigest)
	oc.usedBytes -= entry.byteCount
	// Guard against negative accounting if invariants were ever violated externally.
	if oc.usedBytes < 0 {
		oc.usedBytes = 0
	}
	soKey := scopeOpKey(entry.connScopeKey, entry.opKey)
	if index := oc.byScopeOp[soKey]; index != nil {
		delete(index, entry.keyDigest)
		if len(index) == 0 {
			delete(oc.byScopeOp, soKey)
		}
	}
}

// ApplyInvalidationEvent evicts matching memory entries and monotonically advances the local
// generation floor for (connScopeKey, opKey). Authoritative DB generation checks still guard
// against missed or delayed notifications.
func (oc *OperationCache) ApplyInvalidationEvent(connScopeKey, opKey string, newGeneration int64) {
	soKey := scopeOpKey(connScopeKey, opKey)
	oc.mu.Lock()
	defer oc.mu.Unlock()
	// Only raise the known generation floor so out-of-order events can never regress it.
	if newGeneration > oc.genFloors[soKey] {
		oc.genFloors[soKey] = newGeneration
	}
	index := oc.byScopeOp[soKey]
	if index == nil {
		return
	}
	toEvict := make([]*list.Element, 0, len(index))
	for keyDigest := range index {
		elem := oc.entries[keyDigest]
		if elem == nil {
			continue
		}
		entry := elem.Value.(operationCacheMemEntry)
		// Evict entries strictly older than the new generation, or all entries when newGeneration <= 0.
		if newGeneration <= 0 || entry.generation < newGeneration {
			toEvict = append(toEvict, elem)
		}
	}
	for _, elem := range toEvict {
		oc.removeElementLocked(elem)
	}
}

// GenerationFloor returns the highest generation observed via invalidation events for (connScopeKey, opKey).
func (oc *OperationCache) GenerationFloor(connScopeKey, opKey string) int64 {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	return oc.genFloors[scopeOpKey(connScopeKey, opKey)]
}

// BlockScope marks (connScopeKey, opKey) locally bypassed after a write invalidation DB failure
// and evicts any resident memory entries for that scope.
func (oc *OperationCache) BlockScope(connScopeKey, opKey string) {
	soKey := scopeOpKey(connScopeKey, opKey)
	oc.mu.Lock()
	oc.blockedScopes[soKey] = struct{}{}
	oc.mu.Unlock()
	// Immediately drop resident entries so this replica serves live provider reads.
	oc.ApplyInvalidationEvent(connScopeKey, opKey, 0)
}

// UnblockScope clears a local invalidation block once an operator or subsequent successful bump reconciles it.
func (oc *OperationCache) UnblockScope(connScopeKey, opKey string) {
	oc.mu.Lock()
	delete(oc.blockedScopes, scopeOpKey(connScopeKey, opKey))
	oc.mu.Unlock()
}

// IsScopeBlocked reports whether (connScopeKey, opKey) must bypass cache reads locally.
func (oc *OperationCache) IsScopeBlocked(connScopeKey, opKey string) bool {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	_, blocked := oc.blockedScopes[scopeOpKey(connScopeKey, opKey)]
	return blocked
}

// resolveStoreAndKey reads context overrides first, then falls back to coordinator configuration.
func (oc *OperationCache) resolveStoreAndKey(ctx context.Context) (store.OperationCacheStore, []byte, func(OperationCacheInvalidationEvent)) {
	oc.storeMu.RLock()
	s, key, pub := oc.store, oc.masterKey, oc.publish
	oc.storeMu.RUnlock()
	// Allow per-request context store/key injection without mutating shared coordinator state.
	if ctxStore := OperationCacheStoreFromContext(ctx); ctxStore != nil {
		s = ctxStore
	}
	if ctxKey := OperationCacheMasterKeyFromContext(ctx); len(ctxKey) > 0 {
		key = ctxKey
	}
	return s, key, pub
}

// Context keys for per-replica coordinator, policy, refresh, invalidation, store, and key injection.
type (
	operationCacheCtxKey           struct{}
	operationCachePolicyCtxKey     struct{}
	operationCacheForceRefreshKey  struct{}
	operationCacheInvalidationsKey struct{}
	operationCacheOpKeyCtxKey      struct{}
	operationCacheMasterKeyCtxKey  struct{}
	operationCacheStoreCtxKey      struct{}
)

// ContextWithOperationCache attaches a specific OperationCache coordinator to ctx for isolated replica execution.
func ContextWithOperationCache(ctx context.Context, oc *OperationCache) context.Context {
	return context.WithValue(ctx, operationCacheCtxKey{}, oc)
}

// OperationCacheFromContext returns the context-scoped OperationCache, or the process-default coordinator.
func OperationCacheFromContext(ctx context.Context) *OperationCache {
	if ctx != nil {
		if oc, ok := ctx.Value(operationCacheCtxKey{}).(*OperationCache); ok && oc != nil {
			return oc
		}
	}
	globalOperationCacheMu.RLock()
	oc := globalOperationCache
	globalOperationCacheMu.RUnlock()
	return oc
}

// ContextWithOperationCachePolicy attaches a read cache policy to ctx.
func ContextWithOperationCachePolicy(ctx context.Context, policy *OperationCachePolicy) context.Context {
	return context.WithValue(ctx, operationCachePolicyCtxKey{}, policy)
}

// OperationCachePolicyFromContext reads the optional read cache policy attached to ctx.
func OperationCachePolicyFromContext(ctx context.Context) *OperationCachePolicy {
	if ctx == nil {
		return nil
	}
	policy, _ := ctx.Value(operationCachePolicyCtxKey{}).(*OperationCachePolicy)
	return policy
}

// ContextWithForceCacheRefresh records whether this request must bypass cached reads and refresh live state.
func ContextWithForceCacheRefresh(ctx context.Context, force bool) context.Context {
	return context.WithValue(ctx, operationCacheForceRefreshKey{}, force)
}

// ForceCacheRefreshFromContext reports whether this request requested a live cache bypass.
func ForceCacheRefreshFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	force, _ := ctx.Value(operationCacheForceRefreshKey{}).(bool)
	return force
}

// ContextWithOperationCacheInvalidations attaches target read operation keys invalidated by this mutating call.
func ContextWithOperationCacheInvalidations(ctx context.Context, opKeys []string) context.Context {
	// Clone slice so callers cannot mutate context metadata concurrently.
	if len(opKeys) == 0 {
		return ctx
	}
	copied := append([]string(nil), opKeys...)
	return context.WithValue(ctx, operationCacheInvalidationsKey{}, copied)
}

// OperationCacheInvalidationsFromContext returns the read operation keys invalidated by this call.
func OperationCacheInvalidationsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	keys, _ := ctx.Value(operationCacheInvalidationsKey{}).([]string)
	return keys
}

// ContextWithOperationCacheKey attaches the canonical operation key used for generation tracking.
func ContextWithOperationCacheKey(ctx context.Context, opKey string) context.Context {
	return context.WithValue(ctx, operationCacheOpKeyCtxKey{}, opKey)
}

// OperationCacheKeyFromContext returns the canonical operation key for generation tracking.
func OperationCacheKeyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	opKey, _ := ctx.Value(operationCacheOpKeyCtxKey{}).(string)
	return opKey
}

// ContextWithOperationCacheMasterKey attaches the Engine encryption master key for cache reads/writes.
func ContextWithOperationCacheMasterKey(ctx context.Context, masterKey []byte) context.Context {
	return context.WithValue(ctx, operationCacheMasterKeyCtxKey{}, append([]byte(nil), masterKey...))
}

// OperationCacheMasterKeyFromContext returns the encryption master key attached to ctx, if any.
func OperationCacheMasterKeyFromContext(ctx context.Context) []byte {
	if ctx == nil {
		return nil
	}
	key, _ := ctx.Value(operationCacheMasterKeyCtxKey{}).([]byte)
	return key
}

// ContextWithOperationCacheStore attaches a durable OperationCacheStore override to ctx.
func ContextWithOperationCacheStore(ctx context.Context, s store.OperationCacheStore) context.Context {
	return context.WithValue(ctx, operationCacheStoreCtxKey{}, s)
}

// OperationCacheStoreFromContext returns the context-scoped durable OperationCacheStore, if any.
func OperationCacheStoreFromContext(ctx context.Context) store.OperationCacheStore {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(operationCacheStoreCtxKey{}).(store.OperationCacheStore)
	return s
}

// isRoutingSelectorCredentialKey reports whether key is one of the 5 caller-supplied
// routing selectors (never raw secret or token material).
func isRoutingSelectorCredentialKey(key string) bool {
	switch key {
	case "fused_end_user_ref", "end_user_ref", "fused_auth_type", "fused_auth_name", "fused_resource_id":
		return true
	default:
		return false
	}
}

// hasPassthroughCredentialOverrides reports whether caller-supplied request.Credentials
// includes any key outside the 5 routing selectors (such as a per-call token or API key override).
func hasPassthroughCredentialOverrides(rawCredentials map[string]any) bool {
	for k := range rawCredentials {
		// Any key outside the routing selector allowlist bypasses caching even if fused_bucket_id is also set.
		if !isRoutingSelectorCredentialKey(k) {
			return true
		}
	}
	return false
}

// canonicalOperationCacheEnvironment resolves the canonical lowercased server environment name
// so implicit default-server reads, differently-cased selectors, and clearedBy writes share one scope key.
func canonicalOperationCacheEnvironment(metadata *fusedobject.ServiceMetadata, requested string) string {
	trimmed := strings.TrimSpace(requested)
	// Without service metadata we can only normalize whitespace and case on the caller's value.
	if metadata == nil {
		return strings.ToLower(trimmed)
	}
	// Prefer the dispatcher's own environment resolution so default servers match explicit selections.
	if resolution, err := resolveRuntimeEnvironment(metadata, trimmed); err == nil {
		return strings.ToLower(strings.TrimSpace(resolution.Environment))
	}
	return strings.ToLower(trimmed)
}

// canonicalCacheAuthIdentity normalizes auth_type and auth_name from resolved credentials and,
// when auth_name is known without auth_type, infers the canonical family from service auth definitions.
func canonicalCacheAuthIdentity(creds map[string]any, auths fusedobject.AuthConfigs) (authType, authName string) {
	authType = authrouting.CanonicalType(credentialString(creds, "fused_auth_type"), "")
	authName = strings.TrimSpace(credentialString(creds, "fused_auth_name"))
	// Backfill missing auth_type from the declared scheme definition so read/write scopes align.
	if authType == "" && authName != "" && len(auths) > 0 {
		for _, def := range auths {
			if strings.TrimSpace(def.Name) == authName {
				authType = canonicalFusedAuthType(def)
				break
			}
		}
	}
	return authType, authName
}

// digestBucketValues hashes resolved bucket injection values canonically in memory so rotating
// a bucket-injected header, query, path, or server variable isolates and invalidates cached entries.
func digestBucketValues(values []store.BucketValue) (string, bool) {
	// Empty bucket values contribute no digest component.
	if len(values) == 0 {
		return "", true
	}
	canonical := make([]map[string]string, len(values))
	for i, v := range values {
		canonical[i] = map[string]string{
			"location": strings.ToLower(strings.TrimSpace(v.Location)),
			"key_name": strings.TrimSpace(v.KeyName),
			"mode":     strings.ToLower(strings.TrimSpace(v.Mode)),
			"value":    v.Value,
		}
	}
	// Sort deterministically so query row order never changes the scope digest.
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i]["location"] != canonical[j]["location"] {
			return canonical[i]["location"] < canonical[j]["location"]
		}
		if canonical[i]["key_name"] != canonical[j]["key_name"] {
			return canonical[i]["key_name"] < canonical[j]["key_name"]
		}
		if canonical[i]["mode"] != canonical[j]["mode"] {
			return canonical[i]["mode"] < canonical[j]["mode"]
		}
		return canonical[i]["value"] < canonical[j]["value"]
	})
	digest, err := canonicaljson.SHA256Hex(canonical)
	// Fail closed when bucket values cannot be canonicalized safely (e.g. oversized payload).
	if err != nil {
		return "", false
	}
	return digest, true
}

// normalizeOperationCacheScope canonicalizes policy scope names and rejects unknown values.
func normalizeOperationCacheScope(raw string) (string, bool) {
	scope := strings.ToLower(strings.TrimSpace(raw))
	// Default omitted scope to tenant isolation.
	if scope == "" {
		return "tenant", true
	}
	// Admit only the three reviewed cache partitioning scopes.
	switch scope {
	case "user", "tenant", "global":
		return scope, true
	default:
		return "", false
	}
}

// resolveOperationCacheCallerPrincipal derives a stable caller principal identifier from
// RuntimeIdentity, explicit key input, or Engine-verified InternalEntryInvocation attribution.
func resolveOperationCacheCallerPrincipal(ctx context.Context, identity auth.RuntimeIdentity, explicit string) string {
	// Prefer the durable token/session principal UUID whenever present on RuntimeIdentity.
	if identity.PrincipalID != uuid.Nil {
		return identity.PrincipalID.String()
	}
	// Fall back to an explicit caller principal supplied on OperationCacheKeyInput.
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	// Inspect Engine-verified internal entry invocation attribution when running inside a host frame.
	if ctx != nil {
		if inv, ok := InternalEntryInvocationFromContext(ctx); ok {
			if attr := strings.TrimSpace(inv.CallerAttribution); attr != "" && attr != uuid.Nil.String() {
				return attr
			}
		}
	}
	return ""
}

// ComputeOperationCachePolicyDigest hashes canonical cache policy attributes into SHA-256 hex.
func ComputeOperationCachePolicyDigest(policy *OperationCachePolicy) (string, error) {
	// Fail closed when callers pass a nil policy pointer.
	if policy == nil {
		return "", errors.New("operation cache policy is nil")
	}
	scope, ok := normalizeOperationCacheScope(policy.Scope)
	// Reject unrecognized cache scopes so malformed policies cannot alias valid digests.
	if !ok {
		return "", fmt.Errorf("invalid operation cache scope %q", policy.Scope)
	}
	keys := sortedCopy(policy.Key)
	clearedBy := sortedCopy(policy.ClearedBy)
	return canonicaljson.SHA256Hex(map[string]any{
		"ttl_ms":     policy.TTL.Milliseconds(),
		"stale_ms":   policy.Stale.Milliseconds(),
		"scope":      scope,
		"key":        keys,
		"cleared_by": clearedBy,
	})
}

// ComputeOperationCacheConnScope derives the stable connection-scoped invalidation key shared
// between a read operation and any mutating clearedBy operation on the same account, service,
// and resolved credential. Connected-user dimensions (end_user_ref, connection_id, resource_id)
// are always bound so generations and cache keys never cross user or account boundaries, while
// app_family_id and app_id are partitioned in ComputeOperationCacheKey so clearedBy writes on a
// shared workspace credential invalidate across global, tenant, and user read scopes.
func ComputeOperationCacheConnScope(in OperationCacheKeyInput) (connScopeKey string, stable bool) {
	connectionID := credentialString(in.Credentials, "fused_connection_id")
	bucketID := credentialString(in.Credentials, "fused_bucket_id")
	authType, authName := canonicalCacheAuthIdentity(in.Credentials, in.AuthConfigs)
	// Reuse connectedEndUserRef so legacy end_user_ref matches fused_end_user_ref across reads and writes.
	endUserRef := strings.TrimSpace(connectedEndUserRef(in.Credentials))
	resourceID := credentialString(in.Credentials, "fused_resource_id")
	// Include provider resource ID when resolved separately from the internal UUID.
	if resourceID == "" {
		resourceID = credentialString(in.Credentials, "fused_resource_provider_id")
	}
	scopes := extractSortedGrantedScopes(in.Credentials)
	credDigest, _ := digestCredentialMaterial(in.Credentials)
	bucketValuesDigest, ok := digestBucketValues(in.BucketValues)
	// Fail closed if bucket injection values cannot be hashed deterministically.
	if !ok {
		return "", false
	}

	// Bypass caching when no stable server-managed connection or bucket identity exists
	// (e.g. raw passthrough tokens/secrets), preventing cross-caller sharing or key churn.
	if connectionID == "" && bucketID == "" {
		return "", false
	}
	// Require concrete tenant, family, app, and service UUIDs so persisted attribution never violates store invariants.
	if in.AccountID == uuid.Nil || in.AppFamilyID == uuid.Nil || in.AppID == uuid.Nil || in.ServiceID == uuid.Nil {
		return "", false
	}

	digest, err := canonicaljson.SHA256Hex(map[string]any{
		"account_id":                 in.AccountID.String(),
		"service_id":                 in.ServiceID.String(),
		"auth_type":                  authType,
		"auth_name":                  authName,
		"connection_id":              connectionID,
		"bucket_id":                  bucketID,
		"end_user_ref":               endUserRef,
		"credential_revision_digest": credDigest,
		"bucket_values_digest":       bucketValuesDigest,
		"granted_scopes":             scopes,
		"environment":                strings.ToLower(strings.TrimSpace(in.Environment)),
		"resource_id":                resourceID,
	})
	if err != nil {
		return "", false
	}
	return digest, true
}

// ComputeOperationCacheKey computes the complete SHA-256 cache key digest, policy digest, and
// shared connection scope key. Returns cacheable=false when required identity or contract digest
// is missing or unstable.
func ComputeOperationCacheKey(in OperationCacheKeyInput) (keyDigest, policyDigest, connScopeKey string, cacheable bool) {
	// Reject calls without a positive TTL cache policy.
	if in.Policy == nil || in.Policy.TTL <= 0 {
		return "", "", "", false
	}
	scope, validScope := normalizeOperationCacheScope(in.Policy.Scope)
	// Fail closed on unknown scope labels rather than silently widening cache visibility.
	if !validScope {
		return "", "", "", false
	}
	contractDigest := in.Policy.ContractDigest
	// Fall back to in.ContractDigest when policy.ContractDigest is missing or an all-zero placeholder.
	if !isValidNonZeroDigest(contractDigest) {
		contractDigest = in.ContractDigest
	}
	// Require a valid non-zero contract digest and concrete endpoint UUID before caching.
	if !isValidNonZeroDigest(contractDigest) || in.EndpointID == uuid.Nil {
		return "", "", "", false
	}
	connScopeKey, stable := ComputeOperationCacheConnScope(in)
	if !stable {
		return "", "", "", false
	}
	policyDigest, err := ComputeOperationCachePolicyDigest(in.Policy)
	if err != nil {
		return "", "", "", false
	}
	endUserRef := strings.TrimSpace(connectedEndUserRef(in.Credentials))
	callerPrincipal := resolveOperationCacheCallerPrincipal(nil, in.Identity, in.CallerPrincipal)
	// Enforce user-level isolation on shared workspace credentials by requiring an identifiable caller principal.
	if scope == "user" && endUserRef == "" && callerPrincipal == "" {
		return "", "", "", false
	}
	filteredParams := filterCacheKeyParams(in.Params, in.Policy.Key)
	varyingHeaders := extractVaryingHeaders(in.Params)
	var paginationMap map[string]any
	// Include pagination intent when supplied so page-capped responses never collide with full reads.
	if in.Pagination != nil {
		paginationMap = map[string]any{"max_pages": in.Pagination.MaxPages}
	}
	keyFields := map[string]any{
		"conn_scope_key":  connScopeKey,
		"endpoint_id":     in.EndpointID.String(),
		"contract_digest": contractDigest,
		"policy_digest":   policyDigest,
		"policy_scope":    scope,
		"params":          filteredParams,
		"pagination":      paginationMap,
		"varying_headers": varyingHeaders,
	}
	// Omit app_family_id ONLY when scope is "global" on non-user workspace credentials; connected-user
	// OAuth requests (endUserRef != "") and "tenant"/"user" scopes remain strictly isolated per app family.
	if scope != "global" || endUserRef != "" {
		keyFields["app_family_id"] = in.AppFamilyID.String()
	}
	// Partition shared workspace credentials by caller principal under "user" scope so distinct tokens never share hits.
	if scope == "user" && endUserRef == "" {
		keyFields["caller_principal_id"] = callerPrincipal
	}
	keyDigest, err = canonicaljson.SHA256Hex(keyFields)
	if err != nil {
		return "", "", "", false
	}
	return keyDigest, policyDigest, connScopeKey, true
}

// isValidNonZeroDigest verifies a contract digest is non-empty and not an all-zero placeholder.
func isValidNonZeroDigest(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	stripped := strings.TrimPrefix(trimmed, "sha256:")
	if stripped == "" {
		return false
	}
	for i := 0; i < len(stripped); i++ {
		if stripped[i] != '0' {
			return true
		}
	}
	return false
}

// digestCredentialMaterial hashes resolved credential material in memory into a revision digest.
// Idempotency keys, volatile metadata, and internal routing hints already represented separately
// are excluded while all secret/token fields are included so credential rotation invalidates hits.
func digestCredentialMaterial(creds map[string]any) (string, bool) {
	if len(creds) == 0 {
		return "", false
	}
	filtered := make(map[string]any)
	for k, v := range creds {
		switch k {
		case "fused_resource_metadata", "fused_resource_required", "fused_idempotency_key",
			"fused_connection_id", "fused_bucket_id", "fused_auth_type", "fused_auth_name",
			"fused_end_user_ref", "end_user_ref", "fused_resource_id", "fused_resource_provider_id",
			"fused_granted_scopes", "granted_scopes", "scope", "scopes":
			continue
		default:
			filtered[k] = v
		}
	}
	if len(filtered) == 0 {
		return "", false
	}
	digest, err := canonicaljson.SHA256Hex(filtered)
	if err != nil {
		return "", false
	}
	return digest, true
}

// extractSortedGrantedScopes collects and sorts OAuth/OIDC scopes present in resolved credentials.
func extractSortedGrantedScopes(creds map[string]any) []string {
	if len(creds) == 0 {
		return nil
	}
	for _, key := range []string{"fused_granted_scopes", "granted_scopes", "scope", "scopes"} {
		raw, ok := creds[key]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case []string:
			return sortedCopy(v)
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, strings.TrimSpace(s))
				}
			}
			sort.Strings(out)
			return out
		case string:
			parts := strings.Fields(v)
			sort.Strings(parts)
			return parts
		}
	}
	return nil
}

// isHeaderContainerKey matches HTTP header map keys used by callers and internal injection
// (including idempotency's params["_headers"]).
func isHeaderContainerKey(key string) bool {
	return strings.EqualFold(key, "headers") || strings.EqualFold(key, "header") || strings.EqualFold(key, "_headers")
}

// isTransientCacheHeader reports headers that vary per call or carry auth/idempotency metadata
// and must never enter cache keys.
func isTransientCacheHeader(lowerKey string) bool {
	switch lowerKey {
	case "x-request-id", "x-trace-id", "x-correlation-id", "x-idempotency-key",
		"idempotency-key", "x-fused-request-body-hash", "traceparent", "tracestate",
		"authorization", "cookie":
		return true
	default:
		return false
	}
}

// filterCacheKeyParams returns canonical params restricted to policy.Key when declared.
func filterCacheKeyParams(params map[string]any, subset []string) map[string]any {
	if len(params) == 0 {
		return map[string]any{}
	}
	// Strip transient transport/tracing headers from the default key while varying headers are hashed separately.
	if len(subset) == 0 {
		out := make(map[string]any, len(params))
		for k, v := range params {
			// Skip headers/header/_headers so injected Idempotency-Key and body hashes never split keys.
			if isHeaderContainerKey(k) {
				continue
			}
			out[k] = v
		}
		return out
	}
	out := make(map[string]any, len(subset))
	for _, field := range subset {
		trimmed := strings.TrimSpace(field)
		// Skip empty entries in case a policy contains whitespace-only selectors.
		if trimmed == "" {
			continue
		}
		// Never copy raw header containers (or transient headers inside them) through policy.Key;
		// varying headers are extracted canonically by extractVaryingHeaders.
		if isHeaderContainerKey(trimmed) {
			continue
		}
		if dot := strings.IndexByte(trimmed, '.'); dot > 0 && isHeaderContainerKey(trimmed[:dot]) {
			continue
		}
		if val, ok := lookupNestedParam(params, trimmed); ok {
			out[trimmed] = val
		}
	}
	return out
}

// lookupNestedParam resolves dot-separated parameter paths for policy.Key subsets.
func lookupNestedParam(params map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	var current any = params
	for _, part := range parts {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[part]
		if !exists {
			return nil, false
		}
		current = next
	}
	return current, true
}

// extractVaryingHeaders extracts response-varying request headers across headers, header, and
// _headers (case-insensitively) while ignoring per-call tracing, idempotency, or auth headers.
func extractVaryingHeaders(params map[string]any) map[string]string {
	out := make(map[string]string)
	for containerKey, raw := range params {
		// Match headers/header/_headers regardless of casing so injected _headers cannot bypass extraction.
		if !isHeaderContainerKey(containerKey) || raw == nil {
			continue
		}
		switch m := raw.(type) {
		case map[string]any:
			collectVaryingHeadersAny(out, m)
		case map[string]string:
			for k, v := range m {
				recordVaryingHeader(out, k, v)
			}
		}
	}
	return out
}

// collectVaryingHeadersAny copies eligible varying headers from a map[string]any container.
func collectVaryingHeadersAny(out map[string]string, headers map[string]any) {
	for k, v := range headers {
		recordVaryingHeader(out, k, fmt.Sprint(v))
	}
}

// recordVaryingHeader stores normalized response-varying headers while skipping transient per-call headers.
func recordVaryingHeader(out map[string]string, key, value string) {
	lk := strings.ToLower(strings.TrimSpace(key))
	// Ignore empty or per-call tracing/idempotency/auth headers so retries share cache entries.
	if lk == "" || isTransientCacheHeader(lk) {
		return
	}
	switch lk {
	case "accept", "accept-language", "accept-encoding", "range":
		out[lk] = value
	default:
		// Retain custom provider-affecting X-* headers (transient X-* headers were excluded above).
		if strings.HasPrefix(lk, "x-") {
			out[lk] = value
		}
	}
}

// sortedCopy returns a sorted defensive copy of strings.
func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	sort.Strings(out)
	return out
}

// isOperationCacheSafeRead reports whether obj represents a cache-eligible safe read operation.
func isOperationCacheSafeRead(obj *models.IntegrationObject) bool {
	if obj == nil {
		return false
	}
	// GraphQL queries are safe reads even though they travel over HTTP POST.
	if obj.ProviderProtocol == models.ProviderProtocolGraphQL {
		return obj.OperationKind == models.OperationKindQuery
	}
	method := strings.ToUpper(strings.TrimSpace(obj.Method))
	return method == "GET" || method == "HEAD"
}

// operationCacheTeeStream buffers finite 2xx JSON responses for caching while forwarding live bytes.
type operationCacheTeeStream struct {
	inner       engine.ResponseStream
	buf         bytes.Buffer
	maxBytes    int
	mediaFamily string
	status      int
	sse         bool
	overflow    bool
}

// Send buffers chunks up to maxBytes while streaming immediately to the caller.
func (t *operationCacheTeeStream) Send(chunk []byte) error {
	// Skip buffering once SSE or entry-size overflow disqualifies caching.
	if !t.sse && !t.overflow {
		if t.buf.Len()+len(chunk) > t.maxBytes {
			t.overflow = true
			t.buf.Reset()
		} else {
			_, _ = t.buf.Write(chunk)
		}
	}
	return t.inner.Send(chunk)
}

// SendStatus forwards the provider HTTP status and records it for cache eligibility checks.
func (t *operationCacheTeeStream) SendStatus(status int) error {
	t.status = status
	return engine.SendResponseStatus(t.inner, status)
}

// SendResponseContract forwards media contract metadata and disables caching on SSE streams.
func (t *operationCacheTeeStream) SendResponseContract(status int, mediaFamily string) error {
	t.status = status
	t.mediaFamily = mediaFamily
	// Live SSE streams are unbounded and must never be cached.
	if mediaFamily == "sse" {
		t.sse = true
		t.buf.Reset()
	}
	return engine.SendResponseContract(t.inner, status, mediaFamily)
}

// MediaFamily returns the observed media label, defaulting to "json".
func (t *operationCacheTeeStream) MediaFamily() string {
	if t.mediaFamily == "" {
		return "json"
	}
	return t.mediaFamily
}

// Cacheable reports whether the captured response is finite, non-SSE, within MaxEntryBytes, and 2xx.
func (t *operationCacheTeeStream) Cacheable(status int) bool {
	return !t.sse && !t.overflow && status >= 200 && status < 300 && t.buf.Len() > 0
}

// emitCachedOperationResponse replays contract, body, and status onto stream in canonical order.
func emitCachedOperationResponse(stream engine.ResponseStream, status int, mediaType string, body []byte) error {
	if mediaType == "" {
		mediaType = "json"
	}
	if err := engine.SendResponseContract(stream, status, mediaType); err != nil {
		return err
	}
	if err := stream.Send(body); err != nil {
		return err
	}
	return engine.SendResponseStatus(stream, status)
}

// tryServeOrFetchOperationCache executes the read-through, stale-while-revalidate, singleflight
// miss coalescing, and force-refresh flow for cacheable safe reads.
// Returns handled=true when the response was emitted directly or via singleflight dispatch.
func (oc *OperationCache) tryServeOrFetchOperationCache(
	ctx context.Context,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	obj *models.IntegrationObject,
	params, credentials, rawCredentials map[string]any,
	bucketValues []store.BucketValue,
	environment string,
	stream engine.ResponseStream,
	span trace.Span,
	auditState *executionAuditState,
	executionTimeoutMs int,
	resolutionStarted time.Time,
	policy *OperationCachePolicy,
) (handled bool, err error) {
	// Skip caching for non-read or SSE operations.
	if !isOperationCacheSafeRead(obj) || stream == nil {
		return false, nil
	}
	// Bypass caching whenever caller-supplied credentials include any override outside the
	// 5 routing selector keys, even if fused_bucket_id or fused_connection_id is also present.
	if hasPassthroughCredentialOverrides(rawCredentials) {
		span.SetAttributes(attribute.String("cache.outcome", "bypass_passthrough"))
		return false, nil
	}
	var pagination *engine.PaginationIntent
	// Include pagination intent when present so page-capped reads never collide with full reads.
	if intent, ok := engine.PaginationIntentFromContext(ctx); ok {
		pagination = &intent
	}
	// Resolve the canonical server environment so implicit default reads match clearedBy writes.
	canonicalEnv := canonicalOperationCacheEnvironment(match.service, environment)
	callerPrincipal := resolveOperationCacheCallerPrincipal(ctx, identity, "")
	keyDigest, policyDigest, connScopeKey, cacheable := ComputeOperationCacheKey(OperationCacheKeyInput{
		AccountID:       identity.AccountID,
		AppFamilyID:     identity.AppFamilyID,
		AppID:           identity.AppID,
		ServiceID:       match.service.ID,
		EndpointID:      match.endpoint.ID,
		ContractDigest:  policy.ContractDigest,
		Policy:          policy,
		Identity:        identity,
		CallerPrincipal: callerPrincipal,
		AuthConfigs:     match.service.AuthConfigs,
		Credentials:     credentials,
		BucketValues:    bucketValues,
		Environment:     canonicalEnv,
		Params:          params,
		Pagination:      pagination,
	})
	if !cacheable {
		return false, nil
	}
	opKey := OperationCacheKeyFromContext(ctx)
	// Derive a PostgreSQL-safe UTF-8 operation key (UUIDs never contain ':').
	if opKey == "" {
		opKey = match.service.ID.String() + ":" + match.endpoint.Name
	}

	cacheStore, masterKey, _ := oc.resolveStoreAndKey(ctx)
	forceRefresh := ForceCacheRefreshFromContext(ctx)
	blocked := oc.IsScopeBlocked(connScopeKey, opKey)

	// Read authoritative generation before consulting memory or DB; fail open on cache store outage.
	var currentGen int64 = 1
	storeAvailable := cacheStore != nil && len(masterKey) > 0
	if storeAvailable {
		gen, genErr := cacheStore.GetOperationCacheGeneration(ctx, connScopeKey, opKey)
		if genErr != nil {
			slog.WarnContext(ctx, "Operation cache generation read failed; failing open to provider",
				slog.String("operation_key", opKey), slog.Any("error", genErr))
			span.SetAttributes(attribute.String("cache.outcome", "bypass_store_error"))
			return false, nil
		}
		currentGen = gen
	}
	if floor := oc.GenerationFloor(connScopeKey, opKey); floor > currentGen {
		currentGen = floor
	}

	now := oc.now()
	// Attempt cache lookup only when neither force_refresh nor local invalidation block is active.
	if !forceRefresh && !blocked {
		entry, found, readErr := oc.lookupEntry(ctx, cacheStore, masterKey, keyDigest, opKey, currentGen, now)
		if readErr != nil {
			slog.WarnContext(ctx, "Operation cache read failed; failing open to provider",
				slog.String("operation_key", opKey), slog.Any("error", readErr))
			span.SetAttributes(attribute.String("cache.outcome", "bypass_store_error"))
			return false, nil
		}
		if found {
			// Fresh hit: serve immediately before provider rate-limit identity or dispatch (0 quota).
			if now.Before(entry.freshUntil) {
				span.SetAttributes(attribute.String("cache.outcome", "hit_fresh"))
				auditState.providerHTTPStatus = entry.status
				auditState.selectedEnvironment = canonicalEnv
				engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)
				return true, emitCachedOperationResponse(stream, entry.status, entry.mediaType, entry.body)
			}
			// Stale hit: serve stale immediately and trigger at most one lease-guarded background refresh.
			if now.Before(entry.staleUntil) {
				span.SetAttributes(attribute.String("cache.outcome", "hit_stale"))
				auditState.providerHTTPStatus = entry.status
				auditState.selectedEnvironment = canonicalEnv
				engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)
				oc.maybeStartStaleRefresh(ctx, cacheStore, masterKey, dispatcher, identity, match, obj, params, rawCredentials, environment, canonicalEnv, pagination, policy, keyDigest, policyDigest, connScopeKey, opKey, currentGen, now, executionTimeoutMs)
				return true, emitCachedOperationResponse(stream, entry.status, entry.mediaType, entry.body)
			}
		}
	}

	// Force refresh bypasses singleflight lookup and reads straight from the provider.
	if forceRefresh {
		span.SetAttributes(attribute.String("cache.outcome", "force_refresh"))
		ctx, err = contextWithProviderRateLimitIdentity(ctx, identity.AccountID, credentials)
		// Abort force-refresh if rate-limit identity derivation fails so Fused never dispatches without a scoped quota key.
		if err != nil {
			return true, err
		}
		engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)
		return true, oc.dispatchAndPopulate(ctx, cacheStore, masterKey, dispatcher, identity, match, obj, params, credentials, bucketValues, environment, stream, span, auditState, executionTimeoutMs, policy, keyDigest, policyDigest, connScopeKey, opKey, currentGen, !blocked)
	}

	// Coalesce concurrent misses on this replica so strictly 1 provider call is issued per key.
	span.SetAttributes(attribute.String("cache.outcome", "miss"))
	return true, oc.executeCoalescedMiss(ctx, cacheStore, masterKey, dispatcher, identity, match, obj, params, credentials, bucketValues, environment, stream, span, auditState, executionTimeoutMs, resolutionStarted, policy, keyDigest, policyDigest, connScopeKey, opKey, currentGen, !blocked)
}

// operationCacheMemEntryFromStore converts a durable store row into a resident LRU entry.
func operationCacheMemEntryFromStore(dbEntry *store.OperationCacheEntry, opKey string) operationCacheMemEntry {
	return operationCacheMemEntry{
		keyDigest:    dbEntry.CacheKeyDigest,
		connScopeKey: dbEntry.ConnectionScopeKey,
		opKey:        opKey,
		policyDigest: dbEntry.PolicyDigest,
		generation:   dbEntry.Generation,
		status:       dbEntry.ResponseStatus,
		mediaType:    dbEntry.ResponseMediaType,
		body:         dbEntry.Response,
		byteCount:    len(dbEntry.Response),
		freshUntil:   dbEntry.FreshUntil,
		staleUntil:   dbEntry.StaleUntil,
	}
}

// lookupEntry checks local LRU memory first and falls back to the encrypted durable store,
// accepting only entries whose generation matches currentGen and the local floor.
// Fresh memory hits avoid DB entry reads; stale or expired resident entries re-check the
// durable row so replicas pick up another replica's refresh without extra provider calls.
func (oc *OperationCache) lookupEntry(
	ctx context.Context,
	cacheStore store.OperationCacheStore,
	masterKey []byte,
	keyDigest, opKey string,
	currentGen int64,
	now time.Time,
) (operationCacheMemEntry, bool, error) {
	var staleMem *operationCacheMemEntry
	// Check local LRU memory first to serve fresh hits without incurring a durable entry read.
	if mem, ok := oc.getMem(keyDigest); ok {
		// Accept resident entry only if its generation matches the authoritative DB generation.
		if mem.generation == currentGen {
			// Fresh memory hits skip durable entry reads completely after the generation check.
			if now.Before(mem.freshUntil) {
				return mem, true, nil
			}
			// Retain a still-valid stale entry as fallback while checking if another replica refreshed DB.
			if now.Before(mem.staleUntil) {
				// Return stale directly when no durable store is configured.
				if cacheStore == nil || len(masterKey) == 0 {
					return mem, true, nil
				}
				staleMem = &mem
			}
		}
	}
	// Memory-only deployments have no durable row to inspect.
	if cacheStore == nil || len(masterKey) == 0 {
		return operationCacheMemEntry{}, false, nil
	}
	dbEntry, err := cacheStore.GetOperationCacheEntry(ctx, keyDigest, masterKey)
	// Handle missing or expired durable rows separately from transient store errors.
	if errors.Is(err, store.ErrOperationCacheMiss) {
		// Keep serving the valid stale resident entry if the durable row disappeared or expired.
		if staleMem != nil {
			return *staleMem, true, nil
		}
		return operationCacheMemEntry{}, false, nil
	}
	// Degrade gracefully when the durable store fails so valid stale memory can still absorb blips.
	if err != nil {
		// Fall back cleanly to the still-valid stale resident entry on transient DB read errors.
		if staleMem != nil {
			slog.WarnContext(ctx, "Operation cache stale refresh check failed; serving stale memory entry",
				slog.String("operation_key", opKey), slog.Any("error", err))
			return *staleMem, true, nil
		}
		return operationCacheMemEntry{}, false, err
	}
	// Reject stale-generation DB rows even if a write raced before eviction.
	if dbEntry.Generation != currentGen {
		return operationCacheMemEntry{}, false, nil
	}
	// Keep the resident stale entry when DB has not moved past its freshness window.
	if staleMem != nil && !dbEntry.FreshUntil.After(staleMem.freshUntil) {
		return *staleMem, true, nil
	}
	mem := operationCacheMemEntryFromStore(dbEntry, opKey)
	oc.setMem(mem)
	return mem, true, nil
}

// executeCoalescedMiss ensures concurrent cache misses on one replica share a single provider call.
func (oc *OperationCache) executeCoalescedMiss(
	ctx context.Context,
	cacheStore store.OperationCacheStore,
	masterKey []byte,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	obj *models.IntegrationObject,
	params, credentials map[string]any,
	bucketValues []store.BucketValue,
	environment string,
	stream engine.ResponseStream,
	span trace.Span,
	auditState *executionAuditState,
	executionTimeoutMs int,
	resolutionStarted time.Time,
	policy *OperationCachePolicy,
	keyDigest, policyDigest, connScopeKey, opKey string,
	startingGen int64,
	allowStore bool,
) error {
	oc.flightMu.Lock()
	if flight, exists := oc.inflight[keyDigest]; exists {
		oc.flightMu.Unlock()
		span.SetAttributes(attribute.String("cache.coalesced", "follower"))
		select {
		case <-flight.done:
			// Replay buffered leader bytes only when dispatch succeeded and produced a cacheable response.
			if flight.err == nil && flight.cacheable {
				auditState.providerHTTPStatus = flight.status
				// Prefer the leader's resolved environment so telemetry stays consistent with live calls.
				if flight.environment != "" {
					auditState.selectedEnvironment = flight.environment
				} else {
					auditState.selectedEnvironment = environment
				}
				return emitCachedOperationResponse(stream, flight.status, flight.mediaType, flight.body)
			}
			// Propagate leader errors when dispatch failed without re-hitting a failing provider unnecessarily.
			if flight.err != nil {
				return flight.err
			}
			// Non-cacheable leader responses (overflow, SSE, non-2xx, or empty body) cannot be replayed
			// from the bounded buffer, so followers dispatch live instead of emitting an empty 200.
			span.SetAttributes(attribute.String("cache.coalesced", "follower_live_fallback"))
			ctx, err := contextWithProviderRateLimitIdentity(ctx, identity.AccountID, credentials)
			// Abort follower live fallback if rate-limit identity derivation fails so Fused never dispatches without a scoped quota key.
			if err != nil {
				return err
			}
			engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)
			return dispatchResolvedProvider(ctx, dispatcher, identity, match, obj, params, credentials, bucketValues, environment, stream, span, auditState, executionTimeoutMs)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	flight := &operationCacheFlight{done: make(chan struct{})}
	oc.inflight[keyDigest] = flight
	oc.flightMu.Unlock()

	defer func() {
		oc.flightMu.Lock()
		delete(oc.inflight, keyDigest)
		oc.flightMu.Unlock()
		close(flight.done)
	}()

	ctx, err := contextWithProviderRateLimitIdentity(ctx, identity.AccountID, credentials)
	if err != nil {
		flight.err = err
		return err
	}
	engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)

	tee, cacheable, dispatchErr := oc.dispatchWithCacheTee(ctx, cacheStore, masterKey, dispatcher, identity, match, obj, params, credentials, bucketValues, environment, stream, span, auditState, executionTimeoutMs, policy, keyDigest, policyDigest, connScopeKey, opKey, startingGen, allowStore)
	flight.status = auditState.providerHTTPStatus
	flight.mediaType = tee.MediaFamily()
	flight.environment = auditState.selectedEnvironment
	flight.cacheable = cacheable
	// Only copy buffered bytes when cacheable so followers never retain truncated/empty buffers.
	if cacheable {
		flight.body = append([]byte(nil), tee.buf.Bytes()...)
	}
	flight.err = dispatchErr
	return dispatchErr
}

// dispatchAndPopulate executes a live provider read (used for force_refresh) and commits the new entry.
func (oc *OperationCache) dispatchAndPopulate(
	ctx context.Context,
	cacheStore store.OperationCacheStore,
	masterKey []byte,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	obj *models.IntegrationObject,
	params, credentials map[string]any,
	bucketValues []store.BucketValue,
	environment string,
	stream engine.ResponseStream,
	span trace.Span,
	auditState *executionAuditState,
	executionTimeoutMs int,
	policy *OperationCachePolicy,
	keyDigest, policyDigest, connScopeKey, opKey string,
	startingGen int64,
	allowStore bool,
) error {
	_, _, err := oc.dispatchWithCacheTee(ctx, cacheStore, masterKey, dispatcher, identity, match, obj, params, credentials, bucketValues, environment, stream, span, auditState, executionTimeoutMs, policy, keyDigest, policyDigest, connScopeKey, opKey, startingGen, allowStore)
	return err
}

// dispatchWithCacheTee dispatches through a bounded tee stream and conditionally commits
// the captured response when eligible and storage is permitted.
func (oc *OperationCache) dispatchWithCacheTee(
	ctx context.Context,
	cacheStore store.OperationCacheStore,
	masterKey []byte,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	obj *models.IntegrationObject,
	params, credentials map[string]any,
	bucketValues []store.BucketValue,
	environment string,
	stream engine.ResponseStream,
	span trace.Span,
	auditState *executionAuditState,
	executionTimeoutMs int,
	policy *OperationCachePolicy,
	keyDigest, policyDigest, connScopeKey, opKey string,
	startingGen int64,
	allowStore bool,
) (*operationCacheTeeStream, bool, error) {
	tee := &operationCacheTeeStream{inner: stream, maxBytes: oc.maxEntryBytes}
	dispatchErr := dispatchResolvedProvider(ctx, dispatcher, identity, match, obj, params, credentials, bucketValues, environment, tee, span, auditState, executionTimeoutMs)
	cacheable := dispatchErr == nil && tee.Cacheable(auditState.providerHTTPStatus)
	// Persist only finite 2xx non-SSE responses when the scope is not locally blocked.
	if cacheable && allowStore {
		oc.commitCacheEntry(ctx, cacheStore, masterKey, identity, match, policy, keyDigest, policyDigest, connScopeKey, opKey, startingGen, auditState.providerHTTPStatus, tee.MediaFamily(), tee.buf.Bytes())
	}
	return tee, cacheable, dispatchErr
}

// commitCacheEntry persists to the generation-guarded DB store first (when available) and updates
// local memory only when the DB commit succeeds (or when running memory-only without a DB store).
func (oc *OperationCache) commitCacheEntry(
	ctx context.Context,
	cacheStore store.OperationCacheStore,
	masterKey []byte,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	policy *OperationCachePolicy,
	keyDigest, policyDigest, connScopeKey, opKey string,
	startingGen int64,
	status int,
	mediaType string,
	body []byte,
) {
	now := oc.now()
	freshUntil := now.Add(policy.TTL)
	staleUntil := freshUntil.Add(policy.Stale)

	if cacheStore != nil && len(masterKey) > 0 {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		stored, err := cacheStore.PutOperationCacheEntryIfGenerationMatches(writeCtx, store.OperationCacheEntry{
			CacheKeyDigest:     keyDigest,
			AccountID:          identity.AccountID,
			AppFamilyID:        identity.AppFamilyID,
			AppID:              identity.AppID,
			ServiceID:          match.service.ID,
			EndpointID:         match.endpoint.ID,
			ConnectionScopeKey: connScopeKey,
			PolicyDigest:       policyDigest,
			ResponseStatus:     status,
			ResponseMediaType:  mediaType,
			Response:           json.RawMessage(body),
			ByteCount:          len(body),
			FreshUntil:         freshUntil,
			StaleUntil:         staleUntil,
		}, startingGen, opKey, masterKey)
		// Never populate local memory if the durable generation CAS rejected or failed.
		if err != nil {
			slog.WarnContext(ctx, "Operation cache write failed; response served uncached",
				slog.String("operation_key", opKey), slog.Any("error", err))
			return
		}
		if !stored {
			return
		}
	}

	oc.setMem(operationCacheMemEntry{
		keyDigest:    keyDigest,
		connScopeKey: connScopeKey,
		opKey:        opKey,
		policyDigest: policyDigest,
		generation:   startingGen,
		status:       status,
		mediaType:    mediaType,
		body:         body,
		byteCount:    len(body),
		freshUntil:   freshUntil,
		staleUntil:   staleUntil,
	})
}

// maybeStartStaleRefresh claims a local single-flight slot before acquiring the DB refresh lease
// and runs a tracked, re-authorized asynchronous refresh with its own child span and timeout.
func (oc *OperationCache) maybeStartStaleRefresh(
	parentCtx context.Context,
	cacheStore store.OperationCacheStore,
	masterKey []byte,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	obj *models.IntegrationObject,
	params, rawCredentials map[string]any,
	environment, canonicalEnv string,
	pagination *engine.PaginationIntent,
	policy *OperationCachePolicy,
	keyDigest, policyDigest, connScopeKey, opKey string,
	startingGen int64,
	now time.Time,
	executionTimeoutMs int,
) {
	// Claim the local singleflight slot BEFORE acquiring the DB lease so a concurrent stale hit
	// on the same replica exits immediately and can never release the winner's DB lease.
	flightKey := "refresh:" + keyDigest
	oc.flightMu.Lock()
	if _, active := oc.inflight[flightKey]; active {
		oc.flightMu.Unlock()
		return
	}
	flight := &operationCacheFlight{done: make(chan struct{})}
	oc.inflight[flightKey] = flight
	oc.flightMu.Unlock()

	clearLocalFlight := func() {
		oc.flightMu.Lock()
		delete(oc.inflight, flightKey)
		oc.flightMu.Unlock()
		close(flight.done)
	}

	// Use atomic DB lease when durable store is wired so only one replica refreshes.
	hasLease := false
	if cacheStore != nil && len(masterKey) > 0 {
		won, err := cacheStore.TryAcquireOperationCacheRefreshLease(parentCtx, keyDigest, oc.ownerID, now, now.Add(oc.refreshLeaseTTL))
		// Release only the local slot on lease loss/error because we do not own any DB lease.
		if err != nil || !won {
			clearLocalFlight()
			return
		}
		hasLease = true
	}

	// Detach from parent cancellation so the refresh survives caller completion while keeping trace lineage.
	detachedCtx := trace.ContextWithSpanContext(context.WithoutCancel(parentCtx), trace.SpanContextFromContext(parentCtx))
	refreshCtx, cancel := context.WithTimeout(detachedCtx, oc.refreshLeaseTTL)
	oc.refreshWG.Add(1)
	go func() {
		defer oc.refreshWG.Done()
		defer cancel()
		defer clearLocalFlight()
		// Release the DB lease only from the goroutine that acquired it.
		if hasLease {
			defer func() {
				_ = cacheStore.ReleaseOperationCacheRefreshLease(context.WithoutCancel(refreshCtx), keyDigest, oc.ownerID)
			}()
		}
		// Start a dedicated child span so background latency is never attached to an ended parent span.
		refreshCtx, refreshSpan := otel.Tracer("engine").Start(refreshCtx, "engine.operation_cache.refresh")
		defer refreshSpan.End()
		// Reapply the service's execution policy timeout when configured.
		effectiveTimeoutMs := executionTimeoutMs
		if effectiveTimeoutMs > 0 {
			t := effectiveTimeoutMs
			var cancelExec context.CancelFunc
			refreshCtx, cancelExec, effectiveTimeoutMs = contextWithExecutionPolicyTimeout(refreshCtx, &t, refreshSpan)
			defer cancelExec()
		}
		// Re-check bucket authorization before refreshing so revoked callers never refresh stale data.
		if err := authorizeRuntimeBucketBeforeReplay(refreshCtx, identity); err != nil {
			return
		}
		// Never refresh using passthrough secret overrides.
		if hasPassthroughCredentialOverrides(rawCredentials) {
			return
		}
		// Re-resolve credentials from raw inputs so revoked OAuth/secret connections abort the background refresh.
		freshCreds, freshVals, credErr := prepareResolvedProviderCredentials(refreshCtx, identity, match, obj, rawCredentials)
		if credErr != nil {
			return
		}
		// Recompute cache key and scope against freshly resolved credentials and bucket values so
		// rotated tokens/secrets/resources never overwrite an entry belonging to the old identity.
		callerPrincipal := resolveOperationCacheCallerPrincipal(refreshCtx, identity, "")
		newKeyDigest, newPolicyDigest, newConnScopeKey, stillCacheable := ComputeOperationCacheKey(OperationCacheKeyInput{
			AccountID:       identity.AccountID,
			AppFamilyID:     identity.AppFamilyID,
			AppID:           identity.AppID,
			ServiceID:       match.service.ID,
			EndpointID:      match.endpoint.ID,
			ContractDigest:  policy.ContractDigest,
			Policy:          policy,
			Identity:        identity,
			CallerPrincipal: callerPrincipal,
			AuthConfigs:     match.service.AuthConfigs,
			Credentials:     freshCreds,
			BucketValues:    freshVals,
			Environment:     canonicalEnv,
			Params:          params,
			Pagination:      pagination,
		})
		if !stillCacheable || newKeyDigest != keyDigest || newConnScopeKey != connScopeKey || newPolicyDigest != policyDigest {
			return
		}
		rlCtx, rlErr := contextWithProviderRateLimitIdentity(refreshCtx, identity.AccountID, freshCreds)
		if rlErr != nil {
			return
		}
		var discardBuf bytes.Buffer
		discard := &operationCacheTeeStream{
			inner:    &bufferResponseStream{buf: &discardBuf},
			maxBytes: oc.maxEntryBytes,
		}
		var audit executionAuditState
		dispatchErr := dispatchResolvedProvider(rlCtx, dispatcher, identity, match, obj, params, freshCreds, freshVals, environment, discard, refreshSpan, &audit, effectiveTimeoutMs)
		// Commit only when dispatch succeeded and produced a finite cacheable response.
		if dispatchErr == nil && discard.Cacheable(audit.providerHTTPStatus) {
			oc.commitCacheEntry(rlCtx, cacheStore, masterKey, identity, match, policy, keyDigest, policyDigest, connScopeKey, opKey, startingGen, audit.providerHTTPStatus, discard.MediaFamily(), discard.buf.Bytes())
		}
	}()
}

// bufferResponseStream captures background refresh output without sending to an already-completed caller stream.
type bufferResponseStream struct {
	buf    *bytes.Buffer
	status atomic.Int32
}

// Send appends background refresh bytes into buf.
func (b *bufferResponseStream) Send(chunk []byte) error {
	_, err := b.buf.Write(chunk)
	return err
}

// SendStatus records the background refresh HTTP status.
func (b *bufferResponseStream) SendStatus(status int) error {
	b.status.Store(int32(status))
	return nil
}

// SendResponseContract records the background refresh response status.
func (b *bufferResponseStream) SendResponseContract(status int, _ string) error {
	b.status.Store(int32(status))
	return nil
}

// invalidateTargetsAfterWrite advances authoritative generations for all affected clearedBy targets
// after a confirmed or ambiguous write. On DB failure, it blocks those scopes locally and preserves
// the write outcome without retrying the provider.
func (oc *OperationCache) invalidateTargetsAfterWrite(
	ctx context.Context,
	connScopeKey string,
	targets []string,
	dispatchErr error,
	providerStatus int,
) {
	if len(targets) == 0 || connScopeKey == "" {
		return
	}
	// Confirmed success (2xx/3xx) OR ambiguous/transport failure (ctx err, dispatch error, 5xx) must invalidate.
	// Definite client rejections (4xx with nil transport error) did not mutate provider state.
	confirmedSuccess := dispatchErr == nil && providerStatus >= 200 && providerStatus < 400
	ambiguousFailure := ctx.Err() != nil || dispatchErr != nil || providerStatus >= 500
	if !confirmedSuccess && !ambiguousFailure {
		return
	}

	// Evict matching local memory entries immediately before acknowledging the write.
	for _, targetOp := range targets {
		oc.ApplyInvalidationEvent(connScopeKey, targetOp, 0)
	}

	cacheStore, _, publish := oc.resolveStoreAndKey(ctx)
	if cacheStore == nil {
		return
	}
	invCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	bumped, err := cacheStore.AdvanceOperationCacheGeneration(invCtx, connScopeKey, targets)
	// Preserve the write outcome without retrying the provider; block affected scopes locally instead.
	if err != nil {
		slog.WarnContext(ctx, "Operation cache invalidation failed; blocking affected scopes locally",
			slog.String("connection_scope_key", connScopeKey), slog.Any("error", err))
		for _, targetOp := range targets {
			oc.BlockScope(connScopeKey, targetOp)
		}
		return
	}
	// Advance local floors, reconcile any prior local block, and broadcast peer notifications after durable commit.
	for targetOp, newGen := range bumped {
		oc.ApplyInvalidationEvent(connScopeKey, targetOp, newGen)
		// Clear local invalidation blocks once the authoritative DB generation bump succeeds.
		oc.UnblockScope(connScopeKey, targetOp)
		if publish != nil {
			publish(OperationCacheInvalidationEvent{
				ConnectionScopeKey: connScopeKey,
				OperationKey:       targetOp,
				NewGeneration:      newGen,
			})
		}
	}
}
