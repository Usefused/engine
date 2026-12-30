package apptokeninvalidation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// ExecutionGrantInvalidatedEvent is the secret-free wire contract emitted on JetStream when an
// Execution Grant is tightened, promoted, revoked, deleted, or loses a team service approval.
type ExecutionGrantInvalidatedEvent struct {
	EventID       uuid.UUID `json:"event_id"`
	GrantID       uuid.UUID `json:"grant_id"`
	GrantRev      int64     `json:"grant_rev"`
	Revoked       bool      `json:"revoked"`
	InvalidatedAt time.Time `json:"invalidated_at"`
}

// SigningKeyUpdatedEvent is the secret-free wire contract notifying peer Engine replicas
// to reload Engine Ed25519 verification keys after rotation or emergency compromise revocation.
type SigningKeyUpdatedEvent struct {
	EventID    uuid.UUID `json:"event_id"`
	KID        string    `json:"kid"`
	Revoked    bool      `json:"revoked"`
	OccurredAt time.Time `json:"occurred_at"`
}

// ExecutionGrantPublisher publishes secret-free Execution Grant invalidation events to JetStream.
type ExecutionGrantPublisher struct {
	js jetStreamPublisher
}

// NewExecutionGrantPublisher wraps a JetStream publisher for cross-replica Grant eviction.
func NewExecutionGrantPublisher(js jetStreamPublisher) *ExecutionGrantPublisher {
	return &ExecutionGrantPublisher{js: js}
}

// Publish emits one bounded ExecutionGrantInvalidatedEvent on messaging.ExecutionGrantInvalidatedSubject.
func (p *ExecutionGrantPublisher) Publish(ctx context.Context, grantID uuid.UUID, minGrantRev int64, revoked bool) error {
	event := ExecutionGrantInvalidatedEvent{
		EventID:       uuid.New(),
		GrantID:       grantID,
		GrantRev:      minGrantRev,
		Revoked:       revoked,
		InvalidatedAt: time.Now().UTC(),
	}
	// Reject malformed Grant invalidation events before writing onto the broker.
	if err := validateExecutionGrantInvalidatedEvent(event); err != nil {
		return err
	}
	// Degrade cleanly when JetStream is absent so local synchronous invalidation still commits.
	if p == nil || p.js == nil {
		return ErrExecutionPublisherUnavailable
	}
	payload, err := json.Marshal(event)
	// Abort publication if JSON encoding unexpectedly fails.
	if err != nil {
		return fmt.Errorf("marshal execution grant invalidation: %w", err)
	}
	msg := nats.NewMsg(messaging.ExecutionGrantInvalidatedSubject)
	msg.Data = payload
	// Deduplicate broker retries using the opaque event UUID rather than credential material.
	msg.Header.Set(nats.MsgIdHdr, event.EventID.String())
	if _, err := p.js.PublishMsgJS(msg); err != nil {
		return fmt.Errorf("publish execution grant invalidation: %w", err)
	}
	return nil
}

// ExecutionGrantBroadcaster enforces synchronous local eviction BEFORE broadcasting JetStream peer invalidation.
type ExecutionGrantBroadcaster struct {
	invalidator GrantInvalidator
	publisher   *ExecutionGrantPublisher
}

// NewExecutionGrantBroadcaster wires local GrantInvalidator teardown with cross-replica JetStream fanout.
func NewExecutionGrantBroadcaster(invalidator GrantInvalidator, publisher *ExecutionGrantPublisher) *ExecutionGrantBroadcaster {
	return &ExecutionGrantBroadcaster{
		invalidator: invalidator,
		publisher:   publisher,
	}
}

// InvalidateGrant synchronously tears down local caches/sessions and publishes a peer invalidation event.
func (b *ExecutionGrantBroadcaster) InvalidateGrant(ctx context.Context, grantID uuid.UUID, minGrantRev int64, revoked bool) int {
	// Ignore nil broadcasters or nil Grant IDs safely.
	if b == nil || grantID == uuid.Nil {
		return 0
	}
	evicted := 0
	// Always execute local cache fence + live /mcp + SSE teardown BEFORE returning to the HTTP caller.
	if b.invalidator != nil {
		evicted = b.invalidator.InvalidateGrant(grantID, minGrantRev)
	}
	// Publish cross-replica invalidation; broker outages log safely and rely on <=30s GrantStateCache TTL.
	if b.publisher != nil {
		if err := b.publisher.Publish(ctx, grantID, minGrantRev, revoked); err != nil {
			slog.WarnContext(ctx, "Execution grant invalidation committed locally but peer broadcast failed",
				slog.String("error_code", "execution_grant_invalidation_publish_failed"))
		}
	}
	return evicted
}

