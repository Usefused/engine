package auth

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

var (
	ErrUnauthorized = errors.New("unauthorized: invalid app token")
)

type TokenValidator interface {
	// Validate resolves the immutable app and its family from one token lookup.
	// Control-plane credentials do not cross this runtime boundary; only a token
	// issued for the selected app's family is accepted.
	Validate(ctx context.Context, appID uuid.UUID, token string) (RuntimeIdentity, error)
}

type AppAuthorizer interface {
	AuthorizeApp(context.Context, uuid.UUID, string) (*store.AuthProjection, error)
}

// RuntimeIdentity carries only safe identity metadata from authorization into
// execution receipts and Engine-owned credential selection. TokenID is an
// opaque database identity; bearer values, hashes, and user-auth selectors
// remain inside their dedicated authorization and persistence boundaries.
type RuntimeIdentity struct {
	// OAuthGrantID allows a rotated credential to retire only its own transport session.
	OAuthGrantID   uuid.UUID
	RecoveryOrigin *store.ExecutionRecoveryOrigin
	AccountID      uuid.UUID
	AppFamilyID    uuid.UUID
	AppID          uuid.UUID
	TokenID        uuid.UUID
	PrincipalID    uuid.UUID
	AppVersion     string
	Kind           store.AppKind
	// HostedMCP is the immutable entitlement for SDK kind versions exposed over MCP.
	HostedMCP   bool
	Status      store.AppStatus
	TokenPolicy store.AppTokenPolicy
	BindingMode store.AppTokenBindingMode
	// The validator builds this immutable set once so every tool dispatch does
	// not linearly scan the persisted wire-order slice.
	allowedOperations map[string]struct{}
}

const (
	tokenCacheTTL         = 30 * time.Second
	tokenCacheLoadTimeout = 5 * time.Second
)

type tokenCacheResult string

const (
	tokenCacheResultBypass    tokenCacheResult = "bypass"
	tokenCacheResultHit       tokenCacheResult = "hit"
	tokenCacheResultMiss      tokenCacheResult = "miss"
	tokenCacheResultCoalesced tokenCacheResult = "coalesced"
	tokenCacheResultAttribute                  = "auth.cache.result"
)

type tokenCacheKey struct {
	appID       uuid.UUID
	tokenDigest [sha256.Size]byte
}

type tokenCacheEntry struct {
	identity  RuntimeIdentity
	expiresAt time.Time
	cacheID   uint64
}

type tokenCacheExpiry struct {
	key       tokenCacheKey
	expiresAt time.Time
	cacheID   uint64
}

type tokenCacheExpiryHeap []tokenCacheExpiry

