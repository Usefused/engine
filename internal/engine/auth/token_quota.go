package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

const (
	tokenQuotaWindow         = time.Minute
	tokenQuotaSweepInterval  = time.Minute
	tokenQuotaKVKeyPrefix    = "v1.quota."
	tokenQuotaLeaseTTL       = 5 * time.Minute
	tokenQuotaMaxCASAttempts = 16
	tokenQuotaBucketWidthMs  = int64(250)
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
	tokenID          uuid.UUID
	reservedRPM      bool
	reservedCon      bool
	reservedBucketMs int64
}

type tokenQuotaState struct {
	inFlight   int
	timestamps []time.Time
}

// kvRollingBucket aggregates per-minute RPM hits into 250ms sub-buckets (<= 240 buckets = ~6 KiB max even at millions of RPM).
type kvRollingBucket struct {
	BucketMs int64 `json:"b"`
	Count    int   `json:"c"`
}

// kvTokenQuotaState is the compacted JetStream KV payload stored per limited token, parent, or Grant UUID.
type kvTokenQuotaState struct {
	RPM    []kvRollingBucket `json:"r,omitempty"`
	Leases map[string]int64  `json:"l,omitempty"`
}

// TokenQuotaLimiter atomically enforces per-minute sliding-window rate limits and in-flight
// concurrency limits across token, parent, and Grant tiers so spawning N tokens can never
// multiply a parent or Grant's quota allowance. When backed by JetStream KV, limits are shared
// authoritatively across horizontal Engine replicas; when kv is nil, enforcement stays in-memory.
type TokenQuotaLimiter struct {
	now func() time.Time
	kv  nats.KeyValue

	mu        sync.Mutex
	states    map[uuid.UUID]*tokenQuotaState
	lastSweep time.Time
}

// NewTokenQuotaLimiter constructs an in-memory quota limiter using the wall clock.
func NewTokenQuotaLimiter() *TokenQuotaLimiter {
	return NewTokenQuotaLimiterWithClock(time.Now)
}

// NewTokenQuotaLimiterWithClock constructs an in-memory quota limiter with an injectable clock for deterministic tests.
func NewTokenQuotaLimiterWithClock(now func() time.Time) *TokenQuotaLimiter {
	return NewJetStreamTokenQuotaLimiterWithClock(nil, now)
}

// NewJetStreamTokenQuotaLimiter constructs a JetStream KV-backed distributed quota limiter using the wall clock.
func NewJetStreamTokenQuotaLimiter(kv nats.KeyValue) *TokenQuotaLimiter {
	return NewJetStreamTokenQuotaLimiterWithClock(kv, time.Now)
}

// NewJetStreamTokenQuotaLimiterWithClock constructs a JetStream KV-backed quota limiter with an injectable clock
// (falling back cleanly to in-memory enforcement when kv is nil).
func NewJetStreamTokenQuotaLimiterWithClock(kv nats.KeyValue, now func() time.Time) *TokenQuotaLimiter {
	// Fall back to time.Now when callers omit a custom clock.
	if now == nil {
		now = time.Now
	}
	return &TokenQuotaLimiter{
		now:    now,
		kv:     kv,
		states: make(map[uuid.UUID]*tokenQuotaState),
	}
}

