package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
)

// webhookLifecycleTestStore implements store.Store, store.WebhookSubscriptionStore,
// store.AuthConnectionRefreshStore, and webhookLifecycleContractStore in memory for coordinator tests.
type webhookLifecycleTestStore struct {
	store.Store
	mu sync.Mutex

	subs               map[uuid.UUID]*store.WebhookSubscription
	reconnectMarkedIDs []uuid.UUID
	reconnectErrorCode string
	casRejectNext      bool

	metadata              *fusedobject.ServiceMetadata
	endpoints             map[string]*fusedobject.Endpoint
	connection            *store.AuthConnection
	resource              *store.ConnectionResource
	secrets               []store.WorkspaceSecret
	lastContractVersionID uuid.UUID
	lastBindingVersionID  uuid.UUID
}

// newWebhookLifecycleTestStore creates an empty in-memory lifecycle store fixture.
func newWebhookLifecycleTestStore() *webhookLifecycleTestStore {
	return &webhookLifecycleTestStore{
		subs:      map[uuid.UUID]*store.WebhookSubscription{},
		endpoints: map[string]*fusedobject.Endpoint{},
	}
}

// putSub stores a deep-enough copy of a subscription row for subsequent CAS assertions.
func (s *webhookLifecycleTestStore) putSub(sub store.WebhookSubscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := sub
	s.subs[sub.ID] = &copied
}

// getSub returns a snapshot of a stored subscription by ID.
func (s *webhookLifecycleTestStore) getSub(id uuid.UUID) store.WebhookSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.subs[id]
}

// UpsertPendingWebhookSubscription satisfies store.WebhookSubscriptionStore for test doubles.
func (s *webhookLifecycleTestStore) UpsertPendingWebhookSubscription(_ context.Context, sub store.WebhookSubscription) (*store.WebhookSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sub.ID == uuid.Nil {
		sub.ID = uuid.New()
	}
	copied := sub
	s.subs[sub.ID] = &copied
	return &copied, nil
}

// BackfillConnectionWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) BackfillConnectionWebhookSubscriptions(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (int64, error) {
	return 0, nil
}

// ListManagedConnectionWebhooks satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) ListManagedConnectionWebhooks(context.Context, uuid.UUID, uuid.UUID) ([]store.WorkspaceWebhook, error) {
	return nil, nil
}

// DrainWebhookSubscriptionsByWebhookID satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) DrainWebhookSubscriptionsByWebhookID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}

// DrainWebhookSubscriptionsByConnectionID satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) DrainWebhookSubscriptionsByConnectionID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}

// MarkConnectionWebhookSubscriptionsReconnectRequired records reconnect propagation and updates matching rows.
func (s *webhookLifecycleTestStore) MarkConnectionWebhookSubscriptionsReconnectRequired(_ context.Context, connectionID uuid.UUID, errorCode string, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconnectMarkedIDs = append(s.reconnectMarkedIDs, connectionID)
	s.reconnectErrorCode = errorCode
	var count int64
	for _, sub := range s.subs {
		// Pause all primary subscriptions owned by the invalidated connection.
		if sub.AuthConnectionID != nil && *sub.AuthConnectionID == connectionID &&
			(sub.Status == store.WebhookSubscriptionStatusPending ||
				sub.Status == store.WebhookSubscriptionStatusActive ||
				sub.Status == store.WebhookSubscriptionStatusRenewFailed) {
			sub.Status = store.WebhookSubscriptionStatusReconnectRequired
			sub.LastErrorCode = errorCode
			sub.LastErrorAt = &now
			sub.LeaseOwner = ""
			count++
		}
	}
	return count, nil
}

// ReopenConnectionWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) ReopenConnectionWebhookSubscriptions(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}

// GetWebhookSubscriptionByChannel satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) GetWebhookSubscriptionByChannel(context.Context, uuid.UUID, string, time.Time) (*store.WebhookSubscription, error) {
	return nil, store.ErrWebhookSubscriptionNotFound
}

// GetPrimaryWebhookSubscription satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) GetPrimaryWebhookSubscription(context.Context, uuid.UUID, *uuid.UUID) (*store.WebhookSubscription, error) {
	return nil, store.ErrWebhookSubscriptionNotFound
}

// ClaimDueWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) ClaimDueWebhookSubscriptions(context.Context, string, time.Time, time.Time, int) ([]store.WebhookSubscriptionClaim, error) {
	return nil, nil
}

// CompleteWebhookSubscriptionRegistration commits initial registration fields under lease CAS.
func (s *webhookLifecycleTestStore) CompleteWebhookSubscriptionRegistration(
	_ context.Context,
	id uuid.UUID,
	leaseOwner, remoteID, resourceID string,
	secretCiphertext []byte,
	state json.RawMessage,
	expiresAt *time.Time,
	nextActionAt, now time.Time,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.casRejectNext {
		s.casRejectNext = false
		return false, nil
	}
	sub, ok := s.subs[id]
	if !ok || sub.LeaseOwner != leaseOwner {
		return false, nil
	}
	sub.Status = store.WebhookSubscriptionStatusActive
	sub.RemoteID = remoteID
	sub.ResourceID = resourceID
	sub.SecretCiphertext = bytes.Clone(secretCiphertext)
	sub.State = bytes.Clone(state)
	sub.ExpiresAt = expiresAt
	sub.NextActionAt = nextActionAt
	sub.LeaseOwner = ""
	sub.AttemptCount = 0
	sub.LastErrorCode = ""
	sub.UpdatedAt = now
	return true, nil
}

// CompleteWebhookSubscriptionRenewal commits an in-place patch renewal under lease CAS.
func (s *webhookLifecycleTestStore) CompleteWebhookSubscriptionRenewal(
	_ context.Context,
	id uuid.UUID,
	leaseOwner string,
	expiresAt *time.Time,
	nextActionAt, now time.Time,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	if !ok || sub.LeaseOwner != leaseOwner {
		return false, nil
	}
	sub.Status = store.WebhookSubscriptionStatusActive
	sub.ExpiresAt = expiresAt
	sub.NextActionAt = nextActionAt
	sub.LeaseOwner = ""
	sub.AttemptCount = 0
	sub.LastErrorCode = ""
	sub.UpdatedAt = now
	return true, nil
}

// RotateWebhookSubscription atomically drains the old row and inserts the active replacement row.
func (s *webhookLifecycleTestStore) RotateWebhookSubscription(
	_ context.Context,
	oldID uuid.UUID,
	leaseOwner string,
	replacement store.WebhookSubscription,
	drainUntil, now time.Time,
) (*store.WebhookSubscription, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldSub, ok := s.subs[oldID]
	if !ok || oldSub.LeaseOwner != leaseOwner {
		return nil, false, nil
	}
	if replacement.ID == uuid.Nil {
		replacement.ID = uuid.New()
	}
	replacement.Status = store.WebhookSubscriptionStatusActive
	replacement.CreatedAt = now
	replacement.UpdatedAt = now
	created := replacement
	s.subs[created.ID] = &created

	oldSub.Status = store.WebhookSubscriptionStatusDraining
	oldSub.DrainUntil = &drainUntil
	oldSub.NextActionAt = drainUntil
	oldSub.SupersededBy = &created.ID
	oldSub.LeaseOwner = ""
	oldSub.UpdatedAt = now
	return &created, true, nil
}

// MarkWebhookSubscriptionStopped transitions a draining row to stopped and wipes secret_ciphertext.
func (s *webhookLifecycleTestStore) MarkWebhookSubscriptionStopped(_ context.Context, id uuid.UUID, leaseOwner string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	if !ok || sub.LeaseOwner != leaseOwner {
		return false, nil
	}
	sub.Status = store.WebhookSubscriptionStatusStopped
	sub.SecretCiphertext = nil
	sub.LeaseOwner = ""
	sub.UpdatedAt = now
	return true, nil
}