// ExecutionGrantWorker owns one ephemeral JetStream consumer receiving Execution Grant invalidations.
type ExecutionGrantWorker struct {
	subscription *nats.Subscription
	once         sync.Once
}

// StartExecutionGrantWorker registers an ephemeral DeliverNew JetStream consumer on FusedEngineStream
// so every live Engine replica immediately fences Grant revisions and tears down active /mcp and SSE sessions.
func StartExecutionGrantWorker(js jetStreamSubscriber, invalidator GrantInvalidator) (*ExecutionGrantWorker, error) {
	// Refuse missing broker or invalidator dependencies at startup.
	if js == nil || invalidator == nil {
		return nil, errors.New("execution-grant invalidation subscriber dependencies are required")
	}
	subscription, err := js.Subscribe(
		messaging.ExecutionGrantInvalidatedSubject,
		func(message *nats.Msg) { consumeExecutionGrantInvalidation(message, invalidator) },
		nats.BindStream(messaging.FusedEngineStream),
		nats.DeliverNew(),
		nats.ManualAck(),
		nats.AckExplicit(),
	)
	if err != nil {
		return nil, fmt.Errorf("subscribe to execution-grant invalidations: %w", err)
	}
	return &ExecutionGrantWorker{subscription: subscription}, nil
}

// Stop unsubscribes the ephemeral JetStream consumer idempotently during Engine shutdown.
func (w *ExecutionGrantWorker) Stop() {
	// Tolerate nil receivers or already-stopped workers cleanly.
	if w == nil || w.subscription == nil {
		return
	}
	w.once.Do(func() { _ = w.subscription.Unsubscribe() })
}

// consumeExecutionGrantInvalidation strictly decodes one Grant invalidation event and triggers local teardown.
func consumeExecutionGrantInvalidation(message *nats.Msg, invalidator GrantInvalidator) {
	_, span := otel.Tracer("engine").Start(context.Background(), "engine.execution_grant.invalidation.consume")
	defer span.End()

	event, err := decodeExecutionGrantInvalidatedEvent(message.Data)
	// Ack malformed wire payloads immediately so poison messages cannot stall the subscriber.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", string(outcomeInvalid)))
		span.SetStatus(codes.Error, "invalid execution-grant invalidation event")
		slog.Warn("Discarding invalid execution-grant invalidation event",
			slog.String("error_code", "execution_grant_invalidation_invalid"))
		_ = message.Ack()
		return
	}

	evicted := invalidator.InvalidateGrant(event.GrantID, event.GrantRev)
	span.SetAttributes(
		attribute.Int("auth.runtime_entries_invalidated", evicted),
		attribute.Int64("grant.rev", event.GrantRev),
		attribute.Bool("grant.revoked", event.Revoked),
		attribute.String("outcome", string(outcomeInvalidated)),
	)
	_ = message.Ack()
}

// decodeExecutionGrantInvalidatedEvent strictly decodes exactly one ExecutionGrantInvalidatedEvent JSON object.
func decodeExecutionGrantInvalidatedEvent(payload []byte) (ExecutionGrantInvalidatedEvent, error) {
	var event ExecutionGrantInvalidatedEvent
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	// Reject malformed JSON or unexpected fields fail-closed.
	if err := decoder.Decode(&event); err != nil {
		return ExecutionGrantInvalidatedEvent{}, err
	}
	// Reject concatenated trailing JSON documents.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ExecutionGrantInvalidatedEvent{}, errors.New("execution-grant invalidation event must contain one document")
	}
	if err := validateExecutionGrantInvalidatedEvent(event); err != nil {
		return ExecutionGrantInvalidatedEvent{}, err
	}
	return event, nil
}

