package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// webhookLifecycleClaimStoreStub serves scripted claim batches and tracks lease parameters.
type webhookLifecycleClaimStoreStub struct {
	mu          sync.Mutex
	pages       [][]store.WebhookSubscriptionClaim
	pageIndex   int
	calls       int
	leaseOwners []string
	limits      []int
	claimCh     chan int
	err         error
}

// ClaimDueWebhookSubscriptions returns the next scripted batch and signals tests on each call.
func (s *webhookLifecycleClaimStoreStub) ClaimDueWebhookSubscriptions(
	_ context.Context,
	leaseOwner string,
	_, _ time.Time,
	limit int,
) ([]store.WebhookSubscriptionClaim, error) {
	s.mu.Lock()
	s.calls++
	callNum := s.calls
	s.leaseOwners = append(s.leaseOwners, leaseOwner)
	s.limits = append(s.limits, limit)
	err := s.err
	var page []store.WebhookSubscriptionClaim
	if s.pageIndex < len(s.pages) {
		page = append([]store.WebhookSubscriptionClaim(nil), s.pages[s.pageIndex]...)
		s.pageIndex++
	}
	ch := s.claimCh
	s.mu.Unlock()

	// Notify test observers non-blockingly when waiting for startup, wake, or periodic passes.
	if ch != nil {
		select {
		case ch <- callNum:
		default:
		}
	}
	if err != nil {
		return nil, err
	}
	return page, nil
}

// webhookLifecycleExecutorStub scripts per-subscription outcomes and tracks concurrent pool width.
type webhookLifecycleExecutorStub struct {
	mu        sync.Mutex
	outcomes  map[uuid.UUID]sandbox.WebhookLifecycleResult
	errors    map[uuid.UUID]error
	active    int
	maxActive int
	block     chan struct{}
	entered   chan struct{}
}

// ProcessClaimedSubscription executes one scripted lifecycle outcome while measuring concurrency.
func (e *webhookLifecycleExecutorStub) ProcessClaimedSubscription(ctx context.Context, claim store.WebhookSubscriptionClaim) (sandbox.WebhookLifecycleResult, error) {
	e.mu.Lock()
	e.active++
	if e.active > e.maxActive {
		e.maxActive = e.active
	}
	block := e.block
	entered := e.entered
	res := e.outcomes[claim.Subscription.ID]
	err := e.errors[claim.Subscription.ID]
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		e.active--
		e.mu.Unlock()
	}()

	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	// Optional synchronization gate lets tests verify single-flight overlap and graceful shutdown.
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return sandbox.WebhookLifecycleResult{}, ctx.Err()
		}
	}
	return res, err
}

// manualWebhookLifecycleTicker delivers test-controlled ticks without wall-clock sleeps.
type manualWebhookLifecycleTicker struct {
	ch      chan time.Time
	stopped bool
	mu      sync.Mutex
}

// Chan returns the manual tick channel.
func (t *manualWebhookLifecycleTicker) Chan() <-chan time.Time {
	return t.ch
}

// Stop records timer cleanup on worker shutdown.
func (t *manualWebhookLifecycleTicker) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
}

// makeWebhookLifecycleClaim builds one minimal claim fixture with a unique subscription ID.
func makeWebhookLifecycleClaim(id uuid.UUID) store.WebhookSubscriptionClaim {
	return store.WebhookSubscriptionClaim{
		Subscription: store.WebhookSubscription{ID: id, LeaseOwner: "test-owner"},
	}
}