// RecordWebhookSubscriptionFailure updates failure status, increments attempt_count, and releases the lease.
func (s *webhookLifecycleTestStore) RecordWebhookSubscriptionFailure(
	_ context.Context,
	id uuid.UUID,
	leaseOwner string,
	nextStatus store.WebhookSubscriptionStatus,
	errorCode string,
	nextActionAt, now time.Time,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[id]
	if !ok || sub.LeaseOwner != leaseOwner {
		return false, nil
	}
	sub.Status = nextStatus
	sub.LastErrorCode = errorCode
	sub.LastErrorAt = &now
	sub.NextActionAt = nextActionAt
	sub.AttemptCount++
	sub.LeaseOwner = ""
	sub.UpdatedAt = now
	return true, nil
}

// FlagWebhookSubscriptionHydratePending satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) FlagWebhookSubscriptionHydratePending(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return false, nil
}

// ClaimPendingWebhookHydrations satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) ClaimPendingWebhookHydrations(context.Context, string, time.Time, time.Time, int) ([]store.WebhookHydrationClaim, error) {
	return nil, nil
}

// CompleteWebhookHydrationCursor satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) CompleteWebhookHydrationCursor(context.Context, uuid.UUID, string, json.RawMessage, bool, time.Time) (bool, error) {
	return false, nil
}

// ListWebhookSubscriptionSummaries satisfies store.WebhookSubscriptionStore.
func (s *webhookLifecycleTestStore) ListWebhookSubscriptionSummaries(context.Context, []uuid.UUID) (map[uuid.UUID]store.WebhookSubscriptionSummary, error) {
	return nil, nil
}

// GetServiceContractMetadata returns the pinned test service metadata and records the requested version ID.
func (s *webhookLifecycleTestStore) GetServiceContractMetadata(_ context.Context, _ uuid.UUID, versionID uuid.UUID) (*fusedobject.ServiceMetadata, error) {
	s.mu.Lock()
	s.lastContractVersionID = versionID
	s.mu.Unlock()
	return s.metadata, nil
}

// GetServiceContractEndpointByName returns one pinned test endpoint by operation ID and records the requested version ID.
func (s *webhookLifecycleTestStore) GetServiceContractEndpointByName(_ context.Context, _ uuid.UUID, versionID uuid.UUID, name string) (*fusedobject.Endpoint, error) {
	s.mu.Lock()
	s.lastContractVersionID = versionID
	s.mu.Unlock()
	ep, ok := s.endpoints[name]
	if !ok {
		return nil, store.ErrServiceContractEndpointNotFound
	}
	return ep, nil
}

// GetAuthConnectionByID returns the configured test OAuth connection.
func (s *webhookLifecycleTestStore) GetAuthConnectionByID(_ context.Context, id uuid.UUID) (*store.AuthConnection, error) {
	if s.connection != nil && s.connection.ID == id {
		copied := *s.connection
		return &copied, nil
	}
	return nil, nil
}

// GetAuthConnectionByIDForBuckets enforces bucket match on the configured test OAuth connection.
func (s *webhookLifecycleTestStore) GetAuthConnectionByIDForBuckets(_ context.Context, id uuid.UUID, buckets []uuid.UUID) (*store.AuthConnection, error) {
	if s.connection != nil && s.connection.ID == id {
		for _, b := range buckets {
			if b == s.connection.BucketID {
				copied := *s.connection
				return &copied, nil
			}
		}
	}
	return nil, nil
}

// GetConnectionResourceForExecution returns the configured test ConnectionResource.
func (s *webhookLifecycleTestStore) GetConnectionResourceForExecution(_ context.Context, connID uuid.UUID, _ *uuid.UUID) (*store.ConnectionResource, int, error) {
	if s.resource != nil && s.resource.ConnectionID == connID {
		copied := *s.resource
		return &copied, 1, nil
	}
	return nil, 0, nil
}

// GetFirstCompleteSecretSet returns preconfigured static workspace secrets.
func (s *webhookLifecycleTestStore) GetFirstCompleteSecretSet(context.Context, uuid.UUID, uuid.UUID, []store.SecretKeyAlternative) ([]store.WorkspaceSecret, error) {
	return append([]store.WorkspaceSecret(nil), s.secrets...), nil
}

// ListWorkspaceBindingsForExecution records the requested serviceVersionID so tests verify binding queries pin sub.ServiceVersionID.
func (s *webhookLifecycleTestStore) ListWorkspaceBindingsForExecution(_ context.Context, _, _, versionID uuid.UUID, _, _ string) ([]store.WorkspaceConnectionBinding, error) {
	s.mu.Lock()
	s.lastBindingVersionID = versionID
	s.mu.Unlock()
	return nil, nil
}

// ClaimAuthConnectionsForRefresh satisfies store.AuthConnectionRefreshStore.
func (s *webhookLifecycleTestStore) ClaimAuthConnectionsForRefresh(context.Context, time.Time, time.Time, time.Time, time.Time, int) ([]store.AuthConnectionRefreshClaim, error) {
	return nil, nil
}

// TryClaimAuthConnectionRefresh satisfies store.AuthConnectionRefreshStore.
func (s *webhookLifecycleTestStore) TryClaimAuthConnectionRefresh(context.Context, uuid.UUID, time.Time, time.Time) (*store.AuthConnectionRefreshClaim, error) {
	return nil, nil
}

// CompleteAuthConnectionRefresh satisfies store.AuthConnectionRefreshStore.
func (s *webhookLifecycleTestStore) CompleteAuthConnectionRefresh(context.Context, uuid.UUID, uuid.UUID, store.AuthConnection, time.Time) (*store.AuthConnection, bool, error) {
	return nil, false, nil
}

// ReleaseAuthConnectionRefresh satisfies store.AuthConnectionRefreshStore.
func (s *webhookLifecycleTestStore) ReleaseAuthConnectionRefresh(context.Context, uuid.UUID, uuid.UUID, time.Time, string, string, time.Time) (bool, error) {
	return false, nil
}

// MarkAuthConnectionReconnectRequired satisfies store.AuthConnectionRefreshStore.
func (s *webhookLifecycleTestStore) MarkAuthConnectionReconnectRequired(context.Context, uuid.UUID, uuid.UUID, string, string, time.Time) (bool, error) {
	return true, nil
}

// testWebhookLifecycleMasterKey returns a deterministic 32-byte AES-256 key for unit tests.
func testWebhookLifecycleMasterKey() []byte {
	return bytes.Repeat([]byte{0x42}, 32)
}

// driveV3LifecycleContract builds the reference Google Drive v3 connection-scoped lifecycle contract.
func driveV3LifecycleContract() *webhooklifecycle.Config {
	return &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeConnection,
		Inputs: []webhooklifecycle.InputField{
			{Name: "includeItemsFromAllDrives", Type: webhooklifecycle.InputFieldTypeBoolean, Default: true},
			{Name: "supportsAllDrives", Type: webhooklifecycle.InputFieldTypeBoolean, Default: true},
		},
		Verify: &webhooklifecycle.VerifyConfig{
			Mode:         webhooklifecycle.VerifyChannelToken,
			ChannelID:    &signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Goog-Channel-ID"},
			ChannelToken: &signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Goog-Channel-Token"},
			ResourceID:   &signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Goog-Resource-ID"},
			IgnoreEvents: []string{"sync"},
		},
		Prepare: []webhooklifecycle.OperationStep{
			{
				OperationID: "drive.changes.getStartPageToken",
				Bindings: []webhooklifecycle.ParameterBinding{
					{Location: webhooklifecycle.BindingLocationQuery, Name: "supportsAllDrives", Value: "${webhook.params.supportsAllDrives}"},
				},
				Extract: &webhooklifecycle.ResponseExtract{
					StatePaths: map[string]string{"page_token": "startPageToken"},
				},
			},
		},
		Register: webhooklifecycle.OperationStep{
			OperationID: "drive.changes.watch",
			Bindings: []webhooklifecycle.ParameterBinding{
				{Location: webhooklifecycle.BindingLocationQuery, Name: "pageToken", Value: "${webhook.state.page_token}"},
				{Location: webhooklifecycle.BindingLocationQuery, Name: "includeItemsFromAllDrives", Value: "${webhook.params.includeItemsFromAllDrives}"},
				{Location: webhooklifecycle.BindingLocationQuery, Name: "supportsAllDrives", Value: "${webhook.params.supportsAllDrives}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "id", Value: "${webhook.channel_id}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "type", Value: "web_hook"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "address", Value: "${webhook.callback_url}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "token", Value: "${webhook.channel_token}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "expiration", Value: "${webhook.expires_at_ms}"},
			},
			Extract: &webhooklifecycle.ResponseExtract{
				RemoteIDPath:    "id",
				ResourceIDPath:  "resourceId",
				ExpiresAtPath:   "expiration",
				ExpiresAtFormat: webhooklifecycle.ExpiryUnixMillis,
			},
		},
		Renewal: &webhooklifecycle.RenewalConfig{
			Strategy:            webhooklifecycle.RenewalRecreate,
			RequestedTTLSeconds: 86400,
			DefaultTTLSeconds:   86400,
			RenewBeforeSeconds:  14400,
			GraceWindowSeconds:  300,
		},
		Unregister: &webhooklifecycle.OperationStep{
			OperationID: "drive.channels.stop",
			Bindings: []webhooklifecycle.ParameterBinding{
				{Location: webhooklifecycle.BindingLocationBody, Name: "id", Value: "${webhook.channel_id}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "resourceId", Value: "${webhook.resource_id}"},
			},
		},
	}
}

