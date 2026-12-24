package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type webhookPageTestStore struct {
	*workspaceTestStore
	calls             int
	summaryCalls      int
	summaryWebhookIDs []uuid.UUID
	summaries         map[uuid.UUID]store.WebhookSubscriptionSummary
	scope             accesscontrol.AuthorizedScope
	filter            store.WorkspaceWebhookFilter
	limit, offset     int
	bounded           bool
	rows              []store.WorkspaceWebhookListing
}

// ListAuthorizedWorkspaceWebhookPage records the only persistence call needed by the catalogue resolver.
func (s *webhookPageTestStore) ListAuthorizedWorkspaceWebhookPage(ctx context.Context, scope accesscontrol.AuthorizedScope, filter store.WorkspaceWebhookFilter, limit, offset int) ([]store.WorkspaceWebhookListing, int, error) {
	s.calls++
	s.scope = scope
	s.filter = filter
	s.limit = limit
	s.offset = offset
	_, s.bounded = ctx.Deadline()
	return s.rows, len(s.rows), nil
}

// ListWebhookSubscriptionSummaries records batched summary reads for managed webhooks on the page.
func (s *webhookPageTestStore) ListWebhookSubscriptionSummaries(_ context.Context, webhookIDs []uuid.UUID) (map[uuid.UUID]store.WebhookSubscriptionSummary, error) {
	s.summaryCalls++
	s.summaryWebhookIDs = append([]uuid.UUID(nil), webhookIDs...)
	return s.summaries, nil
}

// Unused WebhookSubscriptionStore methods so webhookPageTestStore satisfies the narrow interface in tests.
func (s *webhookPageTestStore) UpsertPendingWebhookSubscription(context.Context, store.WebhookSubscription) (*store.WebhookSubscription, error) {
	return nil, nil
}
func (s *webhookPageTestStore) BackfillConnectionWebhookSubscriptions(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (int64, error) {
	return 0, nil
}
func (s *webhookPageTestStore) ListManagedConnectionWebhooks(context.Context, uuid.UUID, uuid.UUID) ([]store.WorkspaceWebhook, error) {
	return nil, nil
}
func (s *webhookPageTestStore) DrainWebhookSubscriptionsByWebhookID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}
func (s *webhookPageTestStore) DrainWebhookSubscriptionsByConnectionID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}
func (s *webhookPageTestStore) MarkConnectionWebhookSubscriptionsReconnectRequired(context.Context, uuid.UUID, string, time.Time) (int64, error) {
	return 0, nil
}
func (s *webhookPageTestStore) ReopenConnectionWebhookSubscriptions(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}
func (s *webhookPageTestStore) GetWebhookSubscriptionByChannel(context.Context, uuid.UUID, string, time.Time) (*store.WebhookSubscription, error) {
	return nil, store.ErrWebhookSubscriptionNotFound
}
func (s *webhookPageTestStore) GetPrimaryWebhookSubscription(context.Context, uuid.UUID, *uuid.UUID) (*store.WebhookSubscription, error) {
	return nil, store.ErrWebhookSubscriptionNotFound
}
func (s *webhookPageTestStore) ClaimDueWebhookSubscriptions(context.Context, string, time.Time, time.Time, int) ([]store.WebhookSubscriptionClaim, error) {
	return nil, nil
}
func (s *webhookPageTestStore) CompleteWebhookSubscriptionRegistration(context.Context, uuid.UUID, string, string, string, []byte, json.RawMessage, *time.Time, time.Time, time.Time) (bool, error) {
	return false, nil
}
func (s *webhookPageTestStore) CompleteWebhookSubscriptionRenewal(context.Context, uuid.UUID, string, *time.Time, time.Time, time.Time) (bool, error) {
	return false, nil
}
func (s *webhookPageTestStore) RotateWebhookSubscription(context.Context, uuid.UUID, string, store.WebhookSubscription, time.Time, time.Time) (*store.WebhookSubscription, bool, error) {
	return nil, false, nil
}
func (s *webhookPageTestStore) MarkWebhookSubscriptionStopped(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return false, nil
}
func (s *webhookPageTestStore) RecordWebhookSubscriptionFailure(context.Context, uuid.UUID, string, store.WebhookSubscriptionStatus, string, time.Time, time.Time) (bool, error) {
	return false, nil
}
func (s *webhookPageTestStore) FlagWebhookSubscriptionHydratePending(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return false, nil
}
func (s *webhookPageTestStore) ClaimPendingWebhookHydrations(context.Context, string, time.Time, time.Time, int) ([]store.WebhookHydrationClaim, error) {
	return nil, nil
}
func (s *webhookPageTestStore) CompleteWebhookHydrationCursor(context.Context, uuid.UUID, string, json.RawMessage, bool, time.Time) (bool, error) {
	return false, nil
}