// validateExecutionGrantInvalidatedEvent ensures all required wire fields are populated and monotonic.
func validateExecutionGrantInvalidatedEvent(event ExecutionGrantInvalidatedEvent) error {
	// Require non-nil event and grant UUIDs, positive grant_rev, and non-zero timestamp.
	if event.EventID == uuid.Nil || event.GrantID == uuid.Nil || event.GrantRev < 1 || event.InvalidatedAt.IsZero() {
		return errors.New("execution-grant invalidation event is incomplete")
	}
	return nil
}

// SigningKeyPublisher publishes secret-free signing key rotation/revocation events onto JetStream.
type SigningKeyPublisher struct {
	js jetStreamPublisher
}

// NewSigningKeyPublisher wraps a JetStream publisher for cross-replica signing key ring reloads.
func NewSigningKeyPublisher(js jetStreamPublisher) *SigningKeyPublisher {
	return &SigningKeyPublisher{js: js}
}

// Publish emits one SigningKeyUpdatedEvent on messaging.SigningKeyUpdatedSubject.
func (p *SigningKeyPublisher) Publish(ctx context.Context, kid string, revoked bool) error {
	trimmed := strings.TrimSpace(kid)
	// Require a non-empty signing key identifier before emitting an event.
	if trimmed == "" {
		return errors.New("signing key update event requires kid")
	}
	// Degrade cleanly when JetStream transport is absent.
	if p == nil || p.js == nil {
		return ErrExecutionPublisherUnavailable
	}
	event := SigningKeyUpdatedEvent{
		EventID:    uuid.New(),
		KID:        trimmed,
		Revoked:    revoked,
		OccurredAt: time.Now().UTC(),
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal signing key update: %w", err)
	}
	msg := nats.NewMsg(messaging.SigningKeyUpdatedSubject)
	msg.Data = payload
	msg.Header.Set(nats.MsgIdHdr, event.EventID.String())
	if _, err := p.js.PublishMsgJS(msg); err != nil {
		return fmt.Errorf("publish signing key update: %w", err)
	}
	return nil
}

// SigningKeyWorker owns one ephemeral JetStream consumer receiving Engine signing key updates.
type SigningKeyWorker struct {
	subscription *nats.Subscription
	once         sync.Once
}

// StartSigningKeyWorker registers an ephemeral DeliverNew JetStream consumer invoking onUpdate on every signing key change.
func StartSigningKeyWorker(js jetStreamSubscriber, onUpdate func(ctx context.Context, event SigningKeyUpdatedEvent)) (*SigningKeyWorker, error) {
	// Refuse missing broker or callback dependencies at startup.
	if js == nil || onUpdate == nil {
		return nil, errors.New("signing-key update subscriber dependencies are required")
	}
	subscription, err := js.Subscribe(
		messaging.SigningKeyUpdatedSubject,
		func(message *nats.Msg) {
			var event SigningKeyUpdatedEvent
			dec := json.NewDecoder(bytes.NewReader(message.Data))
			dec.DisallowUnknownFields()
			// Discard malformed wire messages cleanly to prevent consumer wedging.
			if err := dec.Decode(&event); err != nil || event.EventID == uuid.Nil || strings.TrimSpace(event.KID) == "" {
				_ = message.Ack()
				return
			}
			// Execute peer reload/revocation callback under a bounded context.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			onUpdate(ctx, event)
			cancel()
			_ = message.Ack()
		},
		nats.BindStream(messaging.FusedEngineStream),
		nats.DeliverNew(),
		nats.ManualAck(),
		nats.AckExplicit(),
	)
	if err != nil {
		return nil, fmt.Errorf("subscribe to signing-key updates: %w", err)
	}
	return &SigningKeyWorker{subscription: subscription}, nil
}

// Stop unsubscribes the signing-key JetStream consumer idempotently during Engine shutdown.
func (w *SigningKeyWorker) Stop() {
	// Tolerate nil receivers or already-stopped workers cleanly.
	if w == nil || w.subscription == nil {
		return
	}
	w.once.Do(func() { _ = w.subscription.Unsubscribe() })
}

// OIDCProviderInvalidatedEvent is the secret-free wire contract notifying peer Engine replicas
// to evict cached JWKS for an updated or deleted OIDC provider immediately.
type OIDCProviderInvalidatedEvent struct {
	EventID       uuid.UUID `json:"event_id"`
	ProviderID    uuid.UUID `json:"provider_id"`
	InvalidatedAt time.Time `json:"invalidated_at"`
}

