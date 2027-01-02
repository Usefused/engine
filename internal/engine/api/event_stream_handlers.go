package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultEventStreamKeepalive   = 25 * time.Second
	eventStreamBufferSize         = 64
	maxEventStreamFilterCount     = 128
	eventStreamJetStreamName      = "WEBHOOKS"
	eventStreamDurablePrefix      = "fused-ev-"
	defaultEventDurableAckWait    = 30 * time.Second
	minEventDurableAckWait        = 5 * time.Second
	maxEventDurableAckWait        = 5 * time.Minute
	defaultEventDurableMaxPending = 64
	defaultEventDurableMaxDeliver = 10
	defaultEventDurableInactive   = 7 * 24 * time.Hour
	ephemeralEventInactive        = 30 * time.Second
	eventStreamPullExpiry         = 5 * time.Second
	eventStreamCursorPullBatch    = 16
	eventStreamDurablePullBatch   = 1
	eventStreamAckOpTimeout       = 5 * time.Second
	maxEventAckBodyBytes          = 8192
	maxEventConsumerNameLen       = 64
	maxEventNackDelayMs           = 300000
)

var (
	// ErrEventStreamScopeUnresolvable indicates an authorized event could not map to a concrete service and webhook bucket.
	ErrEventStreamScopeUnresolvable = errors.New("event stream scope could not be resolved")
	// ErrEventStreamDurabilityUnavailable indicates JetStream is unavailable for durable consumers or acks.
	ErrEventStreamDurabilityUnavailable = errors.New("jetstream event durability is unavailable")
)

// EventStreamMessage is one inbound webhook delivery forwarded from JetStream or Core NATS to the SSE writer loop.
type EventStreamMessage struct {
	ID         string
	MessageID  string
	Sequence   uint64
	Subject    string
	Data       []byte
	ReceivedAt time.Time
	AckSubject string
	Nak        func()
}

// EventStreamSubscription is one active broker subscription that is closed when a stream terminates.
type EventStreamSubscription interface {
	Unsubscribe() error
}

// EventStreamBroker abstracts subject-based message subscriptions for production NATS and unit tests.
type EventStreamBroker interface {
	Subscribe(subject string, handler func(EventStreamMessage)) (EventStreamSubscription, error)
}

// EventStreamConsumerOptions configures JetStream ordered cursor replay or durable named consumption.
type EventStreamConsumerOptions struct {
	Subjects    []string
	HasStartSeq bool
	StartSeq    uint64
	DurableName string
	AckWait     time.Duration
	DeliverAll  bool
}

// EventStreamConsumer pulls ordered JetStream webhook deliveries with HTTP-driven backpressure.
type EventStreamConsumer interface {
	Next(ctx context.Context) (EventStreamMessage, error)
	Close() error
}

// DurableEventStreamBroker upgrades an EventStreamBroker with JetStream replay, durable consumers, and ack/nack.
type DurableEventStreamBroker interface {
	OpenConsumer(ctx context.Context, opts EventStreamConsumerOptions) (EventStreamConsumer, error)
	AckDelivery(ctx context.Context, ackSubject string) error
	NakDelivery(ctx context.Context, ackSubject string, delay time.Duration) error
}

// EventStreamServiceResolver maps a service slug or UUID from an execution token's allowed_events
// to its canonical workspace (service_id, service_slug) identity.
type EventStreamServiceResolver interface {
	ResolveServiceIdentity(ctx context.Context, serviceRef string) (uuid.UUID, string, error)
}

// EventStreamEnvelope is the sanitized single-line JSON payload emitted in each SSE `data:` frame.
type EventStreamEnvelope struct {
	ID          string          `json:"id"`
	Sequence    uint64          `json:"sequence,omitempty"`
	MessageID   string          `json:"message_id,omitempty"`
	AckToken    string          `json:"ack_token,omitempty"`
	BucketID    uuid.UUID       `json:"bucket_id"`
	ServiceID   uuid.UUID       `json:"service_id"`
	ServiceSlug string          `json:"service_slug,omitempty"`
	WebhookName string          `json:"webhook_name"`
	Event       string          `json:"event"`
	ReceivedAt  time.Time       `json:"received_at"`
	Payload     json.RawMessage `json:"payload"`
}

// natsEventStreamBroker adapts *messaging.NATSClient to EventStreamBroker and DurableEventStreamBroker.
type natsEventStreamBroker struct {
	nc *messaging.NATSClient
}

// NewNATSEventStreamBroker wraps a connected NATSClient for JetStream-durable SSE webhook delivery.
func NewNATSEventStreamBroker(nc *messaging.NATSClient) EventStreamBroker {
	// Return nil fail-closed when no NATS client or underlying connection is configured.
	if nc == nil || nc.Conn == nil {
		return nil
	}
	return &natsEventStreamBroker{nc: nc}
}

// Subscribe attaches a Core NATS subscription for legacy test fixtures that call Subscribe directly.
func (b *natsEventStreamBroker) Subscribe(subject string, handler func(EventStreamMessage)) (EventStreamSubscription, error) {
	// Fail closed when broker or callback is missing.
	if b == nil || b.nc == nil || b.nc.Conn == nil || handler == nil {
		return nil, errors.New("NATS broker is unavailable")
	}
	return b.nc.Subscribe(subject, func(msg *nats.Msg) {
		msgID := ""
		// Preserve JetStream deduplication IDs when present on the inbound message.
		if msg.Header != nil {
			msgID = strings.TrimSpace(msg.Header.Get(nats.MsgIdHdr))
		}
		// Fall back to a fresh UUID when the NATS message carried no deduplication header.
		if msgID == "" {
			msgID = uuid.NewString()
		}
		// Copy payload bytes defensively so NATS buffer reuse cannot race the writer goroutine.
		payload := append([]byte(nil), msg.Data...)
		handler(EventStreamMessage{
			ID:         msgID,
			Subject:    msg.Subject,
			Data:       payload,
			ReceivedAt: time.Now().UTC(),
		})
	})
}

// jetStreamEventConsumer iterates ordered JetStream messages from WEBHOOKS with clean teardown.
type jetStreamEventConsumer struct {
	stream        jetstream.Stream
	consumerName  string
	isEphemeral   bool
	durableAck    bool
	iter          jetstream.MessagesContext
	closeOnce     sync.Once
}

// OpenConsumer opens either an ephemeral ordered replay consumer or a named durable explicit-ack consumer on WEBHOOKS.
func (b *natsEventStreamBroker) OpenConsumer(ctx context.Context, opts EventStreamConsumerOptions) (EventStreamConsumer, error) {
	// Fail closed when NATS or JetStream context is unavailable.
	if b == nil || b.nc == nil || b.nc.Conn == nil || b.nc.JS == nil {
		return nil, ErrEventStreamDurabilityUnavailable
	}
	// Require at least one validated bucket-isolated filter subject.
	if len(opts.Subjects) == 0 {
		return nil, ErrEventStreamScopeUnresolvable
	}
	js, err := jetstream.New(b.nc.Conn)
	// Surface JetStream wrapper initialization errors directly.
	if err != nil {
		return nil, err
	}
	stream, err := js.Stream(ctx, eventStreamJetStreamName)
	// Abort if the durable WEBHOOKS stream is absent or unreachable.
	if err != nil {
		return nil, fmt.Errorf("open JetStream stream %s: %w", eventStreamJetStreamName, err)
	}

	var consumer jetstream.Consumer
	isDurable := opts.DurableName != ""
	// Durable named consumers preserve cursors and unacked deliveries across disconnects and replicas;
	// ephemeral consumers serve cursor-based ordered replay via Last-Event-ID.
	if isDurable {
		consumer, err = openOrCreateDurableWebhookConsumer(ctx, stream, opts)
	} else {
		consumer, err = createEphemeralWebhookConsumer(ctx, stream, opts)
	}
	// Propagate consumer provisioning errors fail-closed before opening pull iteration.
	if err != nil {
		return nil, err
	}

	pullBatch := eventStreamCursorPullBatch
	// Limit durable competing-worker prefetch to 1 so idle sibling workers never starve behind a single slow reader.
	if isDurable {
		pullBatch = eventStreamDurablePullBatch
	}
	iter, err := consumer.Messages(
		jetstream.PullMaxMessages(pullBatch),
		jetstream.PullExpiry(eventStreamPullExpiry),
		jetstream.WithMessagesErrOnMissingHeartbeat(false),
	)
	// Clean up a newly created ephemeral consumer if iterator startup fails.
	if err != nil {
		if !isDurable {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = stream.DeleteConsumer(cleanupCtx, consumer.CachedInfo().Name)
			cancel()
		}
		return nil, err
	}

	return &jetStreamEventConsumer{
		stream:       stream,
		consumerName: consumer.CachedInfo().Name,
		isEphemeral:  !isDurable,
		durableAck:   isDurable,
		iter:         iter,
	}, nil
}

// openOrCreateDurableWebhookConsumer loads an existing named durable consumer or creates it atomically.
func openOrCreateDurableWebhookConsumer(
	ctx context.Context,
	stream jetstream.Stream,
	opts EventStreamConsumerOptions,
) (jetstream.Consumer, error) {
	ackWait := opts.AckWait
	// Apply the default 30-second redelivery timeout when callers omit an explicit ack_wait_ms.
	if ackWait <= 0 {
		ackWait = defaultEventDurableAckWait
	}
	existing, err := stream.Consumer(ctx, opts.DurableName)
	// Reuse an existing durable consumer directly so cursor position and immutable DeliverPolicy stay intact.
	if err == nil {
		return existing, nil
	}
	// Propagate unexpected lookup failures instead of masking broker errors.
	if !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, err
	}
	deliverPolicy := jetstream.DeliverNewPolicy
	// Honor explicit ?deliver=all only when provisioning a brand-new durable consumer.
	if opts.DeliverAll {
		deliverPolicy = jetstream.DeliverAllPolicy
	}
	cfg := jetstream.ConsumerConfig{
		Durable:           opts.DurableName,
		FilterSubjects:    opts.Subjects,
		DeliverPolicy:     deliverPolicy,
		AckPolicy:         jetstream.AckExplicitPolicy,
		AckWait:           ackWait,
		MaxAckPending:     defaultEventDurableMaxPending,
		MaxDeliver:        defaultEventDurableMaxDeliver,
		InactiveThreshold: defaultEventDurableInactive,
	}
	created, createErr := stream.CreateConsumer(ctx, cfg)
	// Handle benign concurrent creation races across competing worker replicas by loading the winner.
	if createErr != nil {
		if reloaded, reloadErr := stream.Consumer(ctx, opts.DurableName); reloadErr == nil {
			return reloaded, nil
		}
		return nil, createErr
	}
	return created, nil
}

