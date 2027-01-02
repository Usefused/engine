package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
)

// fakeWebhookHydrateStore simulates PostgreSQL hydration claims, cursor CAS commits,
// and reconnect-required transitions in memory.
type fakeWebhookHydrateStore struct {
	mu                sync.Mutex
	pendingClaims     []store.WebhookHydrationClaim
	completedCommits  []cursorCommitRecord
	reconnectCalls    []reconnectRecord
	commitApplied     bool
	claimErr          error
	commitErr         error
	claimCount        int
	onClaimSignalChan chan struct{}
}

// cursorCommitRecord captures one CompleteWebhookHydrationCursor call for test assertions.
type cursorCommitRecord struct {
	SubscriptionID uuid.UUID
	LeaseOwner     string
	State          map[string]any
	MorePages      bool
}

// reconnectRecord captures one MarkConnectionWebhookSubscriptionsReconnectRequired call.
type reconnectRecord struct {
	ConnectionID uuid.UUID
	ErrorCode    string
}

// newFakeWebhookHydrateStore constructs a default-accepting hydration store double.
func newFakeWebhookHydrateStore(claims ...store.WebhookHydrationClaim) *fakeWebhookHydrateStore {
	return &fakeWebhookHydrateStore{
		pendingClaims: claims,
		commitApplied: true,
	}
}

// ClaimPendingWebhookHydrations leases up to limit queued claims once per pass.
func (s *fakeWebhookHydrateStore) ClaimPendingWebhookHydrations(_ context.Context, _ string, _, _ time.Time, limit int) ([]store.WebhookHydrationClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimCount++
	// Notify async wake tests whenever a claim attempt occurs.
	if s.onClaimSignalChan != nil {
		select {
		case s.onClaimSignalChan <- struct{}{}:
		default:
		}
	}
	// Surface injected claim errors without modifying queued claims.
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	if len(s.pendingClaims) == 0 {
		return nil, nil
	}
	take := len(s.pendingClaims)
	// Respect caller batch limit exactly like SQL LIMIT.
	if take > limit {
		take = limit
	}
	out := append([]store.WebhookHydrationClaim(nil), s.pendingClaims[:take]...)
	s.pendingClaims = s.pendingClaims[take:]
	return out, nil
}

// CompleteWebhookHydrationCursor records the durable cursor commit and returns configured CAS status.
func (s *fakeWebhookHydrateStore) CompleteWebhookHydrationCursor(_ context.Context, id uuid.UUID, leaseOwner string, state json.RawMessage, morePages bool, _ time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Propagate injected commit errors before recording a commit.
	if s.commitErr != nil {
		return false, s.commitErr
	}
	decoded := make(map[string]any)
	_ = json.Unmarshal(state, &decoded)
	s.completedCommits = append(s.completedCommits, cursorCommitRecord{
		SubscriptionID: id,
		LeaseOwner:     leaseOwner,
		State:          decoded,
		MorePages:      morePages,
	})
	return s.commitApplied, nil
}

// MarkConnectionWebhookSubscriptionsReconnectRequired records reconnect transitions for revoked OAuth grants.
func (s *fakeWebhookHydrateStore) MarkConnectionWebhookSubscriptionsReconnectRequired(_ context.Context, connectionID uuid.UUID, errorCode string, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconnectCalls = append(s.reconnectCalls, reconnectRecord{
		ConnectionID: connectionID,
		ErrorCode:    errorCode,
	})
	return 1, nil
}

// fakeHydrateExecutor scripts sequential provider responses and records resolved operation parameters.
type fakeHydrateExecutor struct {
	mu        sync.Mutex
	calls     []hydrateExecCall
	responses []hydrateExecResponse
}

// hydrateExecCall captures one ExecuteHydrateOperation invocation.
type hydrateExecCall struct {
	OperationID string
	Params      map[string]any
}

// hydrateExecResponse defines one scripted provider HTTP response.
type hydrateExecResponse struct {
	StatusCode int
	Body       string
	Err        error
}

// ExecuteHydrateOperation returns the next scripted response while cloning params for later inspection.
func (e *fakeHydrateExecutor) ExecuteHydrateOperation(
	_ context.Context,
	_ store.BucketWebhook,
	_ store.WebhookSubscription,
	operationID string,
	params map[string]any,
) (int, json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	copied := make(map[string]any, len(params))
	for k, v := range params {
		copied[k] = v
	}
	e.calls = append(e.calls, hydrateExecCall{OperationID: operationID, Params: copied})
	// Fail explicitly if the worker issues more calls than scripted by the test.
	if len(e.responses) == 0 {
		return http.StatusInternalServerError, nil, errors.New("unexpected extra hydrate call")
	}
	resp := e.responses[0]
	e.responses = e.responses[1:]
	return resp.StatusCode, json.RawMessage(resp.Body), resp.Err
}

