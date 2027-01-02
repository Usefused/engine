package apptokeninvalidation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// publishStub captures JetStream invalidation publications and call ordering for unit tests.
type publishStub struct {
	message *nats.Msg
	err     error
	order   *[]string
}

// PublishMsgJS records the published NATS message and returns the configured stub result.
func (s *publishStub) PublishMsgJS(message *nats.Msg) (*nats.PubAck, error) {
	s.message = message
	// Record publication order when the test checks delete-invalidate-publish sequencing.
	if s.order != nil {
		*s.order = append(*s.order, "publish")
	}
	return &nats.PubAck{}, s.err
}

// invalidatorStub records local token eviction calls across concurrent goroutines.
type invalidatorStub struct {
	mu       sync.Mutex
	tokenIDs []uuid.UUID
	order    *[]string
}

// InvalidateToken records the evicted token ID and optional ordering marker.
func (s *invalidatorStub) InvalidateToken(tokenID uuid.UUID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenIDs = append(s.tokenIDs, tokenID)
	// Record invalidation order when the test asserts local eviction precedes publish.
	if s.order != nil {
		*s.order = append(*s.order, "invalidate")
	}
	return 1
}

// count returns the number of recorded local invalidation calls.
func (s *invalidatorStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tokenIDs)
}

// newTestJetStream starts an isolated in-process NATS JetStream server with the Fused Engine stream.
func newTestJetStream(t *testing.T) (*nats.Conn, nats.JetStreamContext) {
	t.Helper()
	natsServer, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
	// Fail immediately if the embedded NATS server cannot initialize.
	if err != nil {
		t.Fatalf("create NATS server: %v", err)
	}
	go natsServer.Start()
	// Abort if the embedded broker does not accept connections within 5 seconds.
	if !natsServer.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS server did not become ready")
	}
	t.Cleanup(natsServer.Shutdown)

	connection, err := nats.Connect(natsServer.ClientURL())
	// Fail immediately if the test client cannot connect to the embedded broker.
	if err != nil {
		t.Fatalf("connect NATS: %v", err)
	}
	t.Cleanup(connection.Close)
	js, err := connection.JetStream()
	// Fail immediately if JetStream context setup fails.
	if err != nil {
		t.Fatalf("JetStream: %v", err)
	}
	// Create the canonical Fused Engine stream so revocation fanout tests match production subjects.
	if _, err := js.AddStream(&nats.StreamConfig{
		Name: messaging.FusedEngineStream, Subjects: messaging.FusedEngineStreamSubjects(), Storage: nats.MemoryStorage,
	}); err != nil {
		t.Fatalf("add stream: %v", err)
	}
	return connection, js
}

// executionRevokeRepoStub simulates transactional Postgres token revocation for unit tests.
type executionRevokeRepoStub struct {
	revocation store.ExecutionTokenRevocation
	err        error
	order      *[]string
}

// RevokeToken records persistence ordering and returns the configured stub outcome.
func (s *executionRevokeRepoStub) RevokeToken(_ context.Context, _ uuid.UUID) (*store.ExecutionTokenRevocation, error) {
	if s.order != nil {
		*s.order = append(*s.order, "revoke")
	}
	if s.err != nil {
		return nil, s.err
	}
	return &s.revocation, nil
}

// sharedExecutionAuthStore simulates a shared PostgreSQL store backing two Engine replicas.
type sharedExecutionAuthStore struct {
	mu      sync.Mutex
	tokens  map[string]*store.AuthorizedExecutionToken
	revoked map[uuid.UUID]bool
}

// AuthorizeToken mirrors Postgres single-JOIN child+parent active checks for multi-replica tests.
func (s *sharedExecutionAuthStore) AuthorizeToken(_ context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, ok := s.tokens[tokenHash]
	// Reject unknown, directly revoked, or parent-revoked tokens identically to SQL.
	if !ok || s.revoked[tok.Token.ID] || (tok.Token.ParentTokenID != nil && s.revoked[*tok.Token.ParentTokenID]) {
		return nil, store.ErrExecutionTokenNotFound
	}
	return tok, nil
}

// RevokeToken marks the token (and logically its children via parent check) revoked in shared state.
func (s *sharedExecutionAuthStore) RevokeToken(_ context.Context, tokenID uuid.UUID) (*store.ExecutionTokenRevocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked[tokenID] = true
	return &store.ExecutionTokenRevocation{
		TokenID:   tokenID,
		RevokedAt: time.Now().UTC(),
	}, nil
}

