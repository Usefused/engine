package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// inMemoryEventBroker is a thread-safe NATS-like subject matcher for deterministic SSE tests.
type inMemoryEventBroker struct {
	mu          sync.Mutex
	nextID      int
	subscribers map[int]*inMemoryBrokerSub
	onSubscribe func(subject string)
}

type inMemoryBrokerSub struct {
	id      int
	broker  *inMemoryEventBroker
	subject string
	handler func(EventStreamMessage)
}

// newInMemoryEventBroker initializes a test broker supporting exact and trailing ">" subject filters.
func newInMemoryEventBroker() *inMemoryEventBroker {
	return &inMemoryEventBroker{
		subscribers: make(map[int]*inMemoryBrokerSub),
	}
}

// Subscribe registers one subject filter callback and returns an unsubscribable handle.
func (b *inMemoryEventBroker) Subscribe(subject string, handler func(EventStreamMessage)) (EventStreamSubscription, error) {
	b.mu.Lock()
	b.nextID++
	sub := &inMemoryBrokerSub{
		id:      b.nextID,
		broker:  b,
		subject: subject,
		handler: handler,
	}
	b.subscribers[sub.id] = sub
	hook := b.onSubscribe
	b.mu.Unlock()
	// Fire optional test hook outside lock to deterministically trigger pre-header races.
	if hook != nil {
		hook(subject)
	}
	return sub, nil
}

// Unsubscribe detaches one subscription handle from the test broker.
func (s *inMemoryBrokerSub) Unsubscribe() error {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	delete(s.broker.subscribers, s.id)
	return nil
}

// ActiveSubjects returns every currently subscribed NATS filter subject.
func (b *inMemoryEventBroker) ActiveSubjects() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.subscribers))
	for _, sub := range b.subscribers {
		out = append(out, sub.subject)
	}
	return out
}

// Publish dispatches msg to every subscriber whose filter matches msg.Subject under NATS rules.
func (b *inMemoryEventBroker) Publish(msg EventStreamMessage) {
	b.mu.Lock()
	targets := make([]func(EventStreamMessage), 0, len(b.subscribers))
	for _, sub := range b.subscribers {
		// Dispatch only to subscriptions whose NATS filter covers msg.Subject.
		if natsFilterMatches(sub.subject, msg.Subject) {
			targets = append(targets, sub.handler)
		}
	}
	b.mu.Unlock()
	for _, fn := range targets {
		fn(msg)
	}
}

// natsFilterMatches implements exact and trailing ">" NATS subject matching for test verification.
func natsFilterMatches(filter, subject string) bool {
	// Exact subject match succeeds immediately.
	if filter == subject {
		return true
	}
	// Trailing ".>" matches any concrete subject with one or more tokens after the prefix.
	if strings.HasSuffix(filter, ".>") {
		prefix := strings.TrimSuffix(filter, ">")
		return strings.HasPrefix(subject, prefix) && len(subject) > len(prefix)
	}
	return false
}

// mapEventServiceResolver resolves seeded workspace service slugs and UUIDs for SSE tests.
type mapEventServiceResolver struct {
	bySlug map[string]uuid.UUID
	byID   map[uuid.UUID]string
}

// newMapEventServiceResolver builds a static test service resolver.
func newMapEventServiceResolver(services map[string]uuid.UUID) *mapEventServiceResolver {
	bySlug := make(map[string]uuid.UUID, len(services))
	byID := make(map[uuid.UUID]string, len(services))
	for slug, id := range services {
		norm := strings.ToLower(slug)
		bySlug[norm] = id
		byID[id] = norm
	}
	return &mapEventServiceResolver{bySlug: bySlug, byID: byID}
}

// ResolveServiceIdentity resolves either a seeded slug or UUID string.
func (r *mapEventServiceResolver) ResolveServiceIdentity(_ context.Context, ref string) (uuid.UUID, string, error) {
	trimmed := strings.TrimSpace(ref)
	// Return canonical slug for direct non-nil UUID references when registered.
	if id, err := uuid.Parse(trimmed); err == nil && id != uuid.Nil {
		return id, r.byID[id], nil
	}
	lower := strings.ToLower(trimmed)
	id, ok := r.bySlug[lower]
	// Unknown service slugs fail closed rather than broadening subscriptions.
	if !ok {
		return uuid.Nil, "", ErrEventStreamScopeUnresolvable
	}
	return id, lower, nil
}

// eventStreamTokenAuthorizer is a thread-safe ExecutionTokenAuthorizer test double supporting live revocation.
type eventStreamTokenAuthorizer struct {
	mu      sync.Mutex
	byHash  map[string]*store.AuthorizedExecutionToken
	revoked map[uuid.UUID]bool
}

// newEventStreamTokenAuthorizer constructs a mutable authorizer for CachedExecutionTokenValidator tests.
func newEventStreamTokenAuthorizer() *eventStreamTokenAuthorizer {
	return &eventStreamTokenAuthorizer{
		byHash:  make(map[string]*store.AuthorizedExecutionToken),
		revoked: make(map[uuid.UUID]bool),
	}
}

// Add stores one active token under its SHA-256 hash.
func (a *eventStreamTokenAuthorizer) Add(plaintext string, authz *store.AuthorizedExecutionToken) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.byHash[auth.HashToken(plaintext)] = authz
}

// Revoke marks tokenID as revoked so future AuthorizeToken lookups reject both it and its children.
func (a *eventStreamTokenAuthorizer) Revoke(tokenID uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revoked[tokenID] = true
}

