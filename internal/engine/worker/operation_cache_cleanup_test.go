package worker

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// stubOperationCacheCleanupStore tracks bounded batch delete calls and injects optional errors.
type stubOperationCacheCleanupStore struct {
	mu      sync.Mutex
	batches []int64
	calls   int
	limits  []int
	errAt   int
	err     error
}

// DeleteExpiredOperationCacheEntries returns the next scripted batch count or error.
func (s *stubOperationCacheCleanupStore) DeleteExpiredOperationCacheEntries(_ context.Context, _ time.Time, limit int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	callIdx := s.calls
	s.calls++
	s.limits = append(s.limits, limit)
	// Return scripted error on the targeted call index to test non-fatal retry behavior.
	if s.err != nil && callIdx == s.errAt {
		return 0, s.err
	}
	// Stop deleting once scripted full batches have been consumed.
	if callIdx >= len(s.batches) {
		return 0, nil
	}
	return s.batches[callIdx], nil
}

// TestCleanupExpiredOperationCachePassDrainsBoundedBatches verifies cleanup loops until a partial
// batch confirms no expired rows remain.
func TestCleanupExpiredOperationCachePassDrainsBoundedBatches(t *testing.T) {
	repo := &stubOperationCacheCleanupStore{
		batches: []int64{100, 100, 42},
	}
	cleanupExpiredOperationCachePass(context.Background(), repo, time.Now().UTC(), 100)
	// Two full batches plus one partial batch must execute exactly three delete statements.
	if repo.calls != 3 {
		t.Fatalf("expected 3 bounded delete calls, got %d", repo.calls)
	}
	for i, lim := range repo.limits {
		if lim != 100 {
			t.Fatalf("call %d passed limit %d, want 100", i, lim)
		}
	}
}

// TestCleanupExpiredOperationCachePassStopsPassOnError verifies transient DB errors abort only
// the current sweep cleanly without spinning in an infinite loop.
func TestCleanupExpiredOperationCachePassStopsPassOnError(t *testing.T) {
	repo := &stubOperationCacheCleanupStore{
		batches: []int64{50, 50},
		errAt:   1,
		err:     errors.New("db connection reset"),
	}
	cleanupExpiredOperationCachePass(context.Background(), repo, time.Now().UTC(), 50)
	// Sweep must stop immediately after call index 1 returned an error.
	if repo.calls != 2 {
		t.Fatalf("expected sweep to halt after failing batch (2 calls), got %d", repo.calls)
	}
}

// TestStartOperationCacheCleanupWorkerLifecycle verifies nil store safety, periodic execution,
// and clean idempotent shutdown.
func TestStartOperationCacheCleanupWorkerLifecycle(t *testing.T) {
	// Nil store must return nil cleanly and nil Stop must be a safe no-op.
	if w := StartOperationCacheCleanupWorker(context.Background(), nil, time.Millisecond, 10); w != nil {
		t.Fatal("expected nil worker when store is nil")
	}
	var nilWorker *OperationCacheCleanupWorker
	nilWorker.Stop(context.Background())

	var hits atomic.Int32
	storeFn := &countingCacheCleanupStore{hits: &hits}
	w := StartOperationCacheCleanupWorker(context.Background(), storeFn, 10*time.Millisecond, 0)
	if w == nil {
		t.Fatal("expected non-nil operation cache cleanup worker")
	}
	// Wait until at least two cleanup passes (initial + tick) have run.
	deadline := time.Now().Add(2 * time.Second)
	for hits.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hits.Load() < 2 {
		t.Fatalf("expected periodic cleanup passes to run, got %d", hits.Load())
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	w.Stop(stopCtx)
	// Idempotent second Stop call must also return immediately without panic.
	w.Stop(stopCtx)
}

// countingCacheCleanupStore records total cleanup invocations for worker ticker lifecycle tests.
type countingCacheCleanupStore struct {
	hits *atomic.Int32
}

// DeleteExpiredOperationCacheEntries increments the invocation counter and signals an empty sweep.
func (c *countingCacheCleanupStore) DeleteExpiredOperationCacheEntries(_ context.Context, _ time.Time, _ int) (int64, error) {
	c.hits.Add(1)
	return 0, nil
}