func (h tokenCacheExpiryHeap) Len() int           { return len(h) }
func (h tokenCacheExpiryHeap) Less(i, j int) bool { return h[i].expiresAt.Before(h[j].expiresAt) }
func (h tokenCacheExpiryHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *tokenCacheExpiryHeap) Push(value any)    { *h = append(*h, value.(tokenCacheExpiry)) }
func (h *tokenCacheExpiryHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

type tokenLoad struct {
	done       chan struct{}
	identity   RuntimeIdentity
	err        error
	generation uint64
}

type tokenCacheLookup struct {
	identity RuntimeIdentity
	load     *tokenLoad
	hit      bool
	leader   bool
}

// CachedTokenValidator keeps the runtime authorization cache behind the same
// validator used by every SDK and MCP execution path.
type CachedTokenValidator struct {
	store AppAuthorizer
	now   func() time.Time

	mu                  sync.Mutex
	entries             map[tokenCacheKey]tokenCacheEntry
	keysByToken         map[uuid.UUID]map[tokenCacheKey]struct{}
	keysByApp           map[uuid.UUID]map[tokenCacheKey]struct{}
	keysByFamily        map[uuid.UUID]map[tokenCacheKey]struct{}
	loads               map[tokenCacheKey]*tokenLoad
	expiries            tokenCacheExpiryHeap
	cacheID             uint64
	invalidationID      uint64
	invalidations       map[uuid.UUID]uint64
	appInvalidations    map[uuid.UUID]uint64
	familyInvalidations map[uuid.UUID]uint64
}

// NewTokenValidator constructs a runtime token cache backed by the wall clock.
func NewTokenValidator(s AppAuthorizer) *CachedTokenValidator {
	return newTokenValidator(s, time.Now)
}

// newTokenValidator initializes cache maps and invalidation epoch trackers with an injectable clock.
func newTokenValidator(s AppAuthorizer, now func() time.Time) *CachedTokenValidator {
	return &CachedTokenValidator{
		store: s, now: now, entries: make(map[tokenCacheKey]tokenCacheEntry),
		keysByToken:         make(map[uuid.UUID]map[tokenCacheKey]struct{}),
		keysByApp:           make(map[uuid.UUID]map[tokenCacheKey]struct{}),
		keysByFamily:        make(map[uuid.UUID]map[tokenCacheKey]struct{}),
		loads:               make(map[tokenCacheKey]*tokenLoad),
		invalidations:       make(map[uuid.UUID]uint64),
		appInvalidations:    make(map[uuid.UUID]uint64),
		familyInvalidations: make(map[uuid.UUID]uint64),
	}
}

// Validate keeps OAuth revocation and live user permissions on the database path.
func (v *CachedTokenValidator) Validate(ctx context.Context, appID uuid.UUID, token string) (RuntimeIdentity, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.auth.app_token.validate")
	defer span.End()

	token = strings.TrimSpace(token)
	// Empty credentials cannot enter either authorization path.
	if token == "" {
		span.SetAttributes(attribute.String(tokenCacheResultAttribute, string(tokenCacheResultBypass)))
		return RuntimeIdentity{}, ErrUnauthorized
	}

	key := tokenCacheKey{appID: appID, tokenDigest: digestToken(token)}
	// OAuth disconnect, refresh expiry, and RBAC changes must apply on the next execution.
	if strings.HasPrefix(token, "foat_") || strings.HasPrefix(token, "frt_") {
		identity, _, err := v.load(ctx, key)
		span.SetAttributes(attribute.String(tokenCacheResultAttribute, string(tokenCacheResultBypass)))
		return identity, err
	}
	identity, result, err := v.validateKey(ctx, key)
	span.SetAttributes(attribute.String(tokenCacheResultAttribute, string(result)))
	return identity, err
}

func (v *CachedTokenValidator) validateKey(ctx context.Context, key tokenCacheKey) (RuntimeIdentity, tokenCacheResult, error) {
	lookup := v.acquire(key)
	if lookup.hit {
		return lookup.identity, tokenCacheResultHit, nil
	}
	if !lookup.leader {
		return waitForTokenLoad(ctx, lookup.load, tokenCacheResultCoalesced)
	}
	// A shared lookup must outlive any one caller, but remains tightly bounded
	// so a broken database cannot leak authorization goroutines.
	go v.loadAndFinish(context.WithoutCancel(ctx), key, lookup.load)
	return waitForTokenLoad(ctx, lookup.load, tokenCacheResultMiss)
}

func (v *CachedTokenValidator) acquire(key tokenCacheKey) tokenCacheLookup {
	now := v.now()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepExpiredLocked(now)
	// Return a cloned cached identity only while its expiry remains in the future.
	if entry, ok := v.entries[key]; ok {
		if now.Before(entry.expiresAt) {
			return tokenCacheLookup{identity: cloneRuntimeIdentity(entry.identity), hit: true}
		}
		v.removeEntryLocked(key, entry.identity)
	}
	if load, ok := v.loads[key]; ok {
		return tokenCacheLookup{load: load}
	}
	load := &tokenLoad{done: make(chan struct{}), generation: v.invalidationID}
	v.loads[key] = load
	return tokenCacheLookup{load: load, leader: true}
}

func (v *CachedTokenValidator) loadAndFinish(ctx context.Context, key tokenCacheKey, load *tokenLoad) {
	loadCtx, cancel := context.WithTimeout(ctx, tokenCacheLoadTimeout)
	defer cancel()
	identity, expiresAt, err := v.load(loadCtx, key)
	v.finishLoad(key, load, identity, expiresAt, err)
}

// load projects the database's current runtime authority, including the OAuth rotation family.
func (v *CachedTokenValidator) load(ctx context.Context, key tokenCacheKey) (RuntimeIdentity, time.Time, error) {
	// PostgreSQL stores the portable hex encoding, while the hot in-memory path
	// keeps the fixed-size digest to avoid allocating a string on every hit.
	tokenHash := hex.EncodeToString(key.tokenDigest[:])
	projection, err := v.store.AuthorizeApp(ctx, key.appID, tokenHash)
	if err != nil {
		return RuntimeIdentity{}, time.Time{}, ErrUnauthorized
	}
	identity := RuntimeIdentity{
		OAuthGrantID: projection.OAuthGrantID,
		AccountID:    projection.AccountID, AppFamilyID: projection.AppFamilyID,
		AppID: projection.AppID, TokenID: projection.TokenID, PrincipalID: projection.PrincipalID, AppVersion: projection.Version,
		Kind: projection.Kind, HostedMCP: projection.HostedMCP, Status: projection.AppStatus, TokenPolicy: projection.TokenPolicy,
		BindingMode: projection.BindingMode,
	}
	if !projection.TokenPolicy.IsUnrestricted() {
		identity.allowedOperations = make(map[string]struct{}, len(projection.TokenPolicy.AllowedOperations))
		for _, operation := range projection.TokenPolicy.AllowedOperations {
			identity.allowedOperations[operation] = struct{}{}
		}
	}
	expiresAt := v.now().Add(tokenCacheTTL)
	if projection.TokenPolicy.ExpiresAt != nil && projection.TokenPolicy.ExpiresAt.Before(expiresAt) {
		expiresAt = *projection.TokenPolicy.ExpiresAt
	}
	if !v.now().Before(expiresAt) {
		return RuntimeIdentity{}, time.Time{}, ErrUnauthorized
	}
	return identity, expiresAt, nil
}

// finishLoad commits or poisons a coalesced authorization load against token, app, and family epochs.
func (v *CachedTokenValidator) finishLoad(key tokenCacheKey, load *tokenLoad, identity RuntimeIdentity, expiresAt time.Time, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	// Any token, app-version, or family invalidation committed after this lookup
	// began makes its snapshot stale. Poison only matching results so unrelated
	// callers do not retry PostgreSQL.
	if v.isStaleLoadLocked(identity, load.generation) {
		identity, err = RuntimeIdentity{}, ErrUnauthorized
	}
	load.identity, load.err = cloneRuntimeIdentity(identity), err
	// Never cache failed or zero-token projections.
	if err == nil && identity.TokenID != uuid.Nil {
		v.addEntryLocked(key, tokenCacheEntry{identity: cloneRuntimeIdentity(identity), expiresAt: expiresAt})
	}
	delete(v.loads, key)
	v.cleanupInvalidationsLocked()
	close(load.done)
}

// isStaleLoadLocked reports whether any token, app-version, or family invalidation
// epoch advanced after a concurrent database snapshot started.
func (v *CachedTokenValidator) isStaleLoadLocked(identity RuntimeIdentity, loadGeneration uint64) bool {
	// Token-level revocation supersedes any in-flight authorization read for that token.
	if identity.TokenID != uuid.Nil && v.invalidations[identity.TokenID] > loadGeneration {
		return true
	}
	// Version deactivation supersedes in-flight reads pinned to that exact app version.
	if identity.AppID != uuid.Nil && v.appInvalidations[identity.AppID] > loadGeneration {
		return true
	}
	// Family archive supersedes in-flight reads belonging to any version in that family.
	if identity.AppFamilyID != uuid.Nil && v.familyInvalidations[identity.AppFamilyID] > loadGeneration {
		return true
	}
	return false
}

func waitForTokenLoad(ctx context.Context, load *tokenLoad, result tokenCacheResult) (RuntimeIdentity, tokenCacheResult, error) {
	select {
	case <-ctx.Done():
		return RuntimeIdentity{}, result, ctx.Err()
	case <-load.done:
		return cloneRuntimeIdentity(load.identity), result, load.err
	}
}

// addEntryLocked stores a cached entry and registers reverse indexes for token, app, and family eviction.
func (v *CachedTokenValidator) addEntryLocked(key tokenCacheKey, entry tokenCacheEntry) {
	// Replace any existing index memberships before overwriting so reverse maps never leak stale keys.
	if existing, ok := v.entries[key]; ok {
		v.removeEntryLocked(key, existing.identity)
	}
	v.cacheID++
	entry.cacheID = v.cacheID
	v.entries[key] = entry
	heap.Push(&v.expiries, tokenCacheExpiry{key: key, expiresAt: entry.expiresAt, cacheID: entry.cacheID})
	addKeyIndexEntry(v.keysByToken, entry.identity.TokenID, key)
	addKeyIndexEntry(v.keysByApp, entry.identity.AppID, key)
	addKeyIndexEntry(v.keysByFamily, entry.identity.AppFamilyID, key)
}

// addKeyIndexEntry adds one cache key to a reverse index when the owner ID is populated.
func addKeyIndexEntry(index map[uuid.UUID]map[tokenCacheKey]struct{}, ownerID uuid.UUID, key tokenCacheKey) {
	// Skip zero UUIDs so unpopulated optional fields never collide into one bucket.
	if ownerID == uuid.Nil {
		return
	}
	keys := index[ownerID]
	// Allocate the reverse-index bucket lazily on the first cached entry for this owner.
	if keys == nil {
		keys = make(map[tokenCacheKey]struct{})
		index[ownerID] = keys
	}
	keys[key] = struct{}{}
}

// removeKeyIndexEntry deletes one cache key from a reverse index and prunes empty sets.
func removeKeyIndexEntry(index map[uuid.UUID]map[tokenCacheKey]struct{}, ownerID uuid.UUID, key tokenCacheKey) {
	// Skip zero UUIDs matching addKeyIndexEntry.
	if ownerID == uuid.Nil {
		return
	}
	keys := index[ownerID]
	delete(keys, key)
	// Prune empty sets so revoked owners do not retain map allocations.
	if len(keys) == 0 {
		delete(index, ownerID)
	}
}

// evictIndexLocked evicts every cached entry currently indexed under ownerID and records its epoch.
func (v *CachedTokenValidator) evictIndexLocked(index map[uuid.UUID]map[tokenCacheKey]struct{}, epochs map[uuid.UUID]uint64, ownerID uuid.UUID) int {
	v.invalidationID++
	// Record the new epoch even if no entry is cached so in-flight loads cannot repopulate stale rows.
	if ownerID != uuid.Nil {
		epochs[ownerID] = v.invalidationID
	}
	keys := index[ownerID]
	invalidated := len(keys)
	// Snapshot keys before removing each entry from all three reverse indexes cleanly.
	toRemove := make([]tokenCacheKey, 0, invalidated)
	for key := range keys {
		toRemove = append(toRemove, key)
	}
	for _, key := range toRemove {
		// Remove full entry links when present, or drop orphaned index keys if already swept.
		if entry, ok := v.entries[key]; ok {
			v.removeEntryLocked(key, entry.identity)
		} else {
			delete(keys, key)
		}
	}
	delete(index, ownerID)
	v.cleanupInvalidationsLocked()
	return invalidated
}

// InvalidateToken evicts only the revoked token across every immutable app
// version. The TTL remains a fallback for a missed invalidation message.
func (v *CachedTokenValidator) InvalidateToken(tokenID uuid.UUID) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.evictIndexLocked(v.keysByToken, v.invalidations, tokenID)
}

