package auth

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const (
	grantStateCacheTTL          = 30 * time.Second
	grantStateCacheLoadTimeout  = 5 * time.Second
	revokedJTISyncInterval      = 30 * time.Second
	revokedJTIFallbackRetention = 65 * time.Minute
)

// GrantStateLoader is the narrow persistence boundary required by GrantStateCache.
type GrantStateLoader interface {
	GetExecutionGrantByID(ctx context.Context, grantID uuid.UUID) (*store.ExecutionGrant, error)
}

// RevokedJTILoader hydrates active short-lived minted JTI revocations from fused_revoked_tokens.
type RevokedJTILoader interface {
	LoadActiveRevokedJTIs(ctx context.Context) ([]store.RevokedMintedToken, error)
}

type grantCacheEntry struct {
	grant     *store.ExecutionGrant
	expiresAt time.Time
}

type grantCacheLoad struct {
	done       chan struct{}
	grant      *store.ExecutionGrant
	err        error
	generation uint64
}

// GrantStateCache caches Execution Grant snapshots with singleflight coalescing, bounded <=30s TTL,
// and monotonic minGrantRev + generation fencing so revoked or updated Grants reject stale tokens immediately.
type GrantStateCache struct {
	loader GrantStateLoader
	now    func() time.Time
	ttl    time.Duration

	mu             sync.Mutex
	entries        map[uuid.UUID]grantCacheEntry
	loads          map[uuid.UUID]*grantCacheLoad
	minGrantRev    map[uuid.UUID]int64
	invalidationID uint64
	invalidations  map[uuid.UUID]uint64
}

// NewGrantStateCache constructs a production GrantStateCache with a bounded 30s TTL.
func NewGrantStateCache(loader GrantStateLoader) *GrantStateCache {
	return NewGrantStateCacheWithClock(loader, time.Now, grantStateCacheTTL)
}

// NewGrantStateCacheWithClock constructs a GrantStateCache with an injectable clock and bounded TTL.
func NewGrantStateCacheWithClock(loader GrantStateLoader, now func() time.Time, ttl time.Duration) *GrantStateCache {
	// Default zero clocks to wall-clock time.
	if now == nil {
		now = time.Now
	}
	// Enforce hard (0, 30s] TTL ceiling so revocation propagation remains bounded even during broker outages.
	if ttl <= 0 || ttl > grantStateCacheTTL {
		ttl = grantStateCacheTTL
	}
	return &GrantStateCache{
		loader:        loader,
		now:           now,
		ttl:           ttl,
		entries:       make(map[uuid.UUID]grantCacheEntry),
		loads:         make(map[uuid.UUID]*grantCacheLoad),
		minGrantRev:   make(map[uuid.UUID]int64),
		invalidations: make(map[uuid.UUID]uint64),
	}
}

// GetGrant loads one Execution Grant snapshot using singleflight coalescing and revision fencing.
func (c *GrantStateCache) GetGrant(ctx context.Context, grantID uuid.UUID) (*store.ExecutionGrant, error) {
	// Fail closed on uninitialized caches or nil Grant IDs.
	if c == nil || c.loader == nil || grantID == uuid.Nil {
		return nil, ErrExecutionTokenUnauthorized
	}

	now := c.now()
	c.mu.Lock()
	minRev := c.minGrantRev[grantID]
	// Serve unexpired snapshots only when their grant_rev meets or exceeds the live revision fence.
	if entry, ok := c.entries[grantID]; ok {
		if now.Before(entry.expiresAt) && entry.grant != nil && entry.grant.GrantRev >= minRev {
			snap := cloneExecutionGrantSnapshot(entry.grant)
			c.mu.Unlock()
			return snap, nil
		}
		delete(c.entries, grantID)
	}
	// Coalesce concurrent cold lookups onto an active singleflight load.
	if load, ok := c.loads[grantID]; ok {
		c.mu.Unlock()
		return waitForGrantLoad(ctx, load)
	}
	load := &grantCacheLoad{done: make(chan struct{}), generation: c.invalidationID}
	c.loads[grantID] = load
	c.mu.Unlock()

	go c.runLoad(context.WithoutCancel(ctx), grantID, load)
	return waitForGrantLoad(ctx, load)
}

// MinGrantRev returns the highest invalidated revision fence observed for grantID.
func (c *GrantStateCache) MinGrantRev(grantID uuid.UUID) int64 {
	// Guard against nil caches cleanly.
	if c == nil || grantID == uuid.Nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.minGrantRev[grantID]
}

// InvalidateGrant advances the minimum accepted grant_rev fence and evicts any cached snapshot for grantID immediately.
func (c *GrantStateCache) InvalidateGrant(grantID uuid.UUID, minGrantRev int64) int {
	// Ignore nil caches or nil Grant IDs safely.
	if c == nil || grantID == uuid.Nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	c.invalidationID++
	c.invalidations[grantID] = c.invalidationID
	// Advance monotonic revision fence only forward so out-of-order peer events never downgrade it.
	if minGrantRev > c.minGrantRev[grantID] {
		c.minGrantRev[grantID] = minGrantRev
	}
	evicted := 0
	if _, ok := c.entries[grantID]; ok {
		delete(c.entries, grantID)
		evicted = 1
	}
	c.cleanupGrantInvalidationsLocked()
	return evicted
}