// createEphemeralWebhookConsumer provisions a short-lived ordered JetStream pull consumer for cursor replay.
func createEphemeralWebhookConsumer(
	ctx context.Context,
	stream jetstream.Stream,
	opts EventStreamConsumerOptions,
) (jetstream.Consumer, error) {
	cfg := jetstream.ConsumerConfig{
		FilterSubjects:    opts.Subjects,
		AckPolicy:         jetstream.AckNonePolicy,
		InactiveThreshold: ephemeralEventInactive,
	}
	// Select start position strictly from Last-Event-ID, explicit ?deliver=all, or live tail.
	switch {
	case opts.HasStartSeq:
		cfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
		cfg.OptStartSeq = opts.StartSeq
	case opts.DeliverAll:
		cfg.DeliverPolicy = jetstream.DeliverAllPolicy
	default:
		cfg.DeliverPolicy = jetstream.DeliverNewPolicy
	}
	return stream.CreateConsumer(ctx, cfg)
}

// Next pulls the next ordered JetStream message, honoring ctx cancellation immediately.
func (c *jetStreamEventConsumer) Next(ctx context.Context) (EventStreamMessage, error) {
	jsMsg, err := c.iter.Next(jetstream.NextContext(ctx))
	// Propagate cancellation, iterator close, or transport errors directly to the SSE loop.
	if err != nil {
		return EventStreamMessage{}, err
	}
	meta, err := jsMsg.Metadata()
	// JetStream metadata supplies the canonical stream sequence and receipt timestamp.
	if err != nil {
		// Release durable delivery immediately if metadata decoding fails unexpectedly.
		if c.durableAck {
			_ = jsMsg.Nak()
		}
		return EventStreamMessage{}, err
	}
	dedupID := ""
	// Preserve provider/JetStream Nats-Msg-Id deduplication headers when present.
	if hdr := jsMsg.Headers(); hdr != nil {
		dedupID = strings.TrimSpace(hdr.Get(nats.MsgIdHdr))
	}
	seq := meta.Sequence.Stream
	receivedAt := meta.Timestamp.UTC()
	// Fall back to current UTC time if broker metadata omitted a timestamp.
	if receivedAt.IsZero() {
		receivedAt = time.Now().UTC()
	}
	// Copy payload bytes defensively so NATS buffer reuse cannot race SSE serialization.
	payload := append([]byte(nil), jsMsg.Data()...)
	evMsg := EventStreamMessage{
		ID:         strconv.FormatUint(seq, 10),
		MessageID:  dedupID,
		Sequence:   seq,
		Subject:    jsMsg.Subject(),
		Data:       payload,
		ReceivedAt: receivedAt,
	}
	// Attach JetStream ack metadata and local Nak cleanup exclusively for durable explicit-ack deliveries.
	if c.durableAck {
		evMsg.AckSubject = jsMsg.Reply()
		evMsg.Nak = func() {
			_ = jsMsg.Nak()
		}
	}
	return evMsg, nil
}

// Close stops JetStream iteration, nacks any unread buffered durable messages, and removes ephemeral consumers.
func (c *jetStreamEventConsumer) Close() error {
	c.closeOnce.Do(func() {
		// Drain and Nak any locally prefetched durable messages so sibling workers receive them immediately.
		if c.durableAck {
			c.iter.Drain()
			for {
				drainCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				leftover, err := c.iter.Next(jetstream.NextContext(drainCtx))
				cancel()
				// Stop draining once buffered durable messages are exhausted.
				if err != nil {
					break
				}
				_ = leftover.Nak()
			}
		} else {
			c.iter.Stop()
		}
		// Delete ephemeral cursor consumers best-effort while preserving named durable consumers across disconnects.
		if c.isEphemeral && c.stream != nil && c.consumerName != "" {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = c.stream.DeleteConsumer(cleanupCtx, c.consumerName)
			cancel()
		}
	})
	return nil
}

// AckDelivery sends a JetStream DoubleAck (+ACK with confirmation) to ackSubject across any Engine replica.
func (b *natsEventStreamBroker) AckDelivery(ctx context.Context, ackSubject string) error {
	// Fail closed when NATS or JetStream is unavailable.
	if b == nil || b.nc == nil || b.nc.Conn == nil || b.nc.JS == nil {
		return ErrEventStreamDurabilityUnavailable
	}
	ackCtx, cancel := ensureAckContextDeadline(ctx)
	defer cancel()
	_, err := b.nc.Conn.RequestWithContext(ackCtx, ackSubject, []byte("+ACK"))
	return err
}

// NakDelivery publishes a JetStream -NAK (with optional nanosecond delay) to ackSubject across any Engine replica.
func (b *natsEventStreamBroker) NakDelivery(ctx context.Context, ackSubject string, delay time.Duration) error {
	// Fail closed when NATS or JetStream is unavailable.
	if b == nil || b.nc == nil || b.nc.Conn == nil || b.nc.JS == nil {
		return ErrEventStreamDurabilityUnavailable
	}
	payload := []byte("-NAK")
	// Encode delayed redelivery using JetStream's canonical JSON delay suffix when requested.
	if delay > 0 {
		payload = []byte(fmt.Sprintf("-NAK {\"delay\": %d}", delay.Nanoseconds()))
	}
	if err := b.nc.Conn.Publish(ackSubject, payload); err != nil {
		return err
	}
	ackCtx, cancel := ensureAckContextDeadline(ctx)
	defer cancel()
	return b.nc.Conn.FlushWithContext(ackCtx)
}

// ensureAckContextDeadline bounds JetStream ack/nack RPCs when the caller context has no deadline.
func ensureAckContextDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	// Preserve caller deadlines when already tighter or explicitly configured.
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, eventStreamAckOpTimeout)
}

// storeEventStreamServiceResolver adapts store.Store to EventStreamServiceResolver.
type storeEventStreamServiceResolver struct {
	store store.Store
}

// NewStoreEventStreamServiceResolver constructs a workspace service resolver backed by store.Store.
func NewStoreEventStreamServiceResolver(s store.Store) EventStreamServiceResolver {
	// Fail closed when no backing store is supplied.
	if s == nil {
		return nil
	}
	return &storeEventStreamServiceResolver{store: s}
}

// ResolveServiceIdentity resolves a service slug or UUID against the workspace service catalog.
func (r *storeEventStreamServiceResolver) ResolveServiceIdentity(ctx context.Context, serviceRef string) (uuid.UUID, string, error) {
	// Prefer the canonical ExecutionTokenRepository lookup whenever supported by the store.
	if execStore, ok := r.store.(store.ExecutionTokenStore); ok {
		if repo := execStore.ExecutionTokens(); repo != nil {
			return repo.ResolveServiceIdentity(ctx, serviceRef)
		}
	}
	trimmed := strings.TrimSpace(serviceRef)
	// Reject empty service references immediately.
	if trimmed == "" {
		return uuid.Nil, "", ErrEventStreamScopeUnresolvable
	}
	// Accept direct non-nil UUIDs when only the base Store interface is available.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		if parsed == uuid.Nil {
			return uuid.Nil, "", ErrEventStreamScopeUnresolvable
		}
		return parsed, "", nil
	}
	lowered := strings.ToLower(trimmed)
	resolved, err := r.store.ResolveWorkspaceServiceIDsByKeys(ctx, []string{lowered})
	// Propagate store lookup failures rather than collapsing them to unknown service.
	if err != nil {
		return uuid.Nil, "", err
	}
	serviceID, ok := resolved[lowered]
	// Reject unknown service slugs rather than falling back across services.
	if !ok || serviceID == uuid.Nil {
		return uuid.Nil, "", ErrEventStreamScopeUnresolvable
	}
	return serviceID, lowered, nil
}

type activeEventStream struct {
	streamID      uuid.UUID
	tokenID       uuid.UUID
	parentTokenID *uuid.UUID
	grantID       *uuid.UUID
	cancel        context.CancelFunc
}

// EventStreamHub tracks every live SSE stream by (streamID, tokenID, parentTokenID, grantID)
// so revoking a token, its parent, or its backing Execution Grant immediately terminates active connections.
type EventStreamHub struct {
	mu       sync.Mutex
	byStream map[uuid.UUID]*activeEventStream
	byToken  map[uuid.UUID]map[uuid.UUID]struct{}
	byParent map[uuid.UUID]map[uuid.UUID]struct{}
	byGrant  map[uuid.UUID]map[uuid.UUID]struct{}
}

// NewEventStreamHub initializes an active SSE stream tracker.
func NewEventStreamHub() *EventStreamHub {
	return &EventStreamHub{
		byStream: make(map[uuid.UUID]*activeEventStream),
		byToken:  make(map[uuid.UUID]map[uuid.UUID]struct{}),
		byParent: make(map[uuid.UUID]map[uuid.UUID]struct{}),
		byGrant:  make(map[uuid.UUID]map[uuid.UUID]struct{}),
	}
}

// Register tracks one active SSE stream without a backing Execution Grant and returns its streamID, cancelable context, and cleanup hook.
func (h *EventStreamHub) Register(parentCtx context.Context, tokenID uuid.UUID, parentTokenID *uuid.UUID) (uuid.UUID, context.Context, func()) {
	return h.RegisterWithGrant(parentCtx, tokenID, parentTokenID, nil)
}

