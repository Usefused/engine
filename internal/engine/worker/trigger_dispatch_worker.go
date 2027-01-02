package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/robfig/cron/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	triggerWebhookStreamName        = "WEBHOOKS"
	triggerWebhookConsumerPrefix    = "fused-trigger-dispatch-"
	triggerWebhookFetchBatchSize    = 16
	triggerWebhookFetchWait         = time.Second
	triggerWebhookMinAckWait        = 2 * time.Minute
	triggerWebhookAckWaitHeadroom   = 30 * time.Second
	triggerWebhookMaxAckPending     = 128
	triggerWebhookMaxDeliver        = 5
	triggerWebhookNakBaseDelay      = 5 * time.Second
	triggerWebhookNakMaxDelay       = 60 * time.Second
	defaultTriggerScheduleInterval  = 10 * time.Second
	defaultTriggerCleanupInterval   = 5 * time.Minute
	defaultTriggerExecutionTimeout  = 2 * time.Minute
	defaultTriggerMaxConcurrency    = 16
	defaultTriggerReadTimeout       = 5 * time.Second
	defaultTriggerCleanupBatchLimit = 500
)

var (
	// errTriggerTokenDenied marks a permanent authorization failure on the trigger's bound Execution Token.
	errTriggerTokenDenied = errors.New("trigger execution token is inactive or unauthorized")
	// errTriggerInputInvalid marks malformed or undecryptable static trigger encrypted_input.
	errTriggerInputInvalid = errors.New("trigger encrypted_input could not be decoded")

	// triggerScheduleCronParser enforces standard 5-field cron syntax matching trigger persistence validation.
	triggerScheduleCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
)

// TriggerDeliveryReserver atomically claims (trigger_id, delivery_key) in fused_trigger_deliveries
// so multiple Engine replicas execute each webhook event or cron tick strictly at most once.
type TriggerDeliveryReserver interface {
	ReserveTriggerDelivery(ctx context.Context, triggerID uuid.UUID, deliveryKey string, executionID uuid.UUID) (bool, error)
}

// ActiveScheduleTriggerLister loads enabled schedule triggers whose bound execution token is active.
type ActiveScheduleTriggerLister interface {
	ListActiveScheduleTriggers(ctx context.Context) ([]store.Trigger, error)
}

// ExecutionRequestExpiryCleaner prunes expired terminal completed/failed rows from fused_execution_requests.
type ExecutionRequestExpiryCleaner interface {
	CleanupExpired(ctx context.Context, limit int) (int64, error)
}

// TriggerCapabilityExecutor invokes Capability App entries via Engine's token-authenticated runtime.
type TriggerCapabilityExecutor interface {
	Execute(ctx context.Context, req sandbox.TokenExecuteRequest) (sandbox.TokenExecuteResult, error)
}

// TriggerDispatchOptions bundles dependencies for TriggerDispatchWorker's webhook and schedule loops.
type TriggerDispatchOptions struct {
	AccountID                uuid.UUID
	BucketWebhooks           store.BucketWebhookRepository
	Triggers                 store.TriggerRepository
	ExecutionTokens          store.ExecutionTokenRepository
	Deliveries               TriggerDeliveryReserver
	ScheduleLister           ActiveScheduleTriggerLister
	RequestCleaner           ExecutionRequestExpiryCleaner
	Executor                 TriggerCapabilityExecutor
	JetStream                nats.JetStreamContext
	MasterKey                []byte
	Now                      func() time.Time
	SchedulePollInterval     time.Duration
	CleanupInterval          time.Duration
	ExecutionTimeout         time.Duration
	WebhookHeartbeatInterval time.Duration
	WebhookNakBaseDelay      time.Duration
	MaxConcurrency           int
	StartFromBeginning       bool
}

// webhookMessageAckControls abstracts JetStream Ack/Nak/InProgress operations for lease heartbeat testing.
type webhookMessageAckControls interface {
	InProgress(opts ...nats.AckOpt) error
	Ack(opts ...nats.AckOpt) error
	NakWithDelay(delay time.Duration, opts ...nats.AckOpt) error
	Metadata() (*nats.MsgMetadata, error)
}

// TriggerDispatchWorker owns decoupled webhook-event and cron-schedule trigger dispatch across replicas,
// authenticating every execution strictly through the trigger's bound Execution Token with zero AllowAll bypass.
type TriggerDispatchWorker struct {
	accountID            uuid.UUID
	bucketWebhooks       store.BucketWebhookRepository
	triggers             store.TriggerRepository
	executionTokens      store.ExecutionTokenRepository
	deliveries           TriggerDeliveryReserver
	scheduleLister       ActiveScheduleTriggerLister
	requestCleaner       ExecutionRequestExpiryCleaner
	executor             TriggerCapabilityExecutor
	js                   nats.JetStreamContext
	masterKey            []byte
	now                  func() time.Time
	schedulePollInterval time.Duration
	cleanupInterval      time.Duration
	executionTimeout     time.Duration
	webhookAckWait       time.Duration
	webhookHeartbeat     time.Duration
	webhookNakBaseDelay  time.Duration
	startFromBeginning   bool
	sem                  chan struct{}
	inFlightSchedules    sync.Map
	startOnce            sync.Once
	startErr             error
	lifecycle            *workerLifecycle
}

