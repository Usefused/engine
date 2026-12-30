package auth

import (
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	tokenQuotaWindow        = time.Minute
	tokenQuotaSweepInterval = time.Minute
)

var (
	// ErrTokenRateLimitExceeded indicates either the token or its parent exhausted its per-minute quota.
	ErrTokenRateLimitExceeded = errors.New("execution token rate limit exceeded")
	// ErrTokenConcurrencyLimitExceeded indicates either the token or its parent exhausted its in-flight concurrency limit.
	ErrTokenConcurrencyLimitExceeded = errors.New("execution token concurrency limit exceeded")
)

// TokenQuotaSpec captures the child, optional parent, and optional Grant ceilings enforced atomically on one execution.
type TokenQuotaSpec struct {
	TokenID                uuid.UUID
	RateLimitRPM           *int
	ConcurrencyLimit       *int
	ParentTokenID          *uuid.UUID
	ParentRateLimitRPM     *int
	ParentConcurrencyLimit *int
	GrantID                *uuid.UUID
	GrantRateLimitRPM      *int
	GrantConcurrencyLimit  *int
}

// QuotaSpecFromIdentity extracts the 3-tier [token, parent, grant] quota ceilings from a validated identity.
func QuotaSpecFromIdentity(identity ExecutionTokenIdentity) TokenQuotaSpec {
	return TokenQuotaSpec{
		TokenID:                identity.TokenID,
		RateLimitRPM:           identity.RateLimitRPM,
		ConcurrencyLimit:       identity.ConcurrencyLimit,
		ParentTokenID:          identity.ParentTokenID,
		ParentRateLimitRPM:     identity.ParentRateLimitRPM,
		ParentConcurrencyLimit: identity.ParentConcurrencyLimit,
		GrantID:                identity.GrantID,
		GrantRateLimitRPM:      identity.GrantRateLimitRPM,
		GrantConcurrencyLimit:  identity.GrantConcurrencyLimit,
	}
}

type tokenQuotaTarget struct {
	tokenID          uuid.UUID
	rateLimitRPM     *int
	concurrencyLimit *int
}

type tokenQuotaReservation struct {
	tokenID     uuid.UUID
	reservedRPM bool
	reservedCon bool
}

type tokenQuotaState struct {
	inFlight   int
	timestamps []time.Time
}

// TokenQuotaLimiter atomically enforces per-minute sliding-window rate limits and in-flight
// concurrency limits across both a substitute token and its parent token so spawning N
// substitutes can never multiply the parent's quota allowance.
type TokenQuotaLimiter struct {
	now func() time.Time

	mu        sync.Mutex
	states    map[uuid.UUID]*tokenQuotaState
	lastSweep time.Time
}

// NewTokenQuotaLimiter constructs a production quota limiter using the wall clock.
func NewTokenQuotaLimiter() *TokenQuotaLimiter {
	return NewTokenQuotaLimiterWithClock(time.Now)
}

// NewTokenQuotaLimiterWithClock constructs a quota limiter with an injectable clock for deterministic tests.
func NewTokenQuotaLimiterWithClock(now func() time.Time) *TokenQuotaLimiter {
	// Fall back to time.Now when callers omit a custom clock.
	if now == nil {
		now = time.Now
	}
	return &TokenQuotaLimiter{
		now:    now,
		states: make(map[uuid.UUID]*tokenQuotaState),
	}
}

// Acquire atomically reserves RPM and concurrency slots across both the presenting token
// and its parent token (if present). Partial reservations roll back completely on denial,
// and the returned release function decrements reserved concurrency slots idempotently.
func (l *TokenQuotaLimiter) Acquire(spec TokenQuotaSpec) (func(), error) {
	// Fail closed if limiter or token identity is missing.
	if l == nil || spec.TokenID == uuid.Nil {
		return nil, ErrExecutionTokenUnauthorized
	}
	targets := buildQuotaTargets(spec)
	// Fast path when neither child nor parent configures any rate or concurrency limit.
	if len(targets) == 0 {
		return func() {}, nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	cutoff := now.Add(-tokenQuotaWindow)
	// Periodically reclaim idle expired token buckets so short-lived substitutes cannot leak memory unboundedly.
	l.sweepIdleStatesLocked(now, cutoff)
	reservations := make([]tokenQuotaReservation, 0, len(targets))

	// Reserve each target in order and roll back all earlier reservations atomically if any target denies.
	for _, target := range targets {
		res, err := l.reserveTargetLocked(target, now, cutoff)
		// Any child or parent denial rolls back every prior reservation in this Acquire call.
		if err != nil {
			l.rollbackReservationsLocked(reservations)
			return nil, err
		}
		reservations = append(reservations, res)
	}

	concurrencyIDs := make([]uuid.UUID, 0, len(reservations))
	for _, res := range reservations {
		// Only targets whose concurrency slot was incremented need a corresponding release decrement.
		if res.reservedCon {
			concurrencyIDs = append(concurrencyIDs, res.tokenID)
		}
	}

	// Fast no-op release when only RPM limits were configured.
	if len(concurrencyIDs) == 0 {
		return func() {}, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			l.releaseConcurrency(concurrencyIDs)
		})
	}, nil
}