// Acquire atomically reserves RPM and concurrency slots across token, parent, and Grant tiers.
// Partial reservations roll back completely on denial, and the returned release function decrements
// reserved concurrency slots idempotently.
func (l *TokenQuotaLimiter) Acquire(spec TokenQuotaSpec) (func(), error) {
	// Fail closed if limiter or token identity is missing.
	if l == nil || spec.TokenID == uuid.Nil {
		return nil, ErrExecutionTokenUnauthorized
	}
	targets := buildQuotaTargets(spec)
	// Fast path when none of the tiers configures a rate or concurrency limit.
	if len(targets) == 0 {
		return func() {}, nil
	}
	// Coordinate quotas through JetStream KV whenever a distributed bucket is attached.
	if l.kv != nil {
		return l.acquireKV(targets)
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
	// Read directly from JetStream KV when distributed coordination is active.
	if l.kv != nil {
		return l.snapshotKV(tokenID)
	}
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

// quotaKVKey returns the canonical JetStream KV key for one token, parent, or Grant UUID.
func quotaKVKey(id uuid.UUID) string {
	return tokenQuotaKVKeyPrefix + id.String()
}

// isKVCASConflict reports whether a JetStream KV write failed due to a concurrent optimistic CAS conflict.
func isKVCASConflict(err error) bool {
	// nats.go maps key creation races to ErrKeyExists; update CAS races surface as ErrKeyExists or wrong-last-sequence (10071).
	if errors.Is(err, nats.ErrKeyExists) {
		return true
	}
	var apiErr *nats.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == nats.JSErrCodeStreamWrongLastSequence
}

// rollingBucketStartMs floors now onto its 250ms rolling sub-bucket boundary so RPM state stays <= 240 entries.
func rollingBucketStartMs(now time.Time) int64 {
	return (now.UnixMilli() / tokenQuotaBucketWidthMs) * tokenQuotaBucketWidthMs
}

// sumKVRPMCount sums the hit counts across all active 250ms rolling sub-buckets.
func sumKVRPMCount(buckets []kvRollingBucket) int {
	total := 0
	for _, b := range buckets {
		total += b.Count
	}
	return total
}

// pruneKVQuotaState drops expired 250ms RPM sub-buckets, zero-count buckets, and expired crash-safe concurrency leases in place.
func pruneKVQuotaState(state *kvTokenQuotaState, now time.Time) {
	nowNano := now.UnixNano()
	cutoffMs := now.Add(-tokenQuotaWindow).UnixMilli()
	// Retain only positive-count sub-buckets strictly inside (now - 1m, now].
	if len(state.RPM) > 0 {
		kept := state.RPM[:0]
		for _, bucket := range state.RPM {
			if bucket.BucketMs > cutoffMs && bucket.Count > 0 {
				kept = append(kept, bucket)
			}
		}
		// Release the backing slice once all sub-buckets have expired or drained.
		if len(kept) == 0 {
			state.RPM = nil
		} else {
			state.RPM = kept
		}
	}
	// Reclaim concurrency leases whose crash-safety TTL has expired so dead replicas cannot wedge slots.
	for id, expNano := range state.Leases {
		if expNano <= nowNano {
			delete(state.Leases, id)
		}
	}
}

// updateKVQuotaState executes one optimistic CAS read-modify-write loop on key, persisting only when mutate reports a change.
func (l *TokenQuotaLimiter) updateKVQuotaState(
	key string,
	mutate func(state *kvTokenQuotaState, now time.Time) (changed bool, err error),
) error {
	for attempt := 0; attempt < tokenQuotaMaxCASAttempts; attempt++ {
		entry, err := l.kv.Get(key)
		var (
			state   kvTokenQuotaState
			rev     uint64
			existed bool
		)
		// Start from an empty state when the key does not yet exist; propagate unexpected storage errors fail-closed.
		if errors.Is(err, nats.ErrKeyNotFound) {
			existed = false
		} else if err != nil {
			return fmt.Errorf("load token quota KV state: %w", err)
		} else {
			existed = true
			rev = entry.Revision()
			// Reject corrupt KV payloads fail-closed instead of silently resetting active quotas.
			if len(entry.Value()) > 0 {
				if decErr := json.Unmarshal(entry.Value(), &state); decErr != nil {
					return fmt.Errorf("decode token quota KV state: %w", decErr)
				}
			}
		}

		now := l.now()
		pruneKVQuotaState(&state, now)
		changed, mutateErr := mutate(&state, now)
		// Return denial sentinels or no-op completions immediately without issuing a KV write.
		if mutateErr != nil || !changed {
			return mutateErr
		}

		payload, encErr := json.Marshal(state)
		// Abort if state encoding unexpectedly fails.
		if encErr != nil {
			return fmt.Errorf("encode token quota KV state: %w", encErr)
		}
		var writeErr error
		// Use Create for brand-new keys and revision-pinned Update for existing keys to guarantee atomic CAS.
		if existed {
			_, writeErr = l.kv.Update(key, payload, rev)
		} else {
			_, writeErr = l.kv.Create(key, payload)
		}
		// Succeed immediately once the CAS write commits.
		if writeErr == nil {
			return nil
		}
		// Retry on optimistic CAS contention; propagate transport or permission errors immediately.
		if !isKVCASConflict(writeErr) {
			return fmt.Errorf("write token quota KV state: %w", writeErr)
		}
	}
	return errors.New("token quota JetStream CAS contention exceeded retry budget")
}

// acquireKV reserves RPM and concurrency slots across every target tier in JetStream KV with exact reservation-ID rollback.
func (l *TokenQuotaLimiter) acquireKV(targets []tokenQuotaTarget) (func(), error) {
	reservationID := uuid.NewString()
	reservations := make([]tokenQuotaReservation, 0, len(targets))

	for _, target := range targets {
		res, err := l.reserveKVTarget(target, reservationID)
		// Roll back every earlier tier reservation on denial or coordination error so rejected calls never leak quota.
		if err != nil {
			l.rollbackKVReservations(reservations, reservationID)
			return nil, err
		}
		reservations = append(reservations, res)
	}

	concurrencyIDs := make([]uuid.UUID, 0, len(reservations))
	for _, res := range reservations {
		// Track only tiers where this Acquire call inserted a concurrency lease.
		if res.reservedCon {
			concurrencyIDs = append(concurrencyIDs, res.tokenID)
		}
	}
	// Return a fast no-op release when only RPM limits were configured.
	if len(concurrencyIDs) == 0 {
		return func() {}, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			l.releaseKVConcurrency(concurrencyIDs, reservationID)
		})
	}, nil
}