// RegisterWithGrant tracks one active SSE stream by token, optional parent, and optional Execution Grant for instant revocation teardown.
func (h *EventStreamHub) RegisterWithGrant(parentCtx context.Context, tokenID uuid.UUID, parentTokenID, grantID *uuid.UUID) (uuid.UUID, context.Context, func()) {
	streamCtx, cancel := context.WithCancel(parentCtx)
	streamID := uuid.New()
	var copiedParent *uuid.UUID
	// Copy optional parent UUID defensively so callers cannot mutate index keys after registration.
	if parentTokenID != nil && *parentTokenID != uuid.Nil {
		p := *parentTokenID
		copiedParent = &p
	}
	var copiedGrant *uuid.UUID
	// Copy optional Execution Grant UUID defensively so Grant revocation tears down matching streams immediately.
	if grantID != nil && *grantID != uuid.Nil {
		g := *grantID
		copiedGrant = &g
	}

	entry := &activeEventStream{
		streamID:      streamID,
		tokenID:       tokenID,
		parentTokenID: copiedParent,
		grantID:       copiedGrant,
		cancel:        cancel,
	}

	h.mu.Lock()
	h.byStream[streamID] = entry
	addStreamIndexLocked(h.byToken, tokenID, streamID)
	// Index depth-1 substitute streams under their parent token so parent revocation terminates them immediately.
	if copiedParent != nil {
		addStreamIndexLocked(h.byParent, *copiedParent, streamID)
	}
	// Index Grant-backed streams under byGrant so Grant revocation or revision bump terminates them immediately.
	if copiedGrant != nil {
		addStreamIndexLocked(h.byGrant, *copiedGrant, streamID)
	}
	h.mu.Unlock()

	var once sync.Once
	unregister := func() {
		once.Do(func() {
			h.mu.Lock()
			// Detach only if InvalidateToken or InvalidateGrant has not already removed this stream entry.
			if existing, ok := h.byStream[streamID]; ok {
				h.detachLocked(existing)
			}
			h.mu.Unlock()
			cancel()
		})
	}
	return streamID, streamCtx, unregister
}

// InvalidateToken immediately closes every active SSE stream bound to tokenID directly OR whose
// parent_token_id equals tokenID, returning the number of terminated streams.
func (h *EventStreamHub) InvalidateToken(tokenID uuid.UUID) int {
	// Ignore nil hub or nil UUID invalidations safely.
	if h == nil || tokenID == uuid.Nil {
		return 0
	}

	h.mu.Lock()
	toClose := make(map[uuid.UUID]*activeEventStream)
	// Collect streams authenticated directly with tokenID.
	for streamID := range h.byToken[tokenID] {
		if entry, ok := h.byStream[streamID]; ok {
			toClose[streamID] = entry
		}
	}
	// Collect substitute-token streams whose parent_token_id equals tokenID.
	for streamID := range h.byParent[tokenID] {
		if entry, ok := h.byStream[streamID]; ok {
			toClose[streamID] = entry
		}
	}
	cancels := make([]context.CancelFunc, 0, len(toClose))
	for _, entry := range toClose {
		h.detachLocked(entry)
		cancels = append(cancels, entry.cancel)
	}
	h.mu.Unlock()

	// Invoke stream cancellation callbacks outside the lock so callbacks can never deadlock on unregister.
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

// InvalidateGrant immediately closes every active SSE stream backed by grantID, returning the count closed.
func (h *EventStreamHub) InvalidateGrant(grantID uuid.UUID, _ int64) int {
	// Ignore nil hub or nil Grant UUID invalidations safely.
	if h == nil || grantID == uuid.Nil {
		return 0
	}

	h.mu.Lock()
	toClose := make([]*activeEventStream, 0, len(h.byGrant[grantID]))
	// Collect every live SSE stream indexed under this Execution Grant.
	for streamID := range h.byGrant[grantID] {
		if entry, ok := h.byStream[streamID]; ok {
			toClose = append(toClose, entry)
		}
	}
	cancels := make([]context.CancelFunc, 0, len(toClose))
	for _, entry := range toClose {
		h.detachLocked(entry)
		cancels = append(cancels, entry.cancel)
	}
	h.mu.Unlock()

	// Invoke cancellation callbacks outside the lock so unregister hooks cannot deadlock.
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

// ActiveStreamCount returns the number of currently tracked live SSE streams.
func (h *EventStreamHub) ActiveStreamCount() int {
	// Treat nil hubs as holding zero active streams.
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.byStream)
}

// detachLocked removes one activeEventStream from all four tracking maps under h.mu.
func (h *EventStreamHub) detachLocked(entry *activeEventStream) {
	delete(h.byStream, entry.streamID)
	removeStreamIndexLocked(h.byToken, entry.tokenID, entry.streamID)
	// Remove parent secondary index entry when the stream belonged to a depth-1 substitute token.
	if entry.parentTokenID != nil {
		removeStreamIndexLocked(h.byParent, *entry.parentTokenID, entry.streamID)
	}
	// Remove Grant secondary index entry when the stream belonged to an Execution Grant.
	if entry.grantID != nil {
		removeStreamIndexLocked(h.byGrant, *entry.grantID, entry.streamID)
	}
}

// addStreamIndexLocked inserts streamID into a secondary token/parent index map.
func addStreamIndexLocked(index map[uuid.UUID]map[uuid.UUID]struct{}, key, streamID uuid.UUID) {
	set := index[key]
	// Allocate the bucket lazily on first stream for this key.
	if set == nil {
		set = make(map[uuid.UUID]struct{})
		index[key] = set
	}
	set[streamID] = struct{}{}
}

// removeStreamIndexLocked removes streamID from a secondary index and prunes empty sets to prevent memory leaks.
func removeStreamIndexLocked(index map[uuid.UUID]map[uuid.UUID]struct{}, key, streamID uuid.UUID) {
	set, ok := index[key]
	// Ignore already-pruned keys cleanly.
	if !ok {
		return
	}
	delete(set, streamID)
	// Reclaim the outer map entry once the last stream for this key exits.
	if len(set) == 0 {
		delete(index, key)
	}
}

// EventStreamConfig holds the dependencies for GET /v1/events/stream, POST /v1/events/ack, and POST /v1/events/nack.
type EventStreamConfig struct {
	AccountID         uuid.UUID
	Validator         auth.ExecutionTokenValidator
	ServiceResolver   EventStreamServiceResolver
	Broker            EventStreamBroker
	Hub               *EventStreamHub
	AckSigningKey     []byte
	KeepaliveInterval time.Duration
	Now               func() time.Time
}

// DeriveEventAckSigningKey derives a domain-separated 32-byte HMAC key for stateless multi-replica ack_token signing.
func DeriveEventAckSigningKey(masterKey []byte) []byte {
	// Return nil when no master key is supplied so NewEventStreamHandler falls back to a random ephemeral key.
	if len(masterKey) == 0 {
		return nil
	}
	mac := hmac.New(sha256.New, masterKey)
	_, _ = mac.Write([]byte("fused-event-ack-token-v1"))
	return mac.Sum(nil)
}

// EventStreamHandler serves token-authenticated JetStream SSE streams and explicit ack/nack endpoints
// scoped strictly to the presenting Execution Token's webhook grants, webhook bucket bindings, and expiry ceilings.
type EventStreamHandler struct {
	accountID         uuid.UUID
	validator         auth.ExecutionTokenValidator
	serviceResolver   EventStreamServiceResolver
	broker            EventStreamBroker
	hub               *EventStreamHub
	ackSigningKey     []byte
	keepaliveInterval time.Duration
	now               func() time.Time
}

// NewEventStreamHandler constructs an EventStreamHandler with safe defaults for hub, signing key, clock, and keepalive.
func NewEventStreamHandler(cfg EventStreamConfig) *EventStreamHandler {
	nowFn := cfg.Now
	// Default to wall-clock time when no deterministic test clock is provided.
	if nowFn == nil {
		nowFn = time.Now
	}
	hub := cfg.Hub
	// Always initialize a live tracking hub so InvalidateToken works out of the box.
	if hub == nil {
		hub = NewEventStreamHub()
	}
	keepalive := cfg.KeepaliveInterval
	// Enforce a sensible default keepalive interval when callers omit or pass a non-positive value.
	if keepalive <= 0 {
		keepalive = defaultEventStreamKeepalive
	}
	var signingKey []byte
	// Copy configured multi-replica signing key defensively, or mint a random 32-byte process key for local/test use.
	if len(cfg.AckSigningKey) > 0 {
		signingKey = append([]byte(nil), cfg.AckSigningKey...)
	} else {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err == nil {
			signingKey = buf
		}
	}
	return &EventStreamHandler{
		accountID:         cfg.AccountID,
		validator:         cfg.Validator,
		serviceResolver:   cfg.ServiceResolver,
		broker:            cfg.Broker,
		hub:               hub,
		ackSigningKey:     signingKey,
		keepaliveInterval: keepalive,
		now:               nowFn,
	}
}

// MountEventStreamRoutes registers GET /v1/events/stream, POST /v1/events/ack, and POST /v1/events/nack on the runtime router.
func MountEventStreamRoutes(r chi.Router, handler *EventStreamHandler) {
	// Refuse nil handlers gracefully by mounting 503 fail-closed fallbacks.
	if handler == nil {
		unavailable := func(w http.ResponseWriter, _ *http.Request) {
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "event_stream_unavailable", "Webhook event streaming is unavailable.")
		}
		r.Get("/v1/events/stream", unavailable)
		r.Post("/v1/events/ack", unavailable)
		r.Post("/v1/events/nack", unavailable)
		return
	}
	r.Get("/v1/events/stream", handler.ServeHTTP)
	r.Post("/v1/events/ack", handler.ServeAckHTTP)
	r.Post("/v1/events/nack", handler.ServeNackHTTP)
}

// InvalidateToken delegates directly to the handler's EventStreamHub so revoking a root or
// substitute token immediately closes matching active SSE streams.
func (h *EventStreamHandler) InvalidateToken(tokenID uuid.UUID) int {
	// Guard nil receivers cleanly.
	if h == nil || h.hub == nil {
		return 0
	}
	return h.hub.InvalidateToken(tokenID)
}

