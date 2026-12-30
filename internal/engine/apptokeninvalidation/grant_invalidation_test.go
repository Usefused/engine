package apptokeninvalidation

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// stubGrantTarget implements both Invalidator and GrantInvalidator for fanout verification.
type stubGrantTarget struct {
	tokenCalls []uuid.UUID
	grantCalls []struct {
		id  uuid.UUID
		rev int64
	}
}

// InvalidateToken records one single-token invalidation call.
func (s *stubGrantTarget) InvalidateToken(id uuid.UUID) int {
	s.tokenCalls = append(s.tokenCalls, id)
	return 1
}

// InvalidateGrant records one Grant revision invalidation call.
func (s *stubGrantTarget) InvalidateGrant(grantID uuid.UUID, minGrantRev int64) int {
	s.grantCalls = append(s.grantCalls, struct {
		id  uuid.UUID
		rev int64
	}{id: grantID, rev: minGrantRev})
	return 2
}

// stubTokenOnlyTarget implements only Invalidator to verify FanoutInvalidator skips non-Grant targets safely.
type stubTokenOnlyTarget struct {
	tokenCalls int
}

// InvalidateToken increments token call count.
func (s *stubTokenOnlyTarget) InvalidateToken(uuid.UUID) int {
	s.tokenCalls++
	return 1
}

// stubFailingJSPublisher simulates a JetStream broker outage during Grant invalidation broadcast.
type stubFailingJSPublisher struct {
	msgs []*nats.Msg
	err  error
}

// PublishMsgJS records outbound messages and returns the configured error.
func (s *stubFailingJSPublisher) PublishMsgJS(msg *nats.Msg) (*nats.PubAck, error) {
	s.msgs = append(s.msgs, msg)
	// Return simulated failure when configured.
	if s.err != nil {
		return nil, s.err
	}
	return &nats.PubAck{}, nil
}

// TestFanoutInvalidatorAndGrantBroadcaster verifies synchronous local Grant teardown, peer event encoding,
// and graceful degradation when JetStream publishing fails.
func TestFanoutInvalidatorAndGrantBroadcaster(t *testing.T) {
	grantTarget := &stubGrantTarget{}
	tokenOnly := &stubTokenOnlyTarget{}
	fanout := NewFanoutInvalidator(grantTarget, tokenOnly, nil)

	grantID := uuid.New()
	if evicted := fanout.InvalidateGrant(grantID, 5); evicted != 2 {
		t.Fatalf("InvalidateGrant evicted = %d, want 2", evicted)
	}
	if len(grantTarget.grantCalls) != 1 || grantTarget.grantCalls[0].id != grantID || grantTarget.grantCalls[0].rev != 5 {
		t.Fatalf("unexpected grantCalls: %+v", grantTarget.grantCalls)
	}

	// Verify broadcaster synchronously evicts local targets BEFORE publishing even on broker outage.
	pubStub := &stubFailingJSPublisher{err: errors.New("broker offline")}
	broadcaster := NewExecutionGrantBroadcaster(fanout, NewExecutionGrantPublisher(pubStub))
	if evicted := broadcaster.InvalidateGrant(context.Background(), grantID, 6, true); evicted != 2 {
		t.Fatalf("broadcaster evicted = %d, want 2", evicted)
	}
	if len(pubStub.msgs) != 1 {
		t.Fatalf("expected 1 publish attempt, got %d", len(pubStub.msgs))
	}

	// Verify strict wire event decoding accepts valid events and rejects unknown fields or invalid grant_rev.
	decoded, err := decodeExecutionGrantInvalidatedEvent(pubStub.msgs[0].Data)
	if err != nil {
		t.Fatalf("decodeExecutionGrantInvalidatedEvent valid payload failed: %v", err)
	}
	if decoded.GrantID != grantID || decoded.GrantRev != 6 || !decoded.Revoked {
		t.Fatalf("unexpected decoded event: %+v", decoded)
	}

	badPayload, _ := json.Marshal(map[string]any{
		"event_id":       uuid.New(),
		"grant_id":       grantID,
		"grant_rev":      0,
		"revoked":        true,
		"invalidated_at": time.Now().UTC(),
	})
	if _, err := decodeExecutionGrantInvalidatedEvent(badPayload); err == nil {
		t.Fatal("expected grant_rev=0 event to be rejected")
	}
	extraFieldPayload, _ := json.Marshal(map[string]any{
		"event_id":       uuid.New(),
		"grant_id":       grantID,
		"grant_rev":      2,
		"revoked":        false,
		"invalidated_at": time.Now().UTC(),
		"secret_leak":    "nope",
	})
	if _, err := decodeExecutionGrantInvalidatedEvent(extraFieldPayload); err == nil {
		t.Fatal("expected unknown field in event to be rejected")
	}
}

// stubOIDCSubscriber captures the registered NATS callback for unit testing OIDCProviderWorker delivery.
type stubOIDCSubscriber struct {
	subject string
	handler nats.MsgHandler
}

// Subscribe records the subject and callback handler and returns an empty subscription handle.
func (s *stubOIDCSubscriber) Subscribe(subject string, cb nats.MsgHandler, _ ...nats.SubOpt) (*nats.Subscription, error) {
	s.subject = subject
	s.handler = cb
	return &nats.Subscription{}, nil
}

// TestOIDCProviderInvalidationPublishAndConsume verifies cross-replica OIDC provider JWKS eviction events (B4).
func TestOIDCProviderInvalidationPublishAndConsume(t *testing.T) {
	pubStub := &stubFailingJSPublisher{}
	publisher := NewOIDCProviderPublisher(pubStub)
	providerID := uuid.New()

	// Reject nil provider UUID fail-closed.
	if err := publisher.Publish(context.Background(), uuid.Nil); err == nil {
		t.Fatal("expected nil providerID publish to fail")
	}
	if err := publisher.Publish(context.Background(), providerID); err != nil {
		t.Fatalf("Publish valid providerID failed: %v", err)
	}
	if len(pubStub.msgs) != 1 {
		t.Fatalf("expected 1 published OIDC provider message, got %d", len(pubStub.msgs))
	}

	sub := &stubOIDCSubscriber{}
	var evicted []string
	worker, err := StartOIDCProviderWorker(sub, func(id string) {
		evicted = append(evicted, id)
	})
	if err != nil {
		t.Fatalf("StartOIDCProviderWorker failed: %v", err)
	}
	if worker == nil || sub.handler == nil {
		t.Fatal("expected OIDCProviderWorker to register subscription callback")
	}

	// Valid wire payload triggers exact provider ID eviction.
	sub.handler(&nats.Msg{Data: pubStub.msgs[0].Data})
	if len(evicted) != 1 || evicted[0] != providerID.String() {
		t.Fatalf("evicted = %v, want [%s]", evicted, providerID.String())
	}

	// Malformed payload with unknown fields must be discarded without invoking onInvalidate.
	sub.handler(&nats.Msg{Data: []byte(`{"event_id":"` + uuid.NewString() + `","provider_id":"` + providerID.String() + `","invalidated_at":"2026-12-29T00:00:00Z","extra":true}`)})
	if len(evicted) != 1 {
		t.Fatalf("malformed payload unexpectedly triggered eviction: %v", evicted)
	}
}