// NewTriggerDispatchWorker validates dependencies and constructs a stopped TriggerDispatchWorker.
func NewTriggerDispatchWorker(opts TriggerDispatchOptions) (*TriggerDispatchWorker, error) {
	// Require trigger metadata, execution token lookup, delivery deduplication, and runtime executor fail-closed.
	if opts.Triggers == nil || opts.ExecutionTokens == nil || opts.Deliveries == nil || opts.Executor == nil {
		return nil, errors.New("trigger dispatch worker requires triggers, execution tokens, deliveries, and executor")
	}
	// Require concrete account isolation and bucket-webhook resolution whenever JetStream webhook consumption is enabled.
	if opts.JetStream != nil && (opts.AccountID == uuid.Nil || opts.BucketWebhooks == nil) {
		return nil, errors.New("trigger dispatch worker requires account_id and bucket webhooks when JetStream is configured")
	}
	nowFn := opts.Now
	// Default to wall-clock time when callers omit an injectable clock.
	if nowFn == nil {
		nowFn = time.Now
	}
	scheduleInterval := opts.SchedulePollInterval
	// Default cron polling well below 1-minute resolution so due ticks fire promptly across replicas.
	if scheduleInterval <= 0 {
		scheduleInterval = defaultTriggerScheduleInterval
	}
	cleanupInterval := opts.CleanupInterval
	// Default optional expired execution-request cleanup to every 5 minutes.
	if cleanupInterval <= 0 {
		cleanupInterval = defaultTriggerCleanupInterval
	}
	execTimeout := opts.ExecutionTimeout
	// Bound each triggered capability execution to prevent wedged guest runs from starving workers.
	if execTimeout <= 0 {
		execTimeout = defaultTriggerExecutionTimeout
	}
	ackWait := computeWebhookAckWait(execTimeout)
	heartbeatInterval := opts.WebhookHeartbeatInterval
	// Default periodic JetStream InProgress heartbeats to one-third of AckWait so long runs keep their broker lease.
	if heartbeatInterval <= 0 {
		heartbeatInterval = ackWait / 3
	}
	nakBaseDelay := opts.WebhookNakBaseDelay
	// Default NAK backoff base to 5s (attempt-scaled up to 60s) to avoid hot retry storms on transient faults.
	if nakBaseDelay <= 0 {
		nakBaseDelay = triggerWebhookNakBaseDelay
	}
	maxConc := opts.MaxConcurrency
	// Bound concurrent triggered executions to protect process memory and downstream provider quotas.
	if maxConc <= 0 {
		maxConc = defaultTriggerMaxConcurrency
	}
	var keyCopy []byte
	// Copy optional master key defensively so callers cannot mutate worker encryption state.
	if len(opts.MasterKey) > 0 {
		keyCopy = append([]byte(nil), opts.MasterKey...)
	}
	return &TriggerDispatchWorker{
		accountID:            opts.AccountID,
		bucketWebhooks:       opts.BucketWebhooks,
		triggers:             opts.Triggers,
		executionTokens:      opts.ExecutionTokens,
		deliveries:           opts.Deliveries,
		scheduleLister:       opts.ScheduleLister,
		requestCleaner:       opts.RequestCleaner,
		executor:             opts.Executor,
		js:                   opts.JetStream,
		masterKey:            keyCopy,
		now:                  nowFn,
		schedulePollInterval: scheduleInterval,
		cleanupInterval:      cleanupInterval,
		executionTimeout:     execTimeout,
		webhookAckWait:       ackWait,
		webhookHeartbeat:     heartbeatInterval,
		webhookNakBaseDelay:  nakBaseDelay,
		startFromBeginning:   opts.StartFromBeginning,
		sem:                  make(chan struct{}, maxConc),
		lifecycle:            newDeferredLifecycle(),
	}, nil
}

// Start provisions the durable JetStream webhook consumer (when configured) at most once and launches both
// the webhook trigger loop and the cron schedule loop under one cancellable lifecycle.
func (w *TriggerDispatchWorker) Start(ctx context.Context) error {
	// Refuse starting a nil worker cleanly.
	if w == nil {
		return errors.New("trigger dispatch worker is nil")
	}

	w.startOnce.Do(func() {
		var webhookSub *nats.Subscription
		// Provision and bind the workspace-scoped JetStream pull consumer strictly once so double Start cannot leak subscriptions.
		if w.js != nil {
			sub, err := w.subscribeWebhookTriggers()
			// Fail startup closed if the durable webhook trigger consumer cannot be bound.
			if err != nil {
				w.startErr = err
				return
			}
			webhookSub = sub
		}

		w.lifecycle.start(ctx, func(workerCtx context.Context) {
			defer close(w.lifecycle.done)
			var wg sync.WaitGroup
			// Launch the JetStream webhook trigger pull loop when subscribed.
			if webhookSub != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { _ = webhookSub.Unsubscribe() }()
					w.runWebhookLoop(workerCtx, webhookSub)
				}()
			}
			// Always launch the cron schedule trigger polling loop.
			wg.Add(1)
			go func() {
				defer wg.Done()
				w.runScheduleLoop(workerCtx)
			}()
			wg.Wait()
		})
	})
	return w.startErr
}

// Stop cancels both webhook and schedule loops and waits for in-flight trigger executions to drain.
func (w *TriggerDispatchWorker) Stop(ctx context.Context) {
	// Treat nil workers safely during optional Engine shutdown.
	if w == nil {
		return
	}
	w.lifecycle.stop(ctx)
}

// subscribeWebhookTriggers ensures one shared durable consumer on WEBHOOKS scoped strictly to webhooks.<account_id>.>.
func (w *TriggerDispatchWorker) subscribeWebhookTriggers() (*nats.Subscription, error) {
	consumerName := triggerWebhookConsumerPrefix + w.accountID.String()
	filterSubject := fmt.Sprintf("%s.%s.>", messaging.BucketWebhookSubjectPrefix, w.accountID)
	deliverPolicy := nats.DeliverNewPolicy
	// Allow tests to consume messages published immediately before worker start.
	if w.startFromBeginning {
		deliverPolicy = nats.DeliverAllPolicy
	}

	_, err := w.js.ConsumerInfo(triggerWebhookStreamName, consumerName)
	// Create the durable consumer on first startup; preserve existing cursor across restarts and peer replicas.
	if errors.Is(err, nats.ErrConsumerNotFound) {
		_, err = w.js.AddConsumer(triggerWebhookStreamName, &nats.ConsumerConfig{
			Durable:       consumerName,
			FilterSubject: filterSubject,
			AckPolicy:     nats.AckExplicitPolicy,
			AckWait:       w.webhookAckWait,
			MaxAckPending: triggerWebhookMaxAckPending,
			MaxDeliver:    triggerWebhookMaxDeliver,
			DeliverPolicy: deliverPolicy,
		})
		// A peer replica may have created the durable consumer concurrently; ignore already-in-use collisions.
		if errors.Is(err, nats.ErrConsumerNameAlreadyInUse) {
			err = nil
		}
	}
	// Fail closed on any JetStream consumer provisioning error.
	if err != nil {
		return nil, fmt.Errorf("ensure trigger webhook consumer: %w", err)
	}
	sub, err := w.js.PullSubscribe(filterSubject, consumerName, nats.Bind(triggerWebhookStreamName, consumerName), nats.ManualAck())
	// Fail closed if binding the pull subscription fails.
	if err != nil {
		return nil, fmt.Errorf("bind trigger webhook pull consumer: %w", err)
	}
	return sub, nil
}

