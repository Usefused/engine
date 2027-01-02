package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/google/uuid"
)

const (
	defaultPIIVaultMaxEntriesPerScope = 4096
	defaultPIIVaultMaxScopes          = 8192
	defaultPIIVaultScopeTTL           = 30 * time.Minute
	defaultPIIVaultSweepInterval      = time.Minute

	piiTokenPrefix        = "{{pii:tok_"
	piiTokenSuffix        = "}}"
	piiTokenRandomBytes   = 8
	piiTokenHexLen        = piiTokenRandomBytes * 2
	piiTokenTotalLen      = len(piiTokenPrefix) + piiTokenHexLen + len(piiTokenSuffix)
	piiTokenCollisionCap  = 8
)

var (
	// ErrPIIVaultScopeInvalid signals an unset token identity or an already-expired token/session scope.
	ErrPIIVaultScopeInvalid = errors.New("pii vault scope is invalid or expired")
	// ErrPIIVaultCapacityExceeded signals the ephemeral vault reached its bounded scope or per-scope entry ceiling.
	ErrPIIVaultCapacityExceeded = errors.New("pii vault capacity exceeded")
)

var (
	_ apptokeninvalidation.Invalidator      = (*PIIVault)(nil)
	_ apptokeninvalidation.GrantInvalidator = (*PIIVault)(nil)
)

// PIIVaultScope identifies the caller token, optional session, lineage IDs, and expiration ceiling
// isolating tokenized PII values in memory.
type PIIVaultScope struct {
	TokenID       uuid.UUID
	ParentTokenID uuid.UUID
	GrantID       uuid.UUID
	SessionID     string
	ExpiresAt     *time.Time
}

// PIIVaultScopeFromIdentity projects an authenticated ExecutionTokenIdentity and optional MCP session ID
// into a strictly bounded PIIVaultScope using min(ExpiresAt, ParentExpiresAt) as its expiration cap.
func PIIVaultScopeFromIdentity(identity auth.ExecutionTokenIdentity, sessionID string) PIIVaultScope {
	scope := PIIVaultScope{
		TokenID:   identity.TokenID,
		SessionID: strings.TrimSpace(sessionID),
		ExpiresAt: effectiveTokenExpiry(identity),
	}
	// Preserve parent token lineage so revoking a root token cascades immediately to substitute scopes.
	if identity.ParentTokenID != nil && *identity.ParentTokenID != uuid.Nil {
		scope.ParentTokenID = *identity.ParentTokenID
	}
	// Preserve Execution Grant lineage so revoking or tightening a Grant purges all Grant-backed scopes.
	if identity.GrantID != nil && *identity.GrantID != uuid.Nil {
		scope.GrantID = *identity.GrantID
	}
	return scope
}

// piiVaultScopeKey uniquely partitions stored PII mappings by presenting token and optional session.
type piiVaultScopeKey struct {
	tokenID   uuid.UUID
	sessionID string
}

// piiVaultScopeEntry stores bidirectional raw<->token mappings and eviction metadata for one scope.
type piiVaultScopeEntry struct {
	key           piiVaultScopeKey
	parentTokenID uuid.UUID
	grantID       uuid.UUID
	expiresAt     time.Time
	rawToToken    map[string]string
	tokenToRaw    map[string]string
}

// PIIVault holds bounded, TTL-expiring, CSPRNG-backed reversible PII token mappings in memory.
// Mappings are strictly isolated by (TokenID, SessionID) and support cascading eviction on token,
// parent-token, Grant, and single-session teardown.
type PIIVault struct {
	now                func() time.Time
	maxScopes          int
	maxEntriesPerScope int
	scopeTTL           time.Duration

	mu       sync.RWMutex
	scopes   map[piiVaultScopeKey]*piiVaultScopeEntry
	byToken  map[uuid.UUID]map[piiVaultScopeKey]struct{}
	byParent map[uuid.UUID]map[piiVaultScopeKey]struct{}
	byGrant  map[uuid.UUID]map[piiVaultScopeKey]struct{}
	closed   bool

	stopOnce sync.Once
	stopCh   chan struct{}
}