// stripeLifecycleContract builds the reference Stripe workspace-scoped lifecycle contract.
func stripeLifecycleContract() *webhooklifecycle.Config {
	return &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeWorkspace,
		Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
		Register: webhooklifecycle.OperationStep{
			OperationID: "PostWebhookEndpoints",
			Bindings: []webhooklifecycle.ParameterBinding{
				{Location: webhooklifecycle.BindingLocationBody, Name: "url", Value: "${webhook.callback_url}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "enabled_events", Value: "${webhook.events}"},
			},
			Extract: &webhooklifecycle.ResponseExtract{
				RemoteIDPath:      "id",
				SigningSecretPath: "secret",
			},
		},
		Unregister: &webhooklifecycle.OperationStep{
			OperationID: "DeleteWebhookEndpointsWebhookEndpoint",
			Bindings: []webhooklifecycle.ParameterBinding{
				{Location: webhooklifecycle.BindingLocationPath, Name: "webhook_endpoint", Value: "${webhook.remote_id}"},
			},
		},
	}
}

// msGraphLifecycleContract builds the reference Microsoft Graph patch-renewal lifecycle contract.
func msGraphLifecycleContract() *webhooklifecycle.Config {
	return &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeConnection,
		Inputs: []webhooklifecycle.InputField{
			{Name: "resource", Type: webhooklifecycle.InputFieldTypeString, Required: true},
			{Name: "changeType", Type: webhooklifecycle.InputFieldTypeString, Default: "created,updated"},
		},
		Verify: &webhooklifecycle.VerifyConfig{
			Mode:         webhooklifecycle.VerifyChannelToken,
			ChannelID:    &signaturepolicy.ValueSource{Location: signaturepolicy.LocationBody, Path: "$.value.0.subscriptionId"},
			ChannelToken: &signaturepolicy.ValueSource{Location: signaturepolicy.LocationBody, Path: "$.value.0.clientState"},
		},
		Register: webhooklifecycle.OperationStep{
			OperationID: "subscriptions.create",
			Bindings: []webhooklifecycle.ParameterBinding{
				{Location: webhooklifecycle.BindingLocationBody, Name: "id", Value: "${webhook.channel_id}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "changeType", Value: "${webhook.params.changeType}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "notificationUrl", Value: "${webhook.callback_url}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "resource", Value: "${webhook.params.resource}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "expirationDateTime", Value: "${webhook.expires_at_rfc3339}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "clientState", Value: "${webhook.channel_token}"},
			},
			Extract: &webhooklifecycle.ResponseExtract{
				RemoteIDPath:    "id",
				ExpiresAtPath:   "expirationDateTime",
				ExpiresAtFormat: webhooklifecycle.ExpiryRFC3339,
			},
		},
		Renewal: &webhooklifecycle.RenewalConfig{
			Strategy:            webhooklifecycle.RenewalPatch,
			RequestedTTLSeconds: 252000,
			DefaultTTLSeconds:   252000,
			RenewBeforeSeconds:  21600,
			RenewStep: &webhooklifecycle.OperationStep{
				OperationID: "subscriptions.update",
				Bindings: []webhooklifecycle.ParameterBinding{
					{Location: webhooklifecycle.BindingLocationPath, Name: "subscription-id", Value: "${webhook.remote_id}"},
					{Location: webhooklifecycle.BindingLocationBody, Name: "expirationDateTime", Value: "${webhook.expires_at_rfc3339}"},
				},
				Extract: &webhooklifecycle.ResponseExtract{
					ExpiresAtPath:   "expirationDateTime",
					ExpiresAtFormat: webhooklifecycle.ExpiryRFC3339,
				},
			},
		},
		Unregister: &webhooklifecycle.OperationStep{
			OperationID: "subscriptions.delete",
			Bindings: []webhooklifecycle.ParameterBinding{
				{Location: webhooklifecycle.BindingLocationPath, Name: "subscription-id", Value: "${webhook.remote_id}"},
			},
		},
	}
}

// TestWebhookLifecycleSecretEnvelopeRoundTrip verifies the shared "v1:" AES-GCM envelope contract.
func TestWebhookLifecycleSecretEnvelopeRoundTrip(t *testing.T) {
	key := testWebhookLifecycleMasterKey()
	ciphertext, err := EncryptWebhookSubscriptionSecret(key, "whsec_live_123456")
	if err != nil {
		t.Fatalf("EncryptWebhookSubscriptionSecret() error = %v", err)
	}
	if !strings.HasPrefix(string(ciphertext), "v1:") {
		t.Fatalf("ciphertext missing v1 prefix: %q", string(ciphertext))
	}
	plain, err := DecryptWebhookSubscriptionSecret(key, ciphertext)
	if err != nil {
		t.Fatalf("DecryptWebhookSubscriptionSecret() error = %v", err)
	}
	if plain != "whsec_live_123456" {
		t.Fatalf("decrypted = %q, want whsec_live_123456", plain)
	}
	// Reject invalid key lengths, empty plaintext, and missing version prefixes fail-closed.
	if _, err := EncryptWebhookSubscriptionSecret([]byte("short"), "secret"); !errors.Is(err, store.ErrInvalidMasterKey) {
		t.Fatalf("short key err = %v, want ErrInvalidMasterKey", err)
	}
	if _, err := EncryptWebhookSubscriptionSecret(key, ""); !errors.Is(err, errEmptyWebhookSubscriptionSecret) {
		t.Fatalf("empty plaintext err = %v, want errEmptyWebhookSubscriptionSecret", err)
	}
	if _, err := DecryptWebhookSubscriptionSecret(key, []byte("unversioned")); !errors.Is(err, store.ErrInvalidCiphertext) {
		t.Fatalf("unversioned ciphertext err = %v, want ErrInvalidCiphertext", err)
	}
}