// runWebhookLoop pulls bounded batches of webhook deliveries from JetStream, dispatches fetched
// messages concurrently up to worker capacity, and drains all in-flight handlers before exiting.
func (w *TriggerDispatchWorker) runWebhookLoop(ctx context.Context, sub *nats.Subscription) {
	msgCap := cap(w.sem)
	// Always allow at least one concurrent webhook message handler even in degenerate configurations.
	if msgCap <= 0 {
		msgCap = 1
	}
	msgSem := make(chan struct{}, msgCap)
	var msgWG sync.WaitGroup
	// Drain all in-flight message handlers so every Ack/NakWithDelay completes before unsubscribing.
	defer msgWG.Wait()

	// Stop pulling fresh JetStream messages as soon as shutdown cancellation begins.
	for ctx.Err() == nil {
		batchCap := acquireWebhookFetchSlots(ctx, msgSem, triggerWebhookFetchBatchSize)
		// Exit immediately when shutdown cancelled the wait for a message concurrency slot.
		if batchCap == 0 {
			return
		}

		fetchCtx, cancel := context.WithTimeout(ctx, triggerWebhookFetchWait)
		messages, err := sub.Fetch(batchCap, nats.Context(fetchCtx))
		cancel()
		// Release every reserved permit when Fetch returns an error without yielding messages.
		if err != nil {
			for i := 0; i < batchCap; i++ {
				<-msgSem
			}
			// Idle fetch timeouts are expected when no webhooks arrived during the poll window.
			if errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			// Return immediately when fetch failed because worker shutdown cancelled ctx.
			if ctx.Err() != nil {
				return
			}
			slog.WarnContext(ctx, "Trigger webhook JetStream fetch failed", slog.String("error_code", "trigger_webhook_fetch_failed"))
			waitForTriggerRetry(ctx, time.Second)
			continue
		}
		// Release spare permits whenever JetStream returned fewer messages than requested.
		for i := len(messages); i < batchCap; i++ {
			<-msgSem
		}

		for _, msg := range messages {
			msgWG.Add(1)
			go func(m *nats.Msg) {
				defer msgWG.Done()
				defer func() { <-msgSem }()
				w.processWebhookJetStreamMessage(ctx, m)
			}(msg)
		}
	}
}

// acquireWebhookFetchSlots blocks for at least one message slot (or shutdown) and opportunistically claims
// additional immediately available slots up to maxBatch so saturated replicas leave unread work for peers.
func acquireWebhookFetchSlots(ctx context.Context, msgSem chan struct{}, maxBatch int) int {
	// Refuse starting a new fetch when worker shutdown is already underway.
	if ctx.Err() != nil {
		return 0
	}
	// Block until at least one message-handling slot opens or shutdown interrupts the wait.
	select {
	case msgSem <- struct{}{}:
	case <-ctx.Done():
		return 0
	}
	claimed := 1
	// Opportunistically claim spare permits without blocking so available concurrency fills in a single Fetch.
	for claimed < maxBatch {
		select {
		case msgSem <- struct{}{}:
			claimed++
		default:
			return claimed
		}
	}
	return claimed
}

// processWebhookJetStreamMessage dispatches one JetStream webhook delivery under an InProgress heartbeat.
func (w *TriggerDispatchWorker) processWebhookJetStreamMessage(ctx context.Context, msg *nats.Msg) {
	eventID := extractWebhookMessageEventID(msg)
	w.processWebhookDelivery(ctx, msg, msg.Subject, eventID, msg.Data)
}

// processWebhookDelivery executes HandleWebhookMessage with periodic InProgress lease refreshes and
// finalizes Ack or attempt-backed NakWithDelay strictly after the heartbeat goroutine exits.
func (w *TriggerDispatchWorker) processWebhookDelivery(
	ctx context.Context,
	ack webhookMessageAckControls,
	subject, eventID string,
	data []byte,
) {
	stopHeartbeat := w.startWebhookHeartbeat(ctx, ack)
	handleErr := w.HandleWebhookMessage(ctx, subject, eventID, data)
	// Stop and join the InProgress ticker before Ack or NakWithDelay so lease refreshes never race finalization.
	stopHeartbeat()
	// NAK with attempt-scaled backoff on transient pre-reservation failures or shutdown before reservation.
	if handleErr != nil {
		var attempts uint64
		// Read JetStream delivery metadata when present to scale redelivery backoff smoothly.
		if meta, err := ack.Metadata(); err == nil && meta != nil {
			attempts = meta.NumDelivered
		}
		_ = ack.NakWithDelay(computeWebhookNakDelay(w.webhookNakBaseDelay, triggerWebhookNakMaxDelay, attempts))
		return
	}
	_ = ack.Ack()
}

// startWebhookHeartbeat periodically sends JetStream InProgress signals while a webhook delivery executes
// and returns an idempotent stop function that waits for the heartbeat goroutine to terminate.
func (w *TriggerDispatchWorker) startWebhookHeartbeat(ctx context.Context, ack webhookMessageAckControls) func() {
	// Skip spawning a heartbeat goroutine when no ack handle or positive interval is configured.
	if ack == nil || w.webhookHeartbeat <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		ticker := time.NewTicker(w.webhookHeartbeat)
		defer ticker.Stop()
		for {
			// Refresh the broker lease on each heartbeat tick until delivery finishes or worker shutdown begins.
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = ack.InProgress()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			<-exited
		})
	}
}

// computeWebhookAckWait derives a JetStream AckWait strictly larger than ExecutionTimeout so healthy runs
// do not trigger premature redelivery even before an InProgress heartbeat fires.
func computeWebhookAckWait(executionTimeout time.Duration) time.Duration {
	required := executionTimeout + triggerWebhookAckWaitHeadroom
	// Keep AckWait at or above triggerWebhookMinAckWait even when tests configure very short execution timeouts.
	if required < triggerWebhookMinAckWait {
		return triggerWebhookMinAckWait
	}
	return required
}