// InvalidateGrant delegates directly to the handler's EventStreamHub so revoking or tightening an
// Execution Grant immediately terminates every matching live SSE stream.
func (h *EventStreamHandler) InvalidateGrant(grantID uuid.UUID, minGrantRev int64) int {
	// Guard nil receivers cleanly.
	if h == nil || h.hub == nil {
		return 0
	}
	return h.hub.InvalidateGrant(grantID, minGrantRev)
}

// ActiveStreamCount reports the count of currently open SSE connections managed by this handler.
func (h *EventStreamHandler) ActiveStreamCount() int {
	// Guard nil receivers cleanly.
	if h == nil || h.hub == nil {
		return 0
	}
	return h.hub.ActiveStreamCount()
}

type resolvedEventScope struct {
	subject     string
	bucketID    uuid.UUID
	serviceID   uuid.UUID
	serviceSlug string
	webhookName string
	eventName   string
}

type eventScopeKey struct {
	bucketID    uuid.UUID
	serviceID   uuid.UUID
	webhookName string
}

// authorizedEventScope tracks the exact event names (or wildcard) authorized on one (bucket, service, webhook_name).
type authorizedEventScope struct {
	serviceSlug string
	allowAll    bool
	exactEvents map[string]struct{}
}

// ServeHTTP authenticates GET /v1/events/stream strictly via Authorization: Bearer <token>,
// verifies "webhooks" transport and non-empty event grants, subscribes to bucket-isolated NATS
// filter subjects, and terminates immediately on revocation, parent revocation, or expiry.
func (h *EventStreamHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.event_stream")
	defer span.End()

	// Authenticate strictly via Authorization: Bearer <token> through CachedExecutionTokenValidator.
	rawToken, ok := bearerTokenFromRequest(r)
	if !ok || h.validator == nil {
		recordEventStreamSpanError(span, "unauthorized")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "authentication_required", "A valid Execution Token bearer credential is required.")
		return
	}
	identity, err := h.validator.ValidateExecutionToken(ctx, rawToken)
	// Collapse missing, invalid, expired, and revoked tokens identically to 401.
	if err != nil {
		recordEventStreamSpanError(span, "unauthorized")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is invalid or inactive.")
		return
	}

	// Enforce mandatory "webhooks" transport grant before inspecting event allowlists.
	if !identity.AllowsTransport(auth.ExecutionTransportWebhooks) {
		recordEventStreamSpanError(span, "transport_forbidden")
		writeRuntimeTokenError(w, http.StatusForbidden, "webhook_transport_forbidden", "This Execution Token is not authorized for the webhooks transport.")
		return
	}
	// Reject tokens holding zero allowed events even when the webhooks transport is enabled.
	if len(identity.AllowedEvents) == 0 {
		recordEventStreamSpanError(span, "events_forbidden")
		writeRuntimeTokenError(w, http.StatusForbidden, "webhook_events_forbidden", "This Execution Token has no authorized webhook events.")
		return
	}

	// Fail closed immediately if effective min(ExpiresAt, ParentExpiresAt) has already passed.
	effectiveExpiry := minTokenExpiry(identity.ExpiresAt, identity.ParentExpiresAt)
	if effectiveExpiry != nil && !effectiveExpiry.After(h.now()) {
		recordEventStreamSpanError(span, "expired")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "execution_token_expired", "The presented Execution Token has expired.")
		return
	}

	// Verify runtime dependencies before resolving subjects or opening broker subscriptions.
	if h.accountID == uuid.Nil || h.serviceResolver == nil || h.broker == nil {
		recordEventStreamSpanError(span, "unavailable")
		writeRuntimeTokenError(w, http.StatusServiceUnavailable, "event_stream_unavailable", "Webhook event streaming is temporarily unavailable.")
		return
	}

	// Parse and validate durability/cursor options (Last-Event-ID, ?consumer=, ?ack_wait_ms=, ?deliver=) fail-closed.
	streamOpts, statusCode, errCode, errMsg := parseEventStreamRequestOptions(r)
	if statusCode != 0 {
		recordEventStreamSpanError(span, errCode)
		writeRuntimeTokenError(w, statusCode, errCode, errMsg)
		return
	}

	// Narrow requested ?events= filter strictly against identity.AllowedEvents without leaking grants.
	selectedEvents, statusCode, errCode, errMsg := selectRequestedStreamEvents(r, identity)
	if statusCode != 0 {
		recordEventStreamSpanError(span, errCode)
		writeRuntimeTokenError(w, statusCode, errCode, errMsg)
		return
	}

	scopes, err := h.resolveEventScopes(ctx, identity, selectedEvents)
	// Reject any event whose service or webhook bucket cannot be resolved unambiguously.
	if err != nil || len(scopes) == 0 {
		recordEventStreamSpanError(span, "scope_unresolvable")
		writeRuntimeTokenError(w, http.StatusForbidden, "webhook_scope_unresolvable", "One or more authorized webhook events do not resolve to a bound webhook bucket.")
		return
	}

	flusher, ok := w.(http.Flusher)
	// SSE requires a streaming ResponseWriter capable of flushing individual frames.
	if !ok {
		recordEventStreamSpanError(span, "streaming_unsupported")
		writeRuntimeTokenError(w, http.StatusInternalServerError, "streaming_unsupported", "Streaming responses are not supported by this HTTP connection.")
		return
	}

	// Register stream BEFORE revalidation so an InvalidateToken or InvalidateGrant racing authorization cannot escape teardown.
	_, streamCtx, unregister := h.hub.RegisterWithGrant(ctx, identity.TokenID, identity.ParentTokenID, identity.GrantID)
	defer unregister()

	// Revalidate once after hub registration to close any concurrent-revocation race window.
	if _, err := h.validator.ValidateExecutionToken(streamCtx, rawToken); err != nil {
		recordEventStreamSpanError(span, "unauthorized")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is no longer active.")
		return
	}
	// Reject immediately if InvalidateToken canceled streamCtx right after a cached revalidation hit.
	if streamCtx.Err() != nil {
		recordEventStreamSpanError(span, "unauthorized")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is no longer active.")
		return
	}

	durableBroker, supportsJetStream := h.broker.(DurableEventStreamBroker)
	ownerScope := eventStreamOwnerScope(identity)
	scopeIndex := buildAuthorizedScopeIndex(scopes)

	// Prefer JetStream pull consumers whenever the broker supports JetStream durability.
	if supportsJetStream {
		subjects := make([]string, len(scopes))
		for i, s := range scopes {
			subjects[i] = s.subject
		}
		consumerOpts := EventStreamConsumerOptions{
			Subjects:    subjects,
			HasStartSeq: streamOpts.hasStartSeq,
			StartSeq:    streamOpts.startSeq,
			AckWait:     streamOpts.ackWait,
			DeliverAll:  streamOpts.deliverAll,
		}
		// Derive a tenant-, grant/token-, and subject-isolated durable consumer name when ?consumer= is set.
		if streamOpts.consumer != "" {
			// Require a valid signing key before issuing durable ack_token deliveries.
			if len(h.ackSigningKey) == 0 {
				recordEventStreamSpanError(span, "unavailable")
				writeRuntimeTokenError(w, http.StatusServiceUnavailable, "event_stream_durability_unavailable", "Durable webhook consumers are unavailable.")
				return
			}
			consumerOpts.DurableName = deriveDurableEventConsumerName(h.accountID, ownerScope, streamOpts.consumer, subjects)
		}
		consumer, openErr := durableBroker.OpenConsumer(streamCtx, consumerOpts)
		// Surface JetStream consumer errors cleanly, falling back to Core NATS only for non-durable tests without JetStream.
		if openErr == nil {
			defer func() { _ = consumer.Close() }()

			expiryTimer, expiryCh, expired := startEventStreamExpiryTimer(effectiveExpiry, h.now)
			if expiryTimer != nil {
				defer expiryTimer.Stop()
			}
			// Fail closed with 401 if token or parent expiry crossed while the JetStream consumer opened.
			if expired {
				recordEventStreamSpanError(span, "expired")
				writeRuntimeTokenError(w, http.StatusUnauthorized, "execution_token_expired", "The presented Execution Token has expired.")
				return
			}
			// Final pre-header revocation fence so an InvalidateToken racing OpenConsumer never produces HTTP 200.
			if streamCtx.Err() != nil {
				recordEventStreamSpanError(span, "unauthorized")
				writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is no longer active.")
				return
			}

			span.SetAttributes(
				attribute.String("outcome", "connected"),
				attribute.Int("event_stream.subscription_count", len(subjects)),
				attribute.Bool("event_stream.jetstream", true),
				attribute.Bool("event_stream.durable_consumer", consumerOpts.DurableName != ""),
				attribute.Bool("token.is_substitute", identity.ParentTokenID != nil),
			)
			h.serveJetStreamSSELoop(streamCtx, w, flusher, consumer, scopeIndex, ownerScope, consumerOpts.DurableName, expiryCh, effectiveExpiry)
			return
		}
		// Explicit durable consumers or Last-Event-ID replay require JetStream and must never fall back silently.
		if streamOpts.consumer != "" || streamOpts.hasStartSeq || streamOpts.deliverAll || !errors.Is(openErr, ErrEventStreamDurabilityUnavailable) {
			recordEventStreamSpanError(span, "broker_unavailable")
			slog.ErrorContext(ctx, "failed to open JetStream event stream consumer", slog.String("error_code", "event_stream_subscribe_failed"))
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "event_stream_broker_unavailable", "The Engine could not attach the durable webhook event stream.")
			return
		}
	} else if streamOpts.consumer != "" {
		// Refuse explicit durable consumer requests when the configured broker lacks JetStream support.
		recordEventStreamSpanError(span, "durability_unavailable")
		writeRuntimeTokenError(w, http.StatusServiceUnavailable, "event_stream_durability_unavailable", "Durable webhook consumers require JetStream.")
		return
	}

	msgCh := make(chan EventStreamMessage, eventStreamBufferSize)
	subs, _, err := h.subscribeScopes(streamCtx, scopes, msgCh)
	// Unsubscribe any partially established subscriptions and return 503 if broker subscription fails.
	if err != nil {
		recordEventStreamSpanError(span, "broker_unavailable")
		slog.ErrorContext(ctx, "failed to subscribe event stream to NATS", slog.String("error_code", "event_stream_subscribe_failed"))
		writeRuntimeTokenError(w, http.StatusServiceUnavailable, "event_stream_broker_unavailable", "The Engine could not attach the webhook event stream.")
		return
	}
	defer unsubscribeAll(subs)

	expiryTimer, expiryCh, expired := startEventStreamExpiryTimer(effectiveExpiry, h.now)
	if expiryTimer != nil {
		defer expiryTimer.Stop()
	}
	// Fail closed with 401 if token or parent expiry crossed while subscriptions were being set up.
	if expired {
		recordEventStreamSpanError(span, "expired")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "execution_token_expired", "The presented Execution Token has expired.")
		return
	}
	// Final pre-header revocation fence so an InvalidateToken racing Subscribe never produces HTTP 200.
	if streamCtx.Err() != nil {
		recordEventStreamSpanError(span, "unauthorized")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is no longer active.")
		return
	}

	span.SetAttributes(
		attribute.String("outcome", "connected"),
		attribute.Int("event_stream.subscription_count", len(subs)),
		attribute.Bool("event_stream.jetstream", false),
		attribute.Bool("token.is_substitute", identity.ParentTokenID != nil),
	)

	h.serveSSELoop(streamCtx, w, flusher, msgCh, scopeIndex, "", "", expiryCh, effectiveExpiry)
}