// publishedHydrateEvent records one event emitted by WebhookHydrateWorker.
type publishedHydrateEvent struct {
	EventName    string
	ConnectionID uuid.UUID
	UserRef      string
	ChannelID    string
	Payload      json.RawMessage
}

// manualHydrateTicker gives scheduler tests full control over fallback timer ticks.
type manualHydrateTicker struct {
	ch chan time.Time
}

// Chan returns the manually controlled tick channel.
func (t *manualHydrateTicker) Chan() <-chan time.Time { return t.ch }

// Stop satisfies WebhookHydrateTicker without closing the test channel prematurely.
func (t *manualHydrateTicker) Stop() {}

// buildDriveHydrationClaim constructs a realistic Google Drive drive.changes.list hydration claim.
func buildDriveHydrationClaim(deliveryMode webhooklifecycle.HydrateDeliveryMode, maxPages int, initialPageToken string) store.WebhookHydrationClaim {
	connID := uuid.New()
	webhookID := uuid.New()
	serviceID := uuid.New()
	return store.WebhookHydrationClaim{
		Subscription: store.WebhookSubscription{
			ID:               uuid.New(),
			WebhookID:        webhookID,
			ServiceID:        serviceID,
			AuthConnectionID: &connID,
			UserRef:          "user-drive-1",
			Scope:            webhooklifecycle.ScopeConnection,
			Status:           store.WebhookSubscriptionStatusActive,
			ChannelID:        "chan-drive-1",
			State:            json.RawMessage(`{"page_token":"` + initialPageToken + `"}`),
		},
		Webhook: store.BucketWebhook{
			ID:               webhookID,
			AccountID:        uuid.New(),
			BucketID:         uuid.New(),
			ServiceID:        serviceID,
			ServiceVersionID: uuid.New(),
			Name:             "docs-webhooks",
			Slug:             "drive-slug",
			ManagedConfig: &store.WebhookManagedConfig{
				Events: []string{"change"},
				Params: map[string]any{
					"includeItemsFromAllDrives": true,
				},
			},
			LifecyclePolicy: &webhooklifecycle.Config{
				Version: webhooklifecycle.Version,
				Scope:   webhooklifecycle.ScopeConnection,
				Inputs: []webhooklifecycle.InputField{
					{Name: "includeItemsFromAllDrives", Type: webhooklifecycle.InputFieldTypeBoolean, Default: false},
					{Name: "supportsAllDrives", Type: webhooklifecycle.InputFieldTypeBoolean, Default: true},
				},
				Register: webhooklifecycle.OperationStep{OperationID: "drive.changes.watch"},
				Hydrate: &webhooklifecycle.HydrateConfig{
					Step: webhooklifecycle.OperationStep{
						OperationID: "drive.changes.list",
						Bindings: []webhooklifecycle.ParameterBinding{
							{Location: webhooklifecycle.BindingLocationQuery, Name: "pageToken", Value: "${webhook.state.page_token}"},
							{Location: webhooklifecycle.BindingLocationQuery, Name: "includeItemsFromAllDrives", Value: "${webhook.params.includeItemsFromAllDrives}"},
							{Location: webhooklifecycle.BindingLocationQuery, Name: "supportsAllDrives", Value: "${webhook.params.supportsAllDrives}"},
							{Location: webhooklifecycle.BindingLocationQuery, Name: "fields", Value: "nextPageToken,newStartPageToken,changes"},
						},
					},
					ItemsPath:         "changes",
					NextPageTokenPath: "nextPageToken",
					PageTokenBinding:  "pageToken",
					NewCursorPath:     "newStartPageToken",
					CursorStateKey:    "page_token",
					MaxPagesPerPing:   maxPages,
					DeliveryMode:      deliveryMode,
					EventNamePath:     "changeType",
					FallbackEventName: "change",
				},
			},
		},
	}
}