// computeWebhookNakDelay computes attempt-scaled linear backoff (baseDelay * numDelivered), capped at maxDelay.
func computeWebhookNakDelay(baseDelay, maxDelay time.Duration, numDelivered uint64) time.Duration {
	// Treat missing or zero delivery metadata conservatively as delivery attempt 1.
	if numDelivered == 0 {
		numDelivered = 1
	}
	// Prevent int64 duration multiplication overflow when attempt counts are large.
	if maxDelay > 0 && baseDelay > 0 {
		maxAttempts := uint64(maxDelay / baseDelay)
		// Clamp immediately when delivery count meets or exceeds the cap threshold.
		if maxAttempts == 0 || numDelivered >= maxAttempts {
			return maxDelay
		}
	}
	delay := time.Duration(numDelivered) * baseDelay
	// Cap redelivery delay so transient storage faults recover promptly.
	if maxDelay > 0 && delay > maxDelay {
		return maxDelay
	}
	return delay
}

// runScheduleLoop periodically evaluates due enabled schedule triggers without letting slow jobs block
// subsequent cron ticks, draining every launched scheduled execution cleanly on shutdown.
func (w *TriggerDispatchWorker) runScheduleLoop(ctx context.Context) {
	ticker := time.NewTicker(w.schedulePollInterval)
	defer ticker.Stop()

	var cleanupTicker *time.Ticker
	var cleanupCh <-chan time.Time
	// Arm periodic expiry cleanup when either execution-request cleanup or expired token cleanup is wired.
	_, hasTokenCleaner := w.executionTokens.(store.ExecutionTokenExpiryCleaner)
	if w.requestCleaner != nil || hasTokenCleaner {
		cleanupTicker = time.NewTicker(w.cleanupInterval)
		defer cleanupTicker.Stop()
		cleanupCh = cleanupTicker.C
	}

	var activeJobs sync.WaitGroup
	// Drain all in-flight scheduled executions before runScheduleLoop exits during Stop.
	defer activeJobs.Wait()

	// Execute one immediate schedule pass at boot so failovers do not miss the active minute bucket.
	w.launchSchedulePass(ctx, w.now().UTC(), &activeJobs)

	for {
		// Multiplex cron evaluation ticks, periodic expired-receipt cleanup, and graceful shutdown cancellation.
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.launchSchedulePass(ctx, w.now().UTC(), &activeJobs)
		case <-cleanupCh:
			w.runExpiredReceiptCleanup(ctx)
		}
	}
}

// runExpiredReceiptCleanup prunes bounded batches of expired execution requests and expired short-lived execution tokens.
func (w *TriggerDispatchWorker) runExpiredReceiptCleanup(ctx context.Context) {
	// Skip cleanup if shutdown is underway.
	if ctx.Err() != nil {
		return
	}
	cleanCtx, cancel := context.WithTimeout(ctx, defaultTriggerReadTimeout)
	defer cancel()
	// Prune expired completed/failed execution requests when a request cleaner is configured.
	if w.requestCleaner != nil {
		if _, err := w.requestCleaner.CleanupExpired(cleanCtx, defaultTriggerCleanupBatchLimit); err != nil {
			slog.WarnContext(ctx, "Expired execution request cleanup failed", slog.String("error_code", "execution_request_cleanup_failed"))
		}
	}
	// Prune short-lived opaque execution tokens expired for over 24 hours so OIDC/dev mints stay bounded.
	if tokenCleaner, ok := w.executionTokens.(store.ExecutionTokenExpiryCleaner); ok && tokenCleaner != nil {
		if _, err := tokenCleaner.CleanupExpiredTokens(cleanCtx, 24*time.Hour, defaultTriggerCleanupBatchLimit); err != nil {
			slog.WarnContext(ctx, "Expired execution token cleanup failed", slog.String("error_code", "execution_token_cleanup_failed"))
		}
	}
}

// HandleWebhookMessage parses one bucket-isolated webhook subject, resolves its bucket webhook and
// active triggers, verifies each trigger's bound Execution Token, reserves (trigger_id, event_id),
// and dispatches app:entry via TokenRuntimeExecutor.Execute.
func (w *TriggerDispatchWorker) HandleWebhookMessage(ctx context.Context, subject, eventID string, data []byte) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.worker.trigger_dispatch.webhook")
	defer span.End()

	// Stop immediately if shutdown cancellation already fired before ingress handling.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Honor Engine suspension and heartbeat lease enforcement before admitting automatic webhook runs.
	if entitlement.EngineSuspended.Load() || entitlement.EngineHeartbeatLeaseExpired.Load() {
		span.SetAttributes(attribute.String("outcome", "engine_restricted"))
		return errors.New("engine runtime restricted")
	}

	parsed, err := messaging.ParseBucketWebhookSubject(subject)
	// Ignore legacy 5-segment, fused-auth, fused-bridge, or malformed subjects without redelivering forever.
	if err != nil || parsed.AccountID != w.accountID {
		span.SetAttributes(attribute.String("outcome", "ignored_subject"))
		return nil
	}
	// Fail closed if bucket-webhook lookup is unconfigured.
	if w.bucketWebhooks == nil {
		return errors.New("bucket webhook repository unavailable")
	}

	readCtx, cancel := context.WithTimeout(ctx, defaultTriggerReadTimeout)
	hook, err := w.bucketWebhooks.GetBucketWebhookByKey(readCtx, parsed.BucketID, parsed.ServiceID, parsed.WebhookName)
	cancel()
	// Absent bucket webhooks (e.g. deleted registration) ACK cleanly rather than redelivering endlessly.
	if errors.Is(err, store.ErrBucketWebhookNotFound) {
		span.SetAttributes(attribute.String("outcome", "webhook_not_found"))
		return nil
	}
	// Transient DB failures bubble up so JetStream NAKs with delay.
	if err != nil {
		span.SetStatus(codes.Error, "bucket_webhook_lookup_failed")
		return err
	}
	// Treat unexpected nil bucket webhook lookups safely as absent registrations.
	if hook == nil {
		span.SetAttributes(attribute.String("outcome", "webhook_not_found"))
		return nil
	}

	listCtx, listCancel := context.WithTimeout(ctx, defaultTriggerReadTimeout)
	triggers, err := w.triggers.ListActiveWebhookTriggers(listCtx, hook.ID, parsed.EventName)
	listCancel()
	// Transient DB failures bubble up so JetStream retries once storage recovers.
	if err != nil {
		span.SetStatus(codes.Error, "trigger_list_failed")
		return err
	}
	// ACK immediately when no active webhook triggers subscribe to this event.
	if len(triggers) == 0 {
		span.SetAttributes(attribute.String("outcome", "no_matching_triggers"))
		return nil
	}

	canonicalEventID := normalizeWebhookEventID(eventID, subject, data)
	decodedPayload := decodeWebhookPayload(data)

	var transientErr error
	dispatched := 0
	for _, tr := range triggers {
		// Stop dispatching remaining triggers if worker shutdown cancelled the context.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		executed, err := w.dispatchWebhookTrigger(ctx, tr, parsed, canonicalEventID, decodedPayload)
		// Track pre-reservation transient failures so JetStream redelivers safely without duplicating already-claimed triggers.
		if err != nil {
			transientErr = err
			continue
		}
		// Count triggers that actually won reservation and executed.
		if executed {
			dispatched++
		}
	}
	span.SetAttributes(
		attribute.Int("trigger.matched_count", len(triggers)),
		attribute.Int("trigger.dispatched_count", dispatched),
	)
	return transientErr
}