// TestWebhookLifecycleWorkerValidation verifies constructor option and dependency guards.
func TestWebhookLifecycleWorkerValidation(t *testing.T) {
	stubStore := &webhookLifecycleClaimStoreStub{}
	stubExec := &webhookLifecycleExecutorStub{}

	if _, err := NewWebhookLifecycleWorker(nil, stubExec, WebhookLifecycleOptions{}); err == nil {
		t.Fatal("expected error for nil claim store")
	}
	if _, err := NewWebhookLifecycleWorker(stubStore, nil, WebhookLifecycleOptions{}); err == nil {
		t.Fatal("expected error for nil executor")
	}
	if _, err := NewWebhookLifecycleWorker(stubStore, stubExec, WebhookLifecycleOptions{WorkerCount: -1}); err == nil {
		t.Fatal("expected error for negative WorkerCount")
	}
	if _, err := NewWebhookLifecycleWorker(stubStore, stubExec, WebhookLifecycleOptions{WorkerCount: maxWebhookLifecycleWorkers + 1}); err == nil {
		t.Fatal("expected error for excessive WorkerCount")
	}
}

// TestWebhookLifecycleWorkerRunOnceAggregatesAllBoundedOutcomes verifies batch draining,
// duplicate filtering, pool bounding, and bounded summary classification.
func TestWebhookLifecycleWorkerRunOnceAggregatesAllBoundedOutcomes(t *testing.T) {
	idRegistered := uuid.New()
	idRenewed := uuid.New()
	idRotated := uuid.New()
	idStopped := uuid.New()
	idTransient := uuid.New()
	idReconnect := uuid.New()
	idContract := uuid.New()
	idContended := uuid.New()
	idNoop := uuid.New()
	idExecFail := uuid.New()

	claimStore := &webhookLifecycleClaimStoreStub{
		pages: [][]store.WebhookSubscriptionClaim{
			{
				makeWebhookLifecycleClaim(idRegistered),
				makeWebhookLifecycleClaim(idRenewed),
				makeWebhookLifecycleClaim(idRotated),
				makeWebhookLifecycleClaim(idStopped),
				makeWebhookLifecycleClaim(idTransient),
				makeWebhookLifecycleClaim(idReconnect),
			},
			{
				// Include a duplicate ID to verify defensive deduplication across pages.
				makeWebhookLifecycleClaim(idRegistered),
				makeWebhookLifecycleClaim(idContract),
				makeWebhookLifecycleClaim(idContended),
				makeWebhookLifecycleClaim(idNoop),
				makeWebhookLifecycleClaim(idExecFail),
			},
		},
	}
	executor := &webhookLifecycleExecutorStub{
		outcomes: map[uuid.UUID]sandbox.WebhookLifecycleResult{
			idRegistered: {Outcome: sandbox.WebhookLifecycleOutcomeRegistered},
			idRenewed:    {Outcome: sandbox.WebhookLifecycleOutcomeRenewed},
			idRotated:    {Outcome: sandbox.WebhookLifecycleOutcomeRotated},
			idStopped:    {Outcome: sandbox.WebhookLifecycleOutcomeStopped},
			idTransient:  {Outcome: sandbox.WebhookLifecycleOutcomeTransientFailure, FailureCode: "provider_server_error"},
			idReconnect:  {Outcome: sandbox.WebhookLifecycleOutcomeReconnectRequired, FailureCode: "provider_unauthorized"},
			idContract:   {Outcome: sandbox.WebhookLifecycleOutcomeContractUnavailable, FailureCode: "lifecycle_contract_invalid"},
			idContended:  {Outcome: sandbox.WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"},
			idNoop:       {Outcome: sandbox.WebhookLifecycleOutcomeNoop},
		},
		errors: map[uuid.UUID]error{
			idTransient: sandbox.ErrWebhookLifecycleFailed,
			idReconnect: sandbox.ErrWebhookLifecycleFailed,
			idContract:  sandbox.ErrWebhookLifecycleContractUnavailable,
			idExecFail:  errors.New("unexpected executor failure"),
		},
	}

	w, err := NewWebhookLifecycleWorker(claimStore, executor, WebhookLifecycleOptions{
		WorkerCount: 2,
		BatchSize:   6,
		QueueSize:   4,
		LeaseOwner:  "worker-unit-1",
	})
	if err != nil {
		t.Fatalf("NewWebhookLifecycleWorker: %v", err)
	}

	summary, err := w.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if summary.Claimed != 10 || summary.Attempted != 10 {
		t.Fatalf("summary claimed/attempted = %d/%d, want 10/10", summary.Claimed, summary.Attempted)
	}
	if summary.Registered != 1 || summary.Renewed != 1 || summary.Rotated != 1 || summary.Stopped != 1 ||
		summary.TransientFailures != 1 || summary.ReconnectRequired != 1 || summary.ContractUnavailable != 1 ||
		summary.LeaseContended != 1 || summary.Noop != 1 || summary.ExecutorFailures != 1 {
		t.Fatalf("unexpected summary breakdown: %+v", summary)
	}
	if executor.maxActive > 2 {
		t.Fatalf("maxActive = %d, exceeded WorkerCount=2", executor.maxActive)
	}
}

// TestWebhookLifecycleWorkerSingleFlightAndWakeStartStop verifies single-flight RunOnce guards,
// immediate Wake() dispatch without waiting on the ticker, periodic ticks, and clean Stop().
func TestWebhookLifecycleWorkerSingleFlightAndWakeStartStop(t *testing.T) {
	idBlock := uuid.New()
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	claimCh := make(chan int, 8)
	ticker := &manualWebhookLifecycleTicker{ch: make(chan time.Time, 2)}

	claimStore := &webhookLifecycleClaimStoreStub{
		pages: [][]store.WebhookSubscriptionClaim{
			{makeWebhookLifecycleClaim(idBlock)},
		},
		claimCh: claimCh,
	}
	executor := &webhookLifecycleExecutorStub{
		outcomes: map[uuid.UUID]sandbox.WebhookLifecycleResult{
			idBlock: {Outcome: sandbox.WebhookLifecycleOutcomeRegistered},
		},
		block:   block,
		entered: entered,
	}

	w, err := NewWebhookLifecycleWorker(claimStore, executor, WebhookLifecycleOptions{
		WorkerCount:  1,
		PollInterval: time.Hour,
		NewTicker:    func(time.Duration) WebhookLifecycleTicker { return ticker },
	})
	if err != nil {
		t.Fatalf("NewWebhookLifecycleWorker: %v", err)
	}

	ctx := context.Background()
	w.Start(ctx)

	// Wait until the startup pass is inside the blocked executor.
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for startup pass to enter executor")
	}

	// Concurrent RunOnce while a pass is running must skip cleanly under single-flight protection.
	skippedSummary, skippedErr := w.RunOnce(ctx)
	if !skippedSummary.Skipped || !errors.Is(skippedErr, errWebhookLifecyclePassRunning) {
		t.Fatalf("concurrent RunOnce = (%+v, %v), want Skipped + errWebhookLifecyclePassRunning", skippedSummary, skippedErr)
	}

	// Unblock startup pass and drain the startup claim notification.
	close(block)
	waitForClaimCall(t, claimCh, 1)

	// Trigger Wake() and confirm an immediate second pass runs without touching the 1-hour ticker.
	w.Wake()
	waitForClaimCall(t, claimCh, 2)

	// Trigger a periodic tick and confirm a third pass runs.
	ticker.ch <- time.Now().UTC()
	waitForClaimCall(t, claimCh, 3)

	// Graceful Stop must exit cleanly within a bounded context and stop the ticker.
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	w.Stop(stopCtx)

	ticker.mu.Lock()
	stopped := ticker.stopped
	ticker.mu.Unlock()
	if !stopped {
		t.Fatal("expected ticker.Stop() to be called on worker shutdown")
	}
}

// waitForClaimCall blocks until the stub store observes the expected claim ordinal or times out.
func waitForClaimCall(t *testing.T, claimCh <-chan int, want int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case got := <-claimCh:
			if got >= want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for claim call %d", want)
		}
	}
}