// InvalidateApp evicts every cached token identity bound to a deactivated app
// version and advances its epoch so concurrent in-flight loads cannot repopulate it.
func (v *CachedTokenValidator) InvalidateApp(appID uuid.UUID) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.evictIndexLocked(v.keysByApp, v.appInvalidations, appID)
}

// InvalidateAppFamily evicts every cached token identity bound to an archived app
// family and advances its epoch so concurrent in-flight loads cannot repopulate it.
func (v *CachedTokenValidator) InvalidateAppFamily(familyID uuid.UUID) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.evictIndexLocked(v.keysByFamily, v.familyInvalidations, familyID)
}

// sweepExpiredLocked pops entries whose TTL elapsed and removes matching reverse-index links.
func (v *CachedTokenValidator) sweepExpiredLocked(now time.Time) {
	for len(v.expiries) > 0 && !now.Before(v.expiries[0].expiresAt) {
		expired := heap.Pop(&v.expiries).(tokenCacheExpiry)
		entry, ok := v.entries[expired.key]
		// Exact invalidation leaves a harmless heap tombstone. The insertion ID
		// prevents it from removing a newer replacement with the same expiry.
		if ok && entry.cacheID == expired.cacheID {
			v.removeEntryLocked(expired.key, entry.identity)
		}
	}
}

