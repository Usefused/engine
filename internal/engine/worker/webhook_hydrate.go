package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
)

const (
	defaultWebhookHydrateWorkers       = 4
	maxWebhookHydrateWorkers           = 64
	defaultWebhookHydrateInterval      = 15 * time.Second
	defaultWebhookHydrateBatchSize     = 50
	defaultWebhookHydrateLeaseDuration = 5 * time.Minute
	defaultHydratedEventName           = "hydrated"
)

// errWebhookHydratePassRunning indicates a manual or triggered hydration pass coalesced behind an active pass.
var errWebhookHydratePassRunning = errors.New("webhook hydrate pass is already running")

// WebhookHydrateStore is the narrow persistence boundary needed to lease pending
// hydration subscriptions, commit durable cursors, and pause revoked OAuth grants.
type WebhookHydrateStore interface {
	ClaimPendingWebhookHydrations(ctx context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]store.WebhookHydrationClaim, error)
	CompleteWebhookHydrationCursor(ctx context.Context, id uuid.UUID, leaseOwner string, state json.RawMessage, morePages bool, now time.Time) (bool, error)
	MarkConnectionWebhookSubscriptionsReconnectRequired(ctx context.Context, connectionID uuid.UUID, errorCode string, now time.Time) (int64, error)
}

// WebhookHydrateOperationExecutor executes one pinned hydration OpenAPI operation
// using the subscription's bucket or connected OAuth credentials.
type WebhookHydrateOperationExecutor interface {
	ExecuteHydrateOperation(
		ctx context.Context,
		webhook store.WorkspaceWebhook,
		sub store.WebhookSubscription,
		operationID string,
		params map[string]any,
	) (statusCode int, body json.RawMessage, err error)
}

// WebhookHydrateEventPublisher publishes one hydrated item or batch onto the NATS webhook bus.
type WebhookHydrateEventPublisher func(
	ctx context.Context,
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	eventName string,
	payload json.RawMessage,
) error

// WebhookHydrateTicker abstracts time.Ticker so scheduler tests run deterministically without sleeping.
type WebhookHydrateTicker interface {
	Chan() <-chan time.Time
	Stop()
}

// WebhookHydrateOptions configures worker pool concurrency, fallback polling cadence,
// lease duration, and testable clock/publisher hooks.
type WebhookHydrateOptions struct {
	WorkerCount   int
	Interval      time.Duration
	BatchSize     int
	QueueSize     int
	LeaseDuration time.Duration
	LeaseOwner    string
	Now           func() time.Time
	NewTicker     func(time.Duration) WebhookHydrateTicker
	Publisher     WebhookHydrateEventPublisher
}

// WebhookHydrateSummary contains bounded, secret-free counters for one hydration pass.
type WebhookHydrateSummary struct {
	Claimed           int
	Processed         int
	PagesFetched      int
	EventsPublished   int
	MorePagesQueued   int
	ReconnectRequired int
	TransientFailures int
	PublishFailures   int
	ContractErrors    int
	LeaseContended    int
	Skipped           bool
}

// WebhookHydrateWorker claims subscriptions flagged by inbound thin pings and
// fetches bounded delta pages asynchronously before publishing enriched events.
type WebhookHydrateWorker struct {
	store     WebhookHydrateStore
	executor  WebhookHydrateOperationExecutor
	opts      WebhookHydrateOptions
	passGate  chan struct{}
	wakeCh    chan struct{}
	lifecycle *workerLifecycle
	stateMu   sync.Mutex
	stopAsked bool
}

// systemWebhookHydrateTicker adapts time.Ticker to WebhookHydrateTicker.
type systemWebhookHydrateTicker struct {
	ticker *time.Ticker
}

// Chan exposes ticker delivery without allowing callers to mutate the underlying timer.
func (t *systemWebhookHydrateTicker) Chan() <-chan time.Time {
	return t.ticker.C
}

// Stop releases the underlying timer resources on worker shutdown.
func (t *systemWebhookHydrateTicker) Stop() {
	t.ticker.Stop()
}

// newSystemWebhookHydrateTicker creates the production fallback polling ticker.
func newSystemWebhookHydrateTicker(interval time.Duration) WebhookHydrateTicker {
	return &systemWebhookHydrateTicker{ticker: time.NewTicker(interval)}
}

// NewWebhookHydrateWorker validates dependencies and constructs a deferred hydration worker
// without launching background goroutines until Start is called.
func NewWebhookHydrateWorker(
	hydrateStore WebhookHydrateStore,
	executor WebhookHydrateOperationExecutor,
	options WebhookHydrateOptions,
) (*WebhookHydrateWorker, error) {
	// Require both persistence and operation execution so hydration never starts half-wired.
	if hydrateStore == nil || executor == nil {
		return nil, errors.New("webhook hydrate store and executor are required")
	}
	normalized, err := normalizeWebhookHydrateOptions(options)
	// Fail fast on invalid pool sizing rather than running with silently altered concurrency.
	if err != nil {
		return nil, err
	}
	return &WebhookHydrateWorker{
		store:     hydrateStore,
		executor:  executor,
		opts:      normalized,
		passGate:  make(chan struct{}, 1),
		wakeCh:    make(chan struct{}, 1),
		lifecycle: newDeferredLifecycle(),
	}, nil
}