// Snapshot returns current in-flight count and active-window RPM count for one token ID (used by diagnostics/tests).
func (l *TokenQuotaLimiter) Snapshot(tokenID uuid.UUID) (inFlight int, recentRPM int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	state, ok := l.states[tokenID]
	// Absent tokens have zero active concurrency and zero window requests.
	if !ok {
		return 0, 0
	}
	pruneExpiredTimestamps(state, l.now().Add(-tokenQuotaWindow))
	return state.inFlight, len(state.timestamps)
}

// buildQuotaTargets constructs the deduplicated list of up to 3 limited tiers: [token, parent, grant].
func buildQuotaTargets(spec TokenQuotaSpec) []tokenQuotaTarget {
	targets := make([]tokenQuotaTarget, 0, 3)
	// Include presenting token tier when it enforces its own RPM or concurrency ceiling.
	if spec.RateLimitRPM != nil || spec.ConcurrencyLimit != nil {
		targets = append(targets, tokenQuotaTarget{
			tokenID:          spec.TokenID,
			rateLimitRPM:     spec.RateLimitRPM,
			concurrencyLimit: spec.ConcurrencyLimit,
		})
	}
	// Include distinct parent tier whenever the parent enforces an RPM or concurrency ceiling.
	if spec.ParentTokenID != nil && *spec.ParentTokenID != uuid.Nil && *spec.ParentTokenID != spec.TokenID &&
		(spec.ParentRateLimitRPM != nil || spec.ParentConcurrencyLimit != nil) {
		targets = append(targets, tokenQuotaTarget{
			tokenID:          *spec.ParentTokenID,
			rateLimitRPM:     spec.ParentRateLimitRPM,
			concurrencyLimit: spec.ParentConcurrencyLimit,
		})
	}
	// Include distinct Grant tier so minting N ephemeral JWTs can never multiply the Grant's shared quota ceiling.
	if spec.GrantID != nil && *spec.GrantID != uuid.Nil && *spec.GrantID != spec.TokenID &&
		(spec.ParentTokenID == nil || *spec.GrantID != *spec.ParentTokenID) &&
		(spec.GrantRateLimitRPM != nil || spec.GrantConcurrencyLimit != nil) {
		targets = append(targets, tokenQuotaTarget{
			tokenID:          *spec.GrantID,
			rateLimitRPM:     spec.GrantRateLimitRPM,
			concurrencyLimit: spec.GrantConcurrencyLimit,
		})
	}
	return targets
}

// sweepIdleStatesLocked amortizes memory reclamation of expired, idle token states across Acquire calls.
func (l *TokenQuotaLimiter) sweepIdleStatesLocked(now, cutoff time.Time) {
	// Skip full map scans until at least one sweep interval has elapsed since the previous cleanup.
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < tokenQuotaSweepInterval {
		return
	}
	l.lastSweep = now
	for tokenID, state := range l.states {
		// Active in-flight tokens must remain tracked until their concurrency release completes.
		if state.inFlight > 0 {
			continue
		}
		// Because timestamps append monotonically, checking the newest entry identifies expired idle buckets in O(1).
		if len(state.timestamps) == 0 || !state.timestamps[len(state.timestamps)-1].After(cutoff) {
			delete(l.states, tokenID)
		}
	}
}