// eventStreamRequestOptions holds validated cursor and durable-consumer parameters parsed from GET /v1/events/stream.
type eventStreamRequestOptions struct {
	hasStartSeq bool
	startSeq    uint64
	consumer    string
	ackWait     time.Duration
	deliverAll  bool
}

// parseEventStreamRequestOptions validates Last-Event-ID, ?consumer=, ?ack_wait_ms=, and ?deliver= fail-closed.
func parseEventStreamRequestOptions(r *http.Request) (eventStreamRequestOptions, int, string, string) {
	var opts eventStreamRequestOptions
	rawLastID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	// Parse optional SSE Last-Event-ID header strictly as an unsigned JetStream stream sequence.
	if rawLastID != "" {
		seq, err := strconv.ParseUint(rawLastID, 10, 64)
		// Reject non-numeric or overflowing sequence cursors fail-closed.
		if err != nil || seq == math.MaxUint64 {
			return eventStreamRequestOptions{}, http.StatusBadRequest, "invalid_last_event_id", "Last-Event-ID must be a valid non-negative integer stream sequence."
		}
		opts.hasStartSeq = true
		opts.startSeq = seq + 1
	}

	query := r.URL.Query()
	rawConsumer := strings.TrimSpace(query.Get("consumer"))
	// Validate optional durable consumer name strictly against safe ASCII identifier characters.
	if query.Has("consumer") {
		if !isValidEventConsumerName(rawConsumer) {
			return eventStreamRequestOptions{}, http.StatusBadRequest, "invalid_event_consumer", "Query parameter consumer must be 1-64 characters matching [A-Za-z0-9_-]."
		}
		opts.consumer = rawConsumer
	}
	// Reject ambiguous combination of a durable server-tracked consumer and client-supplied Last-Event-ID cursor.
	if opts.consumer != "" && opts.hasStartSeq {
		return eventStreamRequestOptions{}, http.StatusBadRequest, "invalid_event_stream_options", "Cannot combine durable consumer with Last-Event-ID."
	}

	// Validate optional ack_wait_ms (valid only with a durable consumer, bounded to [5s, 5m]).
	if query.Has("ack_wait_ms") {
		if opts.consumer == "" {
			return eventStreamRequestOptions{}, http.StatusBadRequest, "invalid_ack_wait", "Query parameter ack_wait_ms requires a durable consumer."
		}
		ms, err := strconv.ParseInt(strings.TrimSpace(query.Get("ack_wait_ms")), 10, 64)
		wait := time.Duration(ms) * time.Millisecond
		// Enforce bounded ack wait so workers cannot set zero-second thrash loops or multi-day locks.
		if err != nil || wait < minEventDurableAckWait || wait > maxEventDurableAckWait {
			return eventStreamRequestOptions{}, http.StatusBadRequest, "invalid_ack_wait", "Query parameter ack_wait_ms must be between 5000 and 300000."
		}
		opts.ackWait = wait
	}

	// Validate optional deliver policy ("new" or "all"), forbidding conflicts with explicit Last-Event-ID.
	if query.Has("deliver") {
		if opts.hasStartSeq {
			return eventStreamRequestOptions{}, http.StatusBadRequest, "invalid_deliver_policy", "Cannot combine deliver with Last-Event-ID."
		}
		switch strings.ToLower(strings.TrimSpace(query.Get("deliver"))) {
		case "new":
			opts.deliverAll = false
		case "all":
			opts.deliverAll = true
		default:
			return eventStreamRequestOptions{}, http.StatusBadRequest, "invalid_deliver_policy", "Query parameter deliver must be \"new\" or \"all\"."
		}
	}
	return opts, 0, "", ""
}

// isValidEventConsumerName checks that consumer is 1-64 ASCII characters in [A-Za-z0-9_-].
func isValidEventConsumerName(raw string) bool {
	// Reject empty or oversized consumer identifiers.
	if len(raw) == 0 || len(raw) > maxEventConsumerNameLen {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		// Reject punctuation, spaces, dots, wildcards, and control bytes that could interfere with NATS naming.
		if !valid {
			return false
		}
	}
	return true
}

// eventStreamOwnerScope returns the stable owner boundary for durable consumers and ack tokens:
// Grant-backed tokens share a Grant scope so OIDC JWT rotation preserves durable consumers cleanly.
func eventStreamOwnerScope(identity auth.ExecutionTokenIdentity) string {
	// Scope Grant-minted JWTs and static Grant tokens to their Execution Grant so short-lived JWT rotation is seamless.
	if identity.GrantID != nil && *identity.GrantID != uuid.Nil {
		return "grant:" + identity.GrantID.String()
	}
	return "token:" + identity.TokenID.String()
}