// normalizeWebhookHydrateOptions validates concurrency and populates production-safe defaults.
func normalizeWebhookHydrateOptions(options WebhookHydrateOptions) (WebhookHydrateOptions, error) {
	// Zero concurrency selects the documented default worker pool size.
	if options.WorkerCount == 0 {
		options.WorkerCount = defaultWebhookHydrateWorkers
	}
	// Reject negative or excessive concurrency to protect provider rate limits.
	if options.WorkerCount < 1 || options.WorkerCount > maxWebhookHydrateWorkers {
		return WebhookHydrateOptions{}, fmt.Errorf("webhook hydrate workers must be between 1 and %d, got %d", maxWebhookHydrateWorkers, options.WorkerCount)
	}
	options = normalizeWebhookHydrateRuntimeOptions(options)
	options = normalizeWebhookHydrateHooks(options)
	return options, nil
}

// normalizeWebhookHydrateRuntimeOptions fills non-positive timing, batch, queue, and lease defaults.
func normalizeWebhookHydrateRuntimeOptions(options WebhookHydrateOptions) WebhookHydrateOptions {
	// Non-positive poll intervals fall back to the 15-second fallback sweep.
	if options.Interval <= 0 {
		options.Interval = defaultWebhookHydrateInterval
	}
	// Non-positive batch sizes use the bounded default claim page size.
	if options.BatchSize <= 0 {
		options.BatchSize = defaultWebhookHydrateBatchSize
	}
	// Twice the worker count keeps the pool saturated without over-leasing idle jobs.
	if options.QueueSize <= 0 {
		options.QueueSize = options.WorkerCount * 2
	}
	maxClaimPage := options.WorkerCount + options.QueueSize
	// Cap claim page size to active workers plus bounded queue capacity.
	if options.BatchSize > maxClaimPage {
		options.BatchSize = maxClaimPage
	}
	// Default lease duration bounds recovery time if a replica crashes mid-hydration.
	if options.LeaseDuration <= 0 {
		options.LeaseDuration = defaultWebhookHydrateLeaseDuration
	}
	// Generate a unique lease owner per worker instance when callers omit one.
	if strings.TrimSpace(options.LeaseOwner) == "" {
		options.LeaseOwner = "webhook-hydrate-" + uuid.NewString()
	}
	return options
}

// normalizeWebhookHydrateHooks wires production clock, ticker, and NATS publisher defaults.
func normalizeWebhookHydrateHooks(options WebhookHydrateOptions) WebhookHydrateOptions {
	// Default clock uses wall-clock UTC time.
	if options.Now == nil {
		options.Now = time.Now
	}
	// Default ticker uses standard Go time.Ticker.
	if options.NewTicker == nil {
		options.NewTicker = newSystemWebhookHydrateTicker
	}
	// Default publisher emits onto the canonical NATS JetStream webhook subject.
	if options.Publisher == nil {
		options.Publisher = sandbox.PublishHydratedWebhookEvent
	}
	return options
}

// Start launches the wake-driven and fallback-polled hydration loop exactly once.
func (w *WebhookHydrateWorker) Start(ctx context.Context) {
	// Nil workers are safe no-ops when managed webhooks are disabled.
	if w == nil {
		return
	}
	w.stateMu.Lock()
	// Pre-start Stop must prevent launching a leaked background loop.
	if w.stopAsked {
		w.stateMu.Unlock()
		return
	}
	w.stateMu.Unlock()
	w.lifecycle.start(ctx, w.run)
}

// Stop cancels the hydration scheduler and waits until shutdown completes or ctx expires.
func (w *WebhookHydrateWorker) Stop(ctx context.Context) {
	// Nil workers require no teardown.
	if w == nil {
		return
	}
	w.stateMu.Lock()
	w.stopAsked = true
	w.stateMu.Unlock()
	w.lifecycle.stop(ctx)
}

// Wake signals the scheduler to claim pending hydrations immediately without blocking callers.
func (w *WebhookHydrateWorker) Wake() {
	// Nil workers safely ignore wake signals.
	if w == nil {
		return
	}
	select {
	case w.wakeCh <- struct{}{}:
	default:
		// Coalesce concurrent pings when a wake trigger is already pending.
	}
}

// RunOnce executes one bounded hydration pass across all currently claimable pending rows.
func (w *WebhookHydrateWorker) RunOnce(ctx context.Context) (WebhookHydrateSummary, error) {
	// Guard against direct calls on an uninitialized worker pointer.
	if w == nil {
		return WebhookHydrateSummary{}, errors.New("webhook hydrate worker is nil")
	}
	// Single-flight gate prevents overlapping passes from multiplying provider load.
	if !w.acquirePass() {
		return WebhookHydrateSummary{Skipped: true}, errWebhookHydratePassRunning
	}
	defer w.releasePass()
	return w.runPass(ctx)
}

