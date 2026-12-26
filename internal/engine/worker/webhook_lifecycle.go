package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

const (
	// defaultWebhookLifecycleWorkers bounds concurrent provider lifecycle calls by default.
	defaultWebhookLifecycleWorkers = 4
	// maxWebhookLifecycleWorkers caps pool concurrency to protect upstream provider APIs.
	maxWebhookLifecycleWorkers = 64
	// defaultWebhookLifecyclePollInterval defines the periodic background scan cadence.
	defaultWebhookLifecyclePollInterval = 30 * time.Second
	// defaultWebhookLifecycleBatchSize caps how many subscriptions are claimed per SQL query.
	defaultWebhookLifecycleBatchSize = 50
	// defaultWebhookLifecycleLeaseDuration holds each claimed subscription lease during provider I/O.
	defaultWebhookLifecycleLeaseDuration = 5 * time.Minute
)

// errWebhookLifecyclePassRunning signals that a single-flight pass is already active.
var errWebhookLifecyclePassRunning = errors.New("webhook lifecycle pass is already running")

// WebhookLifecycleClaimStore is the narrow store interface needed to claim due managed subscriptions.
type WebhookLifecycleClaimStore interface {
	ClaimDueWebhookSubscriptions(ctx context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]store.WebhookSubscriptionClaim, error)
}

// WebhookLifecycleExecutor processes one claimed subscription through its provider-neutral state machine.
type WebhookLifecycleExecutor interface {
	ProcessClaimedSubscription(ctx context.Context, claim store.WebhookSubscriptionClaim) (sandbox.WebhookLifecycleResult, error)
}

// WebhookLifecycleTicker abstracts time.Ticker so scheduler tests run deterministically without sleeping.
type WebhookLifecycleTicker interface {
	Chan() <-chan time.Time
	Stop()
}

// WebhookLifecycleOptions configures worker pool sizing, poll interval, lease parameters, and test hooks.
type WebhookLifecycleOptions struct {
	WorkerCount   int
	PollInterval  time.Duration
	BatchSize     int
	QueueSize     int
	LeaseDuration time.Duration
	LeaseOwner    string
	Now           func() time.Time
	NewTicker     func(time.Duration) WebhookLifecycleTicker
}

// WebhookLifecycleSummary contains only bounded, secret-free outcome counters for one worker pass.
type WebhookLifecycleSummary struct {
	Claimed             int
	Attempted           int
	Registered          int
	Renewed             int
	Rotated             int
	Stopped             int
	TransientFailures   int
	ReconnectRequired   int
	ContractUnavailable    int
	LeaseContended         int
	CleanupBlocked         int
	ReconciliationRequired int
	Noop                   int
	ExecutorFailures       int
	Skipped                bool
}

// WebhookLifecycleWorker polls and reacts to wake signals for Engine-managed webhook subscriptions,
// dispatching claimed batches across a fixed-size goroutine pool.
type WebhookLifecycleWorker struct {
	store     WebhookLifecycleClaimStore
	executor  WebhookLifecycleExecutor
	opts      WebhookLifecycleOptions
	passGate  chan struct{}
	wakeCh    chan struct{}
	lifecycle *workerLifecycle
	stateMu   sync.Mutex
	stopAsked bool
}

// systemWebhookLifecycleTicker adapts time.Ticker to WebhookLifecycleTicker.
type systemWebhookLifecycleTicker struct {
	ticker *time.Ticker
}

// Chan returns the read-only tick delivery channel.
func (t *systemWebhookLifecycleTicker) Chan() <-chan time.Time {
	return t.ticker.C
}

// Stop releases the underlying time.Ticker during shutdown.
func (t *systemWebhookLifecycleTicker) Stop() {
	t.ticker.Stop()
}

// newSystemWebhookLifecycleTicker constructs the production periodic timer.
func newSystemWebhookLifecycleTicker(interval time.Duration) WebhookLifecycleTicker {
	return &systemWebhookLifecycleTicker{ticker: time.NewTicker(interval)}
}

// NewWebhookLifecycleWorker validates options and builds a stopped background lifecycle worker.
func NewWebhookLifecycleWorker(
	claimStore WebhookLifecycleClaimStore,
	executor WebhookLifecycleExecutor,
	options WebhookLifecycleOptions,
) (*WebhookLifecycleWorker, error) {
	normalized, err := normalizeWebhookLifecycleOptions(options)
	if err != nil {
		return nil, err
	}
	// Fail closed when required store or coordinator dependencies are absent.
	if claimStore == nil || executor == nil {
		return nil, errors.New("webhook lifecycle claim store and executor are required")
	}
	return &WebhookLifecycleWorker{
		store:     claimStore,
		executor:  executor,
		opts:      normalized,
		passGate:  make(chan struct{}, 1),
		wakeCh:    make(chan struct{}, 1),
		lifecycle: newDeferredLifecycle(),
	}, nil
}