// dispatchWebhookTrigger validates the bound Execution Token, reserves (trigger_id, event_id) atomically,
// and executes app_slug:entry_name with deterministic idempotency key trigger:<trigger_id>:<event_id>.
func (w *TriggerDispatchWorker) dispatchWebhookTrigger(
	ctx context.Context,
	tr store.Trigger,
	parsed messaging.BucketWebhookSubject,
	eventID string,
	decodedPayload any,
) (bool, error) {
	operation := tr.AppSlug + ":" + tr.EntryName
	identity, err := w.loadVerifiedTriggerToken(ctx, tr.ExecutionTokenID, operation)
	// Permanent token denials (revoked token, revoked parent, expired, non-runtime, ungranted op) skip cleanly.
	if errors.Is(err, errTriggerTokenDenied) {
		slog.WarnContext(ctx, "Skipping webhook trigger due to inactive or unauthorized execution token",
			slog.String("trigger_id", tr.ID.String()),
			slog.String("error_code", "trigger_token_unauthorized"),
		)
		return false, nil
	}
	// Transient token store failures propagate so JetStream can retry cleanly.
	if err != nil {
		return false, err
	}

	staticInput, err := decodeTriggerEncryptedInput(tr.EncryptedInput, w.masterKey)
	// Fail closed on undecryptable or invalid encrypted_input rather than executing with missing configuration.
	if err != nil {
		slog.WarnContext(ctx, "Skipping webhook trigger due to invalid encrypted_input",
			slog.String("trigger_id", tr.ID.String()),
			slog.String("error_code", "trigger_input_invalid"),
		)
		return false, nil
	}

	// Acquire a worker execution slot BEFORE reserving fused_trigger_deliveries so shutdown while saturated
	// leaves the event unclaimed and returns ctx.Err() for JetStream NAK redelivery to a peer replica.
	if err := w.acquireExecutionSlot(ctx); err != nil {
		return false, err
	}
	defer func() { <-w.sem }()

	executionID := uuid.New()
	reserveCtx, reserveCancel := context.WithTimeout(ctx, defaultTriggerReadTimeout)
	claimed, reserveErr := w.deliveries.ReserveTriggerDelivery(reserveCtx, tr.ID, eventID, executionID)
	reserveCancel()
	// Deleted triggers skip cleanly without NAK loops.
	if errors.Is(reserveErr, store.ErrTriggerNotFound) {
		return false, nil
	}
	// Transient reservation failures propagate for JetStream redelivery.
	if reserveErr != nil {
		return false, reserveErr
	}
	// Another replica or earlier delivery already claimed (trigger_id, event_id); enforce strict at-most-once.
	if !claimed {
		return false, nil
	}

	input := buildWebhookTriggerInput(staticInput, tr, parsed, eventID, decodedPayload)
	idempotencyKey := fmt.Sprintf("trigger:%s:%s", tr.ID, eventID)
	w.executeTriggerCapability(ctx, tr, identity, operation, input, idempotencyKey, executionID)
	return true, nil
}

// RunSchedulePass discovers enabled schedule triggers due in now's UTC minute bucket, validates each
// trigger's bound Execution Token, atomically reserves schedule:<trigger_id>:<minute_unix> across replicas,
// and waits for every launched occurrence in this synchronous pass to finish.
func (w *TriggerDispatchWorker) RunSchedulePass(ctx context.Context, now time.Time) {
	var wg sync.WaitGroup
	w.launchSchedulePass(ctx, now, &wg)
	wg.Wait()
}

// launchSchedulePass evaluates due enabled schedule triggers for now's UTC minute bucket and launches
// deduplicated per-(trigger, minute) goroutines tracked under wg without blocking the caller loop.
func (w *TriggerDispatchWorker) launchSchedulePass(ctx context.Context, now time.Time, wg *sync.WaitGroup) {
	// Respect shutdown cancellation and Engine license/suspension boundaries before admitting scheduled runs.
	if ctx.Err() != nil || entitlement.EngineSuspended.Load() || entitlement.EngineHeartbeatLeaseExpired.Load() {
		return
	}

	readCtx, cancel := context.WithTimeout(ctx, defaultTriggerReadTimeout)
	triggers, err := w.listEnabledScheduleTriggers(readCtx)
	cancel()
	// Skip this pass cleanly on transient discovery failures rather than acting on partial state.
	if err != nil {
		slog.WarnContext(ctx, "Scheduled trigger discovery failed", slog.String("error_code", "trigger_schedule_list_failed"))
		return
	}

	minuteStart := now.UTC().Truncate(time.Minute)
	for _, tr := range triggers {
		// Stop admitting additional scheduled triggers once cancellation begins.
		if ctx.Err() != nil {
			break
		}
		// Skip non-schedule or paused rows defensively even when backed by a broad TriggerRepository stub.
		if tr.Kind != store.TriggerKindSchedule || !tr.Enabled {
			continue
		}
		sched, parseErr := triggerScheduleCronParser.Parse(tr.CronExpr)
		// Fail closed on corrupt cron expressions rather than crashing the scheduler loop.
		if parseErr != nil {
			slog.WarnContext(ctx, "Skipping schedule trigger with invalid cron expression",
				slog.String("trigger_id", tr.ID.String()),
				slog.String("error_code", "trigger_cron_invalid"),
			)
			continue
		}
		// Fire only when the canonical UTC minute matches the 5-field cron schedule.
		if !isCronDueForMinute(sched, minuteStart) {
			continue
		}

		deliveryKey := fmt.Sprintf("schedule:%s:%d", tr.ID, minuteStart.Unix())
		// Skip spawning redundant goroutines on repeated polls within the same minute while this replica is still executing it.
		if _, alreadyRunning := w.inFlightSchedules.LoadOrStore(deliveryKey, struct{}{}); alreadyRunning {
			continue
		}

		wg.Add(1)
		go func(trigger store.Trigger, key string) {
			defer wg.Done()
			defer w.inFlightSchedules.Delete(key)
			w.dispatchScheduleTrigger(ctx, trigger, minuteStart)
		}(tr, deliveryKey)
	}
}

