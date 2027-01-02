package auth

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestTokenQuotaLimiterEnforcesSharedParentRPMAndSlidingWindow proves N substitutes share parent RPM.
func TestTokenQuotaLimiterEnforcesSharedParentRPMAndSlidingWindow(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	limiter := NewTokenQuotaLimiterWithClock(clock.Now)
	parentID := uuid.New()
	sub1, sub2, sub3 := uuid.New(), uuid.New(), uuid.New()
	parentRPM := 3

	// Three distinct substitute tokens consume the parent's entire 3-RPM allowance combined.
	for _, childID := range []uuid.UUID{sub1, sub2, sub3} {
		rel, err := limiter.Acquire(TokenQuotaSpec{
			TokenID:            childID,
			ParentTokenID:      &parentID,
			ParentRateLimitRPM: &parentRPM,
		})
		if err != nil {
			t.Fatalf("Acquire(%s) failed unexpectedly: %v", childID, err)
		}
		rel()
	}

	// A fourth call on any substitute must be rejected by the shared parent RPM ceiling.
	if _, err := limiter.Acquire(TokenQuotaSpec{
		TokenID:            sub1,
		ParentTokenID:      &parentID,
		ParentRateLimitRPM: &parentRPM,
	}); !errors.Is(err, ErrTokenRateLimitExceeded) {
		t.Fatalf("4th call err = %v, want ErrTokenRateLimitExceeded", err)
	}

	// Advancing past the 60-second sliding window frees the parent's RPM budget.
	clock.Advance(61 * time.Second)
	rel, err := limiter.Acquire(TokenQuotaSpec{
		TokenID:            sub2,
		ParentTokenID:      &parentID,
		ParentRateLimitRPM: &parentRPM,
	})
	if err != nil {
		t.Fatalf("Acquire after window expiry failed: %v", err)
	}
	rel()
}

// TestTokenQuotaLimiterAtomicRollbackOnPartialFailure proves child reservations roll back when parent denies and vice versa.
func TestTokenQuotaLimiterAtomicRollbackOnPartialFailure(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	limiter := NewTokenQuotaLimiterWithClock(clock.Now)
	parentID := uuid.New()
	childA, childB := uuid.New(), uuid.New()

	// Case 1: Parent concurrency is already full via childA; childB has plenty of own RPM & concurrency.
	parentConc, childConc := 1, 5
	parentRPM, childRPM := 10, 5
	relA, err := limiter.Acquire(TokenQuotaSpec{
		TokenID:                childA,
		RateLimitRPM:           &childRPM,
		ConcurrencyLimit:       &childConc,
		ParentTokenID:          &parentID,
		ParentRateLimitRPM:     &parentRPM,
		ParentConcurrencyLimit: &parentConc,
	})
	if err != nil {
		t.Fatalf("childA Acquire: %v", err)
	}

	// childB reserves child slots first, then parent denies concurrency -> childB must roll back both concurrency AND RPM!
	if _, err := limiter.Acquire(TokenQuotaSpec{
		TokenID:                childB,
		RateLimitRPM:           &childRPM,
		ConcurrencyLimit:       &childConc,
		ParentTokenID:          &parentID,
		ParentRateLimitRPM:     &parentRPM,
		ParentConcurrencyLimit: &parentConc,
	}); !errors.Is(err, ErrTokenConcurrencyLimitExceeded) {
		t.Fatalf("childB err = %v, want ErrTokenConcurrencyLimitExceeded", err)
	}
	inFlightB, rpmB := limiter.Snapshot(childB)
	if inFlightB != 0 || rpmB != 0 {
		t.Fatalf("childB leaked reservation after parent denial: inFlight=%d rpm=%d", inFlightB, rpmB)
	}

	// Release childA twice to prove idempotent release via sync.Once.
	relA()
	relA()
	inFlightP, rpmP := limiter.Snapshot(parentID)
	if inFlightP != 0 || rpmP != 1 {
		t.Fatalf("parent state after idempotent release: inFlight=%d rpm=%d, want 0/1", inFlightP, rpmP)
	}

	// Case 2: Child denies RPM while parent still has room -> parent RPM and concurrency must remain untouched.
	tinyChildRPM := 1
	relB1, err := limiter.Acquire(TokenQuotaSpec{
		TokenID:                childB,
		RateLimitRPM:           &tinyChildRPM,
		ConcurrencyLimit:       &childConc,
		ParentTokenID:          &parentID,
		ParentRateLimitRPM:     &parentRPM,
		ParentConcurrencyLimit: &parentConc,
	})
	if err != nil {
		t.Fatalf("childB first Acquire: %v", err)
	}
	relB1()

	// Now childB is at 1/1 RPM, parent is at 2/10 RPM. Second childB call must not charge parent!
	if _, err := limiter.Acquire(TokenQuotaSpec{
		TokenID:                childB,
		RateLimitRPM:           &tinyChildRPM,
		ConcurrencyLimit:       &childConc,
		ParentTokenID:          &parentID,
		ParentRateLimitRPM:     &parentRPM,
		ParentConcurrencyLimit: &parentConc,
	}); !errors.Is(err, ErrTokenRateLimitExceeded) {
		t.Fatalf("childB second Acquire err = %v, want ErrTokenRateLimitExceeded", err)
	}
	inFlightP2, rpmP2 := limiter.Snapshot(parentID)
	if inFlightP2 != 0 || rpmP2 != 2 {
		t.Fatalf("parent was charged on child denial: inFlight=%d rpm=%d, want 0/2", inFlightP2, rpmP2)
	}
}