// TestWebhookLifecycleGoogleDriveEndToEnd exercises prepare -> register -> recreate rotation
// (preserving page_token without re-running prepare) -> unregister (including 404 idempotency).
func TestWebhookLifecycleGoogleDriveEndToEnd(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	masterKey := testWebhookLifecycleMasterKey()
	memStore := newWebhookLifecycleTestStore()
	connID := uuid.New()
	bucketID := uuid.New()
	webhookID := uuid.New()
	initialChannelID := "chan-initial-1111"

	webhook := store.WorkspaceWebhook{
		ID:               webhookID,
		ServiceID:        uuid.New(),
		ServiceVersionID: uuid.New(),
		Label:            "drive-docs",
		CallbackURL:      "https://engine.example.com/webhook/drive-docs",
		LifecyclePolicy:  driveV3LifecycleContract(),
		ManagedConfig: &store.WebhookManagedConfig{
			AuthType: "oauth",
			AuthName: "oauth2",
			Events:   []string{"change"},
			Params:   map[string]any{"includeItemsFromAllDrives": true},
		},
		ManagedBucketID: &bucketID,
	}
	sub := store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        webhookID,
		ServiceID:        webhook.ServiceID,
		ServiceVersionID: webhook.ServiceVersionID,
		BucketID:         bucketID,
		AuthConnectionID: &connID,
		UserRef:          "user-1",
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusPending,
		ChannelID:        initialChannelID,
		State:            json.RawMessage(`{}`),
		LeaseOwner:       "worker-1",
	}
	memStore.putSub(sub)

	var calls []string
	var lastWatchParams map[string]any
	var stopStatus = http.StatusNoContent
	exec := func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, opID string, params map[string]any) (int, json.RawMessage, error) {
		calls = append(calls, opID)
		switch opID {
		case "drive.changes.getStartPageToken":
			// Confirm contract default fallback for supportsAllDrives=true.
			if params["supportsAllDrives"] != true {
				t.Fatalf("getStartPageToken supportsAllDrives = %#v, want true", params["supportsAllDrives"])
			}
			return http.StatusOK, json.RawMessage(`{"startPageToken":"1001"}`), nil
		case "drive.changes.watch":
			lastWatchParams = params
			expMs := now.Add(24 * time.Hour).UnixMilli()
			return http.StatusOK, json.RawMessage(`{"id":"` + params["id"].(string) + `","resourceId":"res-abc","expiration":"` + jsonIntString(expMs) + `"}`), nil
		case "drive.channels.stop":
			return stopStatus, nil, nil
		default:
			t.Fatalf("unexpected operation %q", opID)
			return 0, nil, errors.New("unexpected op")
		}
	}

	coord := NewWebhookLifecycleCoordinator(memStore, masterKey,
		WithWebhookLifecycleClock(func() time.Time { return now }),
		WithWebhookLifecycleOperationExecutor(exec),
	)

	// Step 1: Initial registration runs prepare + register.
	res, err := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: sub, Webhook: webhook})
	if err != nil || res.Outcome != WebhookLifecycleOutcomeRegistered {
		t.Fatalf("initial register result=%+v err=%v", res, err)
	}
	if !reflect.DeepEqual(calls, []string{"drive.changes.getStartPageToken", "drive.changes.watch"}) {
		t.Fatalf("initial calls = %v, want [getStartPageToken, watch]", calls)
	}
	if lastWatchParams["id"] != initialChannelID || lastWatchParams["pageToken"] != "1001" {
		t.Fatalf("watch params = %#v", lastWatchParams)
	}
	activeSub := memStore.getSub(sub.ID)
	if activeSub.Status != store.WebhookSubscriptionStatusActive || activeSub.RemoteID != initialChannelID || activeSub.ResourceID != "res-abc" {
		t.Fatalf("active subscription mismatch: %+v", activeSub)
	}
	decryptedToken, err := DecryptWebhookSubscriptionSecret(masterKey, activeSub.SecretCiphertext)
	if err != nil || decryptedToken != lastWatchParams["token"] {
		t.Fatalf("decrypted channel token = %q err=%v, want %q", decryptedToken, err, lastWatchParams["token"])
	}
	wantNext := now.Add(20 * time.Hour)
	if !activeSub.NextActionAt.Equal(wantNext) {
		t.Fatalf("next_action_at = %v, want %v", activeSub.NextActionAt, wantNext)
	}

	// Step 2: Advance persisted cursor to "1042" (simulating hydration) and run recreate rotation.
	now = now.Add(20 * time.Hour)
	activeSub.State = json.RawMessage(`{"page_token":"1042"}`)
	activeSub.LeaseOwner = "worker-2"
	memStore.putSub(activeSub)
	calls = nil

	res, err = coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: activeSub, Webhook: webhook})
	if err != nil || res.Outcome != WebhookLifecycleOutcomeRotated {
		t.Fatalf("rotate result=%+v err=%v", res, err)
	}
	// Recreate MUST NOT re-run prepare so cursor "1042" is preserved without missing deltas.
	if !reflect.DeepEqual(calls, []string{"drive.changes.watch"}) {
		t.Fatalf("rotate calls = %v, want only [drive.changes.watch]", calls)
	}
	if lastWatchParams["pageToken"] != "1042" {
		t.Fatalf("rotate pageToken = %#v, want 1042", lastWatchParams["pageToken"])
	}
	if lastWatchParams["id"] == initialChannelID {
		t.Fatalf("rotate reused old channel_id %q", initialChannelID)
	}
	drainingOld := memStore.getSub(activeSub.ID)
	if drainingOld.Status != store.WebhookSubscriptionStatusDraining || drainingOld.SupersededBy == nil {
		t.Fatalf("old row should be draining with superseded_by: %+v", drainingOld)
	}
	if drainingOld.DrainUntil == nil || !drainingOld.DrainUntil.Equal(now.Add(300*time.Second)) {
		t.Fatalf("drain_until = %v, want %v", drainingOld.DrainUntil, now.Add(300*time.Second))
	}
	replacement := memStore.getSub(*drainingOld.SupersededBy)
	if replacement.Status != store.WebhookSubscriptionStatusActive || replacement.ChannelID != lastWatchParams["id"] {
		t.Fatalf("replacement row mismatch: %+v", replacement)
	}
	if string(replacement.State) != `{"page_token":"1042"}` {
		t.Fatalf("replacement state = %s, want page_token 1042", string(replacement.State))
	}

	// Step 3: Drain failure MUST keep status = draining (never renew_failed).
	now = now.Add(301 * time.Second)
	drainingOld.LeaseOwner = "worker-3"
	memStore.putSub(drainingOld)
	stopStatus = http.StatusServiceUnavailable
	res, err = coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: drainingOld, Webhook: webhook})
	if err == nil || res.Outcome != WebhookLifecycleOutcomeTransientFailure {
		t.Fatalf("expected transient failure on 503 stop, got res=%+v err=%v", res, err)
	}
	failedDrain := memStore.getSub(drainingOld.ID)
	if failedDrain.Status != store.WebhookSubscriptionStatusDraining || failedDrain.AttemptCount != 1 {
		t.Fatalf("failed draining row must remain draining with attempt_count=1: %+v", failedDrain)
	}

	// Step 4: Provider 404 on channels.stop is treated as idempotent success and clears secret_ciphertext.
	failedDrain.LeaseOwner = "worker-4"
	memStore.putSub(failedDrain)
	stopStatus = http.StatusNotFound
	res, err = coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: failedDrain, Webhook: webhook})
	if err != nil || res.Outcome != WebhookLifecycleOutcomeStopped {
		t.Fatalf("404 stop should succeed idempotently: res=%+v err=%v", res, err)
	}
	stopped := memStore.getSub(drainingOld.ID)
	if stopped.Status != store.WebhookSubscriptionStatusStopped || len(stopped.SecretCiphertext) != 0 {
		t.Fatalf("stopped row mismatch: %+v", stopped)
	}
}