// acquirePass performs a non-blocking single-flight admission check.
func (w *WebhookHydrateWorker) acquirePass() bool {
	select {
	case w.passGate <- struct{}{}:
		return true
	default:
		return false
	}
}

// releasePass unlocks the single-flight gate after a hydration pass completes.
func (w *WebhookHydrateWorker) releasePass() {
	<-w.passGate
}

// run drives immediate startup hydration, low-latency Wake signals, and periodic fallback sweeps.
func (w *WebhookHydrateWorker) run(ctx context.Context) {
	defer close(w.lifecycle.done)
	ticker := w.opts.NewTicker(w.opts.Interval)
	defer ticker.Stop()

	w.runScheduledPass(ctx, "startup")
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
			w.runScheduledPass(ctx, "wake")
		case <-ticker.Chan():
			// Collapse buffered ticks after slow passes to avoid redundant consecutive sweeps.
			drainWebhookHydrateTicks(ticker.Chan())
			w.runScheduledPass(ctx, "periodic")
		}
	}
}

// drainWebhookHydrateTicks clears already-queued timer events while keeping future ticks intact.
func drainWebhookHydrateTicks(ticks <-chan time.Time) {
	for {
		select {
		case <-ticks:
			continue
		default:
			return
		}
	}
}

// runScheduledPass runs one pass, logs safe bounded telemetry, and re-wakes if more pages remain.
func (w *WebhookHydrateWorker) runScheduledPass(ctx context.Context, trigger string) {
	summary, err := w.RunOnce(ctx)
	// Never terminate the long-running scheduler on a transient pass failure.
	if err != nil {
		if !errors.Is(err, errWebhookHydratePassRunning) {
			slog.WarnContext(ctx, "Webhook hydration pass failed",
				slog.String("trigger", trigger),
				slog.String("error_code", "webhook_hydrate_pass_failed"))
		}
		return
	}
	// Immediately schedule a follow-up sweep when bounded page caps left more pages queued.
	if summary.MorePagesQueued > 0 {
		w.Wake()
	}
	// Emit aggregate logs only when work occurred so idle fallback sweeps stay quiet.
	if summary.Claimed > 0 {
		slog.InfoContext(ctx, "Webhook hydration pass completed",
			slog.String("trigger", trigger),
			slog.Int("claimed", summary.Claimed),
			slog.Int("processed", summary.Processed),
			slog.Int("pages_fetched", summary.PagesFetched),
			slog.Int("events_published", summary.EventsPublished),
			slog.Int("more_pages_queued", summary.MorePagesQueued),
			slog.Int("reconnect_required", summary.ReconnectRequired),
			slog.Int("transient_failures", summary.TransientFailures),
			slog.Int("publish_failures", summary.PublishFailures),
			slog.Int("contract_errors", summary.ContractErrors),
			slog.Int("lease_contended", summary.LeaseContended))
	}
}

// runPass launches the fixed goroutine pool, dispatches claimed hydration jobs, and collects summaries.
func (w *WebhookHydrateWorker) runPass(ctx context.Context) (WebhookHydrateSummary, error) {
	jobs := make(chan store.WebhookHydrationClaim, w.opts.QueueSize)
	results := make(chan WebhookHydrateSummary, w.opts.WorkerCount)
	var workers sync.WaitGroup
	w.startPool(ctx, jobs, results, &workers)

	claimed, dispatchErr := w.dispatchClaims(ctx, jobs)
	close(jobs)
	workers.Wait()
	close(results)

	summary := collectWebhookHydrateResults(results)
	summary.Claimed = claimed
	return summary, dispatchErr
}

