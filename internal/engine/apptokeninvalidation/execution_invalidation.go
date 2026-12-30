// Package apptokeninvalidation propagates precise workspace execution-token revocations
// between Engine processes without putting credential material on NATS.
package apptokeninvalidation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type outcome string

const (
	outcomeInvalid              outcome = "invalid"
	outcomeUnavailable          outcome = "unavailable"
	outcomeMarshalFailed        outcome = "marshal_failed"
	outcomePublishFailed        outcome = "publish_failed"
	outcomePublished            outcome = "published"
	outcomePersistenceFailed    outcome = "persistence_failed"
	outcomeRevokedPublishFailed outcome = "revoked_publish_failed"
	outcomeRevokedPublished     outcome = "revoked_published"
	outcomeInvalidated          outcome = "invalidated"
)

// Invalidator evicts one opaque execution-token identity from volatile caches and live sessions
// without exposing plaintext or credential hashes.
type Invalidator interface {
	InvalidateToken(uuid.UUID) int
}

type jetStreamPublisher interface {
	PublishMsgJS(*nats.Msg) (*nats.PubAck, error)
}

type jetStreamSubscriber interface {
	Subscribe(string, nats.MsgHandler, ...nats.SubOpt) (*nats.Subscription, error)
}

// ErrExecutionPublisherUnavailable indicates JetStream transport is absent for peer invalidation.
var ErrExecutionPublisherUnavailable = errors.New("execution-token invalidation publisher unavailable")

type executionTokenRevokeRepository interface {
	RevokeToken(context.Context, uuid.UUID) (*store.ExecutionTokenRevocation, error)
}

// ExecutionTokenEvent is the secret-free wire contract emitted on JetStream when a root
// or substitute execution token is revoked. Replicas pass TokenID to InvalidateToken,
// which evicts both the token and any cached depth-1 substitutes keyed under byParent.
type ExecutionTokenEvent struct {
	EventID   uuid.UUID `json:"event_id"`
	TokenID   uuid.UUID `json:"token_id"`
	RevokedAt time.Time `json:"revoked_at"`
}

// ExecutionTokenPublisher publishes secret-free execution-token invalidation events to JetStream.
type ExecutionTokenPublisher struct {
	js jetStreamPublisher
}

// NewExecutionTokenPublisher wraps a JetStream publisher for cross-replica token eviction.
func NewExecutionTokenPublisher(js jetStreamPublisher) *ExecutionTokenPublisher {
	return &ExecutionTokenPublisher{js: js}
}

// Publish emits one bounded ExecutionTokenEvent on messaging.ExecutionTokenInvalidatedSubject.
func (p *ExecutionTokenPublisher) Publish(ctx context.Context, revocation store.ExecutionTokenRevocation) error {
	event := ExecutionTokenEvent{
		EventID:   uuid.New(),
		TokenID:   revocation.TokenID,
		RevokedAt: revocation.RevokedAt.UTC(),
	}
	// Reject incomplete revocation payloads before writing anything onto the broker.
	if err := validateExecutionTokenEvent(event); err != nil {
		recordExecutionPublish(ctx, outcomeInvalid)
		return err
	}
	// Fail cleanly when the publisher transport is unavailable so callers can degrade to cache TTL.
	if p == nil || p.js == nil {
		recordExecutionPublish(ctx, outcomeUnavailable)
		return ErrExecutionPublisherUnavailable
	}
	payload, err := json.Marshal(event)
	// Abort publication on unexpected JSON encoding failure.
	if err != nil {
		recordExecutionPublish(ctx, outcomeMarshalFailed)
		return fmt.Errorf("marshal execution-token invalidation: %w", err)
	}
	message := nats.NewMsg(messaging.ExecutionTokenInvalidatedSubject)
	message.Data = payload
	// Deduplicate JetStream retries using a fresh event ID rather than credential material.
	message.Header.Set(nats.MsgIdHdr, event.EventID.String())
	if _, err := p.js.PublishMsgJS(message); err != nil {
		recordExecutionPublish(ctx, outcomePublishFailed)
		return fmt.Errorf("publish execution-token invalidation: %w", err)
	}
	recordExecutionPublish(ctx, outcomePublished)
	return nil
}

// ExecutionTokenRevokerService enforces post-commit invalidation ordering:
// DB revoke -> synchronous local InvalidateToken -> JetStream publish to peer replicas.
type ExecutionTokenRevokerService struct {
	repository  executionTokenRevokeRepository
	invalidator Invalidator
	publisher   *ExecutionTokenPublisher
}

// NewExecutionTokenRevokerService validates required persistence, local eviction, and publish dependencies.
func NewExecutionTokenRevokerService(
	repository executionTokenRevokeRepository,
	invalidator Invalidator,
	publisher *ExecutionTokenPublisher,
) (*ExecutionTokenRevokerService, error) {
	// Refuse partial wiring (including a nil JetStream transport) so peer invalidation is configured at boot.
	if repository == nil || invalidator == nil || publisher == nil || publisher.js == nil {
		return nil, errors.New("execution-token revoker dependencies are required")
	}
	return &ExecutionTokenRevokerService{
		repository:  repository,
		invalidator: invalidator,
		publisher:   publisher,
	}, nil
}