// dispatchScheduleTrigger validates the bound Execution Token, acquires a bounded execution slot BEFORE
// atomically claiming schedule:<id>:<minute_unix> across replicas, and invokes the target Capability App
// through TokenRuntimeExecutor.Execute.
func (w *TriggerDispatchWorker) dispatchScheduleTrigger(ctx context.Context, tr store.Trigger, minuteStart time.Time) {
	operation := tr.AppSlug + ":" + tr.EntryName
	identity, err := w.loadVerifiedTriggerToken(ctx, tr.ExecutionTokenID, operation)
	// Reject revoked, expired, parent-revoked, non-runtime, or ungranted execution tokens fail-closed.
	if errors.Is(err, errTriggerTokenDenied) {
		slog.WarnContext(ctx, "Skipping schedule trigger due to inactive or unauthorized execution token",
			slog.String("trigger_id", tr.ID.String()),
			slog.String("error_code", "trigger_token_unauthorized"),
		)
		return
	}
	// Abort cleanly without claiming fused_trigger_deliveries on transient lookup failures or shutdown cancellation.
	if err != nil {
		slog.WarnContext(ctx, "Skipping schedule trigger due to transient token lookup failure",
			slog.String("trigger_id", tr.ID.String()),
			slog.String("error_code", "trigger_token_lookup_failed"),
		)
		return
	}

	staticInput, err := decodeTriggerEncryptedInput(tr.EncryptedInput, w.masterKey)
	// Fail closed on malformed or undecryptable encrypted_input.
	if err != nil {
		slog.WarnContext(ctx, "Skipping schedule trigger due to invalid encrypted_input",
			slog.String("trigger_id", tr.ID.String()),
			slog.String("error_code", "trigger_input_invalid"),
		)
		return
	}

	// Acquire a worker execution slot BEFORE claiming fused_trigger_deliveries so shutdown while saturated
	// leaves this minute bucket unclaimed for peer replicas or subsequent scheduler polls.
	if err := w.acquireExecutionSlot(ctx); err != nil {
		return
	}
	defer func() { <-w.sem }()

	deliveryKey := fmt.Sprintf("schedule:%s:%d", tr.ID, minuteStart.Unix())
	executionID := uuid.New()
	reserveCtx, reserveCancel := context.WithTimeout(ctx, defaultTriggerReadTimeout)
	claimed, reserveErr := w.deliveries.ReserveTriggerDelivery(reserveCtx, tr.ID, deliveryKey, executionID)
	reserveCancel()
	// Only the single replica that inserts (trigger_id, schedule:<id>:<minute_unix>) may execute this tick.
	if reserveErr != nil || !claimed {
		return
	}

	input := buildScheduleTriggerInput(staticInput, tr, minuteStart)
	w.executeTriggerCapability(ctx, tr, identity, operation, input, deliveryKey, executionID)
}