// normalizeWebhookLifecycleOptions validates pool bounds and fills production-safe defaults.
func normalizeWebhookLifecycleOptions(options WebhookLifecycleOptions) (WebhookLifecycleOptions, error) {
	// Zero WorkerCount selects the default pool size; out-of-range values are rejected explicitly.
	if options.WorkerCount == 0 {
		options.WorkerCount = defaultWebhookLifecycleWorkers
	}
	if options.WorkerCount < 1 || options.WorkerCount > maxWebhookLifecycleWorkers {
		return WebhookLifecycleOptions{}, fmt.Errorf("webhook lifecycle workers must be between 1 and %d, got %d", maxWebhookLifecycleWorkers, options.WorkerCount)
	}
	if options.PollInterval <= 0 {
		options.PollInterval = defaultWebhookLifecyclePollInterval
	}
	if options.BatchSize <= 0 {
		options.BatchSize = defaultWebhookLifecycleBatchSize
	}
	if options.QueueSize <= 0 {
		// Keep the queue bounded at twice the worker count so leases never sit idle in memory.
		options.QueueSize = options.WorkerCount * 2
	}
	maxClaimPage := options.WorkerCount + options.QueueSize
	// Bound each SQL claim batch to fit inside the active pool plus queue.
	if options.BatchSize > maxClaimPage {
		options.BatchSize = maxClaimPage
	}
	if options.LeaseDuration <= 0 {
		options.LeaseDuration = defaultWebhookLifecycleLeaseDuration
	}
	if strings.TrimSpace(options.LeaseOwner) == "" {
		options.LeaseOwner = "webhook-lifecycle-" + uuid.NewString()
	}
	if options.Now == nil {
		options.Now = func() time.Time { return time.Now().UTC() }
	}
	if options.NewTicker == nil {
		options.NewTicker = newSystemWebhookLifecycleTicker
	}
	return options, nil
}

// Start launches the background scheduler loop at most once unless Stop was already requested.
func (w *WebhookLifecycleWorker) Start(ctx context.Context) {
	if w == nil {
		return
	}
	w.stateMu.Lock()
	stopAsked := w.stopAsked
	w.stateMu.Unlock()
	// Honor a pre-start Stop so shutdown never races a late startup call.
	if stopAsked {
		return
	}
	w.lifecycle.start(ctx, w.run)
}

// Stop cancels the scheduler loop and waits up to ctx's deadline for active work to drain.
func (w *WebhookLifecycleWorker) Stop(ctx context.Context) {
	if w == nil {
		return
	}
	w.stateMu.Lock()
	w.stopAsked = true
	w.stateMu.Unlock()
	w.lifecycle.stop(ctx)
}

// Wake non-blockingly signals the background loop to run an immediate lifecycle pass
// (triggered by webhook apply, OAuth connect completion, or OAuth disconnect).
func (w *WebhookLifecycleWorker) Wake() {
	if w == nil {
		return
	}
	// Coalesce concurrent wake triggers into a single pending signal in the buffered channel.
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// RunOnce drains all currently due lifecycle subscriptions using a single-flight fixed worker pool.
func (w *WebhookLifecycleWorker) RunOnce(ctx context.Context) (WebhookLifecycleSummary, error) {
	if w == nil {
		return WebhookLifecycleSummary{}, errors.New("webhook lifecycle worker is nil")
	}
	// Enforce single-flight passes per worker instance so overlapping triggers coalesce cleanly.
	if !w.acquirePass() {
		return WebhookLifecycleSummary{Skipped: true}, errWebhookLifecyclePassRunning
	}
	defer w.releasePass()
	return w.runPass(ctx)
}

// acquirePass performs a non-blocking single-flight admission check.
func (w *WebhookLifecycleWorker) acquirePass() bool {
	select {
	case w.passGate <- struct{}{}:
		return true
	default:
		return false
	}
}

// releasePass unlocks the worker for the next scheduled or wake-triggered pass.
func (w *WebhookLifecycleWorker) releasePass() {
	<-w.passGate
}

// run executes one startup pass and then reacts to wake signals or periodic ticker intervals.
func (w *WebhookLifecycleWorker) run(ctx context.Context) {
	defer close(w.lifecycle.done)
	ticker := w.opts.NewTicker(w.opts.PollInterval)
	defer ticker.Stop()

	// Run an immediate startup pass so pending registrations and overdue renewals recover quickly after restart.
	w.runScheduledPass(ctx, "startup")
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
			w.runScheduledPass(ctx, "wake")
		case <-ticker.Chan():
			// Collapse any ticks buffered during a slow pass into one periodic sweep.
			drainWebhookLifecycleTicks(ticker.Chan())
			w.runScheduledPass(ctx, "periodic")
		}
	}
}