// cleanupInvalidationsLocked drops epoch markers no longer needed by any active in-flight load.
func (v *CachedTokenValidator) cleanupInvalidationsLocked() {
	// With no active loads, no in-flight snapshot can observe prior epochs.
	if len(v.loads) == 0 {
		clear(v.invalidations)
		clear(v.appInvalidations)
		clear(v.familyInvalidations)
		return
	}
	oldest := v.invalidationID
	for _, load := range v.loads {
		// Retain epochs back to the earliest in-flight load so racing commits stay fenced.
		if load.generation < oldest {
			oldest = load.generation
		}
	}
	pruneEpochsLocked(v.invalidations, oldest)
	pruneEpochsLocked(v.appInvalidations, oldest)
	pruneEpochsLocked(v.familyInvalidations, oldest)
}

// pruneEpochsLocked deletes invalidation epochs older than or equal to the oldest active load.
func pruneEpochsLocked(epochs map[uuid.UUID]uint64, oldest uint64) {
	for id, generation := range epochs {
		// Any epoch at or before the oldest active load can no longer affect in-flight writes.
		if generation <= oldest {
			delete(epochs, id)
		}
	}
}

// removeEntryLocked removes one cache entry and cleans all three reverse indexes.
func (v *CachedTokenValidator) removeEntryLocked(key tokenCacheKey, identity RuntimeIdentity) {
	delete(v.entries, key)
	removeKeyIndexEntry(v.keysByToken, identity.TokenID, key)
	removeKeyIndexEntry(v.keysByApp, identity.AppID, key)
	removeKeyIndexEntry(v.keysByFamily, identity.AppFamilyID, key)
}

func cloneRuntimeIdentity(identity RuntimeIdentity) RuntimeIdentity {
	identity.TokenPolicy.AllowedOperations = append([]string(nil), identity.TokenPolicy.AllowedOperations...)
	if identity.TokenPolicy.ExpiresAt != nil {
		expiresAt := *identity.TokenPolicy.ExpiresAt
		identity.TokenPolicy.ExpiresAt = &expiresAt
	}
	return identity
}

// AllowsOperation applies the token's deny-all-except rule. App-version scope
// is checked separately, so this helper cannot grant an unselected operation.
func (identity RuntimeIdentity) AllowsOperation(operation string) bool {
	if identity.TokenPolicy.IsUnrestricted() {
		return true
	}
	if identity.allowedOperations != nil {
		_, allowed := identity.allowedOperations[operation]
		return allowed
	}
	return identity.TokenPolicy.AllowsOperation(operation)
}

func HashToken(token string) string {
	hash := digestToken(token)
	return hex.EncodeToString(hash[:])
}

func digestToken(token string) [sha256.Size]byte {
	return sha256.Sum256([]byte(token))
}