// TestWorkspaceWebhookPageGraphQL preserves resource authorization and secret redaction without Registry access.
func TestWorkspaceWebhookPageGraphQL(t *testing.T) {
	account, workspace, service, bucket := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	repository := &webhookPageTestStore{workspaceTestStore: &workspaceTestStore{accountID: account, workspaceID: workspace}, rows: []store.WorkspaceWebhookListing{{WorkspaceWebhook: store.WorkspaceWebhook{ServiceID: service, Label: "Events", Slug: "route", CallbackURL: "https://engine.example/webhook/route", SecretBucketID: &bucket, SecretRef: "${bucket.private.secret.hidden}"}, ServiceName: "Payments", ServiceRef: "@stripe/payments"}}}
	schema, err := newMCPGraphQLSchema(&mockConfigStore{}, repository, &mockVerifier{}, &mockRegistryClient{}, []byte("12345678901234567890123456789012"), nil, nil)
	require.NoError(t, err)
	handler := mcpGraphQLHandler(schema)
	actor := actorWithResourcePermissions(t, workspace, accesscontrol.Grant{Permission: accesscontrol.PermissionServiceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: service}})
	actor.AccountID = account
	body := `{"query":"query { workspaceWebhookPage(limit: 10, offset: 2, search: \" Events \", service_id: \"` + service.String() + `\") { total items { service_id service_name service_ref slug callback_url signature lifecycle_mode subscriptions { active } signing_secret { bucket_id key_name } } } }"}`
	request := httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(body))
	request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
	response := httptest.NewRecorder()
	handler(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), `"errors"`)
	require.Contains(t, response.Body.String(), "@stripe/payments")
	require.Contains(t, response.Body.String(), `"lifecycle_mode":"manual"`)
	require.Contains(t, response.Body.String(), `"subscriptions":null`)
	require.NotContains(t, response.Body.String(), "private")
	require.Contains(t, response.Body.String(), `"signing_secret":null`)
	require.Equal(t, 1, repository.calls)
	require.Equal(t, 0, repository.summaryCalls)
	require.False(t, repository.scope.All)
	require.Equal(t, []uuid.UUID{service}, repository.scope.IDs)
	require.Equal(t, service, *repository.filter.ServiceID)
	require.Equal(t, "Events", repository.filter.Search)
	require.Equal(t, 10, repository.limit)
	require.Equal(t, 2, repository.offset)
	require.True(t, repository.bounded)
	// A user without service read authority cannot reach storage through the new collection root.
	actor = actorWithResourcePermissions(t, workspace)
	actor.AccountID = account
	request = httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(body))
	request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
	response = httptest.NewRecorder()
	handler(response, request)
	require.Equal(t, http.StatusForbidden, response.Code)
	require.Equal(t, 1, repository.calls)
}