// runLoad executes one bounded database lookup and publishes the result under generation and revision fences.
func (c *GrantStateCache) runLoad(ctx context.Context, grantID uuid.UUID, load *grantCacheLoad) {
	loadCtx, cancel := context.WithTimeout(ctx, grantStateCacheLoadTimeout)
	defer cancel()
	grant, err := c.loader.GetExecutionGrantByID(loadCtx, grantID)

	c.mu.Lock()
	// Discard stale snapshots if an invalidation arrived mid-flight or the loaded grant_rev lags the fence.
	if err == nil && grant != nil {
		if c.invalidations[grantID] > load.generation || grant.GrantRev < c.minGrantRev[grantID] {
			grant, err = nil, ErrExecutionTokenUnauthorized
		} else {
			c.entries[grantID] = grantCacheEntry{
				grant:     cloneExecutionGrantSnapshot(grant),
				expiresAt: c.now().Add(c.ttl),
			}
		}
	}
	load.grant = cloneExecutionGrantSnapshot(grant)
	load.err = err
	delete(c.loads, grantID)
	c.cleanupGrantInvalidationsLocked()
	close(load.done)
	c.mu.Unlock()
}

// cleanupGrantInvalidationsLocked reclaims generation markers no longer needed by any in-flight load.
func (c *GrantStateCache) cleanupGrantInvalidationsLocked() {
	// Clear generation markers immediately once no singleflight loads remain active.
	if len(c.loads) == 0 {
		clear(c.invalidations)
		return
	}
	oldest := c.invalidationID
	for _, load := range c.loads {
		if load.generation < oldest {
			oldest = load.generation
		}
	}
	for id, gen := range c.invalidations {
		if gen <= oldest {
			delete(c.invalidations, id)
		}
	}
}

// waitForGrantLoad waits for a singleflight Grant load while respecting caller context cancellation.
func waitForGrantLoad(ctx context.Context, load *grantCacheLoad) (*store.ExecutionGrant, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-load.done:
		return cloneExecutionGrantSnapshot(load.grant), load.err
	}
}

type mintedJWTCacheEntry struct {
	identity  ExecutionTokenIdentity
	kid       string
	expiresAt time.Time
	cacheID   uint64
}

// MintedJWTValidator validates Engine-signed Ed25519 runtime JWTs with a zero-DB hot path:
// digest cache (~1us hit), in-memory SigningKeyRing, GrantStateCache revision fencing, and bounded revoked JTI set.
type MintedJWTValidator struct {
	keyRing          *SigningKeyRing
	grantCache       *GrantStateCache
	revokedLoader    RevokedJTILoader
	expectedIssuer   string
	expectedAudience string
	now              func() time.Time
	ttl              time.Duration

	mu              sync.Mutex
	entries         map[executionTokenDigest]mintedJWTCacheEntry
	byToken         map[uuid.UUID]executionTokenDigest
	byParent        map[uuid.UUID]map[executionTokenDigest]struct{}
	byGrant         map[uuid.UUID]map[executionTokenDigest]struct{}
	expiries        executionTokenExpiryHeap
	cacheID         uint64
	revokedJTIs     map[uuid.UUID]time.Time
	lastRevokedSync time.Time
}

// MintedJWTValidatorOptions configures MintedJWTValidator dependencies, canonical issuer/audience, and test hooks.
type MintedJWTValidatorOptions struct {
	KeyRing          *SigningKeyRing
	GrantCache       *GrantStateCache
	RevokedLoader    RevokedJTILoader
	ExpectedIssuer   string
	ExpectedAudience string
	Now              func() time.Time
	TTL              time.Duration
}

// NewMintedJWTValidator constructs a MintedJWTValidator enforcing bounded <=30s caching and instant Grant/JTI fences.
func NewMintedJWTValidator(opts MintedJWTValidatorOptions) *MintedJWTValidator {
	nowFn := opts.Now
	// Default zero clocks to wall-clock time.
	if nowFn == nil {
		nowFn = time.Now
	}
	ttl := opts.TTL
	// Clamp digest cache TTL strictly within (0, 30s].
	if ttl <= 0 || ttl > executionTokenCacheTTL {
		ttl = executionTokenCacheTTL
	}
	issuer := strings.TrimRight(strings.TrimSpace(opts.ExpectedIssuer), "/")
	audience := strings.TrimRight(strings.TrimSpace(opts.ExpectedAudience), "/")
	// Default expectedAudience to expectedIssuer when omitted.
	if audience == "" {
		audience = issuer
	}
	return &MintedJWTValidator{
		keyRing:          opts.KeyRing,
		grantCache:       opts.GrantCache,
		revokedLoader:    opts.RevokedLoader,
		expectedIssuer:   issuer,
		expectedAudience: audience,
		now:              nowFn,
		ttl:              ttl,
		entries:          make(map[executionTokenDigest]mintedJWTCacheEntry),
		byToken:          make(map[uuid.UUID]executionTokenDigest),
		byParent:         make(map[uuid.UUID]map[executionTokenDigest]struct{}),
		byGrant:          make(map[uuid.UUID]map[executionTokenDigest]struct{}),
		revokedJTIs:      make(map[uuid.UUID]time.Time),
	}
}