// TestWebhookLifecycleStripeWorkspaceRegisterAndUnregister verifies dynamic signing_secret capture
// and non-expiring schedule parking for workspace-scoped webhooks.
func TestWebhookLifecycleStripeWorkspaceRegisterAndUnregister(t *testing.T) {
	now := time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)
	masterKey := testWebhookLifecycleMasterKey()
	memStore := newWebhookLifecycleTestStore()
	bucketID := uuid.New()
	webhookID := uuid.New()

	webhook := store.WorkspaceWebhook{
		ID:               webhookID,
		ServiceID:        uuid.New(),
		ServiceVersionID: uuid.New(),
		Label:            "stripe-billing",
		CallbackURL:      "https://engine.example.com/webhook/stripe-billing",
		LifecyclePolicy:  stripeLifecycleContract(),
		ManagedConfig: &store.WebhookManagedConfig{
			AuthType: "bearer",
			AuthName: "bearerAuth",
			Events:   []string{"invoice.paid", "customer.subscription.deleted"},
		},
		ManagedBucketID: &bucketID,
	}
	sub := store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        webhookID,
		ServiceID:        webhook.ServiceID,
		ServiceVersionID: webhook.ServiceVersionID,
		BucketID:         bucketID,
		Scope:            webhooklifecycle.ScopeWorkspace,
		Status:           store.WebhookSubscriptionStatusPending,
		ChannelID:        uuid.NewString(),
		State:            json.RawMessage(`{}`),
		LeaseOwner:       "worker-1",
	}
	memStore.putSub(sub)

	var deletedEndpointID any
	exec := func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, opID string, params map[string]any) (int, json.RawMessage, error) {
		switch opID {
		case "PostWebhookEndpoints":
			// Ensure native []string type is preserved for ${webhook.events}.
			events, ok := params["enabled_events"].([]string)
			if !ok || len(events) != 2 || events[0] != "invoice.paid" {
				t.Fatalf("enabled_events = %#v, want []string", params["enabled_events"])
			}
			return http.StatusOK, json.RawMessage(`{"id":"we_12345","secret":"whsec_super_secret"}`), nil
		case "DeleteWebhookEndpointsWebhookEndpoint":
			deletedEndpointID = params["webhook_endpoint"]
			return http.StatusOK, json.RawMessage(`{"deleted":true}`), nil
		default:
			t.Fatalf("unexpected operation %q", opID)
			return 0, nil, nil
		}
	}

	coord := NewWebhookLifecycleCoordinator(memStore, masterKey,
		WithWebhookLifecycleClock(func() time.Time { return now }),
		WithWebhookLifecycleOperationExecutor(exec),
	)

	res, err := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: sub, Webhook: webhook})
	if err != nil || res.Outcome != WebhookLifecycleOutcomeRegistered {
		t.Fatalf("stripe register res=%+v err=%v", res, err)
	}
	active := memStore.getSub(sub.ID)
	if active.RemoteID != "we_12345" || active.Status != store.WebhookSubscriptionStatusActive {
		t.Fatalf("stripe active row = %+v", active)
	}
	if !active.NextActionAt.Equal(farFutureWebhookLifecycleActionAt) {
		t.Fatalf("non-expiring next_action_at = %v, want %v", active.NextActionAt, farFutureWebhookLifecycleActionAt)
	}
	secret, err := DecryptWebhookSubscriptionSecret(masterKey, active.SecretCiphertext)
	if err != nil || secret != "whsec_super_secret" {
		t.Fatalf("decrypted stripe signing secret = %q err=%v", secret, err)
	}

	// Drain and unregister the Stripe endpoint.
	active.Status = store.WebhookSubscriptionStatusDraining
	active.LeaseOwner = "worker-2"
	memStore.putSub(active)
	res, err = coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: active, Webhook: webhook})
	if err != nil || res.Outcome != WebhookLifecycleOutcomeStopped {
		t.Fatalf("stripe unregister res=%+v err=%v", res, err)
	}
	if deletedEndpointID != "we_12345" {
		t.Fatalf("deleted webhook_endpoint = %#v, want we_12345", deletedEndpointID)
	}
}

// TestWebhookLifecycleMSGraphPatchRenewal verifies in-place patch renewal and 404 recreate fallback.
func TestWebhookLifecycleMSGraphPatchRenewal(t *testing.T) {
	now := time.Date(2026, 9, 3, 8, 0, 0, 0, time.UTC)
	masterKey := testWebhookLifecycleMasterKey()
	memStore := newWebhookLifecycleTestStore()
	connID := uuid.New()
	bucketID := uuid.New()
	webhookID := uuid.New()

	webhook := store.WorkspaceWebhook{
		ID:               webhookID,
		ServiceID:        uuid.New(),
		ServiceVersionID: uuid.New(),
		Label:            "msgraph-mail",
		CallbackURL:      "https://engine.example.com/webhook/msgraph-mail",
		LifecyclePolicy:  msGraphLifecycleContract(),
		ManagedConfig: &store.WebhookManagedConfig{
			AuthType: "oauth",
			AuthName: "graphOAuth",
			Params:   map[string]any{"resource": "me/mailFolders('Inbox')/messages"},
		},
		ManagedBucketID: &bucketID,
	}
	sub := store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        webhookID,
		ServiceID:        webhook.ServiceID,
		ServiceVersionID: webhook.ServiceVersionID,
		BucketID:         bucketID,
		AuthConnectionID: &connID,
		UserRef:          "user-ms",
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusActive,
		ChannelID:        "chan-graph-1",
		RemoteID:         "sub-graph-999",
		State:            json.RawMessage(`{}`),
		LeaseOwner:       "worker-1",
	}
	memStore.putSub(sub)

	patchStatus := http.StatusOK
	var updateParams map[string]any
	exec := func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, opID string, params map[string]any) (int, json.RawMessage, error) {
		switch opID {
		case "subscriptions.update":
			updateParams = params
			if patchStatus != http.StatusOK {
				return patchStatus, nil, errors.New("not found")
			}
			nextExpiry := now.Add(252000 * time.Second).UTC().Format(time.RFC3339)
			return http.StatusOK, json.RawMessage(`{"id":"sub-graph-999","expirationDateTime":"` + nextExpiry + `"}`), nil
		case "subscriptions.create":
			nextExpiry := now.Add(252000 * time.Second).UTC().Format(time.RFC3339)
			return http.StatusCreated, json.RawMessage(`{"id":"sub-graph-recreated","expirationDateTime":"` + nextExpiry + `"}`), nil
		default:
			t.Fatalf("unexpected op %q", opID)
			return 0, nil, nil
		}
	}

	coord := NewWebhookLifecycleCoordinator(memStore, masterKey,
		WithWebhookLifecycleClock(func() time.Time { return now }),
		WithWebhookLifecycleOperationExecutor(exec),
	)

	// In-place patch extends expires_at and schedules next renewal 21600s before expiry.
	res, err := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: sub, Webhook: webhook})
	if err != nil || res.Outcome != WebhookLifecycleOutcomeRenewed {
		t.Fatalf("msgraph patch res=%+v err=%v", res, err)
	}
	if updateParams["subscription-id"] != "sub-graph-999" {
		t.Fatalf("patch subscription-id = %#v", updateParams["subscription-id"])
	}
	renewed := memStore.getSub(sub.ID)
	wantExpiry := now.Add(252000 * time.Second)
	wantNext := wantExpiry.Add(-21600 * time.Second)
	if renewed.ExpiresAt == nil || !renewed.ExpiresAt.Equal(wantExpiry) || !renewed.NextActionAt.Equal(wantNext) {
		t.Fatalf("renewed schedule mismatch: expires=%v next=%v", renewed.ExpiresAt, renewed.NextActionAt)
	}

	// If provider returns 404 on patch, coordinator self-heals by falling back to recreate rotation.
	patchStatus = http.StatusNotFound
	renewed.LeaseOwner = "worker-2"
	memStore.putSub(renewed)
	res, err = coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: renewed, Webhook: webhook})
	if err != nil || res.Outcome != WebhookLifecycleOutcomeRotated {
		t.Fatalf("msgraph 404 fallback should rotate: res=%+v err=%v", res, err)
	}
	draining := memStore.getSub(sub.ID)
	if draining.Status != store.WebhookSubscriptionStatusDraining || draining.SupersededBy == nil {
		t.Fatalf("expected draining row with superseded_by after 404 fallback: %+v", draining)
	}
	recreated := memStore.getSub(*draining.SupersededBy)
	if recreated.RemoteID != "sub-graph-recreated" {
		t.Fatalf("recreated remote_id = %q, want sub-graph-recreated", recreated.RemoteID)
	}
}

