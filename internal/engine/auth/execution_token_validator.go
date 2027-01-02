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
	// ErrExecutionTokenUnauthorized is returned on every missing, invalid, expired, or revoked execution token.
	ErrExecutionTokenUnauthorized = errors.New("unauthorized: invalid execution token")
)

const (
	executionTokenCacheTTL         = 30 * time.Second
	executionTokenCacheLoadTimeout = 5 * time.Second
)

// tokenCacheResult enumerates bounded OpenTelemetry cache outcome values for token validation.
type tokenCacheResult string

const (
	tokenCacheResultBypass    tokenCacheResult = "bypass"
	tokenCacheResultHit       tokenCacheResult = "hit"
	tokenCacheResultMiss      tokenCacheResult = "miss"
	tokenCacheResultCoalesced tokenCacheResult = "coalesced"
	tokenCacheResultAttribute                  = "auth.cache.result"
)

// HashToken returns the canonical lowercase hex SHA-256 digest of a raw bearer token.
func HashToken(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

// ExecutionTokenAuthorizer is the narrow persistence boundary required by CachedExecutionTokenValidator.
type ExecutionTokenAuthorizer interface {
	AuthorizeToken(ctx context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error)
}

// ExecutionTokenValidator authenticates one workspace execution token (root or depth-1 substitute).
type ExecutionTokenValidator interface {
	ValidateExecutionToken(ctx context.Context, token string) (ExecutionTokenIdentity, error)
}

// ExecutionTokenIdentity holds secret-free runtime authority derived from an active execution token
// (static opaque credential or minted Ed25519 JWT) alongside its parent and Grant ceilings for
// 3-tier shared quota accounting, instant-kill fencing, and actor-isolated idempotency.
type ExecutionTokenIdentity struct {
	TokenID                  uuid.UUID
	ParentTokenID            *uuid.UUID
	PrincipalID              uuid.UUID
	PolicyID                 *uuid.UUID
	GrantID                  *uuid.UUID
	GrantRev                 int64
	GrantRateLimitRPM        *int
	GrantConcurrencyLimit    *int
	VerifiedActorFingerprint string
	IsMintedJWT              bool
	Name                     string
	DefaultBucketID          *uuid.UUID
	ServiceBuckets           map[string]uuid.UUID
	WebhookBuckets           map[string]uuid.UUID
	AllowedOperations        []string
	VersionPins              map[string]string
	AllowedEvents            []string
	AllowedTransports        []string
	BindingMode              store.ExecutionTokenBindingMode
	Bindings                 []store.ExecutionTokenBinding
	CanDelegate              bool
	MaxChildTTLSec           *int
	RateLimitRPM             *int
	ConcurrencyLimit         *int
	ExpiresAt                *time.Time
	ParentExpiresAt          *time.Time
	ParentRateLimitRPM       *int
	ParentConcurrencyLimit   *int

	// Precomputed O(1) authorization lookup sets built once per load.
	allowedOpsExact    map[string]struct{}
	allowedOpWildcards map[string]struct{}
	allowedEventsExact map[string]struct{}
	allowedEventWilds  map[string]struct{}
	allowedTransports  map[string]struct{}
}

// AllowsOperation reports whether the identity grants the requested flat-catalog operation.
func (id ExecutionTokenIdentity) AllowsOperation(operation string) bool {
	normalized, err := normalizeFlatOperation(operation)
	// Reject malformed operation identifiers fail-closed.
	if err != nil {
		return false
	}
	// Fast-path exact match before checking surface and base-service wildcard grants.
	if _, ok := id.allowedOpsExact[normalized]; ok {
		return true
	}
	target, _, _ := strings.Cut(normalized, ":")
	// Direct target or surface wildcard match (e.g. "stripe:*" for primary ops, or "stripe/mcp:*" for MCP ops).
	if _, wild := id.allowedOpWildcards[target]; wild {
		return true
	}
	// A base-service wildcard ("stripe:*") also authorizes surface-qualified "/mcp" and "/a2a" operations on that service.
	if baseTarget, _, hasSurface, ok := SplitOperationTarget(target); ok && hasSurface {
		_, baseWild := id.allowedOpWildcards[baseTarget]
		return baseWild
	}
	return false
}

// AllowsEvent reports whether the identity grants the requested flat-catalog webhook event.
func (id ExecutionTokenIdentity) AllowsEvent(event string) bool {
	normalized, err := normalizeFlatEvent(event)
	// Reject malformed event identifiers fail-closed.
	if err != nil {
		return false
	}
	// Fast-path exact match before checking source-level wildcard grants.
	if _, ok := id.allowedEventsExact[normalized]; ok {
		return true
	}
	source, _, _ := strings.Cut(normalized, ":")
	_, wild := id.allowedEventWilds[source]
	return wild
}

// AllowsTransport reports whether the identity is authorized on the requested runtime transport.
func (id ExecutionTokenIdentity) AllowsTransport(transport string) bool {
	_, ok := id.allowedTransports[strings.ToLower(strings.TrimSpace(transport))]
	return ok
}

// tightestQuotaCeiling returns a defensive copy of the smallest positive quota ceiling across token, parent, and Grant limits.
func tightestQuotaCeiling(limits ...*int) *int {
	var minVal *int
	for _, limit := range limits {
		// Ignore unset or non-positive entries so absent per-token overrides never mask an active parent or Grant ceiling.
		if limit == nil || *limit <= 0 {
			continue
		}
		// Keep the tightest positive ceiling found across all tiers.
		if minVal == nil || *limit < *minVal {
			copied := *limit
			minVal = &copied
		}
	}
	return minVal
}

// ToExecutionToken projects the validated identity back into a store.ExecutionToken for narrowing checks.
func (id ExecutionTokenIdentity) ToExecutionToken() store.ExecutionToken {
	cloned := cloneExecutionTokenIdentity(id)
	var grantRev *int64
	// Preserve Grant revision lineage when the identity originates from an Execution Grant.
	if cloned.GrantID != nil && cloned.GrantRev > 0 {
		revCopy := cloned.GrantRev
		grantRev = &revCopy
	}
	return store.ExecutionToken{
		ID:                       cloned.TokenID,
		Name:                     cloned.Name,
		PolicyID:                 cloned.PolicyID,
		GrantID:                  cloned.GrantID,
		GrantRev:                 grantRev,
		ParentTokenID:            cloned.ParentTokenID,
		PrincipalID:              cloned.PrincipalID,
		DefaultBucketID:          cloned.DefaultBucketID,
		ServiceBuckets:           cloned.ServiceBuckets,
		WebhookBuckets:           cloned.WebhookBuckets,
		AllowedOperations:        cloned.AllowedOperations,
		VersionPins:              cloned.VersionPins,
		AllowedEvents:            cloned.AllowedEvents,
		AllowedTransports:        cloned.AllowedTransports,
		BindingMode:              cloned.BindingMode,
		VerifiedActorFingerprint: cloned.VerifiedActorFingerprint,
		CanDelegate:              cloned.CanDelegate,
		MaxChildTTLSec:           cloned.MaxChildTTLSec,
		// Fold effective token, parent, and Grant ceilings so substitute narrowing rejects widening a Grant-only cap.
		RateLimitRPM:     tightestQuotaCeiling(cloned.RateLimitRPM, cloned.ParentRateLimitRPM, cloned.GrantRateLimitRPM),
		ConcurrencyLimit: tightestQuotaCeiling(cloned.ConcurrencyLimit, cloned.ParentConcurrencyLimit, cloned.GrantConcurrencyLimit),
		ExpiresAt:        cloned.ExpiresAt,
	}
}

type executionTokenDigest [sha256.Size]byte

type executionTokenCacheEntry struct {
	identity  ExecutionTokenIdentity
	expiresAt time.Time
	cacheID   uint64
}

type executionTokenExpiry struct {
	digest    executionTokenDigest
	expiresAt time.Time
	cacheID   uint64
}

type executionTokenExpiryHeap []executionTokenExpiry

// Len returns the number of scheduled expiry entries in the min-heap.
func (h executionTokenExpiryHeap) Len() int { return len(h) }

// Less orders earlier expirations to the root of the heap.
func (h executionTokenExpiryHeap) Less(i, j int) bool { return h[i].expiresAt.Before(h[j].expiresAt) }

// Swap exchanges two heap elements in place.
func (h executionTokenExpiryHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

// Push appends one expiry entry to the heap slice.
func (h *executionTokenExpiryHeap) Push(value any) { *h = append(*h, value.(executionTokenExpiry)) }

// Pop removes and returns the last element from the heap slice.
func (h *executionTokenExpiryHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

type executionTokenLoad struct {
	done       chan struct{}
	identity   ExecutionTokenIdentity
	err        error
	generation uint64
}

type executionTokenLookup struct {
	identity ExecutionTokenIdentity
	load     *executionTokenLoad
	hit      bool
	leader   bool
}

// CachedExecutionTokenValidator caches active execution tokens keyed solely by SHA-256 digest
// and maintains secondary byToken, byParent, and byGrant indexes so token, parent, or Grant revocation
// immediately evicts all affected root and depth-1 substitute credentials.
type CachedExecutionTokenValidator struct {
	authorizer ExecutionTokenAuthorizer
	now        func() time.Time
	ttl        time.Duration

	mu                 sync.Mutex
	entries            map[executionTokenDigest]executionTokenCacheEntry
	byToken            map[uuid.UUID]executionTokenDigest
	byParent           map[uuid.UUID]map[executionTokenDigest]struct{}
	byGrant            map[uuid.UUID]map[executionTokenDigest]struct{}
	loads              map[executionTokenDigest]*executionTokenLoad
	expiries           executionTokenExpiryHeap
	cacheID            uint64
	invalidationID     uint64
	invalidations      map[uuid.UUID]uint64
	grantInvalidations map[uuid.UUID]uint64
	grantMinRev        map[uuid.UUID]int64
}

// NewExecutionTokenValidator creates a production digest-keyed execution token validator with a 30s max TTL.
func NewExecutionTokenValidator(authorizer ExecutionTokenAuthorizer) *CachedExecutionTokenValidator {
	return NewExecutionTokenValidatorWithClock(authorizer, time.Now, executionTokenCacheTTL)
}

// NewExecutionTokenValidatorWithClock constructs a validator with an injectable clock and bounded TTL for deterministic tests.
func NewExecutionTokenValidatorWithClock(authorizer ExecutionTokenAuthorizer, now func() time.Time, ttl time.Duration) *CachedExecutionTokenValidator {
	// Fall back to system clock when callers omit a custom test clock.
	if now == nil {
		now = time.Now
	}
	// Clamp cache TTL strictly within (0, 30s] so revoked tokens remain bounded even during broker outages.
	if ttl <= 0 || ttl > executionTokenCacheTTL {
		ttl = executionTokenCacheTTL
	}
	return &CachedExecutionTokenValidator{
		authorizer:         authorizer,
		now:                now,
		ttl:                ttl,
		entries:            make(map[executionTokenDigest]executionTokenCacheEntry),
		byToken:            make(map[uuid.UUID]executionTokenDigest),
		byParent:           make(map[uuid.UUID]map[executionTokenDigest]struct{}),
		byGrant:            make(map[uuid.UUID]map[executionTokenDigest]struct{}),
		loads:              make(map[executionTokenDigest]*executionTokenLoad),
		invalidations:      make(map[uuid.UUID]uint64),
		grantInvalidations: make(map[uuid.UUID]uint64),
		grantMinRev:        make(map[uuid.UUID]int64),
	}
}

// ValidateExecutionToken authenticates a bearer execution token with singleflight coalescing,
// parent-aware generation fencing, and bounded TTL caching.
func (v *CachedExecutionTokenValidator) ValidateExecutionToken(ctx context.Context, token string) (ExecutionTokenIdentity, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.auth.execution_token.validate")
	defer span.End()

	trimmed := strings.TrimSpace(token)
	// Reject blank credentials or unconfigured stores fail-closed without touching caches.
	if trimmed == "" || v == nil || v.authorizer == nil {
		span.SetAttributes(attribute.String(tokenCacheResultAttribute, string(tokenCacheResultBypass)))
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}

	digest := executionTokenDigest(sha256.Sum256([]byte(trimmed)))
	identity, result, err := v.validateDigest(ctx, digest)
	// Record only cache hit/miss/coalesced classification; never record tokens, hashes, or allowlists.
	span.SetAttributes(attribute.String(tokenCacheResultAttribute, string(result)))
	return identity, err
}

// validateDigest executes cache lookup, singleflight leader election, or follower wait for one digest.
func (v *CachedExecutionTokenValidator) validateDigest(ctx context.Context, digest executionTokenDigest) (ExecutionTokenIdentity, tokenCacheResult, error) {
	lookup := v.acquire(digest)
	// Serve valid unexpired entries straight from memory.
	if lookup.hit {
		return lookup.identity, tokenCacheResultHit, nil
	}
	// Followers share the in-flight leader query without multiplying DB load.
	if !lookup.leader {
		return waitForExecutionTokenLoad(ctx, lookup.load, tokenCacheResultCoalesced)
	}
	// Detach leader cancellation so one aborted caller cannot starve coalesced peers while still bounding DB time.
	go v.loadAndFinish(context.WithoutCancel(ctx), digest, lookup.load)
	return waitForExecutionTokenLoad(ctx, lookup.load, tokenCacheResultMiss)
}

// acquire checks the cache under lock, sweeping expired entries and joining or creating an in-flight load.
func (v *CachedExecutionTokenValidator) acquire(digest executionTokenDigest) executionTokenLookup {
	now := v.now()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepExpiredLocked(now)
	if entry, ok := v.entries[digest]; ok {
		// Evict cached Grant-backed entries whose Grant revision lags the live monotonic fence.
		staleGrant := entry.identity.GrantID != nil && entry.identity.GrantRev < v.grantMinRev[*entry.identity.GrantID]
		// Admit cached entries strictly before their computed min(TTL, child, parent) deadline and matching Grant revision.
		if now.Before(entry.expiresAt) && !staleGrant {
			return executionTokenLookup{identity: cloneExecutionTokenIdentity(entry.identity), hit: true}
		}
		v.removeEntryLocked(digest, entry.identity)
	}
	// Join an existing singleflight load for the same digest when one is already active.
	if load, ok := v.loads[digest]; ok {
		return executionTokenLookup{load: load}
	}
	load := &executionTokenLoad{done: make(chan struct{}), generation: v.invalidationID}
	v.loads[digest] = load
	return executionTokenLookup{load: load, leader: true}
}

// loadAndFinish runs the bounded database lookup and completes the singleflight barrier.
func (v *CachedExecutionTokenValidator) loadAndFinish(ctx context.Context, digest executionTokenDigest, load *executionTokenLoad) {
	loadCtx, cancel := context.WithTimeout(ctx, executionTokenCacheLoadTimeout)
	defer cancel()
	identity, expiresAt, err := v.load(loadCtx, digest)
	v.finishLoad(digest, load, identity, expiresAt, err)
}

// load executes the single-JOIN store authorization lookup and caps cache expiry to min(TTL, child, parent).
func (v *CachedExecutionTokenValidator) load(ctx context.Context, digest executionTokenDigest) (ExecutionTokenIdentity, time.Time, error) {
	tokenHash := hex.EncodeToString(digest[:])
	authz, err := v.authorizer.AuthorizeToken(ctx, tokenHash)
	// Collapse all database misses or rejections into ErrExecutionTokenUnauthorized.
	if err != nil || authz == nil || authz.Token.ID == uuid.Nil {
		return ExecutionTokenIdentity{}, time.Time{}, ErrExecutionTokenUnauthorized
	}

	now := v.now()
	expiresAt := now.Add(v.ttl)
	// Cap cache lifetime by the child token's own expiry.
	if authz.Token.ExpiresAt != nil && authz.Token.ExpiresAt.Before(expiresAt) {
		expiresAt = *authz.Token.ExpiresAt
	}
	// Cap cache lifetime by the parent token's expiry so a substitute never outlives its parent in cache.
	if authz.ParentExpiresAt != nil && authz.ParentExpiresAt.Before(expiresAt) {
		expiresAt = *authz.ParentExpiresAt
	}
	// Fail closed if the computed effective expiry is already at or past now.
	if !now.Before(expiresAt) {
		return ExecutionTokenIdentity{}, time.Time{}, ErrExecutionTokenUnauthorized
	}

	identity := buildExecutionTokenIdentity(authz)
	return identity, expiresAt, nil
}

// finishLoad applies the generation fence against both TokenID and ParentTokenID before admitting the cache entry.
func (v *CachedExecutionTokenValidator) finishLoad(digest executionTokenDigest, load *executionTokenLoad, identity ExecutionTokenIdentity, expiresAt time.Time, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	// Any revocation of the token itself OR its parent arriving after load start invalidates this snapshot.
	if err == nil && v.isInvalidatedAfterLocked(identity, load.generation) {
		identity, err = ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	load.identity, load.err = cloneExecutionTokenIdentity(identity), err
	// Cache only authenticated, non-invalidated identities; failures are never cached.
	if err == nil && identity.TokenID != uuid.Nil {
		v.addEntryLocked(digest, executionTokenCacheEntry{
			identity:  cloneExecutionTokenIdentity(identity),
			expiresAt: expiresAt,
		})
	}
	delete(v.loads, digest)
	v.cleanupInvalidationsLocked()
	close(load.done)
}

// isInvalidatedAfterLocked checks whether the token, its parent, or its backing Execution Grant was invalidated after generation.
func (v *CachedExecutionTokenValidator) isInvalidatedAfterLocked(identity ExecutionTokenIdentity, generation uint64) bool {
	// Reject snapshots whose own token was revoked while the DB query was in flight.
	if v.invalidations[identity.TokenID] > generation {
		return true
	}
	// Reject substitute snapshots whose parent was revoked while the DB query was in flight.
	if identity.ParentTokenID != nil && v.invalidations[*identity.ParentTokenID] > generation {
		return true
	}
	// Reject Grant-backed static token snapshots whose Grant was invalidated or revision-bumped mid-flight.
	if identity.GrantID != nil && *identity.GrantID != uuid.Nil {
		if v.grantInvalidations[*identity.GrantID] > generation || identity.GrantRev < v.grantMinRev[*identity.GrantID] {
			return true
		}
	}
	return false
}

// InvalidateToken synchronously evicts tokenID itself AND every cached substitute child indexed under byParent[tokenID].
func (v *CachedExecutionTokenValidator) InvalidateToken(tokenID uuid.UUID) int {
	// Ignore nil UUID invalidations safely.
	if v == nil || tokenID == uuid.Nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	v.invalidationID++
	v.invalidations[tokenID] = v.invalidationID

	evicted := 0
	// Evict the exact token if currently cached.
	if digest, ok := v.byToken[tokenID]; ok {
		if entry, exists := v.entries[digest]; exists {
			v.removeEntryLocked(digest, entry.identity)
			evicted++
		} else {
			delete(v.byToken, tokenID)
		}
	}
	// Evict every cached substitute child whose parent_token_id equals tokenID across all secondary indexes.
	if childDigests, ok := v.byParent[tokenID]; ok {
		toEvict := make([]executionTokenDigest, 0, len(childDigests))
		for childDigest := range childDigests {
			toEvict = append(toEvict, childDigest)
		}
		for _, childDigest := range toEvict {
			if entry, exists := v.entries[childDigest]; exists {
				v.removeEntryLocked(childDigest, entry.identity)
				evicted++
			}
		}
		delete(v.byParent, tokenID)
	}
	v.cleanupInvalidationsLocked()
	return evicted
}

// InvalidateGrant advances the monotonic Grant revision fence and synchronously evicts every cached static root
// and depth-1 substitute token belonging to grantID.
func (v *CachedExecutionTokenValidator) InvalidateGrant(grantID uuid.UUID, minGrantRev int64) int {
	// Ignore nil validators or nil Grant IDs safely.
	if v == nil || grantID == uuid.Nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	v.invalidationID++
	v.grantInvalidations[grantID] = v.invalidationID
	// Advance monotonic Grant revision fence strictly forward so out-of-order peer events cannot downgrade it.
	if minGrantRev > v.grantMinRev[grantID] {
		v.grantMinRev[grantID] = minGrantRev
	}

	evicted := 0
	// Evict every cached static token (root and substitute) associated with grantID.
	if grantDigests, ok := v.byGrant[grantID]; ok {
		toEvict := make([]executionTokenDigest, 0, len(grantDigests))
		for digest := range grantDigests {
			toEvict = append(toEvict, digest)
		}
		for _, digest := range toEvict {
			if entry, exists := v.entries[digest]; exists {
				v.removeEntryLocked(digest, entry.identity)
				evicted++
			}
		}
		delete(v.byGrant, grantID)
	}
	v.cleanupInvalidationsLocked()
	return evicted
}

// addEntryLocked stores one validated entry and updates the expiry heap plus byToken, byParent, and byGrant indexes.
func (v *CachedExecutionTokenValidator) addEntryLocked(digest executionTokenDigest, entry executionTokenCacheEntry) {
	// Clean up any prior entry occupying the same digest before replacing it.
	if prev, exists := v.entries[digest]; exists {
		v.removeEntryLocked(digest, prev.identity)
	}
	v.cacheID++
	entry.cacheID = v.cacheID
	v.entries[digest] = entry
	v.byToken[entry.identity.TokenID] = digest
	// Index substitute tokens under their parent so parent revocation evicts all children in O(children).
	if entry.identity.ParentTokenID != nil && *entry.identity.ParentTokenID != uuid.Nil {
		parentID := *entry.identity.ParentTokenID
		children := v.byParent[parentID]
		// Allocate the per-parent child digest set lazily on first cached substitute.
		if children == nil {
			children = make(map[executionTokenDigest]struct{})
			v.byParent[parentID] = children
		}
		children[digest] = struct{}{}
	}
	// Index Grant-backed static tokens under byGrant so Grant revocation or grant_rev++ evicts all static tokens in O(tokens).
	if entry.identity.GrantID != nil && *entry.identity.GrantID != uuid.Nil {
		grantID := *entry.identity.GrantID
		byG := v.byGrant[grantID]
		// Allocate the per-Grant digest set lazily on first cached Grant-backed static token.
		if byG == nil {
			byG = make(map[executionTokenDigest]struct{})
			v.byGrant[grantID] = byG
		}
		byG[digest] = struct{}{}
	}
	heap.Push(&v.expiries, executionTokenExpiry{
		digest:    digest,
		expiresAt: entry.expiresAt,
		cacheID:   entry.cacheID,
	})
}

// removeEntryLocked removes one entry from the primary cache and all secondary indexes (byToken, byParent, byGrant).
func (v *CachedExecutionTokenValidator) removeEntryLocked(digest executionTokenDigest, identity ExecutionTokenIdentity) {
	delete(v.entries, digest)
	// Only clear byToken if it still points to this exact digest.
	if current, ok := v.byToken[identity.TokenID]; ok && current == digest {
		delete(v.byToken, identity.TokenID)
	}
	// Clean up byParent index entry and prune empty parent buckets to avoid map leaks.
	if identity.ParentTokenID != nil && *identity.ParentTokenID != uuid.Nil {
		parentID := *identity.ParentTokenID
		if children, ok := v.byParent[parentID]; ok {
			delete(children, digest)
			// Remove the parent bucket once its last cached child has been evicted.
			if len(children) == 0 {
				delete(v.byParent, parentID)
			}
		}
	}
	// Clean up byGrant index entry and prune empty Grant buckets to avoid map leaks.
	if identity.GrantID != nil && *identity.GrantID != uuid.Nil {
		grantID := *identity.GrantID
		if byG, ok := v.byGrant[grantID]; ok {
			delete(byG, digest)
			// Remove the Grant bucket once its last cached static token has been evicted.
			if len(byG) == 0 {
				delete(v.byGrant, grantID)
			}
		}
	}
}

// sweepExpiredLocked pops and evicts every heap entry whose expiry has reached or passed now.
func (v *CachedExecutionTokenValidator) sweepExpiredLocked(now time.Time) {
	for len(v.expiries) > 0 && !now.Before(v.expiries[0].expiresAt) {
		expired := heap.Pop(&v.expiries).(executionTokenExpiry)
		entry, ok := v.entries[expired.digest]
		// Compare insertion cacheID so stale heap tombstones cannot evict a newer entry for the same digest.
		if ok && entry.cacheID == expired.cacheID {
			v.removeEntryLocked(expired.digest, entry.identity)
		}
	}
}

// cleanupInvalidationsLocked garbage-collects generation markers no longer needed by any in-flight load.
func (v *CachedExecutionTokenValidator) cleanupInvalidationsLocked() {
	// With zero in-flight loads, no future finishLoad can observe an older generation.
	if len(v.loads) == 0 {
		clear(v.invalidations)
		clear(v.grantInvalidations)
		return
	}
	oldest := v.invalidationID
	for _, load := range v.loads {
		// Retain invalidation fences needed by the oldest active singleflight load.
		if load.generation < oldest {
			oldest = load.generation
		}
	}
	for tokenID, gen := range v.invalidations {
		// Reclaim fences older than or equal to every active load's starting generation.
		if gen <= oldest {
			delete(v.invalidations, tokenID)
		}
	}
	for grantID, gen := range v.grantInvalidations {
		// Reclaim Grant generation fences older than or equal to every active load's starting generation.
		if gen <= oldest {
			delete(v.grantInvalidations, grantID)
		}
	}
}

// waitForExecutionTokenLoad blocks until the shared leader completes or the caller context cancels.
func waitForExecutionTokenLoad(ctx context.Context, load *executionTokenLoad, result tokenCacheResult) (ExecutionTokenIdentity, tokenCacheResult, error) {
	select {
	case <-ctx.Done():
		return ExecutionTokenIdentity{}, result, ctx.Err()
	case <-load.done:
		return cloneExecutionTokenIdentity(load.identity), result, load.err
	}
}

// BuildExecutionTokenIdentity synchronously validates token and parent revocation/expiration against now
// and constructs an immutable ExecutionTokenIdentity with precomputed O(1) authorization lookup tables.
func BuildExecutionTokenIdentity(authz *store.AuthorizedExecutionToken, now time.Time) (ExecutionTokenIdentity, error) {
	// Reject missing token projections or nil token IDs fail-closed before constructing runtime authority.
	if authz == nil || authz.Token.ID == uuid.Nil {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	// Default zero timestamps to current UTC wall clock so callers cannot bypass expiry checks with time.Time{}.
	if now.IsZero() {
		now = time.Now().UTC()
	}
	// Reject revoked or expired execution tokens unconditionally.
	if authz.Token.RevokedAt != nil || (authz.Token.ExpiresAt != nil && !now.Before(*authz.Token.ExpiresAt)) {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	// Enforce parent expiration ceiling on depth-1 substitutes so children never outlive their root parent.
	if authz.ParentExpiresAt != nil && !now.Before(*authz.ParentExpiresAt) {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	return buildExecutionTokenIdentity(authz), nil
}

// buildExecutionTokenIdentity constructs an ExecutionTokenIdentity with precomputed O(1) lookup sets
// and populates backing Execution Grant lineage and shared 3-tier quota ceilings when present.
func buildExecutionTokenIdentity(authz *store.AuthorizedExecutionToken) ExecutionTokenIdentity {
	tok := authz.Token
	var grantRev int64
	// Propagate backing Grant revision so cached static tokens respect Grant revision fences.
	if tok.GrantRev != nil {
		grantRev = *tok.GrantRev
	}
	bindingMode := tok.BindingMode
	// Verified end-user actor tokens unconditionally lock runtime routing to fixed mode so callers cannot inject end_user_ref dynamically.
	if strings.TrimSpace(tok.VerifiedActorFingerprint) != "" {
		bindingMode = store.ExecutionTokenBindingFixed
	}
	id := ExecutionTokenIdentity{
		TokenID:                  tok.ID,
		ParentTokenID:            cloneUUIDPtr(tok.ParentTokenID),
		PrincipalID:              tok.PrincipalID,
		PolicyID:                 cloneUUIDPtr(tok.PolicyID),
		GrantID:                  cloneUUIDPtr(tok.GrantID),
		GrantRev:                 grantRev,
		GrantRateLimitRPM:        cloneIntPtr(authz.GrantRateLimitRPM),
		GrantConcurrencyLimit:    cloneIntPtr(authz.GrantConcurrencyLimit),
		VerifiedActorFingerprint: strings.TrimSpace(tok.VerifiedActorFingerprint),
		Name:                     tok.Name,
		DefaultBucketID:          cloneUUIDPtr(tok.DefaultBucketID),
		ServiceBuckets:           cloneUUIDMap(tok.ServiceBuckets),
		WebhookBuckets:           cloneUUIDMap(tok.WebhookBuckets),
		AllowedOperations:        append([]string(nil), tok.AllowedOperations...),
		VersionPins:              cloneStringMap(tok.VersionPins),
		AllowedEvents:            append([]string(nil), tok.AllowedEvents...),
		AllowedTransports:        append([]string(nil), tok.AllowedTransports...),
		BindingMode:              bindingMode,
		Bindings:               cloneTokenBindings(authz.Bindings),
		CanDelegate:            tok.CanDelegate,
		MaxChildTTLSec:         cloneIntPtr(tok.MaxChildTTLSec),
		RateLimitRPM:           cloneIntPtr(tok.RateLimitRPM),
		ConcurrencyLimit:       cloneIntPtr(tok.ConcurrencyLimit),
		ExpiresAt:              cloneTimePtr(tok.ExpiresAt),
		ParentExpiresAt:        cloneTimePtr(authz.ParentExpiresAt),
		ParentRateLimitRPM:     cloneIntPtr(authz.ParentRateLimitRPM),
		ParentConcurrencyLimit: cloneIntPtr(authz.ParentConcurrencyLimit),
		allowedOpsExact:        make(map[string]struct{}, len(tok.AllowedOperations)),
		allowedOpWildcards:     make(map[string]struct{}),
		allowedEventsExact:     make(map[string]struct{}, len(tok.AllowedEvents)),
		allowedEventWilds:      make(map[string]struct{}),
		allowedTransports:      make(map[string]struct{}, len(tok.AllowedTransports)),
	}
	// Populate O(1) operation exact and target-wildcard lookup tables with lowercase-normalized targets.
	for _, op := range tok.AllowedOperations {
		if target, activity, ok := strings.Cut(strings.TrimSpace(op), ":"); ok {
			normTarget := strings.ToLower(target)
			// Route "<target>:*" entries into the target wildcard set and explicit activities into the exact set.
			if activity == "*" {
				id.allowedOpWildcards[normTarget] = struct{}{}
			} else {
				id.allowedOpsExact[normTarget+":"+activity] = struct{}{}
			}
		}
	}
	// Populate O(1) event exact and source-wildcard lookup tables with lowercase-normalized sources.
	for _, ev := range tok.AllowedEvents {
		if source, name, ok := strings.Cut(strings.TrimSpace(ev), ":"); ok {
			normSource := strings.ToLower(source)
			// Route "<source>:*" entries into the source wildcard set and explicit events into the exact set.
			if name == "*" {
				id.allowedEventWilds[normSource] = struct{}{}
			} else {
				id.allowedEventsExact[normSource+":"+name] = struct{}{}
			}
		}
	}
	// Populate O(1) transport lookup table.
	for _, transport := range tok.AllowedTransports {
		id.allowedTransports[strings.ToLower(strings.TrimSpace(transport))] = struct{}{}
	}
	return id
}

// cloneExecutionTokenIdentity deep-copies mutable slices, maps, and pointers to keep cached state immutable.
func cloneExecutionTokenIdentity(id ExecutionTokenIdentity) ExecutionTokenIdentity {
	id.ParentTokenID = cloneUUIDPtr(id.ParentTokenID)
	id.PolicyID = cloneUUIDPtr(id.PolicyID)
	id.GrantID = cloneUUIDPtr(id.GrantID)
	id.GrantRateLimitRPM = cloneIntPtr(id.GrantRateLimitRPM)
	id.GrantConcurrencyLimit = cloneIntPtr(id.GrantConcurrencyLimit)
	id.DefaultBucketID = cloneUUIDPtr(id.DefaultBucketID)
	id.ServiceBuckets = cloneUUIDMap(id.ServiceBuckets)
	id.WebhookBuckets = cloneUUIDMap(id.WebhookBuckets)
	id.AllowedOperations = append([]string(nil), id.AllowedOperations...)
	id.VersionPins = cloneStringMap(id.VersionPins)
	id.AllowedEvents = append([]string(nil), id.AllowedEvents...)
	id.AllowedTransports = append([]string(nil), id.AllowedTransports...)
	id.Bindings = cloneTokenBindings(id.Bindings)
	id.MaxChildTTLSec = cloneIntPtr(id.MaxChildTTLSec)
	id.RateLimitRPM = cloneIntPtr(id.RateLimitRPM)
	id.ConcurrencyLimit = cloneIntPtr(id.ConcurrencyLimit)
	id.ExpiresAt = cloneTimePtr(id.ExpiresAt)
	id.ParentExpiresAt = cloneTimePtr(id.ParentExpiresAt)
	id.ParentRateLimitRPM = cloneIntPtr(id.ParentRateLimitRPM)
	id.ParentConcurrencyLimit = cloneIntPtr(id.ParentConcurrencyLimit)
	// Lookup maps are never mutated after construction so sharing references safely avoids per-hit allocations.
	return id
}

// cloneUUIDPtr returns an independent copy of a nullable UUID pointer.
func cloneUUIDPtr(v *uuid.UUID) *uuid.UUID {
	// Preserve nil pointers without allocating.
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

// cloneIntPtr returns an independent copy of a nullable integer pointer.
func cloneIntPtr(v *int) *int {
	// Preserve nil pointers without allocating.
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

// cloneTimePtr returns an independent copy of a nullable timestamp pointer.
func cloneTimePtr(v *time.Time) *time.Time {
	// Preserve nil pointers without allocating.
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

// cloneStringMap returns an independent copy of a string-to-string map.
func cloneStringMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