// TestWorkspaceWebhookPageProjectsManagedLifecycleAndSummaries verifies batched non-secret subscription
// summaries for managed rows alongside relay and manual classification.
func TestWorkspaceWebhookPageProjectsManagedLifecycleAndSummaries(t *testing.T) {
	account, workspace, service, managedID, relayID, manualID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	nextRenew := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	repository := &webhookPageTestStore{
		workspaceTestStore: &workspaceTestStore{accountID: account, workspaceID: workspace},
		rows: []store.WorkspaceWebhookListing{
			{
				WorkspaceWebhook: store.WorkspaceWebhook{
					ID:              managedID,
					ServiceID:       service,
					Label:           "drive-watch",
					Slug:            "drive-slug",
					CallbackURL:     "https://engine.example/webhook/drive-slug",
					LifecyclePolicy: &webhooklifecycle.Config{Version: 1, Scope: webhooklifecycle.ScopeConnection},
					ManagedConfig:   &store.WebhookManagedConfig{AuthType: "oauth", AuthName: "oauth2"},
				},
				ServiceName: "Google Drive",
				ServiceRef:  "@fused-team/googledrive",
			},
			{
				WorkspaceWebhook: store.WorkspaceWebhook{
					ID:          relayID,
					ServiceID:   service,
					Label:       "slack-relay",
					Slug:        "relay-slug",
					RelayConfig: json.RawMessage(`{"source":{"bucket":"default"}}`),
				},
				ServiceName: "Slack",
				ServiceRef:  "@fused-team/slack",
			},
			{
				WorkspaceWebhook: store.WorkspaceWebhook{
					ID:        manualID,
					ServiceID: service,
					Label:     "manual-hook",
					Slug:      "manual-slug",
				},
				ServiceName: "GitHub",
				ServiceRef:  "@fused-team/github",
			},
		},
		summaries: map[uuid.UUID]store.WebhookSubscriptionSummary{
			managedID: {
				Active:            3,
				Pending:           1,
				RenewFailed:       1,
				ReconnectRequired: 2,
				NextRenewAt:       &nextRenew,
				LastErrorCode:     "oauth_revoked",
			},
		},
	}
	schema, err := newMCPGraphQLSchema(&mockConfigStore{}, repository, &mockVerifier{}, &mockRegistryClient{}, []byte("12345678901234567890123456789012"), nil, nil)
	require.NoError(t, err)
	handler := mcpGraphQLHandler(schema)
	actor := actorWithResourcePermissions(t, workspace, accesscontrol.Grant{Permission: accesscontrol.PermissionServiceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: service}})
	actor.AccountID = account
	body := `{"query":"query { workspaceWebhookPage { total items { label lifecycle_mode subscriptions { active pending rotating renew_failed reconnect_required draining next_renew_at last_error_code } } } }"}`
	request := httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(body))
	request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
	response := httptest.NewRecorder()
	handler(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), `"errors"`)
	// Only the managed webhook ID should enter the single batched summary query.
	require.Equal(t, 1, repository.summaryCalls)
	require.Equal(t, []uuid.UUID{managedID}, repository.summaryWebhookIDs)
	require.Contains(t, response.Body.String(), `"lifecycle_mode":"managed"`)
	require.Contains(t, response.Body.String(), `"lifecycle_mode":"relay"`)
	require.Contains(t, response.Body.String(), `"lifecycle_mode":"manual"`)
	require.Contains(t, response.Body.String(), `"active":3`)
	require.Contains(t, response.Body.String(), `"reconnect_required":2`)
	require.Contains(t, response.Body.String(), `"next_renew_at":"2026-12-25T12:00:00Z"`)
	require.Contains(t, response.Body.String(), `"last_error_code":"oauth_revoked"`)
}