// controllableClock provides a thread-safe injectable clock for TTL-bound degradation tests.
type controllableClock struct {
	mu  sync.Mutex
	now time.Time
}

// Now returns the current synthetic timestamp.
func (c *controllableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance shifts the synthetic clock forward by d.
func (c *controllableClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// TestExecutionTokenRevokerEnforcesOrderAndBoundedContract verifies DB -> local -> JetStream order and wire shape.
func TestExecutionTokenRevokerEnforcesOrderAndBoundedContract(t *testing.T) {
	order := []string{}
	tokenID := uuid.New()
	repo := &executionRevokeRepoStub{
		revocation: store.ExecutionTokenRevocation{TokenID: tokenID, RevokedAt: time.Now().UTC()},
		order:      &order,
	}
	inv := &invalidatorStub{order: &order}
	pub := &publishStub{order: &order}
	svc, err := NewExecutionTokenRevokerService(repo, inv, NewExecutionTokenPublisher(pub))
	if err != nil {
		t.Fatalf("NewExecutionTokenRevokerService: %v", err)
	}

	got, err := svc.RevokeToken(context.Background(), tokenID)
	if err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if got.TokenID != tokenID || strings.Join(order, ",") != "revoke,invalidate,publish" {
		t.Fatalf("revocation/order = %#v / %v", got, order)
	}
	// Verify subject, deduplication header, and strict 3-field secret-free wire contract.
	if pub.message.Subject != messaging.ExecutionTokenInvalidatedSubject {
		t.Fatalf("subject = %q, want %q", pub.message.Subject, messaging.ExecutionTokenInvalidatedSubject)
	}
	if pub.message.Header.Get(nats.MsgIdHdr) == "" {
		t.Fatal("missing JetStream deduplication message ID header")
	}
	var fields map[string]any
	if err := json.Unmarshal(pub.message.Data, &fields); err != nil {
		t.Fatalf("unmarshal published event: %v", err)
	}
	if len(fields) != 3 {
		t.Fatalf("unexpected fields in wire contract: %s", pub.message.Data)
	}
	for _, key := range []string{"event_id", "token_id", "revoked_at"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing wire field %q in %s", key, pub.message.Data)
		}
	}
}

// TestExecutionTokenRevokerKeepsCommittedRevocationWhenBrokerFails ensures broker errors never roll back revocations or leak details.
func TestExecutionTokenRevokerKeepsCommittedRevocationWhenBrokerFails(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	tokenID := uuid.New()
	inv := &invalidatorStub{}
	svc, err := NewExecutionTokenRevokerService(
		&executionRevokeRepoStub{revocation: store.ExecutionTokenRevocation{TokenID: tokenID, RevokedAt: time.Now().UTC()}},
		inv,
		NewExecutionTokenPublisher(&publishStub{err: errors.New("sensitive nats broker auth secret")}),
	)
	if err != nil {
		t.Fatalf("NewExecutionTokenRevokerService: %v", err)
	}

	// Revocation must succeed and evict locally even though JetStream publication failed.
	if _, err := svc.RevokeToken(context.Background(), tokenID); err != nil {
		t.Fatalf("broker failure broke committed revocation: %v", err)
	}
	if inv.count() != 1 {
		t.Fatalf("local invalidation count = %d, want 1", inv.count())
	}
	// Verify OTEL spans never expose raw broker error text or token identity.
	for _, span := range recorder.Ended() {
		for _, attr := range span.Attributes() {
			val := attr.Value.Emit()
			if strings.Contains(val, "sensitive nats broker") || strings.Contains(val, tokenID.String()) {
				t.Fatalf("span %q leaked prohibited detail in %q", span.Name(), attr.Key)
			}
		}
	}
}

// TestExecutionTokenRevokerStopsOnPersistenceFailure ensures local caches and peers are untouched on DB error.
func TestExecutionTokenRevokerStopsOnPersistenceFailure(t *testing.T) {
	// Constructor must fail closed when JetStream transport inside publisher is nil.
	if _, err := NewExecutionTokenRevokerService(&executionRevokeRepoStub{}, &invalidatorStub{}, NewExecutionTokenPublisher(nil)); err == nil {
		t.Fatal("NewExecutionTokenRevokerService unexpectedly accepted nil publisher.js")
	}
	order := []string{}
	svc, err := NewExecutionTokenRevokerService(
		&executionRevokeRepoStub{err: store.ErrExecutionTokenNotFound, order: &order},
		&invalidatorStub{order: &order},
		NewExecutionTokenPublisher(&publishStub{order: &order}),
	)
	if err != nil {
		t.Fatalf("NewExecutionTokenRevokerService: %v", err)
	}
	if _, err := svc.RevokeToken(context.Background(), uuid.New()); !errors.Is(err, store.ErrExecutionTokenNotFound) {
		t.Fatalf("err = %v, want ErrExecutionTokenNotFound", err)
	}
	if strings.Join(order, ",") != "revoke" {
		t.Fatalf("order = %v, want only [revoke]", order)
	}
}

// TestExecutionTokenConsumeRejectsMalformedEvents proves strict wire decoding rejects contract extensions.
func TestExecutionTokenConsumeRejectsMalformedEvents(t *testing.T) {
	inv := &invalidatorStub{}
	valid := ExecutionTokenEvent{EventID: uuid.New(), TokenID: uuid.New(), RevokedAt: time.Now().UTC()}
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	// Reject unknown fields, trailing JSON documents, and malformed UUIDs.
	consumeExecutionTokenInvalidation(&nats.Msg{Data: append(append([]byte(nil), raw[:len(raw)-1]...), `,"token_hash":"leak"}`...)}, inv)
	consumeExecutionTokenInvalidation(&nats.Msg{Data: append(append([]byte(nil), raw...), ` {}`...)}, inv)
	consumeExecutionTokenInvalidation(&nats.Msg{Data: []byte(`{"token_id":"bad"}`)}, inv)
	if inv.count() != 0 {
		t.Fatalf("malformed payloads caused %d invalidations", inv.count())
	}
	// Valid payload triggers exactly one invalidation for Event.TokenID.
	consumeExecutionTokenInvalidation(&nats.Msg{Data: raw}, inv)
	if inv.count() != 1 || inv.tokenIDs[0] != valid.TokenID {
		t.Fatalf("invalidated = %v, want [%s]", inv.tokenIDs, valid.TokenID)
	}
}

// TestExecutionTokenJetStreamTwoValidatorParentRevocationCascade proves revoking a parent on
// Replica A immediately evicts cached substitute tokens on BOTH Replica A and Replica B via JetStream.
func TestExecutionTokenJetStreamTwoValidatorParentRevocationCascade(t *testing.T) {
	conn, js := newTestJetStream(t)

	parentID, childID := uuid.New(), uuid.New()
	parentPlain, parentHash, err := auth.NewRootExecutionToken()
	if err != nil {
		t.Fatal(err)
	}
	childPlain, childHash, err := auth.NewSubstituteExecutionToken()
	if err != nil {
		t.Fatal(err)
	}
	shared := &sharedExecutionAuthStore{
		tokens: map[string]*store.AuthorizedExecutionToken{
			parentHash: {
				Token: store.ExecutionToken{
					ID: parentID, Name: "root", PrincipalID: uuid.New(),
					AllowedOperations: []string{"acme-billing:getInvoice"},
					AllowedTransports: []string{"runtime", "mcp"},
					BindingMode:       store.ExecutionTokenBindingDynamic,
					CanDelegate:       true,
				},
			},
			childHash: {
				Token: store.ExecutionToken{
					ID: childID, Name: "sub-1", ParentTokenID: &parentID, PrincipalID: uuid.New(),
					AllowedOperations: []string{"acme-billing:getInvoice"},
					AllowedTransports: []string{"mcp"},
					BindingMode:       store.ExecutionTokenBindingDynamic,
					CanDelegate:       false,
				},
			},
		},
		revoked: map[uuid.UUID]bool{},
	}

	// Build two independent Engine-replica validators sharing the same DB and NATS cluster.
	validatorA := auth.NewExecutionTokenValidator(shared)
	validatorB := auth.NewExecutionTokenValidator(shared)

	workerA, err := StartExecutionTokenWorker(js, validatorA)
	if err != nil {
		t.Fatalf("StartExecutionTokenWorker A: %v", err)
	}
	t.Cleanup(workerA.Stop)

	workerB, err := StartExecutionTokenWorker(js, validatorB)
	if err != nil {
		t.Fatalf("StartExecutionTokenWorker B: %v", err)
	}
	t.Cleanup(workerB.Stop)

	// Warm BOTH validators' caches with BOTH parent and substitute child tokens.
	ctx := context.Background()
	for name, v := range map[string]*auth.CachedExecutionTokenValidator{"A": validatorA, "B": validatorB} {
		if _, err := v.ValidateExecutionToken(ctx, parentPlain); err != nil {
			t.Fatalf("warm parent on %s: %v", name, err)
		}
		if _, err := v.ValidateExecutionToken(ctx, childPlain); err != nil {
			t.Fatalf("warm child on %s: %v", name, err)
		}
	}

	// Revoke parent on Replica A via ExecutionTokenRevokerService.
	revoker, err := NewExecutionTokenRevokerService(shared, validatorA, NewExecutionTokenPublisher(&messaging.NATSClient{Conn: conn, JS: js}))
	if err != nil {
		t.Fatalf("NewExecutionTokenRevokerService: %v", err)
	}
	if _, err := revoker.RevokeToken(ctx, parentID); err != nil {
		t.Fatalf("RevokeToken(parent): %v", err)
	}

	// Replica A must reject BOTH parent and substitute child synchronously without waiting on NATS.
	if _, err := validatorA.ValidateExecutionToken(ctx, parentPlain); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
		t.Fatalf("Replica A parent after revoke err = %v, want unauthorized", err)
	}
	if _, err := validatorA.ValidateExecutionToken(ctx, childPlain); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
		t.Fatalf("Replica A child after parent revoke err = %v, want unauthorized", err)
	}

	// Replica B must evict BOTH parent and substitute child promptly via JetStream fanout.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, parentErr := validatorB.ValidateExecutionToken(ctx, parentPlain)
		_, childErr := validatorB.ValidateExecutionToken(ctx, childPlain)
		if errors.Is(parentErr, auth.ErrExecutionTokenUnauthorized) && errors.Is(childErr, auth.ErrExecutionTokenUnauthorized) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("Replica B did not evict parent and substitute child via JetStream within 2s")
}