// TestWebhookLifecycleAuthFailureTransitionsToReconnectRequired verifies 401/403 pauses keep-alive
// for the subscription and sibling subscriptions sharing that OAuth connection.
func TestWebhookLifecycleAuthFailureTransitionsToReconnectRequired(t *testing.T) {
	now := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
	masterKey := testWebhookLifecycleMasterKey()
	memStore := newWebhookLifecycleTestStore()
	connID := uuid.New()
	bucketID := uuid.New()
	webhookID := uuid.New()

	webhook := store.WorkspaceWebhook{
		ID:               webhookID,
		ServiceID:        uuid.New(),
		ServiceVersionID: uuid.New(),
		CallbackURL:      "https://engine.example.com/webhook/drive",
		LifecyclePolicy:  driveV3LifecycleContract(),
		ManagedBucketID:  &bucketID,
	}
	sub := store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        webhookID,
		ServiceID:        webhook.ServiceID,
		ServiceVersionID: webhook.ServiceVersionID,
		BucketID:         bucketID,
		AuthConnectionID: &connID,
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusPending,
		ChannelID:        uuid.NewString(),
		State:            json.RawMessage(`{}`),
		LeaseOwner:       "worker-1",
	}
	sibling := store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        uuid.New(),
		ServiceID:        webhook.ServiceID,
		ServiceVersionID: webhook.ServiceVersionID,
		BucketID:         bucketID,
		AuthConnectionID: &connID,
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusActive,
		ChannelID:        uuid.NewString(),
	}
	memStore.putSub(sub)
	memStore.putSub(sibling)

	coord := NewWebhookLifecycleCoordinator(memStore, masterKey,
		WithWebhookLifecycleClock(func() time.Time { return now }),
		WithWebhookLifecycleOperationExecutor(func(context.Context, store.WorkspaceWebhook, store.WebhookSubscription, string, map[string]any) (int, json.RawMessage, error) {
			return http.StatusUnauthorized, nil, errors.New("unauthorized")
		}),
	)

	res, err := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: sub, Webhook: webhook})
	if err == nil || res.Outcome != WebhookLifecycleOutcomeReconnectRequired {
		t.Fatalf("401 res=%+v err=%v, want reconnect_required", res, err)
	}
	updatedSub := memStore.getSub(sub.ID)
	updatedSibling := memStore.getSub(sibling.ID)
	if updatedSub.Status != store.WebhookSubscriptionStatusReconnectRequired {
		t.Fatalf("sub status = %q, want reconnect_required", updatedSub.Status)
	}
	if updatedSibling.Status != store.WebhookSubscriptionStatusReconnectRequired {
		t.Fatalf("sibling status = %q, want reconnect_required", updatedSibling.Status)
	}
}

// TestWebhookLifecycleDrainingMissingConnectionStopsCleanly verifies a draining connection-scoped
// subscription whose OAuth row was deleted (ON DELETE SET NULL) stops without spinning.
func TestWebhookLifecycleDrainingMissingConnectionStopsCleanly(t *testing.T) {
	now := time.Date(2026, 9, 4, 11, 0, 0, 0, time.UTC)
	memStore := newWebhookLifecycleTestStore()
	webhook := store.WorkspaceWebhook{
		ID:               uuid.New(),
		ServiceID:        uuid.New(),
		ServiceVersionID: uuid.New(),
		CallbackURL:      "https://engine.example.com/webhook/drive",
		LifecyclePolicy:  driveV3LifecycleContract(),
	}
	sub := store.WebhookSubscription{
		ID:         uuid.New(),
		WebhookID:  webhook.ID,
		Scope:      webhooklifecycle.ScopeConnection,
		Status:     store.WebhookSubscriptionStatusDraining,
		ChannelID:  "chan-deleted-conn",
		RemoteID:   "chan-deleted-conn",
		ResourceID: "res-deleted-conn",
		LeaseOwner: "worker-1",
	}
	memStore.putSub(sub)

	providerCalled := false
	coord := NewWebhookLifecycleCoordinator(memStore, testWebhookLifecycleMasterKey(),
		WithWebhookLifecycleClock(func() time.Time { return now }),
		WithWebhookLifecycleOperationExecutor(func(context.Context, store.WorkspaceWebhook, store.WebhookSubscription, string, map[string]any) (int, json.RawMessage, error) {
			providerCalled = true
			return http.StatusOK, nil, nil
		}),
	)

	res, err := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{Subscription: sub, Webhook: webhook})
	if err != nil || res.Outcome != WebhookLifecycleOutcomeStopped {
		t.Fatalf("res=%+v err=%v, want stopped", res, err)
	}
	if providerCalled {
		t.Fatal("expected unregister provider call to be skipped when auth_connection_id is nil")
	}
}

