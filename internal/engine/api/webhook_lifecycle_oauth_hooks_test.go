package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
)

// webhookOAuthHookTestStore wraps connectAdminMockStore with WebhookSubscriptionStore hooks
// and bucket-scoped connection lookups to verify OAuth connect and disconnect lifecycle wiring.
type webhookOAuthHookTestStore struct {
	*connectAdminMockStore

	managedWebhooks []store.WorkspaceWebhook
	reopenCount     int64
	reopenErr       error
	listErr         error
	upsertErr       error
	drainCount      int64
	drainErr        error

	reopenedIDs    []uuid.UUID
	listedBuckets  []uuid.UUID
	listedServices []uuid.UUID
	upsertedSubs   []store.WebhookSubscription
	drainedConnIDs []uuid.UUID
	eventOrder     []string
}

// GetAuthConnectionByIDForBuckets checks exact bucket ownership for disconnect drain tests.
func (s *webhookOAuthHookTestStore) GetAuthConnectionByIDForBuckets(_ context.Context, id uuid.UUID, bucketIDs []uuid.UUID) (*store.AuthConnection, error) {
	for _, conn := range s.connections {
		if conn.ID != id {
			continue
		}
		for _, bucketID := range bucketIDs {
			if conn.BucketID == bucketID {
				copied := conn
				return &copied, nil
			}
		}
	}
	return nil, nil
}

// DeleteAuthConnection records deletion order relative to DrainWebhookSubscriptionsByConnectionID.
func (s *webhookOAuthHookTestStore) DeleteAuthConnection(ctx context.Context, bucketID, id uuid.UUID) error {
	s.eventOrder = append(s.eventOrder, "delete")
	return s.connectAdminMockStore.DeleteAuthConnection(ctx, bucketID, id)
}

// ReopenConnectionWebhookSubscriptions records reopen calls made after OAuth callback commit.
func (s *webhookOAuthHookTestStore) ReopenConnectionWebhookSubscriptions(_ context.Context, connectionID uuid.UUID, _ time.Time) (int64, error) {
	s.reopenedIDs = append(s.reopenedIDs, connectionID)
	if s.reopenErr != nil {
		return 0, s.reopenErr
	}
	return s.reopenCount, nil
}

// ListManagedConnectionWebhooks records (bucket, service) discovery calls after OAuth callback commit.
func (s *webhookOAuthHookTestStore) ListManagedConnectionWebhooks(_ context.Context, bucketID, serviceID uuid.UUID) ([]store.WorkspaceWebhook, error) {
	s.listedBuckets = append(s.listedBuckets, bucketID)
	s.listedServices = append(s.listedServices, serviceID)
	if s.listErr != nil {
		return nil, s.listErr
	}
	return append([]store.WorkspaceWebhook(nil), s.managedWebhooks...), nil
}

// UpsertPendingWebhookSubscription captures newly enqueued connection-scoped subscriptions.
func (s *webhookOAuthHookTestStore) UpsertPendingWebhookSubscription(_ context.Context, sub store.WebhookSubscription) (*store.WebhookSubscription, error) {
	if s.upsertErr != nil {
		return nil, s.upsertErr
	}
	sub.ID = uuid.New()
	s.upsertedSubs = append(s.upsertedSubs, sub)
	copied := sub
	return &copied, nil
}

// DrainWebhookSubscriptionsByConnectionID records drain calls and ordering before connection delete.
func (s *webhookOAuthHookTestStore) DrainWebhookSubscriptionsByConnectionID(_ context.Context, connectionID uuid.UUID, _ time.Time) (int64, error) {
	s.eventOrder = append(s.eventOrder, "drain")
	s.drainedConnIDs = append(s.drainedConnIDs, connectionID)
	if s.drainErr != nil {
		return 0, s.drainErr
	}
	return s.drainCount, nil
}

// BackfillConnectionWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) BackfillConnectionWebhookSubscriptions(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (int64, error) {
	return 0, nil
}

// DrainWebhookSubscriptionsByWebhookID satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) DrainWebhookSubscriptionsByWebhookID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}

// MarkConnectionWebhookSubscriptionsReconnectRequired satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) MarkConnectionWebhookSubscriptionsReconnectRequired(context.Context, uuid.UUID, string, time.Time) (int64, error) {
	return 0, nil
}

// GetWebhookSubscriptionByChannel satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) GetWebhookSubscriptionByChannel(context.Context, uuid.UUID, string, time.Time) (*store.WebhookSubscription, error) {
	return nil, store.ErrWebhookSubscriptionNotFound
}

// GetPrimaryWebhookSubscription satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) GetPrimaryWebhookSubscription(context.Context, uuid.UUID, *uuid.UUID) (*store.WebhookSubscription, error) {
	return nil, store.ErrWebhookSubscriptionNotFound
}

// ClaimDueWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) ClaimDueWebhookSubscriptions(context.Context, string, time.Time, time.Time, int) ([]store.WebhookSubscriptionClaim, error) {
	return nil, nil
}

// CompleteWebhookSubscriptionRegistration satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) CompleteWebhookSubscriptionRegistration(context.Context, uuid.UUID, string, string, string, []byte, json.RawMessage, *time.Time, time.Time, time.Time) (bool, error) {
	return false, nil
}

// CompleteWebhookSubscriptionRenewal satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) CompleteWebhookSubscriptionRenewal(context.Context, uuid.UUID, string, *time.Time, time.Time, time.Time) (bool, error) {
	return false, nil
}

// RotateWebhookSubscription satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) RotateWebhookSubscription(context.Context, uuid.UUID, string, store.WebhookSubscription, time.Time, time.Time) (*store.WebhookSubscription, bool, error) {
	return nil, false, nil
}

// MarkWebhookSubscriptionStopped satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) MarkWebhookSubscriptionStopped(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return false, nil
}

// RecordWebhookSubscriptionFailure satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) RecordWebhookSubscriptionFailure(context.Context, uuid.UUID, string, store.WebhookSubscriptionStatus, string, time.Time, time.Time) (bool, error) {
	return false, nil
}

// FlagWebhookSubscriptionHydratePending satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) FlagWebhookSubscriptionHydratePending(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return false, nil
}

// ClaimPendingWebhookHydrations satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) ClaimPendingWebhookHydrations(context.Context, string, time.Time, time.Time, int) ([]store.WebhookHydrationClaim, error) {
	return nil, nil
}

// CompleteWebhookHydrationCursor satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) CompleteWebhookHydrationCursor(context.Context, uuid.UUID, string, json.RawMessage, bool, time.Time) (bool, error) {
	return false, nil
}

// ListWebhookSubscriptionSummaries satisfies store.WebhookSubscriptionStore.
func (s *webhookOAuthHookTestStore) ListWebhookSubscriptionSummaries(context.Context, []uuid.UUID) (map[uuid.UUID]store.WebhookSubscriptionSummary, error) {
	return nil, nil
}

// TestWebhookLifecycleOAuthConnectHookReopensEnqueuesAndWakes verifies ConnectCallbackHandler
// reopens reconnect_required subscriptions, enqueues pending subscriptions for matching managed
// webhooks, and wakes the background lifecycle worker.
func TestWebhookLifecycleOAuthConnectHookReopensEnqueuesAndWakes(t *testing.T) {
	fixture := newConnectRuntimeFixture(t)
	webhookID := uuid.New()
	wrappedStore := &webhookOAuthHookTestStore{
		connectAdminMockStore: fixture.store,
		reopenCount:           1,
		managedWebhooks: []store.WorkspaceWebhook{
			{
				ID:               webhookID,
				ServiceID:        fixture.serviceID,
				ServiceVersionID: fixture.verifier.serviceMetadata.ServiceVersionID,
				ManagedBucketID:  &fixture.bucketID,
			},
		},
	}

	woke := 0
	SetWebhookLifecycleWake(func() { woke++ })
	t.Cleanup(func() { SetWebhookLifecycleWake(nil) })

	state := "oauth-hook-state"
	verifier := "pkce-verifier-hook"
	fixture.store.session = connectRuntimeSession(t, fixture, state, verifier)
	fixture.store.session.RequestedScopes = []string{"openid", "profile"}
	fixture.store.session.ReturnURL = "https://app.example.com/oauth/done"
	restoreClient := replaceDefaultHTTPClient(tokenRoundTripper(t, verifier))
	defer restoreClient()

	handler := ConnectCallbackHandler(wrappedStore, fixture.verifier, fixture.masterKey, nil)
	req := httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=auth-code", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect, got %d: %s", rr.Code, rr.Body.String())
	}
	saved := fixture.store.savedConnection
	if saved == nil {
		t.Fatal("expected OAuth connection to be persisted")
	}
	if len(wrappedStore.reopenedIDs) != 1 || wrappedStore.reopenedIDs[0] != saved.ID {
		t.Fatalf("reopened IDs = %v, want [%s]", wrappedStore.reopenedIDs, saved.ID)
	}
	if len(wrappedStore.upsertedSubs) != 1 {
		t.Fatalf("upserted subscriptions = %d, want 1", len(wrappedStore.upsertedSubs))
	}
	sub := wrappedStore.upsertedSubs[0]
	if sub.WebhookID != webhookID || sub.Scope != webhooklifecycle.ScopeConnection || sub.Status != store.WebhookSubscriptionStatusPending {
		t.Fatalf("unexpected upserted subscription: %+v", sub)
	}
	if sub.AuthConnectionID == nil || *sub.AuthConnectionID != saved.ID || sub.UserRef != saved.EndUserRef || sub.ChannelID == "" {
		t.Fatalf("subscription missing connection or channel identity: %+v", sub)
	}
	if woke != 1 {
		t.Fatalf("webhook lifecycle wake count = %d, want 1", woke)
	}
}