// AuthorizeToken mirrors Postgres single-JOIN child+parent revocation and expiry validation.
func (a *eventStreamTokenAuthorizer) AuthorizeToken(_ context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	authz, ok := a.byHash[tokenHash]
	// Unknown token digests map to ErrExecutionTokenNotFound.
	if !ok {
		return nil, store.ErrExecutionTokenNotFound
	}
	// Reject directly revoked tokens and substitute tokens whose parent was revoked.
	if a.revoked[authz.Token.ID] || (authz.Token.ParentTokenID != nil && a.revoked[*authz.Token.ParentTokenID]) {
		return nil, store.ErrExecutionTokenNotFound
	}
	copied := *authz
	return &copied, nil
}

// readSSELine blocks until one line is read from reader or returns an error on close/EOF.
func readSSELine(t *testing.T, reader *bufio.Reader) (string, error) {
	t.Helper()
	return reader.ReadString('\n')
}

// readNextSSEEnvelope parses one SSE event block and unmarshals its EventStreamEnvelope payload.
func readNextSSEEnvelope(t *testing.T, reader *bufio.Reader) (eventType string, env EventStreamEnvelope) {
	t.Helper()
	for {
		line, err := readSSELine(t, reader)
		// Any unexpected stream termination before receiving the frame fails the test immediately.
		if err != nil {
			t.Fatalf("failed reading SSE event line: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		// Ignore keepalive/readiness comments and emit once a complete event+data block finishes.
		if line == "" || strings.HasPrefix(line, ":") {
			// Return the parsed envelope once both event header and data JSON have been captured.
			if eventType != "" && env.ID != "" {
				return eventType, env
			}
			continue
		}
		// Capture the SSE event type header line.
		if strings.HasPrefix(line, "event: ") {
			eventType = strings.TrimPrefix(line, "event: ")
			continue
		}
		// Decode the single-line JSON SSE data envelope.
		if strings.HasPrefix(line, "data: ") {
			raw := strings.TrimPrefix(line, "data: ")
			// Corrupt JSON in an SSE data frame is a protocol violation.
			if err := json.Unmarshal([]byte(raw), &env); err != nil {
				t.Fatalf("unmarshal SSE envelope %q: %v", raw, err)
			}
		}
	}
}

// TestEventStreamOrgProjectSplitAndOutboundDenial proves a project-a token subscribes to
// github:push from org-github via webhook_buckets while failing closed on outbound github:* ops.
func TestEventStreamOrgProjectSplitAndOutboundDenial(t *testing.T) {
	accountID := uuid.New()
	projectABucketID := uuid.New()
	orgGithubBucketID := uuid.New()
	githubServiceID := uuid.New()

	authorizer := newEventStreamTokenAuthorizer()
	projectAToken := "fused-tok-project-a-org-github-split"
	authorizer.Add(projectAToken, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			PrincipalID:       uuid.New(),
			Name:              "project-a-worker",
			DefaultBucketID:   &projectABucketID,
			ServiceBuckets:    map[string]uuid.UUID{},
			WebhookBuckets:    map[string]uuid.UUID{"github": orgGithubBucketID},
			AllowedOperations: []string{"acme-billing:getInvoice"},
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	validator := auth.NewExecutionTokenValidator(authorizer)
	// Confirm outbound GitHub API calls stay strictly denied on this exact token identity.
	identity, err := validator.ValidateExecutionToken(context.Background(), projectAToken)
	if err != nil {
		t.Fatalf("validate project-a token: %v", err)
	}
	if identity.AllowsOperation("github:createIssue") || identity.AllowsOperation("github:getRepo") {
		t.Fatal("project-a token must NOT authorize outbound github:* API calls")
	}
	if !identity.AllowsOperation("acme-billing:getInvoice") || !identity.AllowsEvent("github:push") {
		t.Fatal("project-a token missing expected billing op or github:push event")
	}

	broker := newInMemoryEventBroker()
	resolver := newMapEventServiceResolver(map[string]uuid.UUID{"github": githubServiceID})
	handler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		Validator:         validator,
		ServiceResolver:   resolver,
		Broker:            broker,
		KeepaliveInterval: 5 * time.Second,
	})

	router := chi.NewRouter()
	MountEventStreamRoutes(router, handler)
	server := httptest.NewServer(router)
	defer server.Close()

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, server.URL+"/v1/events/stream", nil)
	if err != nil {
		t.Fatalf("build SSE request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+projectAToken)

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", resp.Header.Get("Content-Type"))
	}

	reader := bufio.NewReader(resp.Body)
	// Wait for the immediate ": connected" readiness frame before inspecting broker subscriptions.
	firstLine, err := readSSELine(t, reader)
	if err != nil || !strings.Contains(firstLine, ": connected") {
		t.Fatalf("initial SSE line = (%q, %v), want ': connected'", firstLine, err)
	}

	// Verify the exact NATS filter subject points to orgGithubBucketID (NOT projectABucketID).
	wantSubject, err := messaging.BuildBucketWebhookSubject(accountID, orgGithubBucketID, githubServiceID, "default", "push")
	if err != nil {
		t.Fatalf("build expected subject: %v", err)
	}
	activeSubs := broker.ActiveSubjects()
	if len(activeSubs) != 1 || activeSubs[0] != wantSubject {
		t.Fatalf("active NATS subjects = %v, want [%s]", activeSubs, wantSubject)
	}

	// Publish unauthorized deliveries (wrong bucket, wrong named webhook, wrong event) followed by the authorized delivery.
	wrongBucketSubj, _ := messaging.BuildBucketWebhookSubject(accountID, projectABucketID, githubServiceID, "default", "push")
	wrongHookSubj, _ := messaging.BuildBucketWebhookSubject(accountID, orgGithubBucketID, githubServiceID, "repo-b", "push")
	wrongEventSubj, _ := messaging.BuildBucketWebhookSubject(accountID, orgGithubBucketID, githubServiceID, "default", "issues")
	broker.Publish(EventStreamMessage{ID: "wrong-bucket", Subject: wrongBucketSubj, Data: []byte(`{"wrong":"bucket"}`)})
	broker.Publish(EventStreamMessage{ID: "wrong-hook", Subject: wrongHookSubj, Data: []byte(`{"wrong":"hook"}`)})
	broker.Publish(EventStreamMessage{ID: "wrong-event", Subject: wrongEventSubj, Data: []byte(`{"wrong":"event"}`)})
	broker.Publish(EventStreamMessage{ID: "evt-org-push-1", Subject: wantSubject, Data: []byte(`{"ref":"refs/heads/main"}`)})

	evType, env := readNextSSEEnvelope(t, reader)
	if evType != "push" || env.ID != "evt-org-push-1" || env.BucketID != orgGithubBucketID || env.ServiceSlug != "github" || env.WebhookName != "default" {
		t.Fatalf("unexpected SSE delivery: event=%q envelope=%#v", evType, env)
	}
	if !strings.Contains(string(env.Payload), "refs/heads/main") {
		t.Fatalf("unexpected SSE payload: %s", string(env.Payload))
	}
}

// TestEventStreamParentRevocationKillsActiveChildStreamImmediately verifies that revoking a root
// parent token immediately terminates a live SSE connection authenticated with its depth-1 substitute child.
func TestEventStreamParentRevocationKillsActiveChildStreamImmediately(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	githubServiceID := uuid.New()
	parentID := uuid.New()
	childID := uuid.New()

	authorizer := newEventStreamTokenAuthorizer()
	childPlaintext := "fused-sub-child-stream-token"
	authorizer.Add(childPlaintext, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                childID,
			ParentTokenID:     &parentID,
			PrincipalID:       uuid.New(),
			Name:              "agent-webhook-sub",
			DefaultBucketID:   &bucketID,
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	validator := auth.NewExecutionTokenValidator(authorizer)
	broker := newInMemoryEventBroker()
	resolver := newMapEventServiceResolver(map[string]uuid.UUID{"github": githubServiceID})
	handler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		Validator:         validator,
		ServiceResolver:   resolver,
		Broker:            broker,
		KeepaliveInterval: 10 * time.Second,
	})

	router := chi.NewRouter()
	MountEventStreamRoutes(router, handler)
	server := httptest.NewServer(router)
	defer server.Close()

	req, err := http.NewRequest(http.MethodGet, server.URL+"/v1/events/stream", nil)
	if err != nil {
		t.Fatalf("build child SSE request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+childPlaintext)

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("open child SSE stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("child SSE status = %d, want 200", resp.StatusCode)
	}

	reader := bufio.NewReader(resp.Body)
	firstLine, err := readSSELine(t, reader)
	if err != nil || !strings.Contains(firstLine, ": connected") {
		t.Fatalf("initial child SSE line = (%q, %v), want ': connected'", firstLine, err)
	}
	if got := handler.ActiveStreamCount(); got != 1 {
		t.Fatalf("ActiveStreamCount = %d, want 1", got)
	}

	// Revoke parent in persistence, evict validator cache, and invalidate active streams by parentID.
	eofCh := make(chan error, 1)
	go func() {
		_, readErr := io.ReadAll(reader)
		eofCh <- readErr
	}()

	authorizer.Revoke(parentID)
	validator.InvalidateToken(parentID)
	closed := handler.InvalidateToken(parentID)
	if closed != 1 {
		t.Fatalf("handler.InvalidateToken(parentID) = %d, want 1", closed)
	}

	// The live child SSE stream must close immediately on parent revocation.
	select {
	case readErr := <-eofCh:
		if readErr != nil {
			t.Fatalf("unexpected error while closing revoked SSE stream: %v", readErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("child SSE stream did not close immediately after parent token revocation")
	}

	// Reconnecting with the revoked parent's child token must fail closed with 401.
	reconnectReq, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/events/stream", nil)
	reconnectReq.Header.Set("Authorization", "Bearer "+childPlaintext)
	reconnectResp, err := server.Client().Do(reconnectReq)
	if err != nil {
		t.Fatalf("reconnect request error: %v", err)
	}
	defer reconnectResp.Body.Close()
	if reconnectResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reconnect after parent revocation status = %d, want 401", reconnectResp.StatusCode)
	}
}

// TestEventStreamClosesAutomaticallyAtMinTokenOrParentExpiry proves active SSE streams close
// automatically at min(ExpiresAt, ParentExpiresAt).
func TestEventStreamClosesAutomaticallyAtMinTokenOrParentExpiry(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()

	cases := []struct {
		name           string
		childOffset    time.Duration
		parentOffset   time.Duration
		withParentSlot bool
	}{
		{name: "child expires before parent", childOffset: 80 * time.Millisecond, parentOffset: time.Hour, withParentSlot: true},
		{name: "parent expires before child", childOffset: time.Hour, parentOffset: 80 * time.Millisecond, withParentSlot: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parentID := uuid.New()
			childExpiry := time.Now().UTC().Add(tc.childOffset)
			parentExpiry := time.Now().UTC().Add(tc.parentOffset)

			authorizer := newEventStreamTokenAuthorizer()
			tokenPlain := "fused-sub-expiry-" + uuid.NewString()
			tok := store.ExecutionToken{
				ID:                uuid.New(),
				PrincipalID:       uuid.New(),
				Name:              "expiring-stream",
				DefaultBucketID:   &bucketID,
				AllowedEvents:     []string{"github:push"},
				AllowedTransports: []string{auth.ExecutionTransportWebhooks},
				BindingMode:       store.ExecutionTokenBindingDynamic,
				ExpiresAt:         &childExpiry,
			}
			authz := &store.AuthorizedExecutionToken{Token: tok}
			if tc.withParentSlot {
				authz.Token.ParentTokenID = &parentID
				authz.ParentExpiresAt = &parentExpiry
			}
			authorizer.Add(tokenPlain, authz)

			handler := NewEventStreamHandler(EventStreamConfig{
				AccountID:         accountID,
				Validator:         auth.NewExecutionTokenValidator(authorizer),
				ServiceResolver:   newMapEventServiceResolver(map[string]uuid.UUID{"github": serviceID}),
				Broker:            newInMemoryEventBroker(),
				KeepaliveInterval: 10 * time.Second,
			})
			router := chi.NewRouter()
			MountEventStreamRoutes(router, handler)
			server := httptest.NewServer(router)
			defer server.Close()

			req, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/events/stream", nil)
			req.Header.Set("Authorization", "Bearer "+tokenPlain)
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatalf("open expiring SSE stream: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expiring stream initial status = %d, want 200", resp.StatusCode)
			}

			done := make(chan error, 1)
			go func() {
				_, readErr := io.ReadAll(resp.Body)
				done <- readErr
			}()

			// Stream must auto-close once the earlier of child/parent expiry fires.
			select {
			case readErr := <-done:
				if readErr != nil {
					t.Fatalf("stream read error on expiry close: %v", readErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("SSE stream failed to close at min(ExpiresAt, ParentExpiresAt)")
			}
		})
	}
}

// TestEventStreamRejectsUnauthorizedTransportEventsAndCredentials verifies fail-closed 401/403
// responses for missing "webhooks" transport, empty AllowedEvents, ungranted ?events=, and missing bearer auth.
func TestEventStreamRejectsUnauthorizedTransportEventsAndCredentials(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	githubServiceID := uuid.New()

	authorizer := newEventStreamTokenAuthorizer()
	noWebhooksTransportTok := "fused-tok-no-webhooks-transport"
	authorizer.Add(noWebhooksTransportTok, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			PrincipalID:       uuid.New(),
			Name:              "runtime-only",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"acme-billing:getInvoice"},
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	emptyEventsTok := "fused-tok-empty-events"
	authorizer.Add(emptyEventsTok, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			PrincipalID:       uuid.New(),
			Name:              "no-events",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"acme-billing:getInvoice"},
			AllowedEvents:     []string{},
			AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	validTok := "fused-tok-github-only"
	authorizer.Add(validTok, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			PrincipalID:       uuid.New(),
			Name:              "github-only",
			DefaultBucketID:   &bucketID,
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	handler := NewEventStreamHandler(EventStreamConfig{
		AccountID:       accountID,
		Validator:       auth.NewExecutionTokenValidator(authorizer),
		ServiceResolver: newMapEventServiceResolver(map[string]uuid.UUID{"github": githubServiceID}),
		Broker:          newInMemoryEventBroker(),
	})
	router := chi.NewRouter()
	MountEventStreamRoutes(router, handler)

	// 1. Missing Authorization header (even with X-API-Key) returns 401.
	noAuthReq := httptest.NewRequest(http.MethodGet, "/v1/events/stream", nil)
	noAuthReq.Header.Set("X-API-Key", "fsk_control_key")
	noAuthRec := httptest.NewRecorder()
	router.ServeHTTP(noAuthRec, noAuthReq)
	if noAuthRec.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d, want 401", noAuthRec.Code)
	}

	// 2. Unknown bearer token returns 401.
	badTokReq := httptest.NewRequest(http.MethodGet, "/v1/events/stream", nil)
	badTokReq.Header.Set("Authorization", "Bearer fused-tok-unknown")
	badTokRec := httptest.NewRecorder()
	router.ServeHTTP(badTokRec, badTokReq)
	if badTokRec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown bearer status = %d, want 401", badTokRec.Code)
	}

	// 3. Missing "webhooks" transport returns 403 webhook_transport_forbidden.
	noTransReq := httptest.NewRequest(http.MethodGet, "/v1/events/stream", nil)
	noTransReq.Header.Set("Authorization", "Bearer "+noWebhooksTransportTok)
	noTransRec := httptest.NewRecorder()
	router.ServeHTTP(noTransRec, noTransReq)
	if noTransRec.Code != http.StatusForbidden || !strings.Contains(noTransRec.Body.String(), "webhook_transport_forbidden") {
		t.Fatalf("missing webhooks transport status/body = %d / %s, want 403 webhook_transport_forbidden", noTransRec.Code, noTransRec.Body.String())
	}

	// 4. Empty AllowedEvents returns 403 webhook_events_forbidden.
	noEventsReq := httptest.NewRequest(http.MethodGet, "/v1/events/stream", nil)
	noEventsReq.Header.Set("Authorization", "Bearer "+emptyEventsTok)
	noEventsRec := httptest.NewRecorder()
	router.ServeHTTP(noEventsRec, noEventsReq)
	if noEventsRec.Code != http.StatusForbidden || !strings.Contains(noEventsRec.Body.String(), "webhook_events_forbidden") {
		t.Fatalf("empty allowed_events status/body = %d / %s, want 403 webhook_events_forbidden", noEventsRec.Code, noEventsRec.Body.String())
	}

	// 5. Requesting an unauthorized event via ?events= returns 403 without leaking allowed grants.
	wrongEvReq := httptest.NewRequest(http.MethodGet, "/v1/events/stream?events=stripe:invoice.paid", nil)
	wrongEvReq.Header.Set("Authorization", "Bearer "+validTok)
	wrongEvRec := httptest.NewRecorder()
	router.ServeHTTP(wrongEvRec, wrongEvReq)
	if wrongEvRec.Code != http.StatusForbidden || !strings.Contains(wrongEvRec.Body.String(), "webhook_event_forbidden") {
		t.Fatalf("ungranted ?events= status/body = %d / %s, want 403 webhook_event_forbidden", wrongEvRec.Code, wrongEvRec.Body.String())
	}
	if strings.Contains(wrongEvRec.Body.String(), "github:push") {
		t.Fatalf("403 response leaked token's AllowedEvents: %s", wrongEvRec.Body.String())
	}
}

// TestEventStreamNamedWebhookIsolationAndMultiSegmentWildcard verifies that a token scoped to
// github/repo-a:* receives multi-segment events from repo-a while staying isolated from repo-b.
func TestEventStreamNamedWebhookIsolationAndMultiSegmentWildcard(t *testing.T) {
	accountID := uuid.New()
	sharedBucketID := uuid.New()
	githubServiceID := uuid.New()

	authorizer := newEventStreamTokenAuthorizer()
	teamAToken := "fused-tok-team-a-repo-a-wild"
	authorizer.Add(teamAToken, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			PrincipalID:       uuid.New(),
			Name:              "team-a-stream",
			DefaultBucketID:   &sharedBucketID,
			AllowedEvents:     []string{"github/repo-a:*"},
			AllowedTransports: []string{auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	broker := newInMemoryEventBroker()
	handler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		Validator:         auth.NewExecutionTokenValidator(authorizer),
		ServiceResolver:   newMapEventServiceResolver(map[string]uuid.UUID{"github": githubServiceID}),
		Broker:            broker,
		KeepaliveInterval: 5 * time.Second,
	})
	router := chi.NewRouter()
	MountEventStreamRoutes(router, handler)
	server := httptest.NewServer(router)
	defer server.Close()

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, server.URL+"/v1/events/stream", nil)
	req.Header.Set("Authorization", "Bearer "+teamAToken)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("open team-a SSE stream: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	firstLine, err := readSSELine(t, reader)
	if err != nil || !strings.Contains(firstLine, ": connected") {
		t.Fatalf("initial SSE line = (%q, %v), want ': connected'", firstLine, err)
	}

	// Verify NATS subscription filter uses trailing ">" strictly under repo-a.
	wantFilter, err := messaging.BuildBucketWebhookFilterSubject(accountID, sharedBucketID, githubServiceID, "repo-a", "*")
	if err != nil {
		t.Fatalf("build repo-a filter: %v", err)
	}
	activeSubs := broker.ActiveSubjects()
	if len(activeSubs) != 1 || activeSubs[0] != wantFilter {
		t.Fatalf("active subjects = %v, want [%s]", activeSubs, wantFilter)
	}

	// Publish to repo-b (must be ignored) and multi-segment event to repo-a (must be delivered).
	repoBSubj, _ := messaging.BuildBucketWebhookSubject(accountID, sharedBucketID, githubServiceID, "repo-b", "pull_request.opened")
	repoASubj, _ := messaging.BuildBucketWebhookSubject(accountID, sharedBucketID, githubServiceID, "repo-a", "charge.dispute.created")
	broker.Publish(EventStreamMessage{ID: "team-b-evt", Subject: repoBSubj, Data: []byte(`{"team":"b"}`)})
	broker.Publish(EventStreamMessage{ID: "team-a-evt", Subject: repoASubj, Data: []byte(`{"team":"a"}`)})

	evType, env := readNextSSEEnvelope(t, reader)
	if evType != "charge.dispute.created" || env.ID != "team-a-evt" || env.WebhookName != "repo-a" {
		t.Fatalf("unexpected delivery: event=%q envelope=%#v", evType, env)
	}
}

// TestEventStreamDirectRevocationAndDefenseInDepthDrop verifies direct root token revocation
// closes an active SSE stream immediately and out-of-scope broker frames are dropped fail-closed.
func TestEventStreamDirectRevocationAndDefenseInDepthDrop(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	rootID := uuid.New()

	authorizer := newEventStreamTokenAuthorizer()
	rootToken := "fused-tok-root-direct-revoke"
	authorizer.Add(rootToken, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                rootID,
			PrincipalID:       uuid.New(),
			Name:              "root-stream",
			DefaultBucketID:   &bucketID,
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	broker := newInMemoryEventBroker()
	handler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		Validator:         auth.NewExecutionTokenValidator(authorizer),
		ServiceResolver:   newMapEventServiceResolver(map[string]uuid.UUID{"github": serviceID}),
		Broker:            broker,
		KeepaliveInterval: 10 * time.Second,
	})
	router := chi.NewRouter()
	MountEventStreamRoutes(router, handler)
	server := httptest.NewServer(router)
	defer server.Close()

	req, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/events/stream", nil)
	req.Header.Set("Authorization", "Bearer "+rootToken)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("open root SSE stream: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	firstLine, err := readSSELine(t, reader)
	if err != nil || !strings.Contains(firstLine, ": connected") {
		t.Fatalf("initial SSE line = (%q, %v), want ': connected'", firstLine, err)
	}

	// Verify defense-in-depth writer drops an unauthorized event even if invoked directly, while emitting an authorized event.
	straySubject, _ := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "issues")
	validSubject, _ := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "push")
	broker.mu.Lock()
	for _, sub := range broker.subscribers {
		sub.handler(EventStreamMessage{ID: "stray-evt", Subject: straySubject, Data: []byte(`{"leak":true}`)})
	}
	broker.mu.Unlock()
	broker.Publish(EventStreamMessage{ID: "valid-evt", Subject: validSubject, Data: []byte(`{"ok":true}`)})

	evType, env := readNextSSEEnvelope(t, reader)
	if evType != "push" || env.ID != "valid-evt" {
		t.Fatalf("expected stray frame dropped and valid-evt delivered, got event=%q env=%#v", evType, env)
	}

	// Direct revocation of the root token must close the live SSE connection immediately.
	eofCh := make(chan error, 1)
	go func() {
		_, readErr := io.ReadAll(reader)
		eofCh <- readErr
	}()
	if closed := handler.InvalidateToken(rootID); closed != 1 {
		t.Fatalf("handler.InvalidateToken(rootID) = %d, want 1", closed)
	}
	select {
	case readErr := <-eofCh:
		if readErr != nil {
			t.Fatalf("unexpected error closing directly revoked stream: %v", readErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("root SSE stream did not close immediately on InvalidateToken(rootID)")
	}
}

// TestEventStreamDropsPreBufferedFramesOnRevocationAndExpiry deterministically verifies that
// serveSSELoop never delivers pre-buffered messages once streamCtx is canceled or expiryCh has fired.
func TestEventStreamDropsPreBufferedFramesOnRevocationAndExpiry(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	validSubj, err := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "push")
	if err != nil {
		t.Fatalf("build subject: %v", err)
	}
	scopeIndex := map[eventScopeKey]*authorizedEventScope{
		{bucketID: bucketID, serviceID: serviceID, webhookName: "default"}: {
			serviceSlug: "github",
			exactEvents: map[string]struct{}{"push": {}},
		},
	}
	handler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		KeepaliveInterval: time.Hour,
	})

	// Repeat 50 times to defeat Go's pseudo-random select scheduling deterministically.
	for i := 0; i < 50; i++ {
		// Subcase A: revoked (canceled streamCtx) with pre-buffered messages ready in msgCh.
		revokedCtx, cancel := context.WithCancel(context.Background())
		cancel()
		msgCh := make(chan EventStreamMessage, 4)
		msgCh <- EventStreamMessage{ID: "buffered-after-revoke", Subject: validSubj, Data: []byte(`{"secret":"must-not-send"}`)}
		rec := httptest.NewRecorder()
		handler.serveSSELoop(revokedCtx, rec, rec, msgCh, scopeIndex, "", "", nil, nil)
		// No data frame may ever escape after streamCtx cancellation.
		if strings.Contains(rec.Body.String(), "data:") {
			t.Fatalf("iteration %d: delivered buffered SSE frame after revocation: %s", i, rec.Body.String())
		}

		// Subcase B: expired (ready expiryCh + elapsed deadline) with pre-buffered messages ready in msgCh.
		expiredCh := make(chan time.Time, 1)
		past := time.Now().UTC().Add(-time.Second)
		expiredCh <- past
		msgChExp := make(chan EventStreamMessage, 4)
		msgChExp <- EventStreamMessage{ID: "buffered-after-expiry", Subject: validSubj, Data: []byte(`{"secret":"must-not-send"}`)}
		recExp := httptest.NewRecorder()
		handler.serveSSELoop(context.Background(), recExp, recExp, msgChExp, scopeIndex, "", "", expiredCh, &past)
		// No data frame may ever escape after token/parent expiry.
		if strings.Contains(recExp.Body.String(), "data:") {
			t.Fatalf("iteration %d: delivered buffered SSE frame after expiry: %s", i, recExp.Body.String())
		}
	}
}