// reserveTargetLocked checks and mutates one token's concurrency and sliding-window RPM state under lock.
func (l *TokenQuotaLimiter) reserveTargetLocked(target tokenQuotaTarget, now, cutoff time.Time) (tokenQuotaReservation, error) {
	state := l.states[target.tokenID]
	// Allocate per-token quota tracking lazily on first limited call.
	if state == nil {
		state = &tokenQuotaState{}
		l.states[target.tokenID] = state
	}
	pruneExpiredTimestamps(state, cutoff)

	// Reject concurrency exhaustion before recording an RPM event so rejected calls do not burn RPM budget.
	if target.concurrencyLimit != nil {
		// Fail closed on non-positive ceilings or saturated in-flight slots.
		if *target.concurrencyLimit <= 0 || state.inFlight >= *target.concurrencyLimit {
			l.pruneIdleStateLocked(target.tokenID, state)
			return tokenQuotaReservation{}, ErrTokenConcurrencyLimitExceeded
		}
	}
	// Reject RPM exhaustion across the sliding 60-second window.
	if target.rateLimitRPM != nil {
		// Fail closed on non-positive ceilings or saturated rolling-minute buckets.
		if *target.rateLimitRPM <= 0 || len(state.timestamps) >= *target.rateLimitRPM {
			l.pruneIdleStateLocked(target.tokenID, state)
			return tokenQuotaReservation{}, ErrTokenRateLimitExceeded
		}
	}

	res := tokenQuotaReservation{tokenID: target.tokenID}
	// Record concurrency reservation only when this target enforces a concurrency ceiling.
	if target.concurrencyLimit != nil {
		state.inFlight++
		res.reservedCon = true
	}
	// Record sliding-window timestamp only when this target enforces an RPM ceiling.
	if target.rateLimitRPM != nil {
		state.timestamps = append(state.timestamps, now)
		res.reservedRPM = true
	}
	return res, nil
}

// rollbackReservationsLocked reverses every earlier child/parent reservation atomically when a later target denies.
func (l *TokenQuotaLimiter) rollbackReservationsLocked(reservations []tokenQuotaReservation) {
	for i := len(reservations) - 1; i >= 0; i-- {
		res := reservations[i]
		state, ok := l.states[res.tokenID]
		// Guard against missing entries defensively during reverse rollback.
		if !ok {
			continue
		}
		// Roll back concurrency increment defensively without dropping below zero.
		if res.reservedCon && state.inFlight > 0 {
			state.inFlight--
		}
		// Roll back the timestamp appended at the tail of this reservation.
		if res.reservedRPM && len(state.timestamps) > 0 {
			state.timestamps = state.timestamps[:len(state.timestamps)-1]
		}
		l.pruneIdleStateLocked(res.tokenID, state)
	}
}

// releaseConcurrency decrements in-flight slots for each reserved token and prunes idle map entries.
func (l *TokenQuotaLimiter) releaseConcurrency(tokenIDs []uuid.UUID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := l.now().Add(-tokenQuotaWindow)
	for _, tokenID := range tokenIDs {
		state, ok := l.states[tokenID]
		// Skip entries already removed or never allocated.
		if !ok {
			continue
		}
		// Clamp decrement at zero so defensive double-calls cannot underflow.
		if state.inFlight > 0 {
			state.inFlight--
		}
		pruneExpiredTimestamps(state, cutoff)
		l.pruneIdleStateLocked(tokenID, state)
	}
}

// pruneIdleStateLocked deletes empty token state buckets so short-lived substitute tokens never leak memory.
func (l *TokenQuotaLimiter) pruneIdleStateLocked(tokenID uuid.UUID, state *tokenQuotaState) {
	// Evict immediately once both in-flight concurrency and rolling RPM window are empty.
	if state.inFlight == 0 && len(state.timestamps) == 0 {
		delete(l.states, tokenID)
	}
}

// pruneExpiredTimestamps drops all timestamps at or before cutoff while preserving sorted order.
func pruneExpiredTimestamps(state *tokenQuotaState, cutoff time.Time) {
	// Timestamps are appended monotonically, so find the first timestamp strictly after cutoff.
	firstValid := 0
	for firstValid < len(state.timestamps) && !state.timestamps[firstValid].After(cutoff) {
		firstValid++
	}
	// Avoid shifting when every retained timestamp is still within the active 60s window.
	if firstValid == 0 {
		return
	}
	remaining := len(state.timestamps) - firstValid
	// Release the backing array once all historical timestamps expire.
	if remaining == 0 {
		state.timestamps = nil
		return
	}
	copy(state.timestamps, state.timestamps[firstValid:])
	state.timestamps = state.timestamps[:remaining]
}