// drainWebhookLifecycleTicks discards extra buffered timer events without blocking future ticks.
func drainWebhookLifecycleTicks(ticks <-chan time.Time) {
	for {
		select {
		case <-ticks:
			continue
		default:
			return
		}
	}
}

// runScheduledPass runs one bounded pass and emits only secret-free aggregate metrics to structured logs.
func (w *WebhookLifecycleWorker) runScheduledPass(ctx context.Context, trigger string) {
	summary, err := w.RunOnce(ctx)
	if err != nil {
		// Suppress noisy warnings during normal shutdown cancellation.
		if errors.Is(err, context.Canceled) {
			return
		}
		slog.WarnContext(ctx, "Webhook lifecycle pass failed",
			slog.String("trigger", trigger),
			slog.String("error_code", "webhook_lifecycle_pass_failed"),
		)
		return
	}
	// Log only when work was actually claimed to keep idle periodic logs quiet.
	if summary.Claimed > 0 {
		slog.InfoContext(ctx, "Webhook lifecycle pass completed",
			slog.String("trigger", trigger),
			slog.Int("claimed", summary.Claimed),
			slog.Int("attempted", summary.Attempted),
			slog.Int("registered", summary.Registered),
			slog.Int("renewed", summary.Renewed),
			slog.Int("rotated", summary.Rotated),
			slog.Int("stopped", summary.Stopped),
			slog.Int("transient_failure", summary.TransientFailures),
			slog.Int("reconnect_required", summary.ReconnectRequired),
			slog.Int("contract_unavailable", summary.ContractUnavailable),
			slog.Int("lease_contended", summary.LeaseContended),
			slog.Int("cleanup_blocked", summary.CleanupBlocked),
			slog.Int("reconciliation_required", summary.ReconciliationRequired),
			slog.Int("noop", summary.Noop),
			slog.Int("executor_failure", summary.ExecutorFailures),
		)
	}
}

// runPass fans claimed batches out to a fixed goroutine pool and merges bounded per-worker summaries.
func (w *WebhookLifecycleWorker) runPass(ctx context.Context) (WebhookLifecycleSummary, error) {
	jobs := make(chan store.WebhookSubscriptionClaim, w.opts.QueueSize)
	results := make(chan WebhookLifecycleSummary, w.opts.WorkerCount)
	var workers sync.WaitGroup
	w.startPool(ctx, jobs, results, &workers)

	claimed, dispatchErr := w.dispatchClaims(ctx, jobs)
	close(jobs)
	workers.Wait()
	close(results)

	summary := collectWebhookLifecycleResults(results)
	summary.Claimed = claimed
	return summary, dispatchErr
}

// startPool launches exactly WorkerCount goroutines to process claimed lifecycle subscriptions.
func (w *WebhookLifecycleWorker) startPool(
	ctx context.Context,
	jobs <-chan store.WebhookSubscriptionClaim,
	results chan<- WebhookLifecycleSummary,
	workers *sync.WaitGroup,
) {
	workers.Add(w.opts.WorkerCount)
	for range w.opts.WorkerCount {
		go func() {
			defer workers.Done()
			results <- w.consumeClaims(ctx, jobs)
		}()
	}
}

// dispatchClaims repeatedly claims bounded batches until the due set drains or context cancels.
func (w *WebhookLifecycleWorker) dispatchClaims(ctx context.Context, jobs chan<- store.WebhookSubscriptionClaim) (int, error) {
	seen := make(map[uuid.UUID]struct{})
	claimed := 0
	for {
		// Stop claiming additional batches once shutdown begins.
		if err := ctx.Err(); err != nil {
			return claimed, err
		}
		now := w.opts.Now().UTC()
		claims, err := w.store.ClaimDueWebhookSubscriptions(ctx, w.opts.LeaseOwner, now, now.Add(w.opts.LeaseDuration), w.opts.BatchSize)
		if err != nil {
			return claimed, fmt.Errorf("claim due webhook subscriptions: %w", err)
		}
		if len(claims) == 0 {
			return claimed, nil
		}
		queued, err := enqueueWebhookLifecycleClaims(ctx, jobs, claims, seen)
		claimed += queued
		if err != nil {
			return claimed, err
		}
		// An all-duplicate page stops infinite looping on broken stores; a short page proves the due set drained.
		if queued == 0 || len(claims) < w.opts.BatchSize {
			return claimed, nil
		}
	}
}