// TestEventStreamPreHeaderInvalidationReturns401 proves that a token revocation racing
// Subscribe before HTTP 200 SSE headers are written fails closed with 401 and cleans up subscriptions.
func TestEventStreamPreHeaderInvalidationReturns401(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	tokenID := uuid.New()

	authorizer := newEventStreamTokenAuthorizer()
	rawToken := "fused-tok-preheader-race"
	authorizer.Add(rawToken, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                tokenID,
			PrincipalID:       uuid.New(),
			Name:              "preheader-race",
			DefaultBucketID:   &bucketID,
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	broker := newInMemoryEventBroker()
	var handler *EventStreamHandler
	// Trigger token invalidation inside Subscribe right before ServeHTTP writes HTTP 200 SSE headers.
	broker.onSubscribe = func(_ string) {
		handler.InvalidateToken(tokenID)
	}
	handler = NewEventStreamHandler(EventStreamConfig{
		AccountID:       accountID,
		Validator:       auth.NewExecutionTokenValidator(authorizer),
		ServiceResolver: newMapEventServiceResolver(map[string]uuid.UUID{"github": serviceID}),
		Broker:          broker,
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/events/stream", nil)
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	// Pre-header invalidation must produce 401 JSON (never HTTP 200 text/event-stream) and detach cleanly.
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "invalid_execution_token") {
		t.Fatalf("pre-header invalidation status/body = %d / %s, want 401 invalid_execution_token", rec.Code, rec.Body.String())
	}
	if len(broker.ActiveSubjects()) != 0 || handler.ActiveStreamCount() != 0 {
		t.Fatalf("expected zero leaked subs/streams, got subs=%d streams=%d", len(broker.ActiveSubjects()), handler.ActiveStreamCount())
	}
}

// TestEventStreamSanitizeSSEFieldAndEmptyIDFallback verifies all ASCII control bytes are stripped
// and empty/control-only message IDs fall back to a valid generated UUID.
func TestEventStreamSanitizeSSEFieldAndEmptyIDFallback(t *testing.T) {
	// Control characters including NUL, TAB, CR, LF, ESC, and DEL must all be stripped cleanly.
	got := sanitizeSSEField("  evt\x00-\t1\r\n\x1b[31m\x7f  ")
	if got != "evt-1[31m" {
		t.Fatalf("sanitizeSSEField() = %q, want %q", got, "evt-1[31m")
	}

	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	subj, _ := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "push")
	scopeIndex := map[eventScopeKey]*authorizedEventScope{
		{bucketID: bucketID, serviceID: serviceID, webhookName: "default"}: {
			serviceSlug: "github",
			exactEvents: map[string]struct{}{"push": {}},
		},
	}
	handler := NewEventStreamHandler(EventStreamConfig{AccountID: accountID})
	rec := httptest.NewRecorder()
	ok := handler.writeSSEMessage(rec, rec, scopeIndex, "", "", EventStreamMessage{
		ID:      "\x00\r\n\t\x1b\x7f",
		Subject: subj,
		Data:    []byte(`{"ok":true}`),
	})
	if !ok {
		t.Fatal("writeSSEMessage returned false")
	}
	// Verify the emitted id: line and JSON envelope carry a valid non-empty UUID fallback.
	var parsedID string
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "id: ") {
			parsedID = strings.TrimPrefix(line, "id: ")
		}
	}
	if _, err := uuid.Parse(parsedID); err != nil {
		t.Fatalf("expected fallback UUID on control-only msg.ID, got %q (%v)", parsedID, err)
	}
}