// NewPIIVault constructs a production ephemeral PII vault using default bounds, wall clock,
// and a periodic background expiry sweeper stopped by Close.
func NewPIIVault() *PIIVault {
	return newPIIVault(time.Now, defaultPIIVaultMaxScopes, defaultPIIVaultMaxEntriesPerScope, defaultPIIVaultScopeTTL, defaultPIIVaultSweepInterval)
}

// NewPIIVaultWithOptions constructs a PIIVault with injectable clock and custom bounds for deterministic tests.
// Background sweeping is disabled automatically when sweepInterval <= 0 so fake-clock tests stay race-free.
func NewPIIVaultWithOptions(
	now func() time.Time,
	maxScopes int,
	maxEntriesPerScope int,
	scopeTTL time.Duration,
	sweepInterval time.Duration,
) *PIIVault {
	return newPIIVault(now, maxScopes, maxEntriesPerScope, scopeTTL, sweepInterval)
}

// newPIIVault initializes all primary/secondary indexes and starts an optional periodic expiry sweeper.
func newPIIVault(
	now func() time.Time,
	maxScopes int,
	maxEntriesPerScope int,
	scopeTTL time.Duration,
	sweepInterval time.Duration,
) *PIIVault {
	// Default to wall clock when callers omit a custom clock.
	if now == nil {
		now = time.Now
	}
	// Apply safe positive default scope cap when callers pass non-positive bounds.
	if maxScopes <= 0 {
		maxScopes = defaultPIIVaultMaxScopes
	}
	// Apply safe positive default per-scope entry cap when callers pass non-positive bounds.
	if maxEntriesPerScope <= 0 {
		maxEntriesPerScope = defaultPIIVaultMaxEntriesPerScope
	}
	// Apply safe positive default scope TTL when callers omit a positive duration.
	if scopeTTL <= 0 {
		scopeTTL = defaultPIIVaultScopeTTL
	}
	v := &PIIVault{
		now:                now,
		maxScopes:          maxScopes,
		maxEntriesPerScope: maxEntriesPerScope,
		scopeTTL:           scopeTTL,
		scopes:             make(map[piiVaultScopeKey]*piiVaultScopeEntry),
		byToken:            make(map[uuid.UUID]map[piiVaultScopeKey]struct{}),
		byParent:           make(map[uuid.UUID]map[piiVaultScopeKey]struct{}),
		byGrant:            make(map[uuid.UUID]map[piiVaultScopeKey]struct{}),
		stopCh:             make(chan struct{}),
	}
	// Start periodic background sweeping only when a positive sweep interval is requested.
	if sweepInterval > 0 {
		go v.runSweeper(sweepInterval)
	}
	return v
}

// runSweeper periodically reclaims expired scopes until Close signals shutdown.
func (v *PIIVault) runSweeper(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		// Wait for either the next sweep tick or graceful vault shutdown.
		select {
		case <-ticker.C:
			v.SweepExpired()
		case <-v.stopCh:
			return
		}
	}
}

// Close stops the periodic sweeper goroutine and immediately purges all retained PII mappings from memory.
func (v *PIIVault) Close() {
	// Tolerate nil receivers cleanly during optional Engine teardown.
	if v == nil {
		return
	}
	v.stopOnce.Do(func() {
		close(v.stopCh)
	})
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	for key, entry := range v.scopes {
		clear(entry.rawToToken)
		clear(entry.tokenToRaw)
		delete(v.scopes, key)
	}
	clear(v.byToken)
	clear(v.byParent)
	clear(v.byGrant)
}