// HydrateRevokedJTIs loads active unexpired rows from fused_revoked_tokens into the in-memory denylist at boot or periodic refresh.
func (v *MintedJWTValidator) HydrateRevokedJTIs(ctx context.Context) error {
	// Skip hydration cleanly when no persistence loader is attached (e.g. standalone unit tests).
	if v == nil || v.revokedLoader == nil {
		return nil
	}
	rows, err := v.revokedLoader.LoadActiveRevokedJTIs(ctx)
	if err != nil {
		return err
	}
	now := v.now()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pruneExpiredRevokedJTIsLocked(now)
	for _, row := range rows {
		// Record every unexpired revoked JTI and immediately evict any cached entries for it or its depth-1 children.
		if now.Before(row.ExpiresAt) {
			if existing, ok := v.revokedJTIs[row.JTI]; !ok || row.ExpiresAt.After(existing) {
				v.revokedJTIs[row.JTI] = row.ExpiresAt
			}
			v.evictTokenAndChildrenLocked(row.JTI)
		}
	}
	v.lastRevokedSync = now
	return nil
}

// MarkJTIRevoked records jti in the in-memory denylist and evicts cached entries for jti and its depth-1 children immediately.
func (v *MintedJWTValidator) MarkJTIRevoked(jti uuid.UUID, expiresAt time.Time) int {
	// Ignore nil validators or nil JTIs safely.
	if v == nil || jti == uuid.Nil {
		return 0
	}
	now := v.now()
	// Bound denylist retention safely even when a caller supplies a zero expiry timestamp.
	if expiresAt.IsZero() {
		expiresAt = now.Add(revokedJTIFallbackRetention)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pruneExpiredRevokedJTIsLocked(now)
	if existing, ok := v.revokedJTIs[jti]; !ok || expiresAt.After(existing) {
		v.revokedJTIs[jti] = expiresAt
	}
	return v.evictTokenAndChildrenLocked(jti)
}

// ValidateExecutionToken authenticates a compact Ed25519 runtime JWT against SigningKeyRing, revoked JTIs, and GrantStateCache.
func (v *MintedJWTValidator) ValidateExecutionToken(ctx context.Context, rawToken string) (ExecutionTokenIdentity, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.auth.minted_jwt.validate")
	defer span.End()

	trimmed := strings.TrimSpace(rawToken)
	// Fail closed on blank credentials or incomplete validator wiring.
	if trimmed == "" || v == nil || v.keyRing == nil || v.grantCache == nil || v.expectedIssuer == "" {
		span.SetAttributes(attribute.String(tokenCacheResultAttribute, string(tokenCacheResultBypass)))
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}

	now := v.now()
	// Periodically refresh active revoked JTIs at most once per 30s so broker outages remain strictly bounded.
	v.maybeRefreshRevokedJTIs(ctx, now)

	digest := executionTokenDigest(sha256.Sum256([]byte(trimmed)))
	// Fast-path digest lookup avoids Ed25519 signature verification on repeated hot-path requests (~1us).
	if cached, ok := v.lookupCached(digest, now); ok {
		span.SetAttributes(attribute.String(tokenCacheResultAttribute, string(tokenCacheResultHit)))
		return cached, nil
	}
	span.SetAttributes(attribute.String(tokenCacheResultAttribute, string(tokenCacheResultMiss)))

	// Verify Ed25519 signature, alg, typ, iss, aud, nbf, exp, and pexp with zero leeway past exp.
	claims, err := oidcverify.VerifyMintedJWT(trimmed, v.expectedIssuer, v.expectedAudience, v.keyRing.LookupPublicKey, now)
	if err != nil {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	kid := extractUnverifiedHeaderKID(trimmed)

	jti, err := parseNonNilUUID(claims.JTI)
	if err != nil {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	grantID, err := parseNonNilUUID(claims.GrantID)
	if err != nil {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	principalID, err := parseNonNilUUID(claims.PrincipalID)
	if err != nil {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	var parentTokenID *uuid.UUID
	// Parse optional depth-1 parent JTI strictly when present.
	if claims.ParentTokenID != "" {
		parsedParent, pErr := parseNonNilUUID(claims.ParentTokenID)
		if pErr != nil {
			return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
		}
		parentTokenID = &parsedParent
	}

	// Reject immediately if either this JWT's jti OR its parent's ptid has been revoked.
	if v.isTokenOrParentRevoked(jti, parentTokenID, now) {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}

	// Load the Grant snapshot (cached <=30s per Grant, zero DB queries on hot path across all minted tokens).
	grant, err := v.grantCache.GetGrant(ctx, grantID)
	if err != nil || grant == nil {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	// Enforce live Grant approval status, non-revocation, exact grant_rev fence, and principal_id match.
	if grant.ApprovalStatus != store.ExecutionGrantApproved ||
		grant.RevokedAt != nil ||
		grant.GrantRev != claims.GrantRev ||
		grant.PrincipalID != principalID {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}

	identity, effectiveExp, err := materializeMintedJWTIdentity(grant, claims, jti, parentTokenID, now)
	if err != nil {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}

	cacheExp := now.Add(v.ttl)
	// Never retain a minted JWT in cache past its own or parent's exact expiry timestamp.
	if effectiveExp.Before(cacheExp) {
		cacheExp = effectiveExp
	}
	if !now.Before(cacheExp) {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}

	// Re-check revocation and Grant revision fences atomically under lock before admitting into the digest cache.
	if !v.admitCached(digest, identity, kid, cacheExp, now) {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	return cloneExecutionTokenIdentity(identity), nil
}

// InvalidateToken marks tokenID in the revoked JTI denylist and evicts both tokenID and every cached depth-1 child.
func (v *MintedJWTValidator) InvalidateToken(tokenID uuid.UUID) int {
	// Ignore nil validators or nil token IDs safely.
	if v == nil || tokenID == uuid.Nil {
		return 0
	}
	return v.MarkJTIRevoked(tokenID, v.now().Add(revokedJTIFallbackRetention))
}

// InvalidateGrant advances GrantStateCache's minGrantRev fence and immediately evicts every cached minted JWT under grantID.
func (v *MintedJWTValidator) InvalidateGrant(grantID uuid.UUID, minGrantRev int64) int {
	// Ignore nil validators or nil Grant IDs safely.
	if v == nil || grantID == uuid.Nil {
		return 0
	}
	evicted := 0
	// Advance GrantStateCache revision fence FIRST so concurrent misses cannot repopulate stale snapshots.
	if v.grantCache != nil {
		evicted += v.grantCache.InvalidateGrant(grantID, minGrantRev)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if digests, ok := v.byGrant[grantID]; ok {
		for digest := range digests {
			if entry, exists := v.entries[digest]; exists {
				v.removeMintedEntryLocked(digest, entry.identity)
				evicted++
			}
		}
		delete(v.byGrant, grantID)
	}
	return evicted
}

// InvalidateSigningKey evicts every cached minted JWT verified under kid (or all entries if kid is empty).
func (v *MintedJWTValidator) InvalidateSigningKey(kid string) int {
	// Guard against nil validators safely.
	if v == nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	evicted := 0
	for digest, entry := range v.entries {
		// Evict matching key entries (or all cached JWTs when kid is omitted for full purge).
		if kid == "" || entry.kid == kid {
			v.removeMintedEntryLocked(digest, entry.identity)
			evicted++
		}
	}
	return evicted
}

// maybeRefreshRevokedJTIs refreshes fused_revoked_tokens at most once per 30s without adding hot-path DB queries.
func (v *MintedJWTValidator) maybeRefreshRevokedJTIs(ctx context.Context, now time.Time) {
	// Skip when no persistence loader is configured.
	if v.revokedLoader == nil {
		return
	}
	v.mu.Lock()
	due := v.lastRevokedSync.IsZero() || now.Sub(v.lastRevokedSync) >= revokedJTISyncInterval
	if due {
		// Advance sync timestamp eagerly to prevent thundering-herd DB reads across concurrent goroutines.
		v.lastRevokedSync = now
	}
	v.mu.Unlock()
	if !due {
		return
	}
	syncCtx, cancel := context.WithTimeout(ctx, grantStateCacheLoadTimeout)
	defer cancel()
	_ = v.HydrateRevokedJTIs(syncCtx)
}

// lookupCached checks the digest cache while verifying expiry, JTI/parent denylist, and live Grant revision fence.
func (v *MintedJWTValidator) lookupCached(digest executionTokenDigest, now time.Time) (ExecutionTokenIdentity, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepMintedExpiredLocked(now)
	entry, ok := v.entries[digest]
	if !ok {
		return ExecutionTokenIdentity{}, false
	}
	// Reject expired entries or entries invalidated by a newer JTI revocation or Grant revision fence.
	if !now.Before(entry.expiresAt) ||
		v.isRevokedLocked(entry.identity.TokenID, entry.identity.ParentTokenID, now) ||
		(entry.identity.GrantID != nil && entry.identity.GrantRev < v.grantCache.MinGrantRev(*entry.identity.GrantID)) {
		v.removeMintedEntryLocked(digest, entry.identity)
		return ExecutionTokenIdentity{}, false
	}
	return cloneExecutionTokenIdentity(entry.identity), true
}

// isTokenOrParentRevoked checks the in-memory JTI denylist for both jti and optional parentTokenID.
func (v *MintedJWTValidator) isTokenOrParentRevoked(jti uuid.UUID, parentTokenID *uuid.UUID, now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.isRevokedLocked(jti, parentTokenID, now)
}

// isRevokedLocked evaluates denylist membership for jti and optional parentTokenID under v.mu.
func (v *MintedJWTValidator) isRevokedLocked(jti uuid.UUID, parentTokenID *uuid.UUID, now time.Time) bool {
	if exp, revoked := v.revokedJTIs[jti]; revoked && now.Before(exp) {
		return true
	}
	if parentTokenID != nil && *parentTokenID != uuid.Nil {
		if exp, revoked := v.revokedJTIs[*parentTokenID]; revoked && now.Before(exp) {
			return true
		}
	}
	return false
}

// admitCached re-checks JTI/Grant fences under lock and inserts the validated identity into all secondary indexes.
func (v *MintedJWTValidator) admitCached(digest executionTokenDigest, identity ExecutionTokenIdentity, kid string, expiresAt, now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	// Refuse caching if a JTI or Grant invalidation raced signature verification.
	if v.isRevokedLocked(identity.TokenID, identity.ParentTokenID, now) {
		return false
	}
	if identity.GrantID != nil && identity.GrantRev < v.grantCache.MinGrantRev(*identity.GrantID) {
		return false
	}
	if prev, exists := v.entries[digest]; exists {
		v.removeMintedEntryLocked(digest, prev.identity)
	}
	v.cacheID++
	entry := mintedJWTCacheEntry{
		identity:  cloneExecutionTokenIdentity(identity),
		kid:       kid,
		expiresAt: expiresAt,
		cacheID:   v.cacheID,
	}
	v.entries[digest] = entry
	v.byToken[identity.TokenID] = digest
	// Index depth-1 child JWTs under byParent so revoking the parent JTI evicts all children immediately.
	if identity.ParentTokenID != nil && *identity.ParentTokenID != uuid.Nil {
		children := v.byParent[*identity.ParentTokenID]
		if children == nil {
			children = make(map[executionTokenDigest]struct{})
			v.byParent[*identity.ParentTokenID] = children
		}
		children[digest] = struct{}{}
	}
	// Index all minted JWTs under byGrant so Grant revocation or grant_rev++ evicts every token in O(tokens).
	if identity.GrantID != nil && *identity.GrantID != uuid.Nil {
		byG := v.byGrant[*identity.GrantID]
		if byG == nil {
			byG = make(map[executionTokenDigest]struct{})
			v.byGrant[*identity.GrantID] = byG
		}
		byG[digest] = struct{}{}
	}
	heap.Push(&v.expiries, executionTokenExpiry{
		digest:    digest,
		expiresAt: expiresAt,
		cacheID:   entry.cacheID,
	})
	return true
}

// evictTokenAndChildrenLocked evicts tokenID itself and every depth-1 substitute child indexed under byParent[tokenID].
func (v *MintedJWTValidator) evictTokenAndChildrenLocked(tokenID uuid.UUID) int {
	evicted := 0
	if digest, ok := v.byToken[tokenID]; ok {
		if entry, exists := v.entries[digest]; exists {
			v.removeMintedEntryLocked(digest, entry.identity)
			evicted++
		} else {
			delete(v.byToken, tokenID)
		}
	}
	if childDigests, ok := v.byParent[tokenID]; ok {
		for childDigest := range childDigests {
			if entry, exists := v.entries[childDigest]; exists {
				v.removeMintedEntryLocked(childDigest, entry.identity)
				evicted++
			}
		}
		delete(v.byParent, tokenID)
	}
	return evicted
}

// removeMintedEntryLocked removes one cached minted JWT from entries, byToken, byParent, and byGrant.
func (v *MintedJWTValidator) removeMintedEntryLocked(digest executionTokenDigest, identity ExecutionTokenIdentity) {
	delete(v.entries, digest)
	if cur, ok := v.byToken[identity.TokenID]; ok && cur == digest {
		delete(v.byToken, identity.TokenID)
	}
	if identity.ParentTokenID != nil && *identity.ParentTokenID != uuid.Nil {
		if set, ok := v.byParent[*identity.ParentTokenID]; ok {
			delete(set, digest)
			if len(set) == 0 {
				delete(v.byParent, *identity.ParentTokenID)
			}
		}
	}
	if identity.GrantID != nil && *identity.GrantID != uuid.Nil {
		if set, ok := v.byGrant[*identity.GrantID]; ok {
			delete(set, digest)
			if len(set) == 0 {
				delete(v.byGrant, *identity.GrantID)
			}
		}
	}
}

// sweepMintedExpiredLocked pops expired digest entries from the min-heap under v.mu.
func (v *MintedJWTValidator) sweepMintedExpiredLocked(now time.Time) {
	for len(v.expiries) > 0 && !now.Before(v.expiries[0].expiresAt) {
		expired := heap.Pop(&v.expiries).(executionTokenExpiry)
		if entry, ok := v.entries[expired.digest]; ok && entry.cacheID == expired.cacheID {
			v.removeMintedEntryLocked(expired.digest, entry.identity)
		}
	}
}

// pruneExpiredRevokedJTIsLocked reclaims expired JTI tombstones so memory stays strictly bounded.
func (v *MintedJWTValidator) pruneExpiredRevokedJTIsLocked(now time.Time) {
	for jti, exp := range v.revokedJTIs {
		if !now.Before(exp) {
			delete(v.revokedJTIs, jti)
		}
	}
}

// materializeMintedJWTIdentity combines an approved Grant snapshot with verified JWT narrowing and fixed bindings,
// defensively re-validating monotonic narrowing so claims can never exceed Grant authority.
func materializeMintedJWTIdentity(
	grant *store.ExecutionGrant,
	claims *oidcverify.MintedJWTClaims,
	jti uuid.UUID,
	parentTokenID *uuid.UUID,
	now time.Time,
) (ExecutionTokenIdentity, time.Time, error) {
	exp := time.Unix(claims.ExpiresAt, 0).UTC()
	effectiveExp := exp
	var parentExp *time.Time
	// Enforce parent token expiry ceiling on depth-1 child JWTs.
	if claims.ParentExpiresAt > 0 {
		pe := time.Unix(claims.ParentExpiresAt, 0).UTC()
		parentExp = &pe
		if pe.Before(effectiveExp) {
			effectiveExp = pe
		}
	}
	if !now.Before(effectiveExp) {
		return ExecutionTokenIdentity{}, time.Time{}, ErrExecutionTokenUnauthorized
	}

	grantFixed := make([]store.ExecutionTokenBinding, 0, len(grant.FixedBindings))
	for _, b := range grant.FixedBindings {
		grantFixed = append(grantFixed, b.ToExecutionTokenBinding())
	}

	effectiveOps := append([]string(nil), grant.AllowedOperations...)
	effectiveEvents := append([]string(nil), grant.AllowedEvents...)
	effectivePins := cloneStringMap(grant.VersionPins)
	effectiveTransports := append([]string(nil), grant.AllowedTransports...)
	effectiveBindingMode := grant.BindingMode
	effectiveBindings := grantFixed
	var effectiveRPM *int
	var effectiveCon *int

	// Defensively re-validate monotonic containment whenever the JWT carries narrowing overlays or sealed fixed bindings.
	if claims.Narrowing != nil || len(claims.FixedBindings) > 0 {
		decodedBindings, err := decodeMintedFixedBindings(claims.FixedBindings)
		if err != nil {
			return ExecutionTokenIdentity{}, time.Time{}, err
		}
		parentTok := ProjectGrantToVirtualParentToken(*grant, effectiveExp)
		narrowReq := SubstituteNarrowingRequest{
			Name:             grant.Name,
			Allow:            grant.AllowedOperations,
			Events:           []string{},
			Transports:       grant.AllowedTransports,
			VersionPins:      grant.VersionPins,
			Bindings:         decodedBindings,
			ExpiresAt:        &effectiveExp,
			RateLimitRPM:     nil,
			ConcurrencyLimit: nil,
		}
		// Apply explicit narrowing claims while preserving empty events [] when narrowed.
		if claims.Narrowing != nil {
			if claims.Narrowing.Operations != nil {
				narrowReq.Allow = claims.Narrowing.Operations
			}
			narrowReq.Events = claims.Narrowing.Events
			if claims.Narrowing.Transports != nil {
				narrowReq.Transports = claims.Narrowing.Transports
			}
			if claims.Narrowing.VersionPins != nil {
				narrowReq.VersionPins = claims.Narrowing.VersionPins
			}
			narrowReq.RateLimitRPM = claims.Narrowing.RateLimitRPM
			narrowReq.ConcurrencyLimit = claims.Narrowing.ConcurrencyLimit
		} else {
			// When only actor-derived fixed bindings were attached (no nrw), inherit the Grant's full operations & events.
			narrowReq.Events = grant.AllowedEvents
		}
		// Lock binding_mode to fixed whenever fixed bindings are sealed in the JWT.
		if len(decodedBindings) > 0 {
			narrowReq.BindingMode = store.ExecutionTokenBindingFixed
		}
		validated, err := ValidateSubstituteNarrowing(parentTok, grantFixed, narrowReq, now)
		if err != nil {
			return ExecutionTokenIdentity{}, time.Time{}, err
		}
		effectiveOps = validated.Token.AllowedOperations
		effectiveEvents = validated.Token.AllowedEvents
		effectivePins = validated.Token.VersionPins
		effectiveTransports = validated.Token.AllowedTransports
		effectiveBindingMode = validated.Token.BindingMode
		effectiveBindings = validated.Bindings
		effectiveRPM = validated.Token.RateLimitRPM
		effectiveCon = validated.Token.ConcurrencyLimit
	}

	// Defensively verify actor_mode == required always carries a verified actor fingerprint.
	actorFingerprint := ""
	if claims.Actor != nil {
		actorFingerprint = strings.TrimSpace(claims.Actor.SubjectFingerprint)
	}
	if grant.ActorMode == store.ExecutionGrantActorRequired && actorFingerprint == "" {
		return ExecutionTokenIdentity{}, time.Time{}, ErrExecutionTokenUnauthorized
	}
	// CRITICAL INVARIANT: any verified end-user actor identity locks runtime binding_mode to fixed
	// even when FixedBindings is empty (e.g. Mode A form exchange or API-key services) so callers
	// and Capability App guests can NEVER inject a spoofed runtime end_user_ref override.
	if actorFingerprint != "" {
		effectiveBindingMode = store.ExecutionTokenBindingFixed
	}

	// Project into AuthorizedExecutionToken so O(1) lookup maps build through the exact shared helper.
	authz := &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                jti,
			Name:              grant.Name,
			ParentTokenID:     parentTokenID,
			PrincipalID:       grant.PrincipalID,
			DefaultBucketID:   cloneUUIDPtr(grant.DefaultBucketID),
			ServiceBuckets:    cloneUUIDMap(grant.ServiceBuckets),
			WebhookBuckets:    cloneUUIDMap(grant.WebhookBuckets),
			AllowedOperations: effectiveOps,
			VersionPins:       effectivePins,
			AllowedEvents:     effectiveEvents,
			AllowedTransports: effectiveTransports,
			BindingMode:       effectiveBindingMode,
			CanDelegate:       claims.CanDelegate && parentTokenID == nil && grant.CanDelegate,
			MaxChildTTLSec:    cloneIntPtr(grant.MaxChildTTLSec),
			RateLimitRPM:      effectiveRPM,
			ConcurrencyLimit:  effectiveCon,
			ExpiresAt:         &exp,
		},
		Bindings:               effectiveBindings,
		ParentExpiresAt:        parentExp,
		ParentRateLimitRPM:     cloneIntPtr(claims.ParentRateLimitRPM),
		ParentConcurrencyLimit: cloneIntPtr(claims.ParentConcurrencyLimit),
	}
	identity := buildExecutionTokenIdentity(authz)
	gidCopy := grant.ID
	identity.GrantID = &gidCopy
	identity.GrantRev = grant.GrantRev
	identity.GrantRateLimitRPM = cloneIntPtr(grant.RateLimitRPM)
	identity.GrantConcurrencyLimit = cloneIntPtr(grant.ConcurrencyLimit)
	identity.VerifiedActorFingerprint = actorFingerprint
	identity.IsMintedJWT = true
	return identity, effectiveExp, nil
}

// ProjectGrantToVirtualParentToken projects an approved Execution Grant into a virtual parent store.ExecutionToken
// so Grant-to-mint and defensive JWT verification reuse auth.ValidateSubstituteNarrowing identically.
func ProjectGrantToVirtualParentToken(grant store.ExecutionGrant, maxExpiry time.Time) store.ExecutionToken {
	exp := maxExpiry.UTC()
	maxTTL := grant.MaxTTLSec
	return store.ExecutionToken{
		ID:                grant.ID,
		Name:              grant.Name,
		PrincipalID:       grant.PrincipalID,
		DefaultBucketID:   cloneUUIDPtr(grant.DefaultBucketID),
		ServiceBuckets:    cloneUUIDMap(grant.ServiceBuckets),
		WebhookBuckets:    cloneUUIDMap(grant.WebhookBuckets),
		AllowedOperations: append([]string(nil), grant.AllowedOperations...),
		VersionPins:       cloneStringMap(grant.VersionPins),
		AllowedEvents:     append([]string(nil), grant.AllowedEvents...),
		AllowedTransports: append([]string(nil), grant.AllowedTransports...),
		BindingMode:       grant.BindingMode,
		CanDelegate:       true,
		MaxChildTTLSec:    &maxTTL,
		RateLimitRPM:      cloneIntPtr(grant.RateLimitRPM),
		ConcurrencyLimit:  cloneIntPtr(grant.ConcurrencyLimit),
		ExpiresAt:         &exp,
	}
}

// ProjectGrantToStaticParentToken projects an approved Execution Grant into an unbounded-TTL virtual parent
// store.ExecutionToken so Grant-backed static token narrowing reuses auth.ValidateSubstituteNarrowing identically.
func ProjectGrantToStaticParentToken(grant store.ExecutionGrant) store.ExecutionToken {
	gid := grant.ID
	rev := grant.GrantRev
	return store.ExecutionToken{
		ID:                grant.ID,
		Name:              grant.Name,
		GrantID:           &gid,
		GrantRev:          &rev,
		PrincipalID:       grant.PrincipalID,
		DefaultBucketID:   cloneUUIDPtr(grant.DefaultBucketID),
		ServiceBuckets:    cloneUUIDMap(grant.ServiceBuckets),
		WebhookBuckets:    cloneUUIDMap(grant.WebhookBuckets),
		AllowedOperations: append([]string(nil), grant.AllowedOperations...),
		VersionPins:       cloneStringMap(grant.VersionPins),
		AllowedEvents:     append([]string(nil), grant.AllowedEvents...),
		AllowedTransports: append([]string(nil), grant.AllowedTransports...),
		BindingMode:       grant.BindingMode,
		CanDelegate:       true,
		MaxChildTTLSec:    nil,
		RateLimitRPM:      cloneIntPtr(grant.RateLimitRPM),
		ConcurrencyLimit:  cloneIntPtr(grant.ConcurrencyLimit),
		ExpiresAt:         nil,
	}
}

// decodeMintedFixedBindings decodes compact JWT fbd entries into validated store.ExecutionTokenBinding structs.
func decodeMintedFixedBindings(raw []oidcverify.MintedFixedBinding) ([]store.ExecutionTokenBinding, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]store.ExecutionTokenBinding, 0, len(raw))
	for _, b := range raw {
		svcID, err := parseNonNilUUID(b.ServiceID)
		if err != nil {
			return nil, ErrExecutionTokenUnauthorized
		}
		connID, err := parseNonNilUUID(b.AuthConnectionID)
		if err != nil {
			return nil, ErrExecutionTokenUnauthorized
		}
		var resID *uuid.UUID
		if b.ResourceID != "" {
			parsedRes, rErr := parseNonNilUUID(b.ResourceID)
			if rErr != nil {
				return nil, ErrExecutionTokenUnauthorized
			}
			resID = &parsedRes
		}
		out = append(out, store.ExecutionTokenBinding{
			ServiceID:        svcID,
			AuthName:         b.AuthName,
			AuthConnectionID: connID,
			ResourceID:       resID,
		})
	}
	return out, nil
}

// extractUnverifiedHeaderKID parses the JWS header kid for cache-eviction indexing after signature verification succeeds.
func extractUnverifiedHeaderKID(rawJWT string) string {
	dot := strings.IndexByte(rawJWT, '.')
	if dot <= 0 {
		return ""
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(rawJWT[:dot])
	if err != nil {
		return ""
	}
	var hdr struct {
		KID string `json:"kid"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return ""
	}
	return hdr.KID
}

// parseNonNilUUID parses a non-nil UUID string fail-closed.
func parseNonNilUUID(raw string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, ErrExecutionTokenUnauthorized
	}
	return parsed, nil
}

// cloneExecutionGrantSnapshot deep-copies mutable fields on a cached ExecutionGrant snapshot.
func cloneExecutionGrantSnapshot(src *store.ExecutionGrant) *store.ExecutionGrant {
	if src == nil {
		return nil
	}
	copied := *src
	copied.OwnerSubjectID = cloneUUIDPtr(src.OwnerSubjectID)
	copied.OwnerTeamID = cloneUUIDPtr(src.OwnerTeamID)
	copied.DefaultBucketID = cloneUUIDPtr(src.DefaultBucketID)
	copied.ServiceBuckets = cloneUUIDMap(src.ServiceBuckets)
	copied.WebhookBuckets = cloneUUIDMap(src.WebhookBuckets)
	copied.AllowedOperations = append([]string(nil), src.AllowedOperations...)
	copied.VersionPins = cloneStringMap(src.VersionPins)
	copied.AllowedEvents = append([]string(nil), src.AllowedEvents...)
	copied.AllowedTransports = append([]string(nil), src.AllowedTransports...)
	copied.MaxChildTTLSec = cloneIntPtr(src.MaxChildTTLSec)
	copied.RateLimitRPM = cloneIntPtr(src.RateLimitRPM)
	copied.ConcurrencyLimit = cloneIntPtr(src.ConcurrencyLimit)
	copied.RevokedAt = cloneTimePtr(src.RevokedAt)
	copied.RevokedBySubject = cloneUUIDPtr(src.RevokedBySubject)
	if len(src.FixedBindings) > 0 {
		copied.FixedBindings = make([]store.GrantFixedBinding, len(src.FixedBindings))
		for i, b := range src.FixedBindings {
			b.ResourceID = cloneUUIDPtr(b.ResourceID)
			copied.FixedBindings[i] = b
		}
	}
	return &copied
}

// CompositeExecutionTokenValidator performs O(1) prefix/format dispatch between static opaque
// Execution Tokens ("fused-tok-" / "fused-sub-") and Engine-signed Ed25519 minted JWTs.
type CompositeExecutionTokenValidator struct {
	staticValidator *CachedExecutionTokenValidator
	mintedValidator *MintedJWTValidator
}

// NewCompositeExecutionTokenValidator wires static opaque token validation alongside minted Ed25519 JWT validation.
func NewCompositeExecutionTokenValidator(
	staticValidator *CachedExecutionTokenValidator,
	mintedValidator *MintedJWTValidator,
) *CompositeExecutionTokenValidator {
	return &CompositeExecutionTokenValidator{
		staticValidator: staticValidator,
		mintedValidator: mintedValidator,
	}
}

// ValidateExecutionToken dispatches static fused-tok-/fused-sub- tokens and 3-segment minted JWTs fail-closed.
func (c *CompositeExecutionTokenValidator) ValidateExecutionToken(ctx context.Context, token string) (ExecutionTokenIdentity, error) {
	// Fail closed on uninitialized composite validators or empty credentials.
	if c == nil {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
	}
	// Route legacy/break-glass static opaque tokens exclusively to CachedExecutionTokenValidator.
	if strings.HasPrefix(trimmed, RootExecutionTokenPrefix) || strings.HasPrefix(trimmed, SubstituteExecutionTokenPrefix) {
		if c.staticValidator == nil {
			return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
		}
		return c.staticValidator.ValidateExecutionToken(ctx, trimmed)
	}
	// Route compact 3-segment Ed25519 runtime JWTs (<=4096 bytes) exclusively to MintedJWTValidator.
	if len(trimmed) <= oidcverify.MaxMintedJWTBytes && strings.Count(trimmed, ".") == 2 {
		if c.mintedValidator == nil {
			return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
		}
		return c.mintedValidator.ValidateExecutionToken(ctx, trimmed)
	}
	return ExecutionTokenIdentity{}, ErrExecutionTokenUnauthorized
}

// InvalidateToken fans out single-token and parent-lineage eviction across both static and minted validators.
func (c *CompositeExecutionTokenValidator) InvalidateToken(tokenID uuid.UUID) int {
	// Guard against nil composite validators safely.
	if c == nil || tokenID == uuid.Nil {
		return 0
	}
	evicted := 0
	if c.staticValidator != nil {
		evicted += c.staticValidator.InvalidateToken(tokenID)
	}
	if c.mintedValidator != nil {
		evicted += c.mintedValidator.InvalidateToken(tokenID)
	}
	return evicted
}

// InvalidateGrant advances Grant revision fences and evicts all cached static tokens AND minted JWTs belonging to grantID.
func (c *CompositeExecutionTokenValidator) InvalidateGrant(grantID uuid.UUID, minGrantRev int64) int {
	// Guard against nil composite validators or nil Grant IDs safely.
	if c == nil || grantID == uuid.Nil {
		return 0
	}
	evicted := 0
	// Evict cached Grant-backed static tokens and advance their revision fence first.
	if c.staticValidator != nil {
		evicted += c.staticValidator.InvalidateGrant(grantID, minGrantRev)
	}
	// Evict cached minted Ed25519 JWTs and advance GrantStateCache's revision fence.
	if c.mintedValidator != nil {
		evicted += c.mintedValidator.InvalidateGrant(grantID, minGrantRev)
	}
	return evicted
}

// InvalidateSigningKey evicts cached minted JWT entries verified under kid during emergency signing-key revocation.
func (c *CompositeExecutionTokenValidator) InvalidateSigningKey(kid string) int {
	// Guard against nil composite validators safely.
	if c == nil || c.mintedValidator == nil {
		return 0
	}
	return c.mintedValidator.InvalidateSigningKey(kid)
}