// acquireExecutionSlot reserves one bounded worker execution slot while remaining cancellable on shutdown.
func (w *TriggerDispatchWorker) acquireExecutionSlot(ctx context.Context) error {
	// Refuse acquiring a slot deterministically when shutdown cancellation has already fired.
	if err := ctx.Err(); err != nil {
		return err
	}
	// Wait until a concurrency slot opens or worker shutdown interrupts the wait.
	select {
	case w.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// executeTriggerCapability bounds execution time while running app:entry via TokenRuntimeExecutor;
// callers must hold a concurrency slot from acquireExecutionSlot before invoking this method.
func (w *TriggerDispatchWorker) executeTriggerCapability(
	ctx context.Context,
	tr store.Trigger,
	identity auth.ExecutionTokenIdentity,
	operation string,
	input map[string]any,
	idempotencyKey string,
	executionID uuid.UUID,
) {
	execCtx, cancel := context.WithTimeout(ctx, w.executionTimeout)
	defer cancel()
	execCtx, span := otel.Tracer("engine").Start(execCtx, "engine.worker.trigger_dispatch.execute")
	defer span.End()
	span.SetAttributes(
		attribute.String("trigger.id", tr.ID.String()),
		attribute.String("trigger.kind", string(tr.Kind)),
		attribute.String("execution.id", executionID.String()),
		attribute.String("token.id", identity.TokenID.String()),
		attribute.String("operation.name", operation),
	)
	// Record parent token lineage on substitute trigger tokens without exposing secrets or allowlists.
	if identity.ParentTokenID != nil && *identity.ParentTokenID != uuid.Nil {
		span.SetAttributes(attribute.String("token.parent_id", identity.ParentTokenID.String()))
	}

	_, err := w.executor.Execute(execCtx, sandbox.TokenExecuteRequest{
		Identity:       identity,
		Operation:      operation,
		Input:          input,
		IdempotencyKey: idempotencyKey,
		ExecutionID:    executionID,
	})
	// Record sanitized error telemetry on failed capability runs without auto-retrying side effects.
	if err != nil {
		span.SetStatus(codes.Error, "trigger_execution_failed")
		slog.WarnContext(execCtx, "Triggered capability execution failed",
			slog.String("trigger_id", tr.ID.String()),
			slog.String("execution_id", executionID.String()),
			slog.String("error_code", "trigger_execution_failed"),
		)
		return
	}
	span.SetAttributes(attribute.String("outcome", "completed"))
}

// listEnabledScheduleTriggers prefers the dedicated SQL-filtered schedule lister when wired,
// falling back to TriggerRepository.ListTriggers for minimal test doubles.
func (w *TriggerDispatchWorker) listEnabledScheduleTriggers(ctx context.Context) ([]store.Trigger, error) {
	// Use the indexed SQL JOIN query when available to skip revoked/expired tokens directly in PostgreSQL.
	if w.scheduleLister != nil {
		return w.scheduleLister.ListActiveScheduleTriggers(ctx)
	}
	all, err := w.triggers.ListTriggers(ctx)
	// Propagate repository read errors directly.
	if err != nil {
		return nil, err
	}
	out := make([]store.Trigger, 0, len(all))
	for _, tr := range all {
		// Retain only enabled scheduled triggers for cron evaluation.
		if tr.Kind == store.TriggerKindSchedule && tr.Enabled {
			out = append(out, tr)
		}
	}
	return out, nil
}

// loadVerifiedTriggerToken loads the trigger's exact Execution Token directly from ExecutionTokenRepository,
// verifies active non-revoked/unexpired status on both token and parent lineage, verifies the "runtime"
// transport and operation allowlist, and returns a validated auth.ExecutionTokenIdentity (ZERO AllowAll bypass).
func (w *TriggerDispatchWorker) loadVerifiedTriggerToken(
	ctx context.Context,
	tokenID uuid.UUID,
	operation string,
) (auth.ExecutionTokenIdentity, error) {
	// Reject nil token references fail-closed.
	if tokenID == uuid.Nil {
		return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
	}
	readCtx, cancel := context.WithTimeout(ctx, defaultTriggerReadTimeout)
	defer cancel()

	tok, err := w.executionTokens.GetToken(readCtx, tokenID)
	// Missing tokens map to permanent denial so JetStream does not retry deleted tokens endlessly.
	if errors.Is(err, store.ErrExecutionTokenNotFound) {
		return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
	}
	// Preserve transient DB read errors and context cancellation/timeouts so JetStream NAKs cleanly.
	if err != nil {
		return auth.ExecutionTokenIdentity{}, err
	}
	// Reject unexpected nil token projections fail-closed as permanent denial.
	if tok == nil {
		return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
	}

	now := w.now().UTC()
	// Reject revoked or expired execution tokens immediately.
	if tok.RevokedAt != nil || (tok.ExpiresAt != nil && !tok.ExpiresAt.After(now)) {
		return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
	}
	// Trigger execution runs on the runtime surface, so MCP-only and webhooks-only tokens fail closed.
	if !triggerTokenAllowsRuntimeTransport(tok.AllowedTransports) {
		return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
	}

	authz := &store.AuthorizedExecutionToken{
		Token: *tok,
	}
	// Verify active parent lineage and propagate parent ceilings for depth-1 substitute tokens.
	if tok.ParentTokenID != nil && *tok.ParentTokenID != uuid.Nil {
		parent, parentErr := w.executionTokens.GetToken(readCtx, *tok.ParentTokenID)
		// Missing parents deny permanently so orphaned substitutes can never execute.
		if errors.Is(parentErr, store.ErrExecutionTokenNotFound) {
			return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
		}
		// Preserve transient parent lookup errors and context timeouts for bounded retry.
		if parentErr != nil {
			return auth.ExecutionTokenIdentity{}, parentErr
		}
		// Reject unexpected nil parent projections fail-closed.
		if parent == nil {
			return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
		}
		// Revoked or expired parent tokens invalidate all depth-1 substitutes immediately.
		if parent.RevokedAt != nil || (parent.ExpiresAt != nil && !parent.ExpiresAt.After(now)) {
			return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
		}
		authz.ParentExpiresAt = parent.ExpiresAt
		authz.ParentRateLimitRPM = parent.RateLimitRPM
		authz.ParentConcurrencyLimit = parent.ConcurrencyLimit
	}

	// Load immutable pinned connection bindings for fixed-binding tokens.
	if tok.BindingMode == store.ExecutionTokenBindingFixed {
		bindings, bindErr := w.executionTokens.ListTokenBindings(readCtx, tok.ID)
		// Missing token rows deny permanently.
		if errors.Is(bindErr, store.ErrExecutionTokenNotFound) {
			return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
		}
		// Preserve transient binding lookup failures for bounded retry.
		if bindErr != nil {
			return auth.ExecutionTokenIdentity{}, bindErr
		}
		// Fixed-binding tokens without any pinned connection fail closed.
		if len(bindings) == 0 {
			return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
		}
		authz.Bindings = bindings
	}

	// Build immutable O(1) authorization identity synchronously with zero throwaway validator or context timeout risk.
	identity, err := auth.BuildExecutionTokenIdentity(authz, now)
	// Reject expired or unconstructable identities fail-closed.
	if err != nil {
		return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
	}
	// Defense-in-depth: re-verify both runtime transport and exact target capability allowlist.
	if !identity.AllowsTransport(auth.ExecutionTransportRuntime) || !identity.AllowsOperation(operation) {
		return auth.ExecutionTokenIdentity{}, errTriggerTokenDenied
	}
	return identity, nil
}

// triggerTokenAllowsRuntimeTransport reports whether allowedTransports explicitly contains "runtime".
func triggerTokenAllowsRuntimeTransport(allowedTransports []string) bool {
	for _, transport := range allowedTransports {
		// Accept exact case-insensitive "runtime" grant only.
		if strings.EqualFold(strings.TrimSpace(transport), auth.ExecutionTransportRuntime) {
			return true
		}
	}
	return false
}

// isCronDueForMinute reports whether a parsed 5-field cron schedule triggers on minuteStart (UTC minute boundary).
func isCronDueForMinute(sched cron.Schedule, minuteStart time.Time) bool {
	// Query the earliest matching timestamp strictly after (minuteStart - 1s); exact equality proves this minute matches.
	return sched.Next(minuteStart.Add(-time.Second)).Equal(minuteStart)
}

// extractWebhookMessageEventID extracts a deterministic delivery identifier from JetStream headers or stream sequence.
func extractWebhookMessageEventID(msg *nats.Msg) string {
	// Nil messages cannot carry headers or metadata.
	if msg == nil {
		return ""
	}
	// Prefer explicit JetStream deduplication message IDs first, then ingress X-Webhook-Msg-ID headers.
	if msg.Header != nil {
		// Use Nats-Msg-Id when present as the canonical broker deduplication identifier.
		if id := strings.TrimSpace(msg.Header.Get(nats.MsgIdHdr)); id != "" {
			return id
		}
		// Fall back to ingress-generated X-Webhook-Msg-ID header.
		if id := strings.TrimSpace(msg.Header.Get("X-Webhook-Msg-ID")); id != "" {
			return id
		}
	}
	// Fall back to JetStream stream sequence identity so broker redeliveries retain one stable event_id.
	if meta, err := msg.Metadata(); err == nil && meta != nil && meta.Sequence.Stream > 0 {
		return fmt.Sprintf("js:%s:%d", meta.Stream, meta.Sequence.Stream)
	}
	return ""
}

// normalizeWebhookEventID sanitizes eventID or derives a deterministic SHA-256 fallback digest when absent.
func normalizeWebhookEventID(eventID, subject string, data []byte) string {
	trimmed := strings.TrimSpace(eventID)
	// Accept clean printable-ASCII non-whitespace event IDs directly.
	if trimmed != "" && len(trimmed) <= 200 && isCleanDeliveryID(trimmed) {
		return trimmed
	}
	// Derive a deterministic digest over subject + payload when callers omit or supply unsafe event IDs.
	h := sha256.New()
	_, _ = h.Write([]byte(subject))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(data)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// isCleanDeliveryID verifies s contains only printable ASCII non-whitespace characters.
func isCleanDeliveryID(s string) bool {
	for i := 0; i < len(s); i++ {
		// Reject spaces, tabs, newlines, and non-ASCII bytes from deduplication/idempotency keys.
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// decodeWebhookPayload decodes raw JSON webhook bytes into structured Go values or preserves raw text safely.
func decodeWebhookPayload(data []byte) any {
	trimmed := bytes.TrimSpace(data)
	// Represent empty webhook bodies as an empty JSON object.
	if len(trimmed) == 0 {
		return map[string]any{}
	}
	var parsed any
	// Decode valid JSON payloads into structured values; fall back to raw string for non-JSON bodies.
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return string(data)
	}
	return parsed
}

// decodeTriggerEncryptedInput decrypts optional trigger encrypted_input into a JSON object map fail-closed.
func decodeTriggerEncryptedInput(encryptedInput string, masterKey []byte) (map[string]any, error) {
	trimmed := strings.TrimSpace(encryptedInput)
	// Omitted encrypted_input yields an empty static input map.
	if trimmed == "" {
		return map[string]any{}, nil
	}
	// Require a valid 32-byte AES-256 master key whenever encrypted_input is configured.
	if len(masterKey) != 32 {
		return nil, errTriggerInputInvalid
	}

	var plaintext string
	// Support both envelope JSON ({"encrypted_dek":"v1:...","ciphertext":"..."}) and direct "v1:<base64>" ciphertext.
	if strings.HasPrefix(trimmed, "{") {
		var env struct {
			EncryptedDEK string `json:"encrypted_dek"`
			Ciphertext   string `json:"ciphertext"`
		}
		// Reject malformed JSON envelopes fail-closed.
		if err := json.Unmarshal([]byte(trimmed), &env); err != nil || env.EncryptedDEK == "" || env.Ciphertext == "" {
			return nil, errTriggerInputInvalid
		}
		dek, err := store.UnwrapDEK(masterKey, env.EncryptedDEK)
		// Reject unwrappable DEKs fail-closed.
		if err != nil {
			return nil, errTriggerInputInvalid
		}
		decrypted, err := store.DecryptWithDEK(dek, env.Ciphertext)
		// Reject tampered or undecryptable ciphertexts fail-closed.
		if err != nil {
			return nil, errTriggerInputInvalid
		}
		plaintext = decrypted
	} else if strings.HasPrefix(trimmed, "v1:") {
		decrypted, err := store.DecryptWithDEK(masterKey, strings.TrimPrefix(trimmed, "v1:"))
		// Reject tampered or undecryptable direct master-key ciphertexts fail-closed.
		if err != nil {
			return nil, errTriggerInputInvalid
		}
		plaintext = decrypted
	} else {
		// Reject unrecognized plaintext or unsupported formats fail-closed.
		return nil, errTriggerInputInvalid
	}

	var obj map[string]any
	// Decrypted trigger input must unmarshal cleanly into a JSON object.
	if err := json.Unmarshal([]byte(plaintext), &obj); err != nil || obj == nil {
		return nil, errTriggerInputInvalid
	}
	return obj, nil
}

// buildWebhookTriggerInput merges optional decrypted static trigger inputs with canonical webhook delivery context.
func buildWebhookTriggerInput(
	staticInput map[string]any,
	tr store.Trigger,
	parsed messaging.BucketWebhookSubject,
	eventID string,
	decodedPayload any,
) map[string]any {
	out := make(map[string]any, len(staticInput)+3)
	// Preserve any static trigger inputs first while letting canonical trigger/event/payload fields stay authoritative.
	for k, v := range staticInput {
		out[k] = v
	}
	out["event"] = parsed.EventName
	out["payload"] = decodedPayload
	out["trigger"] = map[string]any{
		"id":           tr.ID.String(),
		"name":         tr.Name,
		"kind":         string(store.TriggerKindWebhook),
		"event_id":     eventID,
		"event_name":   parsed.EventName,
		"bucket_id":    parsed.BucketID.String(),
		"service_id":   parsed.ServiceID.String(),
		"webhook_name": parsed.WebhookName,
	}
	return out
}

// buildScheduleTriggerInput merges optional decrypted static trigger inputs with canonical cron occurrence metadata.
func buildScheduleTriggerInput(staticInput map[string]any, tr store.Trigger, minuteStart time.Time) map[string]any {
	out := make(map[string]any, len(staticInput)+1)
	// Preserve configured static trigger parameters while pinning canonical schedule occurrence metadata.
	for k, v := range staticInput {
		out[k] = v
	}
	out["trigger"] = map[string]any{
		"id":           tr.ID.String(),
		"name":         tr.Name,
		"kind":         string(store.TriggerKindSchedule),
		"cron_expr":    tr.CronExpr,
		"scheduled_at": minuteStart.UTC().Format(time.RFC3339),
	}
	return out
}

// waitForTriggerRetry sleeps for delay or returns immediately when ctx is cancelled.
func waitForTriggerRetry(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	// Abort backoff sleep immediately on worker shutdown.
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