// TestResolveExactWebhookBucketRejectsConflictingMixedCaseKeys ensures conflicting mixed-case
// duplicate keys in webhook_buckets fail closed deterministically regardless of map iteration order.
func TestResolveExactWebhookBucketRejectsConflictingMixedCaseKeys(t *testing.T) {
	serviceID := uuid.New()
	bucketA, bucketB := uuid.New(), uuid.New()

	// Repeat 50 iterations to defeat randomized Go map iteration order.
	for i := 0; i < 50; i++ {
		_, err := resolveExactWebhookBucket(nil, map[string]uuid.UUID{
			"GitHub": bucketA,
			"github": bucketB,
		}, serviceID, "github")
		if err != ErrEventStreamScopeUnresolvable {
			t.Fatalf("iteration %d: conflicting mixed-case slug keys err = %v, want ErrEventStreamScopeUnresolvable", i, err)
		}

		_, err = resolveExactWebhookBucket(nil, map[string]uuid.UUID{
			strings.ToUpper(serviceID.String()): bucketA,
			strings.ToLower(serviceID.String()): bucketB,
		}, serviceID, "github")
		if err != ErrEventStreamScopeUnresolvable {
			t.Fatalf("iteration %d: conflicting mixed-case UUID keys err = %v, want ErrEventStreamScopeUnresolvable", i, err)
		}
	}
}