// TestWebhookHydrateWorker_MultiPageFanOutAdvancesDurableCursor verifies multi-page
// drive.changes.list hydration, managed param + default resolution, fan-out attribution,
// and final durable cursor commit to newStartPageToken.
func TestWebhookHydrateWorker_MultiPageFanOutAdvancesDurableCursor(t *testing.T) {
	claim := buildDriveHydrationClaim(webhooklifecycle.HydrateFanOut, 5, "tok-1")
	hydrateStore := newFakeWebhookHydrateStore(claim)
	executor := &fakeHydrateExecutor{
		responses: []hydrateExecResponse{
			{
				StatusCode: http.StatusOK,
				Body: `{
					"nextPageToken": "tok-2",
					"changes": [
						{"changeType": "file", "fileId": "file-1"},
						{"fileId": "file-2"}
					]
				}`,
			},
			{
				StatusCode: http.StatusOK,
				Body: `{
					"newStartPageToken": "tok-3",
					"changes": [
						{"changeType": "drive", "fileId": "file-3"}
					]
				}`,
			},
		},
	}

	var published []publishedHydrateEvent
	worker, err := NewWebhookHydrateWorker(hydrateStore, executor, WebhookHydrateOptions{
		WorkerCount: 1,
		LeaseOwner:  "hydrate-test-owner",
		Publisher: func(_ context.Context, _ store.BucketWebhook, sub store.WebhookSubscription, eventName string, payload json.RawMessage) error {
			var connID uuid.UUID
			// Extract connection ID when subscription is connection-scoped.
			if sub.AuthConnectionID != nil {
				connID = *sub.AuthConnectionID
			}
			published = append(published, publishedHydrateEvent{
				EventName:    eventName,
				ConnectionID: connID,
				UserRef:      sub.UserRef,
				ChannelID:    sub.ChannelID,
				Payload:      payload,
			})
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWebhookHydrateWorker() error = %v", err)
	}

	summary, err := worker.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if summary.Claimed != 1 || summary.Processed != 1 || summary.PagesFetched != 2 || summary.EventsPublished != 3 || summary.MorePagesQueued != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if len(executor.calls) != 2 {
		t.Fatalf("expected 2 provider calls, got %d", len(executor.calls))
	}
	// Verify page 1 resolved managed param override + lifecycle default + initial cursor.
	if executor.calls[0].OperationID != "drive.changes.list" ||
		executor.calls[0].Params["pageToken"] != "tok-1" ||
		executor.calls[0].Params["includeItemsFromAllDrives"] != true ||
		executor.calls[0].Params["supportsAllDrives"] != true {
		t.Fatalf("unexpected page 1 params: %#v", executor.calls[0].Params)
	}
	// Verify page 2 received nextPageToken from page 1.
	if executor.calls[1].Params["pageToken"] != "tok-2" {
		t.Fatalf("page 2 pageToken = %v, want tok-2", executor.calls[1].Params["pageToken"])
	}
	// Verify fan-out event names (EventNamePath with FallbackEventName) and attribution.
	if len(published) != 3 {
		t.Fatalf("expected 3 published events, got %d", len(published))
	}
	if published[0].EventName != "file" || published[1].EventName != "change" || published[2].EventName != "drive" {
		t.Fatalf("unexpected event names: %q, %q, %q", published[0].EventName, published[1].EventName, published[2].EventName)
	}
	for _, ev := range published {
		if ev.ConnectionID != *claim.Subscription.AuthConnectionID || ev.UserRef != "user-drive-1" || ev.ChannelID != "chan-drive-1" {
			t.Fatalf("unexpected event attribution: %+v", ev)
		}
	}
	// Verify durable cursor committed once with newStartPageToken and morePages=false.
	if len(hydrateStore.completedCommits) != 1 {
		t.Fatalf("expected 1 cursor commit, got %d", len(hydrateStore.completedCommits))
	}
	commit := hydrateStore.completedCommits[0]
	if commit.LeaseOwner != "hydrate-test-owner" || commit.MorePages || commit.State["page_token"] != "tok-3" {
		t.Fatalf("unexpected cursor commit: %+v", commit)
	}
}

// TestWebhookHydrateWorker_MaxPagesPerPingQueuesContinuation verifies bounded paging stops
// after max_pages_per_ping and sets morePages=true so hydrate_pending stays true.
func TestWebhookHydrateWorker_MaxPagesPerPingQueuesContinuation(t *testing.T) {
	claim := buildDriveHydrationClaim(webhooklifecycle.HydrateFanOut, 2, "page-1")
	hydrateStore := newFakeWebhookHydrateStore(claim)
	executor := &fakeHydrateExecutor{
		responses: []hydrateExecResponse{
			{StatusCode: http.StatusOK, Body: `{"nextPageToken":"page-2","changes":[{"fileId":"f1"}]}`},
			{StatusCode: http.StatusOK, Body: `{"nextPageToken":"page-3","changes":[{"fileId":"f2"}]}`},
			{StatusCode: http.StatusOK, Body: `{"newStartPageToken":"page-4","changes":[{"fileId":"f3"}]}`},
		},
	}

	publishedCount := 0
	worker, err := NewWebhookHydrateWorker(hydrateStore, executor, WebhookHydrateOptions{
		WorkerCount: 1,
		LeaseOwner:  "hydrate-bounded",
		Publisher: func(context.Context, store.BucketWebhook, store.WebhookSubscription, string, json.RawMessage) error {
			publishedCount++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWebhookHydrateWorker() error = %v", err)
	}

	summary, err := worker.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if summary.PagesFetched != 2 || summary.EventsPublished != 2 || summary.MorePagesQueued != 1 || publishedCount != 2 {
		t.Fatalf("unexpected bounded paging summary: %+v published=%d", summary, publishedCount)
	}
	// Exactly 2 pages must execute; page 3 remains deferred via morePages=true.
	if len(executor.calls) != 2 || len(hydrateStore.completedCommits) != 1 {
		t.Fatalf("calls=%d commits=%d, want 2 calls and 1 commit", len(executor.calls), len(hydrateStore.completedCommits))
	}
	commit := hydrateStore.completedCommits[0]
	if !commit.MorePages || commit.State["page_token"] != "page-3" {
		t.Fatalf("expected morePages=true and page_token=page-3, got %+v", commit)
	}
}

// TestWebhookHydrateWorker_PublishFailureAbortsWithoutAdvancingCursor proves the
// at-least-once invariant: any JetStream publish error aborts before cursor commit.
func TestWebhookHydrateWorker_PublishFailureAbortsWithoutAdvancingCursor(t *testing.T) {
	claim := buildDriveHydrationClaim(webhooklifecycle.HydrateFanOut, 5, "tok-start")
	hydrateStore := newFakeWebhookHydrateStore(claim)
	executor := &fakeHydrateExecutor{
		responses: []hydrateExecResponse{
			{
				StatusCode: http.StatusOK,
				Body:       `{"newStartPageToken":"tok-next","changes":[{"fileId":"f1"},{"fileId":"f2"}]}`,
			},
		},
	}

	calls := 0
	worker, err := NewWebhookHydrateWorker(hydrateStore, executor, WebhookHydrateOptions{
		WorkerCount: 1,
		Publisher: func(context.Context, store.BucketWebhook, store.WebhookSubscription, string, json.RawMessage) error {
			calls++
			// Fail on the second item to verify partial page delivery never commits the cursor.
			if calls == 2 {
				return errors.New("jetstream ack timeout")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWebhookHydrateWorker() error = %v", err)
	}

	summary, err := worker.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if summary.PublishFailures != 1 || summary.Processed != 0 {
		t.Fatalf("expected 1 publish failure and 0 processed, got %+v", summary)
	}
	if len(hydrateStore.completedCommits) != 0 {
		t.Fatalf("cursor must NOT be committed after publish failure, got %+v", hydrateStore.completedCommits)
	}
}

// TestWebhookHydrateWorker_UnauthorizedMarksReconnectRequiredWithoutCursorCommit verifies
// 401 and 403 responses pause connection-scoped subscriptions cleanly without advancing cursor.
func TestWebhookHydrateWorker_UnauthorizedMarksReconnectRequiredWithoutCursorCommit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		wantCode   string
	}{
		{name: "401 unauthorized", statusCode: http.StatusUnauthorized, wantCode: "provider_unauthorized"},
		{name: "403 forbidden", statusCode: http.StatusForbidden, wantCode: "provider_forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := buildDriveHydrationClaim(webhooklifecycle.HydrateFanOut, 5, "tok-auth")
			hydrateStore := newFakeWebhookHydrateStore(claim)
			executor := &fakeHydrateExecutor{
				responses: []hydrateExecResponse{
					{StatusCode: tc.statusCode, Body: `{"error":"invalid_credentials"}`},
				},
			}
			worker, err := NewWebhookHydrateWorker(hydrateStore, executor, WebhookHydrateOptions{
				WorkerCount: 1,
				Publisher: func(context.Context, store.BucketWebhook, store.WebhookSubscription, string, json.RawMessage) error {
					t.Fatal("publisher must not be called on auth error")
					return nil
				},
			})
			if err != nil {
				t.Fatalf("NewWebhookHydrateWorker() error = %v", err)
			}

			summary, err := worker.RunOnce(context.Background())
			if err != nil {
				t.Fatalf("RunOnce() error = %v", err)
			}
			if summary.ReconnectRequired != 1 || summary.Processed != 0 {
				t.Fatalf("unexpected summary: %+v", summary)
			}
			if len(hydrateStore.completedCommits) != 0 {
				t.Fatalf("cursor must not commit on %d, got %+v", tc.statusCode, hydrateStore.completedCommits)
			}
			if len(hydrateStore.reconnectCalls) != 1 ||
				hydrateStore.reconnectCalls[0].ConnectionID != *claim.Subscription.AuthConnectionID ||
				hydrateStore.reconnectCalls[0].ErrorCode != tc.wantCode {
				t.Fatalf("unexpected reconnect calls: %+v", hydrateStore.reconnectCalls)
			}
		})
	}
}

// TestWebhookHydrateWorker_BatchDeliveryMode verifies HydrateBatch emits one combined
// payload carrying the extracted items slice and advances the durable cursor.
func TestWebhookHydrateWorker_BatchDeliveryMode(t *testing.T) {
	claim := buildDriveHydrationClaim(webhooklifecycle.HydrateBatch, 5, "tok-batch-1")
	// Clear per-item EventNamePath so batch delivery uses FallbackEventName ("change").
	claim.Webhook.LifecyclePolicy.Hydrate.EventNamePath = ""
	hydrateStore := newFakeWebhookHydrateStore(claim)
	executor := &fakeHydrateExecutor{
		responses: []hydrateExecResponse{
			{
				StatusCode: http.StatusOK,
				Body:       `{"newStartPageToken":"tok-batch-2","changes":[{"fileId":"a"},{"fileId":"b"}]}`,
			},
		},
	}

	var published []publishedHydrateEvent
	worker, err := NewWebhookHydrateWorker(hydrateStore, executor, WebhookHydrateOptions{
		WorkerCount: 1,
		Publisher: func(_ context.Context, _ store.BucketWebhook, sub store.WebhookSubscription, eventName string, payload json.RawMessage) error {
			published = append(published, publishedHydrateEvent{
				EventName: eventName,
				UserRef:   sub.UserRef,
				Payload:   payload,
			})
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWebhookHydrateWorker() error = %v", err)
	}

	summary, err := worker.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if summary.Processed != 1 || summary.EventsPublished != 1 || len(published) != 1 {
		t.Fatalf("expected 1 batch event, summary=%+v published=%d", summary, len(published))
	}
	if published[0].EventName != "change" {
		t.Fatalf("batch event name = %q, want change", published[0].EventName)
	}
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(published[0].Payload, &body); err != nil {
		t.Fatalf("unmarshal batch payload: %v", err)
	}
	if len(body.Items) != 2 || body.Items[0]["fileId"] != "a" || body.Items[1]["fileId"] != "b" {
		t.Fatalf("unexpected batch items: %#v", body.Items)
	}
	if len(hydrateStore.completedCommits) != 1 || hydrateStore.completedCommits[0].State["page_token"] != "tok-batch-2" {
		t.Fatalf("unexpected batch cursor commit: %+v", hydrateStore.completedCommits)
	}
}

// TestWebhookHydrateWorker_WakeTriggersImmediatePassAndCleanStop verifies that Start,
// non-blocking Wake, and Stop execute a claim pass promptly without waiting for fallback ticks.
func TestWebhookHydrateWorker_WakeTriggersImmediatePassAndCleanStop(t *testing.T) {
	claimSignal := make(chan struct{}, 4)
	hydrateStore := newFakeWebhookHydrateStore()
	hydrateStore.onClaimSignalChan = claimSignal
	executor := &fakeHydrateExecutor{}
	ticker := &manualHydrateTicker{ch: make(chan time.Time, 1)}

	worker, err := NewWebhookHydrateWorker(hydrateStore, executor, WebhookHydrateOptions{
		WorkerCount: 1,
		Interval:    time.Hour,
		NewTicker:   func(time.Duration) WebhookHydrateTicker { return ticker },
		Publisher: func(context.Context, store.BucketWebhook, store.WebhookSubscription, string, json.RawMessage) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWebhookHydrateWorker() error = %v", err)
	}

	worker.Start(context.Background())
	// Wait for the immediate startup pass before testing explicit Wake delivery.
	select {
	case <-claimSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for startup hydration pass")
	}

	worker.Wake()
	select {
	case <-claimSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Wake-triggered hydration pass")
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	worker.Stop(stopCtx)
}