// TestTokenQuotaLimiterConcurrentStress enforces parent concurrency ceiling under race detector.
func TestTokenQuotaLimiterConcurrentStress(t *testing.T) {
	limiter := NewTokenQuotaLimiter()
	parentID := uuid.New()
	children := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	parentConc := 3
	childConc := 2

	var active atomic.Int32
	var maxObserved atomic.Int32
	var wg sync.WaitGroup

	for i := range 24 {
		wg.Add(1)
		childID := children[i%len(children)]
		go func() {
			defer wg.Done()
			for range 10 {
				rel, err := limiter.Acquire(TokenQuotaSpec{
					TokenID:                childID,
					ConcurrencyLimit:       &childConc,
					ParentTokenID:          &parentID,
					ParentConcurrencyLimit: &parentConc,
				})
				if err != nil {
					time.Sleep(time.Millisecond)
					continue
				}
				cur := active.Add(1)
				for {
					prev := maxObserved.Load()
					if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				active.Add(-1)
				// Exercise double-release under concurrency.
				rel()
				rel()
			}
		}()
	}
	wg.Wait()

	if maxObserved.Load() > int32(parentConc) {
		t.Fatalf("observed concurrent calls %d exceeded parent ceiling %d", maxObserved.Load(), parentConc)
	}
	inFlightP, _ := limiter.Snapshot(parentID)
	if inFlightP != 0 {
		t.Fatalf("parent inFlight = %d after drain, want 0", inFlightP)
	}
}

// TestTokenQuotaLimiterEvictsExpiredIdleSubstituteStates proves MAJOR 5: expired idle RPM-only
// substitute token entries are reclaimed automatically without further calls for those token IDs.
func TestTokenQuotaLimiterEvictsExpiredIdleSubstituteStates(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	limiter := NewTokenQuotaLimiterWithClock(clock.Now)
	rpm := 10

	// Spawn 50 short-lived substitute tokens that each make one RPM-tracked call and never return.
	for range 50 {
		rel, err := limiter.Acquire(TokenQuotaSpec{
			TokenID:      uuid.New(),
			RateLimitRPM: &rpm,
		})
		if err != nil {
			t.Fatalf("Acquire substitute: %v", err)
		}
		rel()
	}

	limiter.mu.Lock()
	beforeSweep := len(limiter.states)
	limiter.mu.Unlock()
	if beforeSweep != 50 {
		t.Fatalf("states before sweep = %d, want 50", beforeSweep)
	}

	// Advance past the 60s rolling window + sweep interval and acquire on one fresh unrelated token.
	clock.Advance(61 * time.Second)
	freshID := uuid.New()
	rel, err := limiter.Acquire(TokenQuotaSpec{
		TokenID:      freshID,
		RateLimitRPM: &rpm,
	})
	if err != nil {
		t.Fatalf("Acquire fresh token: %v", err)
	}
	rel()

	// All 50 expired idle substitute entries must have been evicted, leaving only freshID.
	limiter.mu.Lock()
	afterSweep := len(limiter.states)
	_, freshPresent := limiter.states[freshID]
	limiter.mu.Unlock()
	if afterSweep != 1 || !freshPresent {
		t.Fatalf("states after sweep = %d (freshPresent=%v), want 1 (fresh only)", afterSweep, freshPresent)
	}
}