// TestWebhookLifecyclePinnedDispatcherAndHydrateExecution exercises the real Engine Dispatcher path
// with an httptest provider, encrypted OAuth credentials, ConnectionResource binding, and ExecuteHydrateOperation.
func TestWebhookLifecyclePinnedDispatcherAndHydrateExecution(t *testing.T) {
	now := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)
	masterKey := testWebhookLifecycleMasterKey()
	var gotAuthHeader, gotTenantHeader, gotPageToken string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		gotTenantHeader = r.Header.Get("X-Tenant-ID")
		gotPageToken = r.URL.Query().Get("pageToken")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"changes":[{"fileId":"f1"}],"newStartPageToken":"2002"}`))
	}))
	defer provider.Close()

	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encAccess, err := store.EncryptWithDEK(dek, "live-oauth-token")
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}

	serviceID := uuid.New()
	versionID := uuid.New()
	bucketID := uuid.New()
	connID := uuid.New()
	futureExpiry := now.Add(time.Hour)

	memStore := newWebhookLifecycleTestStore()
	memStore.metadata = &fusedobject.ServiceMetadata{
		ID:               serviceID,
		ServiceVersionID: versionID,
		Name:             "drive",
		BaseURL:          provider.URL,
		AuthConfigs: fusedobject.AuthConfigs{
			{Type: "oauth2", Name: "oauth2"},
		},
	}
	memStore.endpoints["drive.changes.list"] = &fusedobject.Endpoint{
		Name:   "drive.changes.list",
		Method: http.MethodGet,
		Path:   "/drive/v3/changes",
		Parameters: []fusedobject.Parameter{
			{Name: "pageToken", In: "query", Type: "string"},
		},
		SecurityRequirements: authrouting.Requirements{
			{Schemes: []authrouting.Requirement{{Scheme: "oauth2"}}},
		},
	}
	memStore.connection = &store.AuthConnection{
		ID:                   connID,
		BucketID:             bucketID,
		ServiceID:            serviceID,
		ServiceVersionID:     versionID,
		AuthType:             "oauth",
		AuthName:             "oauth2",
		EncryptedDEK:         wrappedDEK,
		EncryptedAccessToken: encAccess,
		ExpiresAt:            &futureExpiry,
		RefreshState:         "ok",
	}
	memStore.resource = &store.ConnectionResource{
		ID:                 uuid.New(),
		ConnectionID:       connID,
		ProviderResourceID: "tenant-99",
		BaseURL:            provider.URL,
		MetadataJSON:       []byte(`{"region":"us-east"}`),
	}

	webhook := store.WorkspaceWebhook{
		ID:               uuid.New(),
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		ManagedBucketID:  &bucketID,
		ManagedConfig:    &store.WebhookManagedConfig{AuthType: "oauth", AuthName: "oauth2"},
	}
	sub := store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        webhook.ID,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		BucketID:         bucketID,
		AuthConnectionID: &connID,
		Scope:            webhooklifecycle.ScopeConnection,
	}

	coord := NewWebhookLifecycleCoordinator(memStore, masterKey,
		WithWebhookLifecycleClock(func() time.Time { return now }),
		WithWebhookLifecycleDispatcher(engine.NewDispatcher()),
	)

	status, body, execErr := coord.ExecuteHydrateOperation(context.Background(), webhook, sub, "drive.changes.list", map[string]any{
		"pageToken": "1042",
		"_headers":  map[string]any{"X-Tenant-ID": "tenant-99"},
	})
	if execErr != nil || status != http.StatusOK {
		t.Fatalf("ExecuteHydrateOperation status=%d err=%v", status, execErr)
	}
	if gotAuthHeader != "Bearer live-oauth-token" || gotTenantHeader != "tenant-99" || gotPageToken != "1042" {
		t.Fatalf("provider saw auth=%q tenant=%q pageToken=%q", gotAuthHeader, gotTenantHeader, gotPageToken)
	}
	if !strings.Contains(string(body), `"newStartPageToken":"2002"`) {
		t.Fatalf("hydrate response body = %s", string(body))
	}

	// Verify executePinnedOperation prefers sub.ServiceVersionID over an upgraded webhook.ServiceVersionID across both contract and binding lookups.
	upgradedWebhook := webhook
	upgradedWebhook.ServiceVersionID = uuid.New()
	status2, _, execErr2 := coord.ExecuteHydrateOperation(context.Background(), upgradedWebhook, sub, "drive.changes.list", map[string]any{
		"pageToken": "2002",
	})
	// Require both contract lookup and workspace connection-profile binding lookup to query sub.ServiceVersionID.
	if execErr2 != nil || status2 != http.StatusOK || memStore.lastContractVersionID != versionID || memStore.lastBindingVersionID != versionID {
		t.Fatalf("expected executePinnedOperation to pin sub.ServiceVersionID=%s, got contract=%s binding=%s status=%d err=%v",
			versionID, memStore.lastContractVersionID, memStore.lastBindingVersionID, status2, execErr2)
	}
}

// TestAuthRefreshCoordinatorPropagatesReconnectRequiredToWebhookSubscriptions verifies that when
// OAuth refresh enters reconnect_required, managed webhook subscriptions on that connection pause too.
func TestAuthRefreshCoordinatorPropagatesReconnectRequiredToWebhookSubscriptions(t *testing.T) {
	now := time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC)
	fixture := newAuthRefreshCoordinatorFixture(t, now, time.Minute)

	// Wrap the existing refresh test store with WebhookSubscriptionStore propagation tracking.
	wrapped := &authRefreshWebhookPropagationStore{resolverMockStore: fixture.db}
	claim, err := wrapped.TryClaimAuthConnectionRefresh(context.Background(), fixture.connection.ID, now, now.Add(time.Minute))
	if err != nil || claim == nil {
		t.Fatalf("TryClaimAuthConnectionRefresh: claim=%v err=%v", claim != nil, err)
	}

	coordinator := NewAuthRefreshCoordinator(wrapped, fixture.masterKey,
		WithAuthRefreshClock(func() time.Time { return now }),
		WithAuthRefreshHTTPClient(authRefreshResponseClient(http.StatusBadRequest, `{"error":"invalid_grant"}`)),
	)

	result, _ := coordinator.RefreshClaimedConnection(context.Background(), *claim)
	if result.Outcome != AuthRefreshOutcomeReconnectRequired {
		t.Fatalf("outcome = %q, want reconnect_required", result.Outcome)
	}
	if len(wrapped.markedConnectionIDs) != 1 || wrapped.markedConnectionIDs[0] != fixture.connection.ID {
		t.Fatalf("propagated connection IDs = %v, want [%s]", wrapped.markedConnectionIDs, fixture.connection.ID)
	}
	if wrapped.markedErrorCode != "refresh_token_rejected" {
		t.Fatalf("propagated error code = %q, want refresh_token_rejected", wrapped.markedErrorCode)
	}
}

// authRefreshWebhookPropagationStore wraps resolverMockStore to record webhook subscription reconnect propagation.
type authRefreshWebhookPropagationStore struct {
	*resolverMockStore
	markedConnectionIDs []uuid.UUID
	markedErrorCode     string
}

// MarkConnectionWebhookSubscriptionsReconnectRequired captures propagation calls from AuthRefreshCoordinator.
func (s *authRefreshWebhookPropagationStore) MarkConnectionWebhookSubscriptionsReconnectRequired(_ context.Context, connectionID uuid.UUID, errorCode string, _ time.Time) (int64, error) {
	s.markedConnectionIDs = append(s.markedConnectionIDs, connectionID)
	s.markedErrorCode = errorCode
	return 1, nil
}

// UpsertPendingWebhookSubscription satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) UpsertPendingWebhookSubscription(context.Context, store.WebhookSubscription) (*store.WebhookSubscription, error) {
	return nil, nil
}

// BackfillConnectionWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) BackfillConnectionWebhookSubscriptions(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (int64, error) {
	return 0, nil
}

// ListManagedConnectionWebhooks satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) ListManagedConnectionWebhooks(context.Context, uuid.UUID, uuid.UUID) ([]store.WorkspaceWebhook, error) {
	return nil, nil
}

// DrainWebhookSubscriptionsByWebhookID satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) DrainWebhookSubscriptionsByWebhookID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}

// DrainWebhookSubscriptionsByConnectionID satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) DrainWebhookSubscriptionsByConnectionID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}

// ReopenConnectionWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) ReopenConnectionWebhookSubscriptions(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, nil
}

// GetWebhookSubscriptionByChannel satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) GetWebhookSubscriptionByChannel(context.Context, uuid.UUID, string, time.Time) (*store.WebhookSubscription, error) {
	return nil, store.ErrWebhookSubscriptionNotFound
}

// GetPrimaryWebhookSubscription satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) GetPrimaryWebhookSubscription(context.Context, uuid.UUID, *uuid.UUID) (*store.WebhookSubscription, error) {
	return nil, store.ErrWebhookSubscriptionNotFound
}

// ClaimDueWebhookSubscriptions satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) ClaimDueWebhookSubscriptions(context.Context, string, time.Time, time.Time, int) ([]store.WebhookSubscriptionClaim, error) {
	return nil, nil
}

// CompleteWebhookSubscriptionRegistration satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) CompleteWebhookSubscriptionRegistration(context.Context, uuid.UUID, string, string, string, []byte, json.RawMessage, *time.Time, time.Time, time.Time) (bool, error) {
	return false, nil
}

// CompleteWebhookSubscriptionRenewal satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) CompleteWebhookSubscriptionRenewal(context.Context, uuid.UUID, string, *time.Time, time.Time, time.Time) (bool, error) {
	return false, nil
}

// RotateWebhookSubscription satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) RotateWebhookSubscription(context.Context, uuid.UUID, string, store.WebhookSubscription, time.Time, time.Time) (*store.WebhookSubscription, bool, error) {
	return nil, false, nil
}

// MarkWebhookSubscriptionStopped satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) MarkWebhookSubscriptionStopped(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return false, nil
}

// RecordWebhookSubscriptionFailure satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) RecordWebhookSubscriptionFailure(context.Context, uuid.UUID, string, store.WebhookSubscriptionStatus, string, time.Time, time.Time) (bool, error) {
	return false, nil
}

// FlagWebhookSubscriptionHydratePending satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) FlagWebhookSubscriptionHydratePending(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return false, nil
}

// ClaimPendingWebhookHydrations satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) ClaimPendingWebhookHydrations(context.Context, string, time.Time, time.Time, int) ([]store.WebhookHydrationClaim, error) {
	return nil, nil
}

// CompleteWebhookHydrationCursor satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) CompleteWebhookHydrationCursor(context.Context, uuid.UUID, string, json.RawMessage, bool, time.Time) (bool, error) {
	return false, nil
}

// ListWebhookSubscriptionSummaries satisfies store.WebhookSubscriptionStore.
func (s *authRefreshWebhookPropagationStore) ListWebhookSubscriptionSummaries(context.Context, []uuid.UUID) (map[uuid.UUID]store.WebhookSubscriptionSummary, error) {
	return nil, nil
}

// jsonIntString formats a 64-bit integer as a decimal string for JSON fixture payloads.
func jsonIntString(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestWebhookLifecycleAppHookRecreateRotationAndPatch404SelfHealing verifies that both scheduled
// recreate rotation and 404/410 patch-renewal self-healing on app-owned useWebhook subscriptions
// dispatch through RegisterWebhookHook, preserve cursor state and registering attribution on the
// replacement row, encrypt extracted secrets, and tear down superseded channels via RemoveWebhookHook.
func TestWebhookLifecycleAppHookRecreateRotationAndPatch404SelfHealing(t *testing.T) {
	now := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	masterKey := testWebhookLifecycleMasterKey()
	familyID := uuid.New()
	appID := uuid.New()
	regEntry := "entry_lc_webhook_register_1"
	remEntry := "entry_lc_webhook_remove_2"

	recreateLifecycle := &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeWorkspace,
		Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
		Register: webhooklifecycle.OperationStep{
			OperationID: "createHook",
			Extract:     &webhooklifecycle.ResponseExtract{RemoteIDPath: "$.id", SigningSecretPath: "$.signing_secret"},
		},
		Renewal: &webhooklifecycle.RenewalConfig{
			Strategy:            webhooklifecycle.RenewalRecreate,
			RequestedTTLSeconds: 3600,
			DefaultTTLSeconds:   3600,
			RenewBeforeSeconds:  300,
			GraceWindowSeconds:  120,
		},
	}

	mem := newWebhookLifecycleTestStore()
	origID := uuid.New()
	webhookID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	bucketID := uuid.New()
	origSub := store.WebhookSubscription{
		ID:                     origID,
		WebhookID:              webhookID,
		ServiceID:              serviceID,
		ServiceVersionID:       versionID,
		BucketID:               bucketID,
		Scope:                  webhooklifecycle.ScopeWorkspace,
		Status:                 store.WebhookSubscriptionStatusActive,
		ChannelID:              "chan-orig-1",
		RemoteID:               "rem-orig-1",
		State:                  json.RawMessage(`{"page_token":"1042"}`),
		LeaseOwner:             "worker-rot-1",
		RegisteringAppFamilyID: &familyID,
		RegisteringAppID:       &appID,
		RegisterHookEntryID:    &regEntry,
		RemoveHookEntryID:      &remEntry,
	}
	mem.putSub(origSub)

	var registeredChannels []string
	var removedRemoteIDs []string
	hookExec := &stage53HookExecutor{
		registerFn: func(_ context.Context, req WebhookLifecycleHookRegisterRequest) (WebhookLifecycleHookRegisterResult, error) {
			registeredChannels = append(registeredChannels, req.ChannelID)
			exp := now.Add(time.Hour)
			return WebhookLifecycleHookRegisterResult{
				RemoteID:         "rem-rot-" + req.ChannelID[:8],
				ResourceID:       "res-rot-1",
				ExpiresAt:        &exp,
				StatusCode:       http.StatusCreated,
				ExtractedSecrets: []string{"whsec_rotated_secret"},
			}, nil
		},
		removeFn: func(_ context.Context, req WebhookLifecycleHookRemoveRequest) (WebhookLifecycleHookRemoveResult, error) {
			// Ensure teardown stays pinned strictly to the original registering app version and remove hook entry.
			if req.RegisteringAppID != appID || req.RemoveHookEntryID != remEntry {
				t.Fatalf("unexpected remove pin: %+v", req)
			}
			removedRemoteIDs = append(removedRemoteIDs, req.RemoteSubscriptionID)
			return WebhookLifecycleHookRemoveResult{StatusCode: http.StatusNoContent}, nil
		},
	}

	coord := NewWebhookLifecycleCoordinator(mem, masterKey,
		WithWebhookLifecycleClock(func() time.Time { return now }),
		WithWebhookLifecycleOperationExecutor(func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, opID string, _ map[string]any) (int, json.RawMessage, error) {
			// Only patch renewal's renew_step may invoke operationExecutor; recreate register must never call it directly.
			if opID == "subscriptions.update" {
				return http.StatusGone, nil, errors.New("gone")
			}
			t.Fatalf("unexpected direct operationExecutor call %q bypassing RegisterWebhookHook", opID)
			return 0, nil, nil
		}),
		WithWebhookLifecycleHookExecutor(hookExec),
	)

	webhook := store.WorkspaceWebhook{
		ID:               webhookID,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		CallbackURL:      "https://engine.example.com/webhook/rot",
		LifecyclePolicy:  recreateLifecycle,
		ManagedConfig:    &store.WebhookManagedConfig{Events: []string{"issue.created"}},
		ManagedBucketID:  &bucketID,
	}

	// 1. Scheduled recreate rotation calls RegisterWebhookHook, carries cursor state, and encrypts secret.
	rotRes, rotErr := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{
		Subscription: origSub,
		Webhook:      webhook,
	})
	if rotErr != nil || rotRes.Outcome != WebhookLifecycleOutcomeRotated || len(registeredChannels) != 1 {
		t.Fatalf("recreate rotation res=%+v err=%v channels=%v", rotRes, rotErr, registeredChannels)
	}
	drainingOrig := mem.getSub(origID)
	// Predecessor must transition to draining and reference the new active replacement row.
	if drainingOrig.Status != store.WebhookSubscriptionStatusDraining || drainingOrig.SupersededBy == nil {
		t.Fatalf("expected draining predecessor with superseded_by, got %+v", drainingOrig)
	}
	replacement := mem.getSub(*drainingOrig.SupersededBy)
	// Replacement must carry forward state, encrypted signing secret, and all four app attribution columns.
	if string(replacement.State) != `{"page_token":"1042"}` {
		t.Fatalf("replacement cursor state = %s, want page_token 1042", string(replacement.State))
	}
	decrypted, decErr := DecryptWebhookSubscriptionSecret(masterKey, replacement.SecretCiphertext)
	if decErr != nil || decrypted != "whsec_rotated_secret" {
		t.Fatalf("replacement decrypted secret = %q err=%v", decrypted, decErr)
	}
	if replacement.RegisteringAppFamilyID == nil || *replacement.RegisteringAppFamilyID != familyID ||
		replacement.RegisteringAppID == nil || *replacement.RegisteringAppID != appID ||
		replacement.RegisterHookEntryID == nil || *replacement.RegisterHookEntryID != regEntry ||
		replacement.RemoveHookEntryID == nil || *replacement.RemoveHookEntryID != remEntry {
		t.Fatalf("replacement lost registering attribution: %+v", replacement)
	}

	// 2. Draining the superseded predecessor invokes RemoveWebhookHook with rem-orig-1.
	drainingOrig.LeaseOwner = "worker-drain-1"
	mem.putSub(drainingOrig)
	drainRes, drainErr := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{
		Subscription: drainingOrig,
		Webhook:      webhook,
	})
	if drainErr != nil || drainRes.Outcome != WebhookLifecycleOutcomeStopped || !reflect.DeepEqual(removedRemoteIDs, []string{"rem-orig-1"}) {
		t.Fatalf("drain predecessor res=%+v err=%v removed=%v", drainRes, drainErr, removedRemoteIDs)
	}

	// 3. Patch renewal receiving 410 Gone on the replacement self-heals via RegisterWebhookHook.
	patchWebhook := webhook
	patchLifecycle := *msGraphLifecycleContract()
	patchLifecycle.Scope = webhooklifecycle.ScopeWorkspace
	patchLifecycle.Verify = &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited}
	patchLifecycle.Register.Bindings = nil
	patchLifecycle.Register.Extract = &webhooklifecycle.ResponseExtract{RemoteIDPath: "$.id", SigningSecretPath: "$.signing_secret"}
	patchWebhook.LifecyclePolicy = &patchLifecycle

	replacement.LeaseOwner = "worker-patch-410"
	mem.putSub(replacement)
	healRes, healErr := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{
		Subscription: replacement,
		Webhook:      patchWebhook,
	})
	if healErr != nil || healRes.Outcome != WebhookLifecycleOutcomeRotated || len(registeredChannels) != 2 {
		t.Fatalf("410 patch self-heal res=%+v err=%v channels=%v", healRes, healErr, registeredChannels)
	}
}