// enqueueWebhookLifecycleClaims deduplicates one pass's claimed IDs and feeds the bounded worker channel.
func enqueueWebhookLifecycleClaims(
	ctx context.Context,
	jobs chan<- store.WebhookSubscriptionClaim,
	claims []store.WebhookSubscriptionClaim,
	seen map[uuid.UUID]struct{},
) (int, error) {
	queued := 0
	for _, claim := range claims {
		// Prevent a misbehaving store from executing the same subscription twice within one pass.
		if _, duplicate := seen[claim.Subscription.ID]; duplicate {
			continue
		}
		seen[claim.Subscription.ID] = struct{}{}
		select {
		case jobs <- claim:
			queued++
		case <-ctx.Done():
			return queued, ctx.Err()
		}
	}
	return queued, nil
}

// consumeClaims processes independent claims until jobs closes, isolating errors per subscription.
func (w *WebhookLifecycleWorker) consumeClaims(ctx context.Context, jobs <-chan store.WebhookSubscriptionClaim) WebhookLifecycleSummary {
	summary := WebhookLifecycleSummary{}
	for claim := range jobs {
		// Avoid starting new provider calls once shutdown cancellation has fired.
		if ctx.Err() != nil {
			continue
		}
		summary.Attempted++
		result, err := w.executor.ProcessClaimedSubscription(ctx, claim)
		// Trust explicit bounded coordinator outcomes even when paired with a sanitized error signal.
		if result.Outcome != "" {
			classifyWebhookLifecycleOutcome(&summary, result.Outcome)
			continue
		}
		if err != nil {
			summary.ExecutorFailures++
			continue
		}
		classifyWebhookLifecycleOutcome(&summary, result.Outcome)
	}
	return summary
}

// classifyWebhookLifecycleOutcome maps one closed coordinator outcome onto bounded summary counters.
func classifyWebhookLifecycleOutcome(summary *WebhookLifecycleSummary, outcome sandbox.WebhookLifecycleOutcome) {
	switch outcome {
	case sandbox.WebhookLifecycleOutcomeRegistered:
		summary.Registered++
	case sandbox.WebhookLifecycleOutcomeRenewed:
		summary.Renewed++
	case sandbox.WebhookLifecycleOutcomeRotated:
		summary.Rotated++
	case sandbox.WebhookLifecycleOutcomeStopped:
		summary.Stopped++
	case sandbox.WebhookLifecycleOutcomeTransientFailure:
		summary.TransientFailures++
	case sandbox.WebhookLifecycleOutcomeReconnectRequired:
		summary.ReconnectRequired++
	case sandbox.WebhookLifecycleOutcomeContractUnavailable:
		summary.ContractUnavailable++
	case sandbox.WebhookLifecycleOutcomeLeaseContended:
		summary.LeaseContended++
	case sandbox.WebhookLifecycleOutcomeCleanupBlocked:
		summary.CleanupBlocked++
	case sandbox.WebhookLifecycleOutcomeReconciliationRequired:
		summary.ReconciliationRequired++
	case sandbox.WebhookLifecycleOutcomeNoop:
		summary.Noop++
	default:
		// Unrecognized outcomes remain visible under a fixed counter without creating unbounded labels.
		summary.ExecutorFailures++
	}
}

// collectWebhookLifecycleResults aggregates per-goroutine summaries after the pool finishes.
func collectWebhookLifecycleResults(results <-chan WebhookLifecycleSummary) WebhookLifecycleSummary {
	total := WebhookLifecycleSummary{}
	for result := range results {
		total.Attempted += result.Attempted
		total.Registered += result.Registered
		total.Renewed += result.Renewed
		total.Rotated += result.Rotated
		total.Stopped += result.Stopped
		total.TransientFailures += result.TransientFailures
		total.ReconnectRequired += result.ReconnectRequired
		total.ContractUnavailable += result.ContractUnavailable
		total.LeaseContended += result.LeaseContended
		total.CleanupBlocked += result.CleanupBlocked
		total.ReconciliationRequired += result.ReconciliationRequired
		total.Noop += result.Noop
		total.ExecutorFailures += result.ExecutorFailures
	}
	return total
}