// reserveKVTarget atomically checks and records one tier's concurrency lease and aggregated 250ms RPM bucket in JetStream KV.
func (l *TokenQuotaLimiter) reserveKVTarget(target tokenQuotaTarget, reservationID string) (tokenQuotaReservation, error) {
	var res tokenQuotaReservation
	err := l.updateKVQuotaState(quotaKVKey(target.tokenID), func(state *kvTokenQuotaState, now time.Time) (bool, error) {
		// Reject concurrency exhaustion before recording an RPM hit so rejected calls do not burn RPM budget.
		if target.concurrencyLimit != nil {
			// Fail closed on non-positive ceilings or saturated active concurrency leases.
			if *target.concurrencyLimit <= 0 || len(state.Leases) >= *target.concurrencyLimit {
				return false, ErrTokenConcurrencyLimitExceeded
			}
		}
		// Reject RPM exhaustion across the active 60-second rolling sub-bucket window.
		if target.rateLimitRPM != nil {
			// Fail closed on non-positive ceilings or saturated aggregated rolling-window hits.
			if *target.rateLimitRPM <= 0 || sumKVRPMCount(state.RPM) >= *target.rateLimitRPM {
				return false, ErrTokenRateLimitExceeded
			}
		}

		res = tokenQuotaReservation{tokenID: target.tokenID}
		// Attach a crash-safe bounded lease when this tier enforces a concurrency limit.
		if target.concurrencyLimit != nil {
			if state.Leases == nil {
				state.Leases = make(map[string]int64, 1)
			}
			state.Leases[reservationID] = now.Add(tokenQuotaLeaseTTL).UnixNano()
			res.reservedCon = true
		}
		// Increment the matching 250ms sub-bucket (or append a new one) when this tier enforces a per-minute limit.
		if target.rateLimitRPM != nil {
			bucketMs := rollingBucketStartMs(now)
			res.reservedRPM = true
			res.reservedBucketMs = bucketMs
			incremented := false
			// Scan backward because the current 250ms sub-bucket is almost always at the tail.
			for i := len(state.RPM) - 1; i >= 0; i-- {
				if state.RPM[i].BucketMs == bucketMs {
					state.RPM[i].Count++
					incremented = true
					break
				}
			}
			// Append a new sub-bucket when no entry exists yet for this 250ms interval.
			if !incremented {
				state.RPM = append(state.RPM, kvRollingBucket{BucketMs: bucketMs, Count: 1})
			}
		}
		return res.reservedCon || res.reservedRPM, nil
	})
	if err != nil {
		return tokenQuotaReservation{}, err
	}
	return res, nil
}

// rollbackKVReservations decrements only the exact sub-bucket and concurrency lease written by an aborted Acquire across earlier tiers.
func (l *TokenQuotaLimiter) rollbackKVReservations(reservations []tokenQuotaReservation, reservationID string) {
	for i := len(reservations) - 1; i >= 0; i-- {
		res := reservations[i]
		_ = l.updateKVQuotaState(quotaKVKey(res.tokenID), func(state *kvTokenQuotaState, _ time.Time) (bool, error) {
			changed := false
			// Remove only the exact concurrency lease written by this aborted Acquire.
			if res.reservedCon && state.Leases != nil {
				if _, exists := state.Leases[reservationID]; exists {
					delete(state.Leases, reservationID)
					changed = true
				}
			}
			// Decrement only the exact 250ms sub-bucket incremented by this aborted Acquire without disturbing concurrent hits.
			if res.reservedRPM && len(state.RPM) > 0 {
				for idx := len(state.RPM) - 1; idx >= 0; idx-- {
					if state.RPM[idx].BucketMs != res.reservedBucketMs {
						continue
					}
					state.RPM[idx].Count--
					changed = true
					// Drop empty sub-buckets immediately so KV state stays compact.
					if state.RPM[idx].Count <= 0 {
						state.RPM = append(state.RPM[:idx], state.RPM[idx+1:]...)
					}
					break
				}
			}
			return changed, nil
		})
	}
}

// releaseKVConcurrency removes reservationID from each reserved tier's active concurrency lease map in JetStream KV.
func (l *TokenQuotaLimiter) releaseKVConcurrency(tokenIDs []uuid.UUID, reservationID string) {
	for _, tokenID := range tokenIDs {
		_ = l.updateKVQuotaState(quotaKVKey(tokenID), func(state *kvTokenQuotaState, _ time.Time) (bool, error) {
			// Skip writing when the lease already expired or was never present.
			if state.Leases == nil {
				return false, nil
			}
			if _, exists := state.Leases[reservationID]; !exists {
				return false, nil
			}
			delete(state.Leases, reservationID)
			return true, nil
		})
	}
}

// snapshotKV reads and prunes one target's JetStream KV quota entry to report active concurrency and RPM counts.
func (l *TokenQuotaLimiter) snapshotKV(tokenID uuid.UUID) (inFlight int, recentRPM int) {
	entry, err := l.kv.Get(quotaKVKey(tokenID))
	// Absent or unreadable keys report zero active usage for diagnostic callers.
	if err != nil || len(entry.Value()) == 0 {
		return 0, 0
	}
	var state kvTokenQuotaState
	if json.Unmarshal(entry.Value(), &state) != nil {
		return 0, 0
	}
	pruneKVQuotaState(&state, l.now())
	return len(state.Leases), sumKVRPMCount(state.RPM)
}