// TestEventStreamServiceBucketsExcludedAndWildcardDedupAndQueryLimit verifies that ServiceBuckets
// never satisfies webhook bucket resolution, wildcard+exact queries deduplicate cleanly, and oversized
// ?events= filters bail out with 400.
func TestEventStreamServiceBucketsExcludedAndWildcardDedupAndQueryLimit(t *testing.T) {
	accountID := uuid.New()
	defaultBucketID := uuid.New()
	outboundOnlyBucketID := uuid.New()
	githubServiceID := uuid.New()

	authorizer := newEventStreamTokenAuthorizer()
	// Token 1: nil DefaultBucketID, ServiceBuckets has github, WebhookBuckets is empty -> MUST fail 403.
	serviceBucketsOnlyTok := "fused-tok-service-buckets-only"
	authorizer.Add(serviceBucketsOnlyTok, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			PrincipalID:       uuid.New(),
			Name:              "service-buckets-only",
			DefaultBucketID:   nil,
			ServiceBuckets:    map[string]uuid.UUID{"github": outboundOnlyBucketID},
			WebhookBuckets:    map[string]uuid.UUID{},
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	// Token 2: DefaultBucketID set, ServiceBuckets overrides github to outboundOnlyBucketID, WebhookBuckets empty,
	// AllowedEvents grants github:* -> MUST subscribe to defaultBucketID (NOT outboundOnlyBucketID) and dedupe wildcard+exact.
	wildTok := "fused-tok-wildcard-dedup"
	authorizer.Add(wildTok, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			PrincipalID:       uuid.New(),
			Name:              "wildcard-dedup",
			DefaultBucketID:   &defaultBucketID,
			ServiceBuckets:    map[string]uuid.UUID{"github": outboundOnlyBucketID},
			WebhookBuckets:    map[string]uuid.UUID{},
			AllowedEvents:     []string{"github:*"},
			AllowedTransports: []string{auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	broker := newInMemoryEventBroker()
	handler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		Validator:         auth.NewExecutionTokenValidator(authorizer),
		ServiceResolver:   newMapEventServiceResolver(map[string]uuid.UUID{"github": githubServiceID}),
		Broker:            broker,
		KeepaliveInterval: 5 * time.Second,
	})
	router := chi.NewRouter()
	MountEventStreamRoutes(router, handler)

	// 1. ServiceBuckets alone cannot satisfy inbound webhook bucket resolution (returns 403).
	reqSvcOnly := httptest.NewRequest(http.MethodGet, "/v1/events/stream", nil)
	reqSvcOnly.Header.Set("Authorization", "Bearer "+serviceBucketsOnlyTok)
	recSvcOnly := httptest.NewRecorder()
	router.ServeHTTP(recSvcOnly, reqSvcOnly)
	if recSvcOnly.Code != http.StatusForbidden || !strings.Contains(recSvcOnly.Body.String(), "webhook_scope_unresolvable") {
		t.Fatalf("service_buckets-only status/body = %d / %s, want 403 webhook_scope_unresolvable", recSvcOnly.Code, recSvcOnly.Body.String())
	}

	// 2. Oversized ?events= (> maxEventStreamFilterCount) fails fast with 400 invalid_event_filter.
	tooMany := strings.Repeat("github:push,", maxEventStreamFilterCount+5)
	reqTooMany := httptest.NewRequest(http.MethodGet, "/v1/events/stream?events="+tooMany, nil)
	reqTooMany.Header.Set("Authorization", "Bearer "+wildTok)
	recTooMany := httptest.NewRecorder()
	router.ServeHTTP(recTooMany, reqTooMany)
	if recTooMany.Code != http.StatusBadRequest || !strings.Contains(recTooMany.Body.String(), "invalid_event_filter") {
		t.Fatalf("oversized ?events= status/body = %d / %s, want 400 invalid_event_filter", recTooMany.Code, recTooMany.Body.String())
	}

	// 3. ?events=github:*,github:push deduplicates to ONE wildcard subscription on defaultBucketID (never outboundOnlyBucketID).
	server := httptest.NewServer(router)
	defer server.Close()
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reqWild, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, server.URL+"/v1/events/stream?events=github:*,github:push", nil)
	reqWild.Header.Set("Authorization", "Bearer "+wildTok)
	resp, err := server.Client().Do(reqWild)
	if err != nil {
		t.Fatalf("open wildcard dedup SSE stream: %v", err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	firstLine, err := readSSELine(t, reader)
	if err != nil || !strings.Contains(firstLine, ": connected") {
		t.Fatalf("initial SSE line = (%q, %v), want ': connected'", firstLine, err)
	}

	wantWildSubj, _ := messaging.BuildBucketWebhookFilterSubject(accountID, defaultBucketID, githubServiceID, "default", "*")
	activeSubs := broker.ActiveSubjects()
	// Wildcard covers exact "github:push", so exactly ONE broker subscription on defaultBucketID must exist.
	if len(activeSubs) != 1 || activeSubs[0] != wantWildSubj {
		t.Fatalf("active subjects = %v, want single deduplicated [%s]", activeSubs, wantWildSubj)
	}

	// Publish one push event and one sentinel event: if deduplication failed, push would arrive twice before sentinel.
	pushSubj, _ := messaging.BuildBucketWebhookSubject(accountID, defaultBucketID, githubServiceID, "default", "push")
	sentinelSubj, _ := messaging.BuildBucketWebhookSubject(accountID, defaultBucketID, githubServiceID, "default", "release.published")
	broker.Publish(EventStreamMessage{ID: "evt-push-once", Subject: pushSubj, Data: []byte(`{"n":1}`)})
	broker.Publish(EventStreamMessage{ID: "evt-sentinel", Subject: sentinelSubj, Data: []byte(`{"n":2}`)})

	ev1, env1 := readNextSSEEnvelope(t, reader)
	ev2, env2 := readNextSSEEnvelope(t, reader)
	if ev1 != "push" || env1.ID != "evt-push-once" || ev2 != "release.published" || env2.ID != "evt-sentinel" {
		t.Fatalf("duplicate or unexpected frames: first=(%q,%q) second=(%q,%q)", ev1, env1.ID, ev2, env2.ID)
	}
}

// TestEventStreamHandlerClearsWriteTimeoutForAcceptedSSE proves an accepted GET /v1/events/stream
// clears http.Server.WriteTimeout via ResponseController so long-lived streams deliver frames past WriteTimeout.
func TestEventStreamHandlerClearsWriteTimeoutForAcceptedSSE(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	githubServiceID := uuid.New()
	tokenID := uuid.New()
	rawToken := "fused-tok-sse-writetimeout"

	authorizer := newEventStreamTokenAuthorizer()
	authorizer.Add(rawToken, &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                tokenID,
			PrincipalID:       uuid.New(),
			Name:              "sse-long-lived",
			DefaultBucketID:   &bucketID,
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	})

	broker := newInMemoryEventBroker()
	handler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		Validator:         auth.NewExecutionTokenValidator(authorizer),
		ServiceResolver:   newMapEventServiceResolver(map[string]uuid.UUID{"github": githubServiceID}),
		Broker:            broker,
		KeepaliveInterval: 5 * time.Second,
	})
	router := chi.NewRouter()
	MountEventStreamRoutes(router, handler)

	// Configure a short 50ms WriteTimeout mirroring production's http.Server.WriteTimeout (60s).
	srv := httptest.NewUnstartedServer(router)
	srv.Config.WriteTimeout = 50 * time.Millisecond
	srv.Start()
	defer srv.Close()

	reqCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, srv.URL+"/v1/events/stream", nil)
	// Abort setup if HTTP request construction fails.
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+rawToken)
	resp, err := srv.Client().Do(req)
	// Opening the SSE stream must succeed cleanly under a short server WriteTimeout.
	if err != nil {
		t.Fatalf("GET /v1/events/stream failed: %v", err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	firstLine, err := readSSELine(t, reader)
	// Server must immediately flush the readiness comment after clearing WriteTimeout.
	if err != nil || !strings.Contains(firstLine, ": connected") {
		t.Fatalf("initial SSE line = (%q, %v), want ': connected'", firstLine, err)
	}

	// Wait well past the 50ms WriteTimeout before publishing to prove the connection stays open.
	time.Sleep(120 * time.Millisecond)

	pushSubj, err := messaging.BuildBucketWebhookSubject(accountID, bucketID, githubServiceID, "default", "push")
	// Abort if subject construction fails unexpectedly.
	if err != nil {
		t.Fatalf("BuildBucketWebhookSubject: %v", err)
	}
	broker.Publish(EventStreamMessage{
		ID:         "evt-after-timeout",
		Subject:    pushSubj,
		Data:       []byte(`{"after_timeout":true}`),
		ReceivedAt: time.Now().UTC(),
	})

	eventName, env := readNextSSEEnvelope(t, reader)
	// Accepted SSE stream must deliver frames cleanly after WriteTimeout has elapsed.
	if eventName != "push" || env.ID != "evt-after-timeout" || !strings.Contains(string(env.Payload), `"after_timeout":true`) {
		t.Fatalf("post-WriteTimeout SSE frame = (%q, %+v), want push/evt-after-timeout", eventName, env)
	}
}