// deriveDurableEventConsumerName derives a deterministic NATS-safe durable consumer name strictly isolated
// to (accountID, ownerScope, consumerName, exact sorted filter subjects).
func deriveDurableEventConsumerName(accountID uuid.UUID, ownerScope, consumerName string, subjects []string) string {
	sortedSubjects := append([]string(nil), subjects...)
	sort.Strings(sortedSubjects)
	h := sha256.New()
	_, _ = h.Write([]byte("fused-durable-event-consumer-v1\x00"))
	_, _ = h.Write([]byte(accountID.String()))
	_, _ = h.Write([]byte{'\x00'})
	_, _ = h.Write([]byte(ownerScope))
	_, _ = h.Write([]byte{'\x00'})
	_, _ = h.Write([]byte(consumerName))
	for _, s := range sortedSubjects {
		_, _ = h.Write([]byte{'\x00'})
		_, _ = h.Write([]byte(s))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return eventStreamDurablePrefix + sum[:24]
}

// startEventStreamExpiryTimer computes remaining stream lifetime and starts a timer when bounded.
func startEventStreamExpiryTimer(effectiveExpiry *time.Time, now func() time.Time) (*time.Timer, <-chan time.Time, bool) {
	// Unbounded tokens run until client disconnect or explicit revocation.
	if effectiveExpiry == nil {
		return nil, nil, false
	}
	remaining := effectiveExpiry.Sub(now())
	// Signal immediate expiry if the deadline already crossed before stream headers were written.
	if remaining <= 0 {
		return nil, nil, true
	}
	timer := time.NewTimer(remaining)
	return timer, timer.C, false
}

// buildAuthorizedScopeIndex indexes authorized (bucket, service, webhook_name) event grants for defense-in-depth checks.
func buildAuthorizedScopeIndex(scopes []resolvedEventScope) map[eventScopeKey]*authorizedEventScope {
	scopeIndex := make(map[eventScopeKey]*authorizedEventScope, len(scopes))
	for _, scope := range scopes {
		key := eventScopeKey{
			bucketID:    scope.bucketID,
			serviceID:   scope.serviceID,
			webhookName: scope.webhookName,
		}
		entry := scopeIndex[key]
		// Initialize per-webhook authorized event tracker on first scope for this key.
		if entry == nil {
			entry = &authorizedEventScope{
				serviceSlug: scope.serviceSlug,
				exactEvents: make(map[string]struct{}),
			}
			scopeIndex[key] = entry
		}
		// Record either wildcard event grant or exact event name for delivery-time verification.
		if scope.eventName == "*" {
			entry.allowAll = true
		} else {
			entry.exactEvents[scope.eventName] = struct{}{}
		}
	}
	return scopeIndex
}

// signedEventAckPayload is the authenticated payload encoded inside durable SSE `ack_token` values.
type signedEventAckPayload struct {
	V           int    `json:"v"`
	AccountID   string `json:"a"`
	OwnerScope  string `json:"o"`
	Consumer    string `json:"c"`
	Reply       string `json:"r"`
	IssuedAtSec int64  `json:"i"`
}

// signEventAckToken creates an HMAC-SHA256-authenticated ack token bound to account, owner scope, consumer, and reply subject.
func (h *EventStreamHandler) signEventAckToken(ownerScope, consumerName, replySubject string) (string, error) {
	// Refuse signing when key, consumer, or JetStream reply subject is missing.
	if len(h.ackSigningKey) == 0 || consumerName == "" || replySubject == "" {
		return "", errors.New("cannot sign event ack token")
	}
	rawPayload, err := json.Marshal(signedEventAckPayload{
		V:           1,
		AccountID:   h.accountID.String(),
		OwnerScope:  ownerScope,
		Consumer:    consumerName,
		Reply:       replySubject,
		IssuedAtSec: h.now().UTC().Unix(),
	})
	// Propagate unexpected JSON encoding errors fail-closed.
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, h.ackSigningKey)
	_, _ = mac.Write(rawPayload)
	sig := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(rawPayload) + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// verifyEventAckToken validates HMAC integrity, account/owner ownership, and strict JetStream ack subject bounds.
func (h *EventStreamHandler) verifyEventAckToken(rawToken string, identity auth.ExecutionTokenIdentity) (signedEventAckPayload, int, string, string) {
	// Fail closed if the handler lacks an active ack signing key.
	if len(h.ackSigningKey) == 0 {
		return signedEventAckPayload{}, http.StatusServiceUnavailable, "event_stream_durability_unavailable", "Durable event acknowledgements are unavailable."
	}
	encodedPayload, encodedSig, ok := strings.Cut(strings.TrimSpace(rawToken), ".")
	// Require exact two-segment base64url token format.
	if !ok || encodedPayload == "" || encodedSig == "" || strings.Contains(encodedSig, ".") {
		return signedEventAckPayload{}, http.StatusBadRequest, "invalid_ack_token", "The supplied ack_token is invalid."
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	// Reject malformed base64url payload segments fail-closed.
	if err != nil {
		return signedEventAckPayload{}, http.StatusBadRequest, "invalid_ack_token", "The supplied ack_token is invalid."
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	// Reject malformed base64url signature segments fail-closed.
	if err != nil {
		return signedEventAckPayload{}, http.StatusBadRequest, "invalid_ack_token", "The supplied ack_token is invalid."
	}
	mac := hmac.New(sha256.New, h.ackSigningKey)
	_, _ = mac.Write(rawPayload)
	expectedSig := mac.Sum(nil)
	// Constant-time HMAC comparison prevents forged or tampered JetStream reply subjects.
	if !hmac.Equal(gotSig, expectedSig) {
		return signedEventAckPayload{}, http.StatusBadRequest, "invalid_ack_token", "The supplied ack_token is invalid."
	}
	var payload signedEventAckPayload
	// Decode verified payload strictly.
	if err := json.Unmarshal(rawPayload, &payload); err != nil || payload.V != 1 {
		return signedEventAckPayload{}, http.StatusBadRequest, "invalid_ack_token", "The supplied ack_token is invalid."
	}
	// Enforce tenant and Grant/token ownership isolation so callers cannot ack another scope's deliveries.
	if payload.AccountID != h.accountID.String() || payload.OwnerScope != eventStreamOwnerScope(identity) {
		return signedEventAckPayload{}, http.StatusForbidden, "event_ack_forbidden", "This Execution Token is not authorized to acknowledge this delivery."
	}
	// Defense-in-depth: validate reply subject stays strictly inside JetStream's $JS.ACK.WEBHOOKS.<consumer> namespace.
	expectedPrefix := "$JS.ACK." + eventStreamJetStreamName + "." + payload.Consumer + "."
	if !strings.HasPrefix(payload.Consumer, eventStreamDurablePrefix) ||
		!strings.HasPrefix(payload.Reply, expectedPrefix) ||
		strings.ContainsAny(payload.Reply, " \t\r\n*>") {
		return signedEventAckPayload{}, http.StatusBadRequest, "invalid_ack_token", "The supplied ack_token is invalid."
	}
	return payload, 0, "", ""
}

// ServeAckHTTP handles POST /v1/events/ack for explicit at-least-once JetStream delivery acknowledgement.
func (h *EventStreamHandler) ServeAckHTTP(w http.ResponseWriter, r *http.Request) {
	h.handleEventAckMutation(w, r, false)
}

// ServeNackHTTP handles POST /v1/events/nack for immediate or delayed JetStream delivery redelivery.
func (h *EventStreamHandler) ServeNackHTTP(w http.ResponseWriter, r *http.Request) {
	h.handleEventAckMutation(w, r, true)
}

// handleEventAckMutation authenticates the caller token, verifies the signed ack_token, and dispatches Ack or Nak to JetStream.
func (h *EventStreamHandler) handleEventAckMutation(w http.ResponseWriter, r *http.Request, isNack bool) {
	spanName := "engine.api.event_ack"
	// Label telemetry spans distinctly between ack and nack mutations.
	if isNack {
		spanName = "engine.api.event_nack"
	}
	ctx, span := otel.Tracer("engine").Start(r.Context(), spanName)
	defer span.End()

	rawToken, ok := bearerTokenFromRequest(r)
	// Require Bearer Execution Token authentication strictly.
	if !ok || h.validator == nil {
		recordEventStreamSpanError(span, "unauthorized")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "authentication_required", "A valid Execution Token bearer credential is required.")
		return
	}
	identity, err := h.validator.ValidateExecutionToken(ctx, rawToken)
	// Reject inactive, revoked, or expired tokens uniformly with 401.
	if err != nil {
		recordEventStreamSpanError(span, "unauthorized")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is invalid or inactive.")
		return
	}
	// Require the webhooks transport and at least one granted event before allowing ack/nack.
	if !identity.AllowsTransport(auth.ExecutionTransportWebhooks) || len(identity.AllowedEvents) == 0 {
		recordEventStreamSpanError(span, "forbidden")
		writeRuntimeTokenError(w, http.StatusForbidden, "webhook_transport_forbidden", "This Execution Token is not authorized for the webhooks transport.")
		return
	}
	effectiveExpiry := minTokenExpiry(identity.ExpiresAt, identity.ParentExpiresAt)
	// Reject already-expired tokens or parent chains before touching JetStream.
	if effectiveExpiry != nil && !effectiveExpiry.After(h.now()) {
		recordEventStreamSpanError(span, "expired")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "execution_token_expired", "The presented Execution Token has expired.")
		return
	}

	durableBroker, ok := h.broker.(DurableEventStreamBroker)
	// Fail closed with 503 if JetStream durability is unavailable on this Engine.
	if !ok || h.accountID == uuid.Nil {
		recordEventStreamSpanError(span, "unavailable")
		writeRuntimeTokenError(w, http.StatusServiceUnavailable, "event_stream_durability_unavailable", "Durable event acknowledgements are unavailable.")
		return
	}

	var req struct {
		AckToken string `json:"ack_token"`
		DelayMs  *int64 `json:"delay_ms,omitempty"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxEventAckBodyBytes+1))
	dec.DisallowUnknownFields()
	// Reject oversized, malformed, or unknown-field ack payloads fail-closed.
	if err := dec.Decode(&req); err != nil {
		recordEventStreamSpanError(span, "invalid_request")
		writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_request", "Request body must be a valid JSON object containing ack_token.")
		return
	}
	// Reject trailing garbage after the JSON object.
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		recordEventStreamSpanError(span, "invalid_request")
		writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_request", "Request body must contain a single JSON object.")
		return
	}
	// Reject delay_ms on /v1/events/ack since redelivery delay applies only to nack.
	if !isNack && req.DelayMs != nil {
		recordEventStreamSpanError(span, "invalid_request")
		writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_request", "delay_ms is only supported on POST /v1/events/nack.")
		return
	}
	var delay time.Duration
	// Bound optional redelivery delay on /v1/events/nack to [0, 5m].
	if isNack && req.DelayMs != nil {
		if *req.DelayMs < 0 || *req.DelayMs > maxEventNackDelayMs {
			recordEventStreamSpanError(span, "invalid_delay")
			writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_delay", "delay_ms must be between 0 and 300000.")
			return
		}
		delay = time.Duration(*req.DelayMs) * time.Millisecond
	}

	payload, statusCode, errCode, errMsg := h.verifyEventAckToken(req.AckToken, identity)
	// Reject invalid, tampered, or cross-scope ack_tokens before publishing to NATS.
	if statusCode != 0 {
		recordEventStreamSpanError(span, errCode)
		writeRuntimeTokenError(w, statusCode, errCode, errMsg)
		return
	}

	// Dispatch confirmed JetStream ack or nack across the shared NATS cluster.
	if isNack {
		err = durableBroker.NakDelivery(ctx, payload.Reply, delay)
	} else {
		err = durableBroker.AckDelivery(ctx, payload.Reply)
	}
	// Surface broker ack/nack failures cleanly as 503 retryable errors.
	if err != nil {
		recordEventStreamSpanError(span, "broker_error")
		writeRuntimeTokenError(w, http.StatusServiceUnavailable, "event_ack_failed", "The Engine could not record the event acknowledgement.")
		return
	}

	status := "acked"
	// Report distinct confirmation status for nack vs ack responses.
	if isNack {
		status = "nacked"
	}
	span.SetAttributes(attribute.String("outcome", status))
	writeRESTExecutionJSON(w, http.StatusOK, map[string]string{"status": status})
}

// selectRequestedStreamEvents parses optional ?events= query parameters and verifies every entry
// is authorized by identity.AllowsEvent without disclosing the token's allowlist on failure.
func selectRequestedStreamEvents(r *http.Request, identity auth.ExecutionTokenIdentity) ([]string, int, string, string) {
	rawValues, hasQuery := r.URL.Query()["events"]
	// Omitted ?events= subscribes to the token's full authorized event list.
	if !hasQuery {
		return identity.AllowedEvents, 0, "", ""
	}
	requested := make([]string, 0, len(rawValues))
	for _, group := range rawValues {
		for _, part := range strings.Split(group, ",") {
			trimmed := strings.TrimSpace(part)
			// Skip empty comma fragments so trailing commas do not inject blank filters.
			if trimmed == "" {
				continue
			}
			requested = append(requested, trimmed)
			// Bail out immediately once filter count exceeds the cap to bound parsing work.
			if len(requested) > maxEventStreamFilterCount {
				return nil, http.StatusBadRequest, "invalid_event_filter", "The requested events query parameter is invalid."
			}
		}
	}
	// Reject explicit ?events= queries that contain zero valid entries.
	if len(requested) == 0 {
		return nil, http.StatusBadRequest, "invalid_event_filter", "The requested events query parameter is invalid."
	}
	for _, ev := range requested {
		// Fail closed with uniform 403 whenever any requested event is outside the token's grant.
		if !identity.AllowsEvent(ev) {
			return nil, http.StatusForbidden, "webhook_event_forbidden", "One or more requested webhook events are not authorized by this Execution Token."
		}
	}
	return requested, 0, "", ""
}

// resolveEventScopes translates normalized "<service>:<event>" or "<service>/<hook>:<event>" entries
// into deduplicated, bucket-isolated NATS filter subjects using ONLY WebhookBuckets and DefaultBucketID.
func (h *EventStreamHandler) resolveEventScopes(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	events []string,
) ([]resolvedEventScope, error) {
	// Cap total filter expansion to protect broker subscription counts per SSE client.
	if len(events) > maxEventStreamFilterCount {
		return nil, ErrEventStreamScopeUnresolvable
	}
	bySubject := make(map[string]resolvedEventScope, len(events))
	wildcardKeys := make(map[eventScopeKey]struct{})
	for _, rawEvent := range events {
		serviceRef, webhookName, eventName, err := parseTokenEventSelector(rawEvent)
		// Reject malformed event selectors fail-closed.
		if err != nil {
			return nil, err
		}
		serviceID, serviceSlug, err := h.serviceResolver.ResolveServiceIdentity(ctx, serviceRef)
		// Unresolvable services fail closed instead of broadening or skipping silently.
		if err != nil || serviceID == uuid.Nil {
			return nil, ErrEventStreamScopeUnresolvable
		}
		// Resolve bucket strictly from WebhookBuckets -> DefaultBucketID (never ServiceBuckets).
		bucketID, err := resolveExactWebhookBucket(identity.DefaultBucketID, identity.WebhookBuckets, serviceID, serviceSlug)
		if err != nil {
			return nil, err
		}
		filterSubject, err := messaging.BuildBucketWebhookFilterSubject(h.accountID, bucketID, serviceID, webhookName, eventName)
		// Reject any NATS segment validation failure fail-closed.
		if err != nil {
			return nil, err
		}
		// Track wildcard subscriptions per (bucket, service, webhook_name) so narrower exact filters are deduplicated.
		if eventName == "*" {
			wildcardKeys[eventScopeKey{bucketID: bucketID, serviceID: serviceID, webhookName: webhookName}] = struct{}{}
		}
		bySubject[filterSubject] = resolvedEventScope{
			subject:     filterSubject,
			bucketID:    bucketID,
			serviceID:   serviceID,
			serviceSlug: serviceSlug,
			webhookName: webhookName,
			eventName:   eventName,
		}
	}
	subjects := make([]string, 0, len(bySubject))
	for subject, scope := range bySubject {
		// Drop exact event subscriptions already covered by a "*" wildcard on the same webhook to prevent duplicate frames.
		if scope.eventName != "*" {
			key := eventScopeKey{bucketID: scope.bucketID, serviceID: scope.serviceID, webhookName: scope.webhookName}
			if _, covered := wildcardKeys[key]; covered {
				continue
			}
		}
		subjects = append(subjects, subject)
	}
	sort.Strings(subjects)
	scopes := make([]resolvedEventScope, 0, len(subjects))
	for _, subject := range subjects {
		scopes = append(scopes, bySubject[subject])
	}
	return scopes, nil
}

// parseTokenEventSelector splits "<service>:<event>", "<service>/<webhook_name>:<event>",
// "@<provider>/<slug>:<event>", or "@<provider>/<slug>/<webhook_name>:<event>" into
// validated (serviceRef, webhookName, eventName) components, defaulting omitted webhook names to "default".
func parseTokenEventSelector(raw string) (serviceRef, webhookName, eventName string, err error) {
	source, ev, hasColon := strings.Cut(strings.TrimSpace(raw), ":")
	// Require explicit "<source>:<event>" structure.
	if !hasColon || source == "" || ev == "" {
		return "", "", "", ErrEventStreamScopeUnresolvable
	}
	svc, hook, hasSlash, ok := auth.SplitEventSource(source)
	// Reject malformed service targets or nested slashes in the event source.
	if !ok {
		return "", "", "", ErrEventStreamScopeUnresolvable
	}
	// Default unqualified "<service>:<event>" selectors strictly to the canonical "default" webhook slot.
	if !hasSlash {
		hook = messaging.DefaultBucketWebhookName
	}
	// Validate webhook_name against NATS segment smuggling before resolving service identity.
	if err := messaging.ValidateBucketWebhookName(hook); err != nil {
		return "", "", "", ErrEventStreamScopeUnresolvable
	}
	return svc, hook, ev, nil
}

// bareEventServiceSlugSuffix extracts the bare "<slug>" suffix from a provider-qualified
// "@provider/<slug>" workspace service slug so webhook_buckets keyed by bare catalog slugs match cleanly.
func bareEventServiceSlugSuffix(normalizedSlug string) string {
	// Only provider-qualified "@provider/<slug>" slugs expose a bare suffix alias.
	if !strings.HasPrefix(normalizedSlug, "@") {
		return ""
	}
	// Require a non-empty single-slash suffix to avoid aliasing malformed nested paths.
	if _, bare, hasSlash := strings.Cut(normalizedSlug, "/"); hasSlash && bare != "" && !strings.Contains(bare, "/") {
		return bare
	}
	return ""
}

// resolveExactWebhookBucket resolves the SINGLE exact inbound webhook bucket for (serviceID, serviceSlug)
// strictly from webhookBuckets and defaultBucketID, matching UUID, canonical slug, and bare "@provider/<slug>"
// suffix keys while failing closed deterministically on conflicting or nil overrides.
func resolveExactWebhookBucket(
	defaultBucketID *uuid.UUID,
	webhookBuckets map[string]uuid.UUID,
	serviceID uuid.UUID,
	serviceSlug string,
) (uuid.UUID, error) {
	// Require a valid non-nil service identity.
	if serviceID == uuid.Nil {
		return uuid.Nil, ErrEventStreamScopeUnresolvable
	}
	idKey := strings.ToLower(serviceID.String())
	slugKey := strings.ToLower(strings.TrimSpace(serviceSlug))
	bareSlug := bareEventServiceSlugSuffix(slugKey)

	var matchedBucket uuid.UUID
	hasMatch := false
	hasNilMatch := false
	hasConflict := false
	hasNonUUIDKey := false
	for rawKey, bktID := range webhookBuckets {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		// Ignore empty map keys safely.
		if key == "" {
			continue
		}
		// Track slug-keyed overrides so an unknown-slug UUID cannot silently fall back past an override.
		if _, parseErr := uuid.Parse(key); parseErr != nil {
			hasNonUUIDKey = true
		}
		matches := key == idKey ||
			(slugKey != "" && key == slugKey) ||
			(bareSlug != "" && key == bareSlug)
		// Skip webhook bucket overrides belonging to unrelated services.
		if !matches {
			continue
		}
		// Record explicit uuid.Nil overrides so they fail closed instead of falling back to default_bucket_id.
		if bktID == uuid.Nil {
			hasNilMatch = true
			continue
		}
		// Detect conflicting bucket targets deterministically regardless of Go map iteration order.
		if hasMatch && matchedBucket != bktID {
			hasConflict = true
			continue
		}
		matchedBucket = bktID
		hasMatch = true
	}
	// Reject conflicting or nil webhook bucket assignments fail-closed.
	if hasConflict || hasNilMatch {
		return uuid.Nil, ErrEventStreamScopeUnresolvable
	}
	// Exact unambiguous service webhook bucket override wins (enabling org/project split without default bucket match).
	if hasMatch {
		return matchedBucket, nil
	}
	// Refuse fallback to default_bucket_id if the service slug is unknown while slug-keyed overrides exist.
	if slugKey == "" && hasNonUUIDKey {
		return uuid.Nil, ErrEventStreamScopeUnresolvable
	}
	// Fall back to default_bucket_id only when no service-specific webhook bucket override applies.
	if defaultBucketID != nil && *defaultBucketID != uuid.Nil {
		return *defaultBucketID, nil
	}
	return uuid.Nil, ErrEventStreamScopeUnresolvable
}

// subscribeScopes attaches broker subscriptions for every resolved filter subject and indexes
// authorized (bucketID, serviceID, webhookName, eventName) tuples for defense-in-depth verification.
func (h *EventStreamHandler) subscribeScopes(
	streamCtx context.Context,
	scopes []resolvedEventScope,
	msgCh chan<- EventStreamMessage,
) ([]EventStreamSubscription, map[eventScopeKey]*authorizedEventScope, error) {
	subs := make([]EventStreamSubscription, 0, len(scopes))
	scopeIndex := make(map[eventScopeKey]*authorizedEventScope, len(scopes))
	for _, scope := range scopes {
		sub, err := h.broker.Subscribe(scope.subject, func(msg EventStreamMessage) {
			// Deliver non-blockingly so stalled HTTP readers can never block NATS callback goroutines.
			select {
			case msgCh <- msg:
			case <-streamCtx.Done():
			default:
				slog.Warn("dropping event stream message for slow consumer", slog.String("error_code", "event_stream_buffer_full"))
			}
		})
		// Clean up all previously opened subscriptions if any single subscription fails.
		if err != nil {
			unsubscribeAll(subs)
			return nil, nil, err
		}
		subs = append(subs, sub)
		key := eventScopeKey{
			bucketID:    scope.bucketID,
			serviceID:   scope.serviceID,
			webhookName: scope.webhookName,
		}
		entry := scopeIndex[key]
		// Initialize per-webhook authorized event tracker on first subscription for this key.
		if entry == nil {
			entry = &authorizedEventScope{
				serviceSlug: scope.serviceSlug,
				exactEvents: make(map[string]struct{}),
			}
			scopeIndex[key] = entry
		}
		// Record either wildcard event grant or exact event name for delivery-time verification.
		if scope.eventName == "*" {
			entry.allowAll = true
		} else {
			entry.exactEvents[scope.eventName] = struct{}{}
		}
	}
	return subs, scopeIndex, nil
}

// serveJetStreamSSELoop streams ordered JetStream deliveries with synchronous HTTP backpressure so slow
// clients never lose events and disconnects immediately Nak any unsent durable message.
func (h *EventStreamHandler) serveJetStreamSSELoop(
	streamCtx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	consumer EventStreamConsumer,
	scopeIndex map[eventScopeKey]*authorizedEventScope,
	ownerScope string,
	durableName string,
	expiryCh <-chan time.Time,
	effectiveExpiry *time.Time,
) {
	pullCtx, cancelPull := context.WithCancel(streamCtx)
	msgCh := make(chan EventStreamMessage)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		defer close(msgCh)
		for {
			msg, err := consumer.Next(pullCtx)
			// Stop pulling cleanly on stream teardown, revocation, or consumer closure.
			if err != nil {
				return
			}
			// Hand off synchronously to the SSE writer so JetStream holds backpressure while HTTP flushes.
			select {
			case msgCh <- msg:
			case <-pullCtx.Done():
				// Immediately release any unsent durable delivery so sibling workers do not wait for AckWait.
				if msg.Nak != nil {
					msg.Nak()
				}
				return
			}
		}
	}()
	defer func() {
		cancelPull()
		_ = consumer.Close()
		<-doneCh
	}()
	h.serveSSELoop(streamCtx, w, flusher, msgCh, scopeIndex, ownerScope, durableName, expiryCh, effectiveExpiry)
}

// serveSSELoop writes SSE headers, an immediate readiness comment, heartbeats, and verified webhook frames
// from one single writer goroutine until client disconnect, token/parent revocation, or expiry.
func (h *EventStreamHandler) serveSSELoop(
	streamCtx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	msgCh <-chan EventStreamMessage,
	scopeIndex map[eventScopeKey]*authorizedEventScope,
	ownerScope string,
	durableName string,
	expiryCh <-chan time.Time,
	effectiveExpiry *time.Time,
) {
	// Clear server-level http.Server.WriteTimeout only after auth, transport, and broker setup succeed
	// so rejected 401/403 responses keep bounded write deadlines while accepted SSE streams outlive 60s.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// Flush an immediate SSE readiness comment so clients observe connection establishment deterministically.
	if !writeSSEComment(w, flusher, "connected") {
		return
	}

	keepalive := time.NewTicker(h.keepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-streamCtx.Done():
			// Terminates immediately on client disconnect or token/parent revocation via InvalidateToken.
			return
		case <-expiryCh:
			// Terminates automatically when min(ExpiresAt, ParentExpiresAt) elapses.
			return
		case <-keepalive.C:
			// Priority fence ensures revocation or expiry always beats a simultaneous keepalive tick.
			if eventStreamTerminated(streamCtx, expiryCh, effectiveExpiry, h.now) {
				return
			}
			// Emit periodic keepalive comments to prevent intermediary idle timeouts.
			if !writeSSEComment(w, flusher, "keepalive") {
				return
			}
		case msg, open := <-msgCh:
			// Exit cleanly when the JetStream reader goroutine shuts down.
			if !open {
				return
			}
			// Priority fence guarantees Go's random select can never emit buffered frames after revocation or expiry.
			if eventStreamTerminated(streamCtx, expiryCh, effectiveExpiry, h.now) {
				// Release unsent durable deliveries immediately when termination beats frame emission.
				if msg.Nak != nil {
					msg.Nak()
				}
				return
			}
			// Verify subject isolation defense-in-depth and emit a single-line JSON SSE frame.
			if !h.writeSSEMessage(w, flusher, scopeIndex, ownerScope, durableName, msg) {
				// Release durable deliveries immediately if writing to the disconnected socket failed.
				if msg.Nak != nil {
					msg.Nak()
				}
				return
			}
		}
	}
}

// eventStreamTerminated performs a non-blocking priority check against revocation, client disconnect,
// timer expiry, and effective clock deadline before writing any buffered SSE output.
func eventStreamTerminated(
	streamCtx context.Context,
	expiryCh <-chan time.Time,
	effectiveExpiry *time.Time,
	now func() time.Time,
) bool {
	// Revocation, parent revocation, or client disconnect cancels streamCtx immediately.
	if streamCtx.Err() != nil {
		return true
	}
	// Non-blocking drain catches an already-fired expiry timer before delivering buffered messages.
	select {
	case <-expiryCh:
		return true
	default:
	}
	// Clock deadline check closes sub-tick races where min(ExpiresAt, ParentExpiresAt) already passed.
	if effectiveExpiry != nil && !now().Before(*effectiveExpiry) {
		return true
	}
	return false
}

// writeSSEMessage parses the NATS subject defense-in-depth, drops any out-of-scope delivery,
// and writes a sanitized SSE frame (`id:`, `event:`, `data:`).
func (h *EventStreamHandler) writeSSEMessage(
	w http.ResponseWriter,
	flusher http.Flusher,
	scopeIndex map[eventScopeKey]*authorizedEventScope,
	ownerScope string,
	durableName string,
	msg EventStreamMessage,
) bool {
	parsed, err := messaging.ParseBucketWebhookSubject(msg.Subject)
	// Defense-in-depth: drop any malformed or foreign-account delivery silently without breaking the stream.
	if err != nil || parsed.AccountID != h.accountID {
		return true
	}
	authorizedScope, authorized := scopeIndex[eventScopeKey{
		bucketID:    parsed.BucketID,
		serviceID:   parsed.ServiceID,
		webhookName: parsed.WebhookName,
	}]
	// Defense-in-depth: drop any delivery outside this stream's subscribed (bucket, service, webhook_name) set.
	if !authorized {
		return true
	}
	// Defense-in-depth: also verify the concrete event name matches either wildcard or exact granted events.
	if !authorizedScope.allowAll {
		if _, allowedEvent := authorizedScope.exactEvents[parsed.EventName]; !allowedEvent {
			return true
		}
	}

	receivedAt := msg.ReceivedAt
	// Stamp UTC receipt time when a test or broker message omitted it.
	if receivedAt.IsZero() {
		receivedAt = h.now().UTC()
	}
	sanitizedID := sanitizeSSEField(msg.ID)
	// Use the canonical JetStream stream sequence as SSE id when available so Last-Event-ID replay is exact.
	if msg.Sequence > 0 {
		sanitizedID = strconv.FormatUint(msg.Sequence, 10)
	}
	// Generate a fallback UUID whenever the incoming message ID was empty or stripped to empty by sanitization.
	if sanitizedID == "" {
		sanitizedID = uuid.NewString()
	}
	ackToken := ""
	// Attach a signed multi-replica ack_token only for durable explicit-ack deliveries.
	if durableName != "" && msg.AckSubject != "" {
		signed, signErr := h.signEventAckToken(ownerScope, durableName, msg.AckSubject)
		// Abort frame emission if signing fails so a durable delivery is never emitted without an ack handle.
		if signErr != nil {
			return false
		}
		ackToken = signed
	}
	envelope := EventStreamEnvelope{
		ID:          sanitizedID,
		Sequence:    msg.Sequence,
		MessageID:   sanitizeSSEField(msg.MessageID),
		AckToken:    ackToken,
		BucketID:    parsed.BucketID,
		ServiceID:   parsed.ServiceID,
		ServiceSlug: authorizedScope.serviceSlug,
		WebhookName: parsed.WebhookName,
		Event:       parsed.EventName,
		ReceivedAt:  receivedAt.UTC(),
		Payload:     safeJSONPayload(msg.Data),
	}
	encoded, err := json.Marshal(envelope)
	// Skip unencodable frames defensively rather than emitting corrupted SSE output.
	if err != nil {
		return true
	}

	// Write sanitized id, event, and single-line JSON data lines terminating with a blank line.
	if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n",
		sanitizedID,
		sanitizeSSEField(parsed.EventName),
		encoded,
	); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

// writeSSEComment emits one SSE comment line and flushes immediately.
func writeSSEComment(w http.ResponseWriter, flusher http.Flusher, comment string) bool {
	// Abort the SSE loop immediately if writing to the underlying HTTP response fails.
	if _, err := fmt.Fprintf(w, ": %s\n\n", sanitizeSSEField(comment)); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

// sanitizeSSEField strips all ASCII control bytes (< 0x20 and 0x7f) and surrounding whitespace
// so untrusted broker metadata can never inject SSE frames or terminal control sequences.
func sanitizeSSEField(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); i++ {
		c := value[i]
		// Drop every ASCII control byte (CR, LF, NUL, TAB, ESC, DEL) while preserving printable bytes.
		if c < 0x20 || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

// safeJSONPayload preserves valid JSON payloads verbatim and JSON-encodes non-JSON bytes as a safe string.
func safeJSONPayload(raw []byte) json.RawMessage {
	// Empty payloads serialize as JSON null.
	if len(raw) == 0 {
		return json.RawMessage("null")
	}
	// Preserve already-valid JSON documents without double encoding.
	if json.Valid(raw) {
		return json.RawMessage(raw)
	}
	quoted, err := json.Marshal(string(raw))
	// Fallback to null if unexpected encoding failure occurs.
	if err != nil {
		return json.RawMessage("null")
	}
	return json.RawMessage(quoted)
}

// minTokenExpiry computes min(tokenExpiresAt, parentExpiresAt) when either deadline is present.
func minTokenExpiry(tokenExpiresAt, parentExpiresAt *time.Time) *time.Time {
	var earliest *time.Time
	// Start from the token's own absolute expiry when present.
	if tokenExpiresAt != nil {
		t := tokenExpiresAt.UTC()
		earliest = &t
	}
	// Cap lifetime at the parent token's expiry whenever it expires sooner.
	if parentExpiresAt != nil {
		p := parentExpiresAt.UTC()
		if earliest == nil || p.Before(*earliest) {
			earliest = &p
		}
	}
	return earliest
}

// unsubscribeAll closes every broker subscription best-effort on stream shutdown or partial setup failure.
func unsubscribeAll(subs []EventStreamSubscription) {
	for _, sub := range subs {
		// Guard nil entries defensively.
		if sub != nil {
			_ = sub.Unsubscribe()
		}
	}
}

// recordEventStreamSpanError annotates the stream span with a secret-free error classification.
func recordEventStreamSpanError(span trace.Span, outcome string) {
	span.SetAttributes(attribute.String("outcome", outcome))
	span.SetStatus(codes.Error, outcome)
}