// TestWorkspaceWebhookDetailProjectsManagedLifecycleAndSummaries verifies the single-webhook
// detail GraphQL query returns lifecycle_mode and non-secret subscriptions without exposing secrets.
func TestWorkspaceWebhookDetailProjectsManagedLifecycleAndSummaries(t *testing.T) {
	account, workspace, service, managedID, bucket := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	nextRenew := time.Date(2026, 12, 26, 8, 30, 0, 0, time.UTC)
	repository := &webhookPageTestStore{
		workspaceTestStore: &workspaceTestStore{accountID: account, workspaceID: workspace},
		rows: []store.WorkspaceWebhookListing{
			{
				WorkspaceWebhook: store.WorkspaceWebhook{
					ID:              managedID,
					ServiceID:       service,
					Label:           "drive-watch",
					Slug:            "drive-detail",
					CallbackURL:     "https://engine.example/webhook/drive-detail",
					SecretBucketID:  &bucket,
					SecretRef:       "${bucket.private.secret.hidden}",
					LifecyclePolicy: &webhooklifecycle.Config{Version: 1, Scope: webhooklifecycle.ScopeConnection},
					ManagedConfig:   &store.WebhookManagedConfig{AuthType: "oauth", AuthName: "oauth2"},
				},
				ServiceName: "Google Drive",
				ServiceRef:  "@fused-team/googledrive",
			},
		},
		summaries: map[uuid.UUID]store.WebhookSubscriptionSummary{
			managedID: {
				Active:            4,
				Pending:           1,
				Rotating:          1,
				RenewFailed:       0,
				ReconnectRequired: 1,
				Draining:          2,
				NextRenewAt:       &nextRenew,
				LastErrorCode:     "oauth_reconnect_required",
			},
		},
	}
	schema, err := newMCPGraphQLSchema(&mockConfigStore{}, repository, &mockVerifier{}, &mockRegistryClient{}, []byte("12345678901234567890123456789012"), nil, nil)
	require.NoError(t, err)
	handler := mcpGraphQLHandler(schema)
	actor := actorWithResourcePermissions(t, workspace, accesscontrol.Grant{Permission: accesscontrol.PermissionServiceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: service}})
	actor.AccountID = account

	// Managed detail read must project lifecycle_mode, full subscription summary, and zero secret material.
	body := `{"query":"query { workspaceWebhook(service_id: \"` + service.String() + `\", slug: \"drive-detail\") { id service_id service_name service_ref label slug callback_url lifecycle_mode subscriptions { active pending rotating renew_failed reconnect_required draining next_renew_at last_error_code } signing_secret { bucket_id key_name } } }"}`
	request := httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(body))
	request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
	response := httptest.NewRecorder()
	handler(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), `"errors"`)
	require.Equal(t, 1, repository.summaryCalls)
	require.Equal(t, []uuid.UUID{managedID}, repository.summaryWebhookIDs)
	require.Contains(t, response.Body.String(), `"lifecycle_mode":"managed"`)
	require.Contains(t, response.Body.String(), `"active":4`)
	require.Contains(t, response.Body.String(), `"rotating":1`)
	require.Contains(t, response.Body.String(), `"draining":2`)
	require.Contains(t, response.Body.String(), `"reconnect_required":1`)
	require.Contains(t, response.Body.String(), `"next_renew_at":"2026-12-26T08:30:00Z"`)
	require.Contains(t, response.Body.String(), `"last_error_code":"oauth_reconnect_required"`)
	require.Contains(t, response.Body.String(), `"signing_secret":null`)
	require.NotContains(t, response.Body.String(), "private")
	require.NotContains(t, response.Body.String(), "hidden")

	// Manual detail read must return lifecycle_mode="manual", subscriptions=null, and make zero summary queries.
	repository.rows = []store.WorkspaceWebhookListing{
		{
			WorkspaceWebhook: store.WorkspaceWebhook{
				ID:        uuid.New(),
				ServiceID: service,
				Label:     "manual-hook",
				Slug:      "manual-detail",
			},
			ServiceName: "GitHub",
			ServiceRef:  "@fused-team/github",
		},
	}
	bodyManual := `{"query":"query { workspaceWebhook(service_id: \"` + service.String() + `\", slug: \"manual-detail\") { slug lifecycle_mode subscriptions { active } } }"}`
	request = httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(bodyManual))
	request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
	response = httptest.NewRecorder()
	handler(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), `"errors"`)
	require.Equal(t, 1, repository.summaryCalls)
	require.Contains(t, response.Body.String(), `"lifecycle_mode":"manual"`)
	require.Contains(t, response.Body.String(), `"subscriptions":null`)
}