// TestExecutionTokenBrokerDownFallsBackToBoundedTTL proves that when JetStream publication fails,
// Replica A evicts synchronously and Replica B enforces revocation once the 30s cache TTL elapses.
func TestExecutionTokenBrokerDownFallsBackToBoundedTTL(t *testing.T) {
	clock := &controllableClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	parentID, childID := uuid.New(), uuid.New()
	childPlain, childHash, err := auth.NewSubstituteExecutionToken()
	if err != nil {
		t.Fatal(err)
	}
	shared := &sharedExecutionAuthStore{
		tokens: map[string]*store.AuthorizedExecutionToken{
			childHash: {
				Token: store.ExecutionToken{
					ID: childID, Name: "sub-ttl", ParentTokenID: &parentID, PrincipalID: uuid.New(),
					AllowedOperations: []string{"acme-billing:getInvoice"},
					AllowedTransports: []string{"mcp"},
					BindingMode:       store.ExecutionTokenBindingDynamic,
				},
			},
		},
		revoked: map[uuid.UUID]bool{},
	}

	validatorA := auth.NewExecutionTokenValidatorWithClock(shared, clock.Now, 30*time.Second)
	validatorB := auth.NewExecutionTokenValidatorWithClock(shared, clock.Now, 30*time.Second)

	// Warm both replicas with the substitute child token.
	ctx := context.Background()
	if _, err := validatorA.ValidateExecutionToken(ctx, childPlain); err != nil {
		t.Fatalf("warm A: %v", err)
	}
	if _, err := validatorB.ValidateExecutionToken(ctx, childPlain); err != nil {
		t.Fatalf("warm B: %v", err)
	}

	// Revoke parent on Replica A while JetStream is unavailable.
	revoker, err := NewExecutionTokenRevokerService(
		shared,
		validatorA,
		NewExecutionTokenPublisher(&publishStub{err: errors.New("nats disconnected")}),
	)
	if err != nil {
		t.Fatalf("NewExecutionTokenRevokerService: %v", err)
	}
	if _, err := revoker.RevokeToken(ctx, parentID); err != nil {
		t.Fatalf("RevokeToken should succeed even when broker is down: %v", err)
	}

	// Replica A rejects immediately (synchronous local eviction).
	if _, err := validatorA.ValidateExecutionToken(ctx, childPlain); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
		t.Fatalf("Replica A err = %v, want unauthorized", err)
	}
	// Replica B still hits cache inside the 30s TTL window because the broker message was lost.
	clock.Advance(29 * time.Second)
	if _, err := validatorB.ValidateExecutionToken(ctx, childPlain); err != nil {
		t.Fatalf("Replica B inside TTL unexpectedly failed: %v", err)
	}
	// Advancing past the 30s TTL forces Replica B to re-query DB and reject the revoked child.
	clock.Advance(2 * time.Second)
	if _, err := validatorB.ValidateExecutionToken(ctx, childPlain); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
		t.Fatalf("Replica B after TTL err = %v, want unauthorized", err)
	}
}