// TestWebhookLifecycleOAuthConnectHookFailureIsNonFatal ensures webhook subscription store errors
// never break or fail the user's OAuth callback redirect.
func TestWebhookLifecycleOAuthConnectHookFailureIsNonFatal(t *testing.T) {
	fixture := newConnectRuntimeFixture(t)
	wrappedStore := &webhookOAuthHookTestStore{
		connectAdminMockStore: fixture.store,
		reopenErr:             errors.New("db hiccup"),
		listErr:               errors.New("db hiccup"),
	}

	woke := 0
	SetWebhookLifecycleWake(func() { woke++ })
	t.Cleanup(func() { SetWebhookLifecycleWake(nil) })

	state := "oauth-nonfatal-state"
	verifier := "pkce-verifier-nonfatal"
	fixture.store.session = connectRuntimeSession(t, fixture, state, verifier)
	fixture.store.session.RequestedScopes = []string{"openid", "profile"}
	fixture.store.session.ReturnURL = "https://app.example.com/oauth/done"
	restoreClient := replaceDefaultHTTPClient(tokenRoundTripper(t, verifier))
	defer restoreClient()

	handler := ConnectCallbackHandler(wrappedStore, fixture.verifier, fixture.masterKey, nil)
	req := httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=auth-code", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect despite hook failure, got %d: %s", rr.Code, rr.Body.String())
	}
	if woke != 0 {
		t.Fatalf("expected no wake when reopen and list failed, got %d", woke)
	}
}

// TestWebhookLifecycleOAuthDisconnectHookDrainsBeforeDeleteAndEnforcesBucketIsolation verifies
// DeleteAuthConnectionHandler drains subscriptions BEFORE deleting the connection and refuses
// cross-bucket drains when a connection belongs to another bucket.
func TestWebhookLifecycleOAuthDisconnectHookDrainsBeforeDeleteAndEnforcesBucketIsolation(t *testing.T) {
	fixture := newConnectRuntimeFixture(t)
	connID := uuid.New()
	otherBucketID := uuid.New()
	fixture.store.connections = []store.AuthConnection{
		{ID: connID, BucketID: fixture.bucketID, ServiceID: fixture.serviceID},
	}
	wrappedStore := &webhookOAuthHookTestStore{
		connectAdminMockStore: fixture.store,
		drainCount:            1,
	}

	woke := 0
	SetWebhookLifecycleWake(func() { woke++ })
	t.Cleanup(func() { SetWebhookLifecycleWake(nil) })

	// Cross-bucket call must NOT drain another bucket's subscriptions.
	drainConnectionWebhookSubscriptionsOnDisconnect(context.Background(), wrappedStore, otherBucketID, connID, time.Now().UTC())
	if len(wrappedStore.drainedConnIDs) != 0 || woke != 0 {
		t.Fatalf("cross-bucket disconnect should not drain or wake: drained=%v woke=%d", wrappedStore.drainedConnIDs, woke)
	}

	// Authorized bucket delete handler must drain BEFORE deleting the connection row and wake the worker.
	router := newControlTestRouter(fixture.store.accountID)
	router.Delete("/buckets/{bucket_id}/auth/connections/{connection_id}", DeleteAuthConnectionHandler(wrappedStore))
	req := httptest.NewRequest(http.MethodDelete, "/buckets/"+fixture.bucketID.String()+"/auth/connections/"+connID.String(), nil)
	req.Header.Set("X-API-Key", "fsk_test")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete auth connection status = %d, want 204: %s", rr.Code, rr.Body.String())
	}
	if len(wrappedStore.drainedConnIDs) != 1 || wrappedStore.drainedConnIDs[0] != connID {
		t.Fatalf("drained connection IDs = %v, want [%s]", wrappedStore.drainedConnIDs, connID)
	}
	if len(wrappedStore.eventOrder) != 2 || wrappedStore.eventOrder[0] != "drain" || wrappedStore.eventOrder[1] != "delete" {
		t.Fatalf("event order = %v, want [drain, delete]", wrappedStore.eventOrder)
	}
	if woke != 1 {
		t.Fatalf("wake count = %d, want 1", woke)
	}
}