// startPool spawns exactly WorkerCount goroutines to process claimed hydration subscriptions.
func (w *WebhookHydrateWorker) startPool(
	ctx context.Context,
	jobs <-chan store.WebhookHydrationClaim,
	results chan<- WebhookHydrateSummary,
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

// dispatchClaims leases bounded batches from PostgreSQL and feeds them to the worker pool.
func (w *WebhookHydrateWorker) dispatchClaims(ctx context.Context, jobs chan<- store.WebhookHydrationClaim) (int, error) {
	seen := make(map[uuid.UUID]struct{})
	claimed := 0
	for {
		now := w.opts.Now().UTC()
		claims, err := w.store.ClaimPendingWebhookHydrations(ctx, w.opts.LeaseOwner, now, now.Add(w.opts.LeaseDuration), w.opts.BatchSize)
		// Abort only this pass on claim errors; the next wake or poll tick retries cleanly.
		if err != nil {
			return claimed, fmt.Errorf("claim pending webhook hydrations: %w", err)
		}
		// Empty claim proves no pending hydration rows remain ready right now.
		if len(claims) == 0 {
			return claimed, nil
		}
		queued, err := enqueueWebhookHydrateClaims(ctx, jobs, claims, seen)
		claimed += queued
		// Propagate context cancellation immediately without claiming additional pages.
		if err != nil {
			return claimed, err
		}
		// Stop once a short or all-duplicate page indicates the pending backlog has drained.
		if queued == 0 || len(claims) < w.opts.BatchSize {
			return claimed, nil
		}
	}
}

// enqueueWebhookHydrateClaims deduplicates claimed subscription IDs within one pass and applies backpressure.
func enqueueWebhookHydrateClaims(
	ctx context.Context,
	jobs chan<- store.WebhookHydrationClaim,
	claims []store.WebhookHydrationClaim,
	seen map[uuid.UUID]struct{},
) (int, error) {
	queued := 0
	for _, claim := range claims {
		// Defensive deduplication guarantees one pass never processes the same subscription concurrently.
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

// consumeClaims executes claimed hydration jobs sequentially per worker goroutine.
func (w *WebhookHydrateWorker) consumeClaims(ctx context.Context, jobs <-chan store.WebhookHydrationClaim) WebhookHydrateSummary {
	summary := WebhookHydrateSummary{}
	for claim := range jobs {
		// Skip starting new provider requests once worker shutdown has been requested.
		if ctx.Err() != nil {
			continue
		}
		w.processClaim(ctx, claim, &summary)
	}
	return summary
}

// processClaim executes the bounded pagination loop for one leased subscription,
// publishing every item before durably committing the advanced cursor state.
func (w *WebhookHydrateWorker) processClaim(ctx context.Context, claim store.WebhookHydrationClaim, summary *WebhookHydrateSummary) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.webhook.hydrate")
	defer span.End()
	span.SetAttributes(
		attribute.String("webhook.id", claim.Webhook.ID.String()),
		attribute.String("webhook.subscription.id", claim.Subscription.ID.String()),
		attribute.String("webhook.service_id", claim.Webhook.ServiceID.String()),
		attribute.String("webhook.lifecycle.scope", string(claim.Subscription.Scope)),
	)

	lifecycle, hydrate, err := validateClaimHydrateConfig(claim)
	// Fail closed if the webhook row lacks a valid hydration contract.
	if err != nil {
		summary.ContractErrors++
		span.SetStatus(codes.Error, "hydrate contract invalid")
		return
	}
	state, err := parseSubscriptionStateMap(claim.Subscription.State)
	// Fail closed on corrupt persisted cursor JSON rather than overwriting it with an empty object.
	if err != nil {
		summary.ContractErrors++
		span.SetStatus(codes.Error, "subscription state invalid")
		return
	}

	hasMorePages, completed := w.runHydratePages(ctx, span, claim, lifecycle, hydrate, state, summary)
	// Never advance or commit the cursor when any page fetch or publish step failed.
	if !completed {
		return
	}
	w.commitHydratedCursor(ctx, span, claim, state, hasMorePages, summary)
}

// runHydratePages executes up to max_pages_per_ping provider calls, publishing all items
// from each page before advancing the in-memory cursor to the next page.
func (w *WebhookHydrateWorker) runHydratePages(
	ctx context.Context,
	span trace.Span,
	claim store.WebhookHydrationClaim,
	lifecycle *webhooklifecycle.Config,
	hydrate *webhooklifecycle.HydrateConfig,
	state map[string]any,
	summary *WebhookHydrateSummary,
) (bool, bool) {
	maxPages := boundedHydrateMaxPages(hydrate.MaxPagesPerPing)
	currentPageToken := ""
	hasMorePages := false

	for page := 0; page < maxPages; page++ {
		// Stop cleanly on cancellation without committing partial page state.
		if ctx.Err() != nil {
			summary.TransientFailures++
			span.SetStatus(codes.Error, "context canceled")
			return false, false
		}
		params, err := buildHydrateOperationParams(claim.Webhook, claim.Subscription, lifecycle, hydrate, state, currentPageToken, page > 0, w.opts.Now().UTC())
		// Fail closed if required binding expressions cannot resolve from config or cursor state.
		if err != nil {
			summary.ContractErrors++
			span.SetStatus(codes.Error, "hydrate binding resolution failed")
			return false, false
		}
		statusCode, body, execErr := w.executor.ExecuteHydrateOperation(ctx, claim.Webhook, claim.Subscription, hydrate.Step.OperationID, params)
		// Classify auth revocation separately from transient errors and never commit cursor on failure.
		if !w.handleHydrateOperationResult(ctx, span, claim, statusCode, execErr, summary) {
			return false, false
		}
		summary.PagesFetched++

		publishedCount, pubErr := w.publishHydratePage(ctx, claim, hydrate, body)
		// At-least-once invariant: abort immediately on JetStream ACK failure without committing cursor.
		if pubErr != nil {
			summary.PublishFailures++
			span.SetStatus(codes.Error, "hydrate publish failed")
			return false, false
		}
		summary.EventsPublished += publishedCount

		currentPageToken, hasMorePages = advanceHydrateCursorState(hydrate, body, state)
		// Exit early as soon as the provider reports no remaining pagination pages.
		if !hasMorePages {
			break
		}
	}
	return hasMorePages, true
}

// handleHydrateOperationResult checks status codes and errors from one hydration operation call,
// marking connection-scoped subscriptions reconnect_required on 401/403 or reconnect errors.
func (w *WebhookHydrateWorker) handleHydrateOperationResult(
	ctx context.Context,
	span trace.Span,
	claim store.WebhookHydrationClaim,
	statusCode int,
	err error,
	summary *WebhookHydrateSummary,
) bool {
	if errorCode, reconnect := isHydrateReconnectRequiredError(statusCode, err); reconnect {
		// Pause connection-scoped subscriptions immediately so hydration stops hammering revoked OAuth grants.
		if claim.Subscription.Scope == webhooklifecycle.ScopeConnection &&
			claim.Subscription.AuthConnectionID != nil &&
			*claim.Subscription.AuthConnectionID != uuid.Nil {
			_, _ = w.store.MarkConnectionWebhookSubscriptionsReconnectRequired(
				ctx,
				*claim.Subscription.AuthConnectionID,
				errorCode,
				w.opts.Now().UTC(),
			)
		}
		summary.ReconnectRequired++
		span.SetStatus(codes.Error, "reconnect required")
		return false
	}
	// Any other transport error or non-2xx provider status leaves the cursor untouched for retry.
	if err != nil || statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		summary.TransientFailures++
		span.SetStatus(codes.Error, "provider operation failed")
		return false
	}
	return true
}

// isHydrateReconnectRequiredError classifies provider 401/403 statuses and OAuth reconnect errors.
func isHydrateReconnectRequiredError(statusCode int, err error) (string, bool) {
	var reconnectErr *sandbox.ReconnectRequiredError
	// Foreground OAuth refresh signals dead refresh tokens via ReconnectRequiredError.
	if errors.As(err, &reconnectErr) {
		return "oauth_reconnect_required", true
	}
	// HTTP 401 indicates an expired or revoked access grant rejected by the provider.
	if statusCode == http.StatusUnauthorized {
		return "provider_unauthorized", true
	}
	// HTTP 403 indicates revoked scopes or forbidden access on the watched resource.
	if statusCode == http.StatusForbidden {
		return "provider_forbidden", true
	}
	return "", false
}

// publishHydratePage extracts items from one provider page and publishes them according to delivery_mode.
func (w *WebhookHydrateWorker) publishHydratePage(
	ctx context.Context,
	claim store.WebhookHydrationClaim,
	hydrate *webhooklifecycle.HydrateConfig,
	body json.RawMessage,
) (int, error) {
	itemsResult := gjson.GetBytes(body, cleanGJSONPath(hydrate.ItemsPath))
	// Empty or missing item arrays still allow cursor advancement without emitting empty messages.
	if !itemsResult.Exists() || !itemsResult.IsArray() {
		return 0, nil
	}
	items := itemsResult.Array()
	// Skip publishing when the provider returned an empty delta array.
	if len(items) == 0 {
		return 0, nil
	}
	// Batch mode emits one message carrying the extracted items slice.
	if hydrate.DeliveryMode == webhooklifecycle.HydrateBatch {
		return w.publishHydrateBatch(ctx, claim, hydrate, body, itemsResult.Raw)
	}
	return w.publishHydrateFanOut(ctx, claim, hydrate, items)
}

// publishHydrateFanOut emits one attributed NATS event per extracted delta item.
func (w *WebhookHydrateWorker) publishHydrateFanOut(
	ctx context.Context,
	claim store.WebhookHydrationClaim,
	hydrate *webhooklifecycle.HydrateConfig,
	items []gjson.Result,
) (int, error) {
	published := 0
	for _, item := range items {
		eventName := resolveHydratedItemEventName(hydrate, item)
		// Abort immediately on the first failed publish so cursor commit never overtakes delivery.
		if err := w.opts.Publisher(ctx, claim.Webhook, claim.Subscription, eventName, json.RawMessage(item.Raw)); err != nil {
			return published, err
		}
		published++
	}
	return published, nil
}

// publishHydrateBatch emits one attributed NATS event carrying all extracted items for the page.
func (w *WebhookHydrateWorker) publishHydrateBatch(
	ctx context.Context,
	claim store.WebhookHydrationClaim,
	hydrate *webhooklifecycle.HydrateConfig,
	body json.RawMessage,
	itemsRaw string,
) (int, error) {
	eventName := resolveHydratedBatchEventName(hydrate, body)
	batchPayload, err := json.Marshal(map[string]json.RawMessage{
		"items": json.RawMessage(itemsRaw),
	})
	// Abort if the batch envelope cannot marshal cleanly.
	if err != nil {
		return 0, err
	}
	if err := w.opts.Publisher(ctx, claim.Webhook, claim.Subscription, eventName, batchPayload); err != nil {
		return 0, err
	}
	return 1, nil
}

// resolveHydratedItemEventName computes the NATS event name for one fan-out item.
func resolveHydratedItemEventName(hydrate *webhooklifecycle.HydrateConfig, item gjson.Result) string {
	// Prefer explicit per-item event_name_path extraction when configured and non-empty.
	if hydrate.EventNamePath != "" {
		if candidate := strings.TrimSpace(item.Get(cleanGJSONPath(hydrate.EventNamePath)).String()); candidate != "" {
			return candidate
		}
	}
	// Fall back to the contract's declared fallback event name before the generic default.
	if candidate := strings.TrimSpace(hydrate.FallbackEventName); candidate != "" {
		return candidate
	}
	return defaultHydratedEventName
}

// resolveHydratedBatchEventName computes the NATS event name for one batch delivery.
func resolveHydratedBatchEventName(hydrate *webhooklifecycle.HydrateConfig, body json.RawMessage) string {
	// Allow optional envelope-level event extraction on batch responses.
	if hydrate.EventNamePath != "" {
		if candidate := strings.TrimSpace(gjson.GetBytes(body, cleanGJSONPath(hydrate.EventNamePath)).String()); candidate != "" {
			return candidate
		}
	}
	// Fall back to the contract's declared fallback event name before the generic default.
	if candidate := strings.TrimSpace(hydrate.FallbackEventName); candidate != "" {
		return candidate
	}
	return defaultHydratedEventName
}

// advanceHydrateCursorState inspects next_page_token_path and new_cursor_path to update
// the in-memory state map and report whether another pagination page remains.
func advanceHydrateCursorState(hydrate *webhooklifecycle.HydrateConfig, body json.RawMessage, state map[string]any) (string, bool) {
	// NextPageTokenPath signals more pages remain in this delta window.
	if hydrate.NextPageTokenPath != "" {
		if nextToken := strings.TrimSpace(gjson.GetBytes(body, cleanGJSONPath(hydrate.NextPageTokenPath)).String()); nextToken != "" {
			// Persist the intermediate page token so hitting max_pages_per_ping resumes cleanly.
			if hydrate.CursorStateKey != "" {
				state[hydrate.CursorStateKey] = nextToken
			}
			return nextToken, true
		}
	}
	// NewCursorPath records the terminal watermark token once the final page completes.
	if hydrate.NewCursorPath != "" {
		if newCursor := strings.TrimSpace(gjson.GetBytes(body, cleanGJSONPath(hydrate.NewCursorPath)).String()); newCursor != "" {
			if hydrate.CursorStateKey != "" {
				state[hydrate.CursorStateKey] = newCursor
			}
		}
	}
	return "", false
}

// commitHydratedCursor persists the updated cursor state under hydration-lease CAS after all publishes ACKed.
func (w *WebhookHydrateWorker) commitHydratedCursor(
	ctx context.Context,
	span trace.Span,
	claim store.WebhookHydrationClaim,
	state map[string]any,
	morePages bool,
	summary *WebhookHydrateSummary,
) {
	stateJSON, err := json.Marshal(state)
	// Never commit invalid JSON state back to PostgreSQL.
	if err != nil {
		summary.ContractErrors++
		span.SetStatus(codes.Error, "marshal cursor state failed")
		return
	}
	applied, err := w.store.CompleteWebhookHydrationCursor(
		ctx,
		claim.Subscription.ID,
		w.opts.LeaseOwner,
		stateJSON,
		morePages,
		w.opts.Now().UTC(),
	)
	// Surface storage failures as transient without reporting completion.
	if err != nil {
		summary.TransientFailures++
		span.SetStatus(codes.Error, "commit cursor failed")
		return
	}
	// Lost lease ownership indicates another replica reclaimed this subscription after lease expiry.
	if !applied {
		summary.LeaseContended++
		span.SetStatus(codes.Error, "hydration lease lost")
		return
	}
	summary.Processed++
	// Track truncated multi-page backlogs so the scheduler wakes immediately for the remaining pages.
	if morePages {
		summary.MorePagesQueued++
	}
	span.SetStatus(codes.Ok, "hydrated")
}

// validateClaimHydrateConfig confirms the claimed webhook carries a usable hydration contract.
func validateClaimHydrateConfig(claim store.WebhookHydrationClaim) (*webhooklifecycle.Config, *webhooklifecycle.HydrateConfig, error) {
	// Reject claims whose owning webhook no longer declares a lifecycle hydration contract.
	if claim.Webhook.LifecyclePolicy == nil || claim.Webhook.LifecyclePolicy.Hydrate == nil {
		return nil, nil, errors.New("webhook lifecycle hydrate policy is missing")
	}
	hydrate := claim.Webhook.LifecyclePolicy.Hydrate
	// Both operation_id and items_path are required to execute and parse delta pages.
	if strings.TrimSpace(hydrate.Step.OperationID) == "" || strings.TrimSpace(hydrate.ItemsPath) == "" {
		return nil, nil, errors.New("webhook lifecycle hydrate step is incomplete")
	}
	return claim.Webhook.LifecyclePolicy, hydrate, nil
}

// parseSubscriptionStateMap decodes persisted non-secret cursor state into a mutable JSON map.
func parseSubscriptionStateMap(raw json.RawMessage) (map[string]any, error) {
	state := make(map[string]any)
	trimmed := strings.TrimSpace(string(raw))
	// Empty or null state begins as an empty map so initial cursors can be written safely.
	if trimmed == "" || trimmed == "null" {
		return state, nil
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	// Normalize JSON null map values to an initialized map.
	if state == nil {
		state = make(map[string]any)
	}
	return state, nil
}

// boundedHydrateMaxPages clamps max_pages_per_ping into the closed contract bounds [1, MaxPagesPerPingCap].
func boundedHydrateMaxPages(configured int) int {
	// Zero or negative values inherit the contract default page cap.
	if configured <= 0 {
		return webhooklifecycle.DefaultMaxPagesPerPing
	}
	// Hard-cap runaway configurations so one ping cannot monopolize a worker goroutine.
	if configured > webhooklifecycle.MaxPagesPerPingCap {
		return webhooklifecycle.MaxPagesPerPingCap
	}
	return configured
}

// buildHydrateOperationParams resolves hydrate.step.bindings into the Engine dispatcher's
// parameter map and applies the active pagination token on follow-up pages.
func buildHydrateOperationParams(
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	lifecycle *webhooklifecycle.Config,
	hydrate *webhooklifecycle.HydrateConfig,
	state map[string]any,
	currentPageToken string,
	isContinuationPage bool,
	now time.Time,
) (map[string]any, error) {
	params := make(map[string]any, len(hydrate.Step.Bindings)+1)
	for _, binding := range hydrate.Step.Bindings {
		value, present, err := resolveHydrateBindingValue(binding.Value, webhook, sub, lifecycle, state, now)
		// Propagate malformed expression syntax immediately.
		if err != nil {
			return nil, err
		}
		// Skip absent optional bindings while failing closed on missing required bindings.
		if !present {
			if binding.Optional {
				continue
			}
			return nil, fmt.Errorf("required hydrate binding %q resolved empty", binding.Name)
		}
		applyHydrateBindingParam(params, binding.Location, binding.Name, value)
	}
	// Override the pagination parameter explicitly on follow-up pages so paging advances
	// even when CursorStateKey is omitted or differs from PageTokenBinding.
	if isContinuationPage && currentPageToken != "" && hydrate.PageTokenBinding != "" {
		params[hydrate.PageTokenBinding] = currentPageToken
	}
	return params, nil
}

// resolveHydrateBindingValue evaluates one literal or closed ${webhook.*} binding expression.
func resolveHydrateBindingValue(
	rawValue any,
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	lifecycle *webhooklifecycle.Config,
	state map[string]any,
	now time.Time,
) (any, bool, error) {
	strVal, isString := rawValue.(string)
	// Non-string literals (booleans, numbers, string slices) pass through directly.
	if !isString {
		return rawValue, rawValue != nil, nil
	}
	expr, err := webhooklifecycle.ParseExpression(strVal)
	// Reject unrecognized template syntax rather than sending raw placeholders to providers.
	if err != nil {
		return nil, false, err
	}
	// Route each closed expression kind to its deterministic runtime source.
	switch expr.Kind {
	case webhooklifecycle.SourceLiteral:
		return expr.Raw, true, nil
	case webhooklifecycle.SourceWebhook:
		return resolveHydrateWebhookField(expr.Field, webhook, sub, lifecycle, now)
	case webhooklifecycle.SourceWebhookParam:
		return resolveHydrateManagedParam(expr.Key, webhook.ManagedConfig, lifecycle.Inputs)
	case webhooklifecycle.SourceWebhookState:
		return lookupNestedStateValue(state, expr.Key)
	default:
		return nil, false, nil
	}
}

// resolveHydrateWebhookField resolves built-in ${webhook.<field>} references from webhook and subscription rows.
func resolveHydrateWebhookField(
	field string,
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	lifecycle *webhooklifecycle.Config,
	now time.Time,
) (any, bool, error) {
	switch field {
	case webhooklifecycle.WebhookFieldCallbackURL:
		return webhook.CallbackURL, webhook.CallbackURL != "", nil
	case webhooklifecycle.WebhookFieldChannelID:
		return sub.ChannelID, sub.ChannelID != "", nil
	case webhooklifecycle.WebhookFieldRemoteID:
		return sub.RemoteID, sub.RemoteID != "", nil
	case webhooklifecycle.WebhookFieldResourceID:
		return sub.ResourceID, sub.ResourceID != "", nil
	case webhooklifecycle.WebhookFieldEvents:
		if webhook.ManagedConfig == nil || len(webhook.ManagedConfig.Events) == 0 {
			return nil, false, nil
		}
		return webhook.ManagedConfig.Events, true, nil
	case webhooklifecycle.WebhookFieldTTLSeconds:
		if lifecycle.Renewal == nil {
			return nil, false, nil
		}
		return lifecycle.Renewal.RequestedTTLSeconds, true, nil
	case webhooklifecycle.WebhookFieldExpiresAtMs:
		if lifecycle.Renewal == nil {
			return nil, false, nil
		}
		expiresAt := now.Add(time.Duration(lifecycle.Renewal.RequestedTTLSeconds) * time.Second)
		return strconv.FormatInt(expiresAt.UnixMilli(), 10), true, nil
	case webhooklifecycle.WebhookFieldExpiresAtRFC3339:
		if lifecycle.Renewal == nil {
			return nil, false, nil
		}
		expiresAt := now.Add(time.Duration(lifecycle.Renewal.RequestedTTLSeconds) * time.Second)
		return expiresAt.UTC().Format(time.RFC3339), true, nil
	default:
		return nil, false, nil
	}
}

// resolveHydrateManagedParam reads a non-secret parameter from managed_config.params,
// falling back to the matching default declared in lifecycle.inputs.
func resolveHydrateManagedParam(key string, managed *store.WebhookManagedConfig, inputs []webhooklifecycle.InputField) (any, bool, error) {
	// Explicit apply-time workspace params take precedence over contract defaults.
	if managed != nil && managed.Params != nil {
		if value, ok := managed.Params[key]; ok && value != nil {
			return value, true, nil
		}
	}
	// Fall back to the contract's declared default value when workspace config omitted it.
	for _, input := range inputs {
		if input.Name == key && input.Default != nil {
			return input.Default, true, nil
		}
	}
	return nil, false, nil
}

// lookupNestedStateValue resolves a direct or dot-separated key inside the subscription state map.
func lookupNestedStateValue(state map[string]any, key string) (any, bool, error) {
	// Direct key lookup preserves literal keys containing dots (for example, "cursor.v1").
	if value, ok := state[key]; ok && value != nil && value != "" {
		return value, true, nil
	}
	// Support nested dot-paths when state stores structured cursor objects.
	parts := strings.Split(key, ".")
	var current any = state
	for _, part := range parts {
		obj, ok := current.(map[string]any)
		if !ok {
			return nil, false, nil
		}
		next, exists := obj[part]
		if !exists {
			return nil, false, nil
		}
		current = next
	}
	// Treat nil or empty strings as unresolved so optional/required checks behave consistently.
	if current == nil || current == "" {
		return nil, false, nil
	}
	return current, true, nil
}

// applyHydrateBindingParam places one resolved value into the Engine dispatcher's params map.
func applyHydrateBindingParam(params map[string]any, location, name string, value any) {
	switch location {
	case webhooklifecycle.BindingLocationHeader:
		headers, ok := params["_headers"].(map[string]any)
		// Lazily allocate the custom header map consumed by Dispatcher.extractCustomHeaders.
		if !ok {
			headers = make(map[string]any)
			params["_headers"] = headers
		}
		headers[name] = value
	case webhooklifecycle.BindingLocationBody:
		setNestedHydrateBodyParam(params, name, value)
	default:
		// Path and query bindings attach directly by parameter name for Dispatcher.mapParameters.
		params[name] = value
	}
}

// setNestedHydrateBodyParam assigns a flat or nested dot/JSON-pointer body path inside params.
func setNestedHydrateBodyParam(params map[string]any, path string, value any) {
	trimmed := strings.TrimPrefix(path, "/")
	var segments []string
	// Support JSON-pointer ("/a/b") and dot-path ("a.b") body field syntax.
	if strings.HasPrefix(path, "/") {
		segments = strings.Split(trimmed, "/")
	} else {
		segments = strings.Split(path, ".")
	}
	current := params
	for index := 0; index < len(segments)-1; index++ {
		segment := segments[index]
		next, ok := current[segment].(map[string]any)
		// Create intermediate maps when a nested body object does not yet exist.
		if !ok {
			next = make(map[string]any)
			current[segment] = next
		}
		current = next
	}
	current[segments[len(segments)-1]] = value
}

// cleanGJSONPath strips an optional leading JSONPath "$." prefix before gjson evaluation.
func cleanGJSONPath(path string) string {
	return strings.TrimPrefix(strings.TrimSpace(path), "$.")
}

// collectWebhookHydrateResults merges per-goroutine counters into one pass summary.
func collectWebhookHydrateResults(results <-chan WebhookHydrateSummary) WebhookHydrateSummary {
	total := WebhookHydrateSummary{}
	for result := range results {
		total.Processed += result.Processed
		total.PagesFetched += result.PagesFetched
		total.EventsPublished += result.EventsPublished
		total.MorePagesQueued += result.MorePagesQueued
		total.ReconnectRequired += result.ReconnectRequired
		total.TransientFailures += result.TransientFailures
		total.PublishFailures += result.PublishFailures
		total.ContractErrors += result.ContractErrors
		total.LeaseContended += result.LeaseContended
	}
	return total
}