// RevokeToken commits revocation (and child cascade) in Postgres, synchronously evicts local cache
// entries for both token and children, and publishes one JetStream invalidation event for peer replicas.
func (s *ExecutionTokenRevokerService) RevokeToken(ctx context.Context, tokenID uuid.UUID) (*store.ExecutionTokenRevocation, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.execution_token.revoke.propagate")
	defer span.End()

	revocation, err := s.repository.RevokeToken(ctx, tokenID)
	// Never evict or publish when the durable revocation did not commit.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", string(outcomePersistenceFailed)))
		span.SetStatus(codes.Error, "execution-token revocation persistence failed")
		return nil, err
	}

	// Synchronously evict this replica's cache (parent + all cached children) before returning.
	invalidated := s.invalidator.InvalidateToken(revocation.TokenID)
	span.SetAttributes(attribute.Int("auth.runtime_entries_invalidated", invalidated))

	// A broker outage cannot roll back a committed Postgres revocation; log a safe warning and rely on bounded TTL.
	if err := s.publisher.Publish(ctx, *revocation); err != nil {
		span.SetAttributes(attribute.String("outcome", string(outcomeRevokedPublishFailed)))
		span.SetStatus(codes.Error, "execution-token invalidation publication failed")
		slog.WarnContext(ctx, "Execution token revocation committed but peer invalidation was not published",
			slog.String("error_code", "execution_token_invalidation_publish_failed"))
		return revocation, nil
	}
	span.SetAttributes(attribute.String("outcome", string(outcomeRevokedPublished)))
	return revocation, nil
}

// ExecutionTokenWorker owns one ephemeral JetStream consumer receiving execution-token revocations.
type ExecutionTokenWorker struct {
	subscription *nats.Subscription
	once         sync.Once
}

// StartExecutionTokenWorker registers an ephemeral DeliverNew JetStream consumer on FusedEngineStream
// so every live Engine replica immediately evicts revoked root tokens and their cached substitutes.
func StartExecutionTokenWorker(js jetStreamSubscriber, invalidator Invalidator) (*ExecutionTokenWorker, error) {
	// Refuse missing broker or invalidator dependencies at startup.
	if js == nil || invalidator == nil {
		return nil, errors.New("execution-token invalidation subscriber dependencies are required")
	}
	subscription, err := js.Subscribe(
		messaging.ExecutionTokenInvalidatedSubject,
		func(message *nats.Msg) { consumeExecutionTokenInvalidation(message, invalidator) },
		nats.BindStream(messaging.FusedEngineStream),
		nats.DeliverNew(),
		nats.ManualAck(),
		nats.AckExplicit(),
	)
	if err != nil {
		return nil, fmt.Errorf("subscribe to execution-token invalidations: %w", err)
	}
	return &ExecutionTokenWorker{subscription: subscription}, nil
}

// Stop unsubscribes the ephemeral JetStream consumer idempotently during Engine shutdown.
func (w *ExecutionTokenWorker) Stop() {
	// Tolerate nil receivers or already-stopped workers during shutdown cleanup.
	if w == nil || w.subscription == nil {
		return
	}
	w.once.Do(func() { _ = w.subscription.Unsubscribe() })
}

// consumeExecutionTokenInvalidation validates one wire event strictly and evicts its token lineage locally.
func consumeExecutionTokenInvalidation(message *nats.Msg, invalidator Invalidator) {
	_, span := otel.Tracer("engine").Start(context.Background(), "engine.execution_token.invalidation.consume")
	defer span.End()

	event, err := decodeExecutionTokenEvent(message.Data)
	// Discard malformed or contract-violating messages with an explicit Ack to avoid poison-pill loops.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", string(outcomeInvalid)))
		span.SetStatus(codes.Error, "invalid execution-token invalidation event")
		slog.Warn("Discarding invalid execution-token invalidation event",
			slog.String("error_code", "execution_token_invalidation_invalid"))
		_ = message.Ack()
		return
	}

	invalidated := invalidator.InvalidateToken(event.TokenID)
	span.SetAttributes(
		attribute.Int("auth.runtime_entries_invalidated", invalidated),
		attribute.String("outcome", string(outcomeInvalidated)),
	)
	_ = message.Ack()
}

// decodeExecutionTokenEvent strictly decodes exactly one ExecutionTokenEvent JSON object.
func decodeExecutionTokenEvent(payload []byte) (ExecutionTokenEvent, error) {
	var event ExecutionTokenEvent
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	// Reject malformed JSON or unexpected contract extensions.
	if err := decoder.Decode(&event); err != nil {
		return ExecutionTokenEvent{}, err
	}
	// Reject trailing documents appended after the event payload.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ExecutionTokenEvent{}, errors.New("execution-token invalidation event must contain one document")
	}
	if err := validateExecutionTokenEvent(event); err != nil {
		return ExecutionTokenEvent{}, err
	}
	return event, nil
}

// validateExecutionTokenEvent ensures every required opaque wire field is populated.
func validateExecutionTokenEvent(event ExecutionTokenEvent) error {
	if event.EventID == uuid.Nil || event.TokenID == uuid.Nil || event.RevokedAt.IsZero() {
		return errors.New("execution-token invalidation event is incomplete")
	}
	return nil
}

// recordExecutionPublish appends a secret-free publication outcome event to the active trace span.
func recordExecutionPublish(ctx context.Context, result outcome) {
	span := trace.SpanFromContext(ctx)
	span.AddEvent("engine.execution_token.invalidation.publish", trace.WithAttributes(
		attribute.String("outcome", string(result)),
	))
}