// Tokenize returns a deterministic CSPRNG-backed "{{pii:tok_<16_hex>}}" token for raw within scope.
// It fails closed on nil/expired scopes or capacity exhaustion so raw PII is never left unprotected.
func (v *PIIVault) Tokenize(scope PIIVaultScope, raw string) (string, error) {
	// Fail closed when the vault is uninitialized or token identity is missing.
	if v == nil || scope.TokenID == uuid.Nil {
		return "", ErrPIIVaultScopeInvalid
	}
	// Empty strings carry no sensitive content and do not consume vault slots.
	if raw == "" {
		return "", nil
	}

	now := v.now()
	effectiveExp, valid := v.computeScopeExpiry(now, scope.ExpiresAt)
	// Reject already-expired token scopes fail-closed before storing any mapping.
	if !valid {
		return "", ErrPIIVaultScopeInvalid
	}
	key := piiVaultScopeKey{
		tokenID:   scope.TokenID,
		sessionID: strings.TrimSpace(scope.SessionID),
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	// Reject new tokenizations after vault shutdown.
	if v.closed {
		return "", ErrPIIVaultScopeInvalid
	}

	entry, exists := v.scopes[key]
	// Evict an expired existing scope entry before evaluating reuse or capacity limits.
	if exists && !now.Before(entry.expiresAt) {
		v.removeScopeLocked(key)
		exists = false
		entry = nil
	}

	// Allocate a new bounded scope entry on first tokenization for this (tokenID, sessionID).
	if !exists {
		// Sweep expired scopes before failing closed when the global scope cap is reached.
		if len(v.scopes) >= v.maxScopes {
			v.sweepExpiredLocked(now)
		}
		// Fail closed if active live scopes still occupy the entire bounded capacity.
		if len(v.scopes) >= v.maxScopes {
			return "", ErrPIIVaultCapacityExceeded
		}
		entry = &piiVaultScopeEntry{
			key:           key,
			parentTokenID: scope.ParentTokenID,
			grantID:       scope.GrantID,
			expiresAt:     effectiveExp,
			rawToToken:    make(map[string]string),
			tokenToRaw:    make(map[string]string),
		}
		v.insertScopeLocked(entry)
	} else {
		// Cap an existing scope's expiry tightly if the caller's latest token metadata expires earlier.
		if effectiveExp.Before(entry.expiresAt) {
			entry.expiresAt = effectiveExp
		}
		// Avoid double-wrapping a value that is already a live PII token belonging to this exact scope.
		if _, alreadyToken := entry.tokenToRaw[raw]; alreadyToken {
			return raw, nil
		}
		// Reuse the existing token deterministically when raw was already tokenized in this scope.
		if existingTok, found := entry.rawToToken[raw]; found {
			return existingTok, nil
		}
	}

	// Enforce the per-scope entry cap fail-closed so unbounded payloads cannot exhaust memory.
	if len(entry.rawToToken) >= v.maxEntriesPerScope {
		return "", ErrPIIVaultCapacityExceeded
	}

	token, err := generateUniquePIIToken(entry.tokenToRaw)
	// Propagate CSPRNG or collision failures fail-closed rather than emitting predictable tokens.
	if err != nil {
		return "", err
	}
	entry.rawToToken[raw] = token
	entry.tokenToRaw[token] = raw
	return token, nil
}

// DetokenizeString replaces every "{{pii:tok_<16_hex>}}" token in s that belongs strictly to scope
// (and is unexpired) with its original raw value, leaving unknown or foreign-scope tokens untouched.
func (v *PIIVault) DetokenizeString(scope PIIVaultScope, s string) string {
	out, _ := v.detokenizeString(scope, s)
	return out
}

// detokenizeString performs a single-pass non-recursive detokenization over s, returning the rewritten
// string and all raw values substituted (for taint propagation on Capability App root inputs).
func (v *PIIVault) detokenizeString(scope PIIVaultScope, s string) (string, []string) {
	// Fast-path exit without locking when the vault is absent, identity is nil, or no token prefix appears.
	if v == nil || scope.TokenID == uuid.Nil || !strings.Contains(s, piiTokenPrefix) {
		return s, nil
	}

	now := v.now()
	key := piiVaultScopeKey{
		tokenID:   scope.TokenID,
		sessionID: strings.TrimSpace(scope.SessionID),
	}

	v.mu.RLock()
	// Closed vaults never resolve tokens.
	if v.closed {
		v.mu.RUnlock()
		return s, nil
	}
	entry, ok := v.scopes[key]
	// Missing or expired scopes must never detokenize values.
	if !ok || !now.Before(entry.expiresAt) {
		v.mu.RUnlock()
		return s, nil
	}
	out, replacedValues := replacePIITokensSinglePass(s, entry.tokenToRaw)
	v.mu.RUnlock()
	return out, replacedValues
}

// DetokenizeMap recursively walks input and returns a cloned copy whenever any token belonging to scope
// is replaced, guaranteeing the caller's original map, nested maps, and slices are never mutated in place.
func (v *PIIVault) DetokenizeMap(scope PIIVaultScope, input map[string]any) map[string]any {
	out, _ := v.DetokenizeMapWithValues(scope, input)
	return out
}

// DetokenizeMapWithValues detokenizes a cloned copy of input and also returns the distinct raw values
// substituted so Capability Apps can taint detokenized inputs against accidental echo leakage.
func (v *PIIVault) DetokenizeMapWithValues(scope PIIVaultScope, input map[string]any) (map[string]any, []string) {
	// Fast-path return when vault, scope identity, or input map is empty.
	if v == nil || scope.TokenID == uuid.Nil || len(input) == 0 {
		return input, nil
	}
	var collected []string
	seen := make(map[string]struct{})
	replaced, changed := v.detokenizeAnyValue(scope, input, &collected, seen)
	// Preserve caller's original map reference when zero tokens were substituted anywhere in the tree.
	if !changed {
		return input, nil
	}
	typed, ok := replaced.(map[string]any)
	// Defensive fallback in case the root container type ever differed unexpectedly.
	if !ok {
		return input, collected
	}
	return typed, collected
}

// detokenizeAnyValue walks strings, maps, and slices using copy-on-write semantics so caller inputs stay immutable.
func (v *PIIVault) detokenizeAnyValue(
	scope PIIVaultScope,
	val any,
	collected *[]string,
	seen map[string]struct{},
) (any, bool) {
	// Dispatch only on value kinds that can hold tokenized string content.
	switch typed := val.(type) {
	case string:
		out, rawVals := v.detokenizeString(scope, typed)
		// Report unchanged when no scope-owned tokens matched inside this string.
		if len(rawVals) == 0 {
			return typed, false
		}
		for _, raw := range rawVals {
			// Deduplicate substituted raw values for compact taint propagation.
			if _, dup := seen[raw]; !dup {
				seen[raw] = struct{}{}
				*collected = append(*collected, raw)
			}
		}
		return out, true

	case map[string]any:
		var cloned map[string]any
		for k, elem := range typed {
			nextElem, elemChanged := v.detokenizeAnyValue(scope, elem, collected, seen)
			// Allocate a fresh map lazily on the first changed descendant to avoid unnecessary copies.
			if elemChanged && cloned == nil {
				cloned = make(map[string]any, len(typed))
				for copyKey, copyVal := range typed {
					cloned[copyKey] = copyVal
				}
			}
			// Update only the newly allocated clone so the caller's map is never mutated.
			if cloned != nil && elemChanged {
				cloned[k] = nextElem
			}
		}
		// Return original reference when no nested entries changed.
		if cloned == nil {
			return typed, false
		}
		return cloned, true

	case map[string]string:
		var cloned map[string]string
		for k, elem := range typed {
			out, rawVals := v.detokenizeString(scope, elem)
			// Skip unchanged string header/map entries.
			if len(rawVals) == 0 {
				continue
			}
			// Copy-on-write clone on first modified entry.
			if cloned == nil {
				cloned = make(map[string]string, len(typed))
				for copyKey, copyVal := range typed {
					cloned[copyKey] = copyVal
				}
			}
			cloned[k] = out
			for _, raw := range rawVals {
				// Record each distinct substituted raw value once.
				if _, dup := seen[raw]; !dup {
					seen[raw] = struct{}{}
					*collected = append(*collected, raw)
				}
			}
		}
		// Return original map when no entries contained scope-owned tokens.
		if cloned == nil {
			return typed, false
		}
		return cloned, true

	case []any:
		var cloned []any
		for i, elem := range typed {
			nextElem, elemChanged := v.detokenizeAnyValue(scope, elem, collected, seen)
			// Copy-on-write slice allocation on first modified element.
			if elemChanged && cloned == nil {
				cloned = make([]any, len(typed))
				copy(cloned, typed)
			}
			// Write replaced values strictly into the cloned slice.
			if cloned != nil && elemChanged {
				cloned[i] = nextElem
			}
		}
		// Return original slice when zero elements changed.
		if cloned == nil {
			return typed, false
		}
		return cloned, true

	case []string:
		var cloned []string
		for i, elem := range typed {
			out, rawVals := v.detokenizeString(scope, elem)
			// Skip elements containing no scope-owned tokens.
			if len(rawVals) == 0 {
				continue
			}
			// Copy-on-write slice allocation on first modified string element.
			if cloned == nil {
				cloned = make([]string, len(typed))
				copy(cloned, typed)
			}
			cloned[i] = out
			for _, raw := range rawVals {
				// Record each distinct substituted raw value once.
				if _, dup := seen[raw]; !dup {
					seen[raw] = struct{}{}
					*collected = append(*collected, raw)
				}
			}
		}
		// Return original string slice when unchanged.
		if cloned == nil {
			return typed, false
		}
		return cloned, true

	default:
		return val, false
	}
}

// InvalidateToken purges every scope owned by tokenID as well as every child scope whose ParentTokenID == tokenID.
func (v *PIIVault) InvalidateToken(tokenID uuid.UUID) int {
	// Ignore nil vaults and nil token IDs defensively.
	if v == nil || tokenID == uuid.Nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	victims := make(map[piiVaultScopeKey]struct{})
	// Collect all direct scopes (stateless and stateful MCP sessions) belonging to tokenID.
	if direct, ok := v.byToken[tokenID]; ok {
		for key := range direct {
			victims[key] = struct{}{}
		}
	}
	// Collect all substitute child scopes derived from parent tokenID so revocation cascades completely.
	if children, ok := v.byParent[tokenID]; ok {
		for key := range children {
			victims[key] = struct{}{}
		}
	}
	purged := 0
	for key := range victims {
		// Count only live scopes actually removed from the primary map.
		if v.removeScopeLocked(key) {
			purged++
		}
	}
	return purged
}

// InvalidateGrant purges every scope backed by Execution Grant grantID on Grant revocation or revision bump.
func (v *PIIVault) InvalidateGrant(grantID uuid.UUID, _ int64) int {
	// Ignore nil vaults and nil Grant IDs defensively.
	if v == nil || grantID == uuid.Nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	grantScopes, ok := v.byGrant[grantID]
	// Fast-path exit when no active scopes belong to this Grant.
	if !ok || len(grantScopes) == 0 {
		return 0
	}
	keys := make([]piiVaultScopeKey, 0, len(grantScopes))
	for key := range grantScopes {
		keys = append(keys, key)
	}
	purged := 0
	for _, key := range keys {
		// Count each removed Grant-backed scope once.
		if v.removeScopeLocked(key) {
			purged++
		}
	}
	return purged
}

// PurgeSession immediately evicts the single (tokenID, sessionID) scope (used on MCP session DELETE/expiry).
func (v *PIIVault) PurgeSession(tokenID uuid.UUID, sessionID string) int {
	// Ignore nil vaults or unset token IDs defensively.
	if v == nil || tokenID == uuid.Nil {
		return 0
	}
	key := piiVaultScopeKey{
		tokenID:   tokenID,
		sessionID: strings.TrimSpace(sessionID),
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// Return 1 when the target session scope existed and was purged, 0 otherwise.
	if v.removeScopeLocked(key) {
		return 1
	}
	return 0
}

// SweepExpired evicts every scope whose effective TTL or token expiration ceiling has elapsed.
func (v *PIIVault) SweepExpired() int {
	// Tolerate nil vaults defensively.
	if v == nil {
		return 0
	}
	now := v.now()
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.sweepExpiredLocked(now)
}

// ActiveScopeCount returns the number of currently retained scopes (intended for observability and tests).
func (v *PIIVault) ActiveScopeCount() int {
	// Tolerate nil vaults safely.
	if v == nil {
		return 0
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.scopes)
}

// computeScopeExpiry computes min(now + scopeTTL, scopeExpiresAt) and reports whether the deadline is in the future.
func (v *PIIVault) computeScopeExpiry(now time.Time, scopeExpiresAt *time.Time) (time.Time, bool) {
	exp := now.Add(v.scopeTTL)
	// Never allow a vault scope to outlive the presenting token or its parent token.
	if scopeExpiresAt != nil && scopeExpiresAt.Before(exp) {
		exp = *scopeExpiresAt
	}
	// Reject already-expired deadlines fail-closed.
	if !now.Before(exp) {
		return time.Time{}, false
	}
	return exp, true
}

// insertScopeLocked registers entry in the primary scope map and all applicable secondary indexes under v.mu.
func (v *PIIVault) insertScopeLocked(entry *piiVaultScopeEntry) {
	v.scopes[entry.key] = entry
	addScopeIndex(v.byToken, entry.key.tokenID, entry.key)
	// Index under parent token ID when this scope belongs to a depth-1 substitute token.
	if entry.parentTokenID != uuid.Nil {
		addScopeIndex(v.byParent, entry.parentTokenID, entry.key)
	}
	// Index under Grant ID when this scope belongs to a Grant-backed token.
	if entry.grantID != uuid.Nil {
		addScopeIndex(v.byGrant, entry.grantID, entry.key)
	}
}

// removeScopeLocked removes key from the primary map, clears its PII maps, and prunes secondary indexes under v.mu.
func (v *PIIVault) removeScopeLocked(key piiVaultScopeKey) bool {
	entry, ok := v.scopes[key]
	// Ignore absent keys cleanly so repeated revocations stay idempotent.
	if !ok {
		return false
	}
	delete(v.scopes, key)
	removeScopeIndex(v.byToken, entry.key.tokenID, key)
	// Clean up parent lineage index when populated.
	if entry.parentTokenID != uuid.Nil {
		removeScopeIndex(v.byParent, entry.parentTokenID, key)
	}
	// Clean up Grant lineage index when populated.
	if entry.grantID != uuid.Nil {
		removeScopeIndex(v.byGrant, entry.grantID, key)
	}
	// Clear raw PII maps eagerly so garbage collection reclaims sensitive values promptly.
	clear(entry.rawToToken)
	clear(entry.tokenToRaw)
	return true
}

// sweepExpiredLocked removes all scopes whose expiresAt is at or before now while holding v.mu.
func (v *PIIVault) sweepExpiredLocked(now time.Time) int {
	var expired []piiVaultScopeKey
	for key, entry := range v.scopes {
		// Reclaim scopes whose deadline has arrived or passed.
		if !now.Before(entry.expiresAt) {
			expired = append(expired, key)
		}
	}
	purged := 0
	for _, key := range expired {
		// Remove each expired scope along with its secondary index entries.
		if v.removeScopeLocked(key) {
			purged++
		}
	}
	return purged
}

// addScopeIndex inserts key into index[id], allocating the inner set lazily.
func addScopeIndex(index map[uuid.UUID]map[piiVaultScopeKey]struct{}, id uuid.UUID, key piiVaultScopeKey) {
	bucket := index[id]
	// Lazily initialize the per-ID scope set on first insertion.
	if bucket == nil {
		bucket = make(map[piiVaultScopeKey]struct{})
		index[id] = bucket
	}
	bucket[key] = struct{}{}
}

// removeScopeIndex removes key from index[id] and deletes the bucket when empty to prevent map leaks.
func removeScopeIndex(index map[uuid.UUID]map[piiVaultScopeKey]struct{}, id uuid.UUID, key piiVaultScopeKey) {
	bucket, ok := index[id]
	// Skip when no secondary index bucket exists for id.
	if !ok {
		return
	}
	delete(bucket, key)
	// Prune empty buckets so revoked IDs leave zero residual memory.
	if len(bucket) == 0 {
		delete(index, id)
	}
}

// generateUniquePIIToken mints an 8-byte CSPRNG "{{pii:tok_<16_lowercase_hex>}}" token unused in existing.
func generateUniquePIIToken(existing map[string]string) (string, error) {
	var buf [piiTokenRandomBytes]byte
	for attempt := 0; attempt < piiTokenCollisionCap; attempt++ {
		// Source randomness strictly from OS CSPRNG so tokens cannot be guessed or correlated across scopes.
		if _, err := rand.Read(buf[:]); err != nil {
			return "", err
		}
		tok := piiTokenPrefix + hex.EncodeToString(buf[:]) + piiTokenSuffix
		// Retry defensively in the astronomical event of a random collision inside the scope.
		if _, dup := existing[tok]; !dup {
			return tok, nil
		}
	}
	return "", ErrPIIVaultCapacityExceeded
}

// replacePIITokensSinglePass scans s left-to-right once and replaces valid "{{pii:tok_<16_hex>}}" tokens
// present in tokenToRaw without re-scanning replacement text.
func replacePIITokensSinglePass(s string, tokenToRaw map[string]string) (string, []string) {
	var b strings.Builder
	var replacedValues []string
	lastCopied := 0

	for i := 0; i < len(s); {
		rel := strings.Index(s[i:], piiTokenPrefix)
		// Stop scanning once no further token prefixes remain in s.
		if rel < 0 {
			break
		}
		start := i + rel
		end := start + piiTokenTotalLen
		// Verify there are enough bytes remaining, exact closing suffix, and 16 lowercase hex digits.
		if end <= len(s) && s[end-len(piiTokenSuffix):end] == piiTokenSuffix && isLowerHex16(s[start+len(piiTokenPrefix):end-len(piiTokenSuffix)]) {
			candidate := s[start:end]
			// Substitute ONLY tokens registered in this exact scope; leave unknown or foreign-scope tokens untouched.
			if raw, ok := tokenToRaw[candidate]; ok {
				// Grow the output builder lazily only when at least one token actually resolves.
				if b.Len() == 0 {
					b.Grow(len(s))
				}
				b.WriteString(s[lastCopied:start])
				b.WriteString(raw)
				replacedValues = append(replacedValues, raw)
				lastCopied = end
				i = end
				continue
			}
		}
		// Advance past the prefix start so malformed or foreign tokens never cause an infinite loop.
		i = start + len(piiTokenPrefix)
	}

	// Return s untouched without allocation when zero tokens in s belonged to this scope.
	if len(replacedValues) == 0 {
		return s, nil
	}
	b.WriteString(s[lastCopied:])
	return b.String(), replacedValues
}

// isLowerHex16 reports whether s is exactly 16 lowercase hexadecimal ASCII characters.
func isLowerHex16(s string) bool {
	// Require exact 16-byte length matching 8 CSPRNG bytes.
	if len(s) != piiTokenHexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		// Accept strictly lowercase hex digits ('0'-'9', 'a'-'f').
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