// OIDCProviderPublisher publishes secret-free OIDC provider JWKS eviction events onto JetStream.
type OIDCProviderPublisher struct {
	js jetStreamPublisher
}

// NewOIDCProviderPublisher wraps a JetStream publisher for cross-replica OIDC provider JWKS invalidation.
func NewOIDCProviderPublisher(js jetStreamPublisher) *OIDCProviderPublisher {
	return &OIDCProviderPublisher{js: js}
}

// Publish emits one OIDCProviderInvalidatedEvent on messaging.OIDCProviderInvalidatedSubject.
func (p *OIDCProviderPublisher) Publish(ctx context.Context, providerID uuid.UUID) error {
	// Reject nil provider UUIDs before publishing onto JetStream.
	if providerID == uuid.Nil {
		return errors.New("oidc provider invalidation requires provider_id")
	}
	// Degrade cleanly when JetStream transport is absent so local eviction still succeeds.
	if p == nil || p.js == nil {
		return ErrExecutionPublisherUnavailable
	}
	event := OIDCProviderInvalidatedEvent{
		EventID:       uuid.New(),
		ProviderID:    providerID,
		InvalidatedAt: time.Now().UTC(),
	}
	payload, err := json.Marshal(event)
	// Abort publication if JSON encoding unexpectedly fails.
	if err != nil {
		return fmt.Errorf("marshal oidc provider invalidation: %w", err)
	}
	msg := nats.NewMsg(messaging.OIDCProviderInvalidatedSubject)
	msg.Data = payload
	// Deduplicate broker retries using the opaque event UUID.
	msg.Header.Set(nats.MsgIdHdr, event.EventID.String())
	if _, err := p.js.PublishMsgJS(msg); err != nil {
		return fmt.Errorf("publish oidc provider invalidation: %w", err)
	}
	return nil
}

// OIDCProviderWorker owns one ephemeral JetStream consumer receiving OIDC provider JWKS invalidations.
type OIDCProviderWorker struct {
	subscription *nats.Subscription
	once         sync.Once
}

// StartOIDCProviderWorker registers an ephemeral DeliverNew JetStream consumer invoking onInvalidate
// with the canonical provider UUID string whenever an OIDC provider is updated or deleted on any replica.
func StartOIDCProviderWorker(js jetStreamSubscriber, onInvalidate func(providerID string)) (*OIDCProviderWorker, error) {
	// Refuse missing broker or callback dependencies at startup.
	if js == nil || onInvalidate == nil {
		return nil, errors.New("oidc-provider invalidation subscriber dependencies are required")
	}
	subscription, err := js.Subscribe(
		messaging.OIDCProviderInvalidatedSubject,
		func(message *nats.Msg) {
			var event OIDCProviderInvalidatedEvent
			dec := json.NewDecoder(bytes.NewReader(message.Data))
			dec.DisallowUnknownFields()
			// Discard malformed wire payloads cleanly so poison messages never wedge peer JWKS eviction.
			if err := dec.Decode(&event); err != nil || event.EventID == uuid.Nil || event.ProviderID == uuid.Nil || event.InvalidatedAt.IsZero() {
				_ = message.Ack()
				return
			}
			// Reject concatenated trailing JSON documents before evicting cache entries.
			if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				_ = message.Ack()
				return
			}
			onInvalidate(event.ProviderID.String())
			_ = message.Ack()
		},
		nats.BindStream(messaging.FusedEngineStream),
		nats.DeliverNew(),
		nats.ManualAck(),
		nats.AckExplicit(),
	)
	// Surface subscription errors immediately at Engine startup.
	if err != nil {
		return nil, fmt.Errorf("subscribe to oidc-provider invalidations: %w", err)
	}
	return &OIDCProviderWorker{subscription: subscription}, nil
}

// Stop unsubscribes the OIDC-provider JetStream consumer idempotently during Engine shutdown.
func (w *OIDCProviderWorker) Stop() {
	// Tolerate nil receivers or already-stopped workers cleanly.
	if w == nil || w.subscription == nil {
		return
	}
	w.once.Do(func() { _ = w.subscription.Unsubscribe() })
}
