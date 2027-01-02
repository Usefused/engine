package sandbox

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"

	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
)

// stubWebhookSubscriptionStore implements store.WebhookSubscriptionStore in memory
// for deterministic ingress verification and hydration enqueueing tests.
type stubWebhookSubscriptionStore struct {
	mu           sync.Mutex
	byChannel    map[string]*store.WebhookSubscription
	primary      map[string]*store.WebhookSubscription
	flaggedCalls []flaggedHydrationCall
	flagErr      error
}

// flaggedHydrationCall records one ingress hydration enqueue attempt for test assertions.
type flaggedHydrationCall struct {
	WebhookID uuid.UUID
	ChannelID string
	TargetID  uuid.UUID
}

// newStubWebhookSubscriptionStore initializes empty lookup maps for ingress lifecycle tests.
func newStubWebhookSubscriptionStore() *stubWebhookSubscriptionStore {
	return &stubWebhookSubscriptionStore{
		byChannel: make(map[string]*store.WebhookSubscription),
		primary:   make(map[string]*store.WebhookSubscription),
	}
}

// seedChannel registers a channel subscription under (webhookID, channelID).
func (s *stubWebhookSubscriptionStore) seedChannel(sub *store.WebhookSubscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byChannel[sub.WebhookID.String()+":"+sub.ChannelID] = sub
}

// seedPrimary registers the primary workspace or connection subscription.
func (s *stubWebhookSubscriptionStore) seedPrimary(sub *store.WebhookSubscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	connKey := "workspace"
	// Distinguish connection-scoped primaries from workspace-scoped primaries.
	if sub.AuthConnectionID != nil {
		connKey = sub.AuthConnectionID.String()
	}
	s.primary[sub.WebhookID.String()+":"+connKey] = sub
}

// GetWebhookSubscriptionByChannel enforces the same active/rotating and grace-window draining
// visibility rules as the PostgreSQL store implementation.
func (s *stubWebhookSubscriptionStore) GetWebhookSubscriptionByChannel(_ context.Context, webhookID uuid.UUID, channelID string, now time.Time) (*store.WebhookSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.byChannel[webhookID.String()+":"+channelID]
	// Missing channels return the canonical not-found sentinel.
	if !ok || sub == nil {
		return nil, store.ErrWebhookSubscriptionNotFound
	}
	// Active and rotating channels accept deliveries unconditionally.
	if sub.Status == store.WebhookSubscriptionStatusActive || sub.Status == store.WebhookSubscriptionStatusRotating {
		cp := *sub
		return &cp, nil
	}
	// Draining channels remain valid strictly while drain_until is in the future.
	if sub.Status == store.WebhookSubscriptionStatusDraining && sub.DrainUntil != nil && sub.DrainUntil.After(now) {
		cp := *sub
		return &cp, nil
	}
	return nil, store.ErrWebhookSubscriptionNotFound
}

// GetPrimaryWebhookSubscription returns the primary subscription for a workspace or connection.
func (s *stubWebhookSubscriptionStore) GetPrimaryWebhookSubscription(_ context.Context, webhookID uuid.UUID, authConnectionID *uuid.UUID) (*store.WebhookSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	connKey := "workspace"
	// Match workspace key when authConnectionID is omitted.
	if authConnectionID != nil {
		connKey = authConnectionID.String()
	}
	sub, ok := s.primary[webhookID.String()+":"+connKey]
	// Missing primary rows return the canonical not-found sentinel.
	if !ok || sub == nil {
		return nil, store.ErrWebhookSubscriptionNotFound
	}
	cp := *sub
	return &cp, nil
}

// FlagWebhookSubscriptionHydratePending records a hydration enqueue and simulates
// routing a draining channel's flag onto its superseded_by active replacement.
func (s *stubWebhookSubscriptionStore) FlagWebhookSubscriptionHydratePending(_ context.Context, webhookID uuid.UUID, channelID string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Propagate injected store errors so fail-closed 500 handling can be verified.
	if s.flagErr != nil {
		return false, s.flagErr
	}
	sub, ok := s.byChannel[webhookID.String()+":"+channelID]
	// Reject flagging when no active or grace-window draining channel matches.
	if !ok || sub == nil {
		return false, nil
	}
	if sub.Status == store.WebhookSubscriptionStatusDraining && (sub.DrainUntil == nil || !sub.DrainUntil.After(now)) {
		return false, nil
	}
	targetID := sub.ID
	// Route draining channel pings onto the active replacement subscription when superseded.
	if sub.SupersededBy != nil {
		targetID = *sub.SupersededBy
	}
	sub.HydratePending = true
	s.flaggedCalls = append(s.flaggedCalls, flaggedHydrationCall{
		WebhookID: webhookID,
		ChannelID: channelID,
		TargetID:  targetID,
	})
	return true, nil
}

// UpsertPendingWebhookSubscription satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) UpsertPendingWebhookSubscription(context.Context, store.WebhookSubscription) (*store.WebhookSubscription, error) {
	return nil, errors.New("not implemented in ingress stub")
}

// BackfillConnectionWebhookSubscriptions satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) BackfillConnectionWebhookSubscriptions(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) (int64, error) {
	return 0, errors.New("not implemented in ingress stub")
}

// ListManagedConnectionWebhooks satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) ListManagedConnectionWebhooks(context.Context, uuid.UUID, uuid.UUID) ([]store.BucketWebhook, error) {
	return nil, errors.New("not implemented in ingress stub")
}

// DrainWebhookSubscriptionsByWebhookID satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) DrainWebhookSubscriptionsByWebhookID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, errors.New("not implemented in ingress stub")
}

// DrainWebhookSubscriptionsByConnectionID satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) DrainWebhookSubscriptionsByConnectionID(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, errors.New("not implemented in ingress stub")
}

// MarkConnectionWebhookSubscriptionsReconnectRequired satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) MarkConnectionWebhookSubscriptionsReconnectRequired(context.Context, uuid.UUID, string, time.Time) (int64, error) {
	return 0, errors.New("not implemented in ingress stub")
}

// ReopenConnectionWebhookSubscriptions satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) ReopenConnectionWebhookSubscriptions(context.Context, uuid.UUID, time.Time) (int64, error) {
	return 0, errors.New("not implemented in ingress stub")
}

// ClaimDueWebhookSubscriptions satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) ClaimDueWebhookSubscriptions(context.Context, string, time.Time, time.Time, int) ([]store.WebhookSubscriptionClaim, error) {
	return nil, errors.New("not implemented in ingress stub")
}

// CompleteWebhookSubscriptionRegistration satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) CompleteWebhookSubscriptionRegistration(context.Context, uuid.UUID, string, string, string, []byte, json.RawMessage, *time.Time, time.Time, time.Time) (bool, error) {
	return false, errors.New("not implemented in ingress stub")
}

// CompleteWebhookSubscriptionRenewal satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) CompleteWebhookSubscriptionRenewal(context.Context, uuid.UUID, string, *time.Time, time.Time, time.Time) (bool, error) {
	return false, errors.New("not implemented in ingress stub")
}

// RotateWebhookSubscription satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) RotateWebhookSubscription(context.Context, uuid.UUID, string, store.WebhookSubscription, time.Time, time.Time) (*store.WebhookSubscription, bool, error) {
	return nil, false, errors.New("not implemented in ingress stub")
}

// MarkWebhookSubscriptionStopped satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) MarkWebhookSubscriptionStopped(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return false, errors.New("not implemented in ingress stub")
}

// RecordWebhookSubscriptionFailure satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) RecordWebhookSubscriptionFailure(context.Context, uuid.UUID, string, store.WebhookSubscriptionStatus, string, time.Time, time.Time) (bool, error) {
	return false, errors.New("not implemented in ingress stub")
}

// ClaimPendingWebhookHydrations satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) ClaimPendingWebhookHydrations(context.Context, string, time.Time, time.Time, int) ([]store.WebhookHydrationClaim, error) {
	return nil, errors.New("not implemented in ingress stub")
}

// CompleteWebhookHydrationCursor satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) CompleteWebhookHydrationCursor(context.Context, uuid.UUID, string, json.RawMessage, bool, time.Time) (bool, error) {
	return false, errors.New("not implemented in ingress stub")
}

// ListWebhookSubscriptionSummaries satisfies store.WebhookSubscriptionStore for ingress test doubles.
func (s *stubWebhookSubscriptionStore) ListWebhookSubscriptionSummaries(context.Context, []uuid.UUID) (map[uuid.UUID]store.WebhookSubscriptionSummary, error) {
	return nil, errors.New("not implemented in ingress stub")
}

// testLifecycleMasterKey returns a deterministic 32-byte AES-256 test key.
func testLifecycleMasterKey() []byte {
	return bytes.Repeat([]byte{0x42}, 32)
}

// encryptTestLifecycleSecret encrypts plaintext using the shared "v1:" + store.EncryptWithDEK format.
func encryptTestLifecycleSecret(t *testing.T, key []byte, plaintext string) []byte {
	t.Helper()
	enc, err := store.EncryptWithDEK(key, plaintext)
	// Encryption failure indicates a broken test key setup.
	if err != nil {
		t.Fatalf("EncryptWithDEK() error = %v", err)
	}
	return []byte("v1:" + enc)
}

// setupLifecycleIngressEnv wires isolated subscription store, master key, wake hook, and test clock with cleanup.
func setupLifecycleIngressEnv(t *testing.T, subStore store.WebhookSubscriptionStore, key []byte, wake func(), now time.Time) {
	t.Helper()
	origStore := getWebhookSubscriptionStore()
	origKey := append([]byte(nil), getWebhookLifecycleMasterKey()...)
	webhookLifecycleStateMu.RLock()
	origWake := globalWebhookHydrateWake
	origNow := webhookLifecycleNowFunc
	webhookLifecycleStateMu.RUnlock()

	SetWebhookSubscriptionStore(subStore)
	SetWebhookLifecycleMasterKey(key)
	SetWebhookHydrateWake(wake)
	webhookLifecycleStateMu.Lock()
	webhookLifecycleNowFunc = func() time.Time { return now }
	webhookLifecycleStateMu.Unlock()

	t.Cleanup(func() {
		SetWebhookSubscriptionStore(origStore)
		SetWebhookLifecycleMasterKey(origKey)
		SetWebhookHydrateWake(origWake)
		webhookLifecycleStateMu.Lock()
		webhookLifecycleNowFunc = origNow
		webhookLifecycleStateMu.Unlock()
	})
}

// buildDriveLifecyclePolicy constructs a valid channel_token + ignore_events + hydrate contract matching Google Drive semantics.
func buildDriveLifecyclePolicy(withHydrate bool) *webhooklifecycle.Config {
	cfg := &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeConnection,
		Verify: &webhooklifecycle.VerifyConfig{
			Mode:         webhooklifecycle.VerifyChannelToken,
			ChannelID:    &signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Goog-Channel-ID"},
			ChannelToken: &signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Goog-Channel-Token"},
			ResourceID:   &signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Goog-Resource-ID"},
			IgnoreEvents: []string{"sync"},
		},
		Register: webhooklifecycle.OperationStep{
			OperationID: "drive.changes.watch",
			Bindings: []webhooklifecycle.ParameterBinding{
				{Location: webhooklifecycle.BindingLocationBody, Name: "id", Value: "${webhook.channel_id}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "token", Value: "${webhook.channel_token}"},
				{Location: webhooklifecycle.BindingLocationBody, Name: "address", Value: "${webhook.callback_url}"},
			},
		},
	}
	// Attach bounded post-ping hydration when exercising async thin-ping flows.
	if withHydrate {
		cfg.Hydrate = &webhooklifecycle.HydrateConfig{
			Step: webhooklifecycle.OperationStep{
				OperationID: "drive.changes.list",
				Bindings: []webhooklifecycle.ParameterBinding{
					{Location: webhooklifecycle.BindingLocationQuery, Name: "pageToken", Value: "${webhook.state.page_token}"},
				},
			},
			ItemsPath:         "changes",
			NextPageTokenPath: "nextPageToken",
			PageTokenBinding:  "pageToken",
			NewCursorPath:     "newStartPageToken",
			CursorStateKey:    "page_token",
			MaxPagesPerPing:   5,
			DeliveryMode:      webhooklifecycle.HydrateFanOut,
			FallbackEventName: "change",
		}
	}
	return cfg
}

// seedManagedWebhook registers a managed bucket webhook row in the in-memory ingress store.
func seedManagedWebhook(slug string, eventExtractionPath string, sigPolicy *signaturepolicy.Config, lifecyclePolicy *webhooklifecycle.Config, authType string, secretRef string) *store.BucketWebhook {
	bw := &store.BucketWebhook{
		ID:                  uuid.New(),
		AccountID:           uuid.New(),
		BucketID:            uuid.New(),
		ServiceID:           uuid.New(),
		ServiceVersionID:    uuid.New(),
		Name:                "docs-webhooks",
		Slug:                slug,
		AuthType:            authType,
		EventExtractionPath: eventExtractionPath,
		SignaturePolicy:     sigPolicy,
		LifecyclePolicy:     lifecyclePolicy,
		SecretRef:           secretRef,
		CallbackURL:         "https://engine.example.test/webhook/" + slug,
	}
	testWebhookConfigStore.set(slug, bw)
	return bw
}

// TestWebhookLifecycleIngress_ChannelTokenVerificationAndAttribution verifies active/draining
// channel tokens, resource_id checks, error concealment, and connection attribution headers.
func TestWebhookLifecycleIngress_ChannelTokenVerificationAndAttribution(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	masterKey := testLifecycleMasterKey()
	subStore := newStubWebhookSubscriptionStore()
	setupLifecycleIngressEnv(t, subStore, masterKey, nil, now)

	const slug = "drive-direct-push"
	ww := seedManagedWebhook(slug, "header.X-Goog-Resource-State", nil, buildDriveLifecyclePolicy(false), "none", "")

	connID := uuid.New()
	activeSub := &store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        ww.ID,
		AuthConnectionID: &connID,
		UserRef:          "user-42",
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusActive,
		ChannelID:        "chan-active",
		ResourceID:       "res-123",
		SecretCiphertext: encryptTestLifecycleSecret(t, masterKey, "tok-secret-active"),
	}
	subStore.seedChannel(activeSub)

	drainFuture := now.Add(2 * time.Minute)
	drainingSub := &store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        ww.ID,
		AuthConnectionID: &connID,
		UserRef:          "user-42",
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusDraining,
		ChannelID:        "chan-draining",
		ResourceID:       "res-old",
		SecretCiphertext: encryptTestLifecycleSecret(t, masterKey, "tok-secret-draining"),
		DrainUntil:       &drainFuture,
	}
	subStore.seedChannel(drainingSub)

	drainExpired := now.Add(-1 * time.Second)
	expiredSub := &store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        ww.ID,
		AuthConnectionID: &connID,
		UserRef:          "user-42",
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusDraining,
		ChannelID:        "chan-expired",
		ResourceID:       "res-exp",
		SecretCiphertext: encryptTestLifecycleSecret(t, masterKey, "tok-secret-expired"),
		DrainUntil:       &drainExpired,
	}
	subStore.seedChannel(expiredSub)

	var published []*nats.Msg
	origPublish := webhookPublishFunc
	webhookPublishFunc = func(msg *nats.Msg) error {
		published = append(published, msg)
		return nil
	}
	t.Cleanup(func() { webhookPublishFunc = origPublish })

	// 1. Valid active channel with empty HTTP body succeeds and embeds connection attribution.
	t.Run("valid active channel empty body", func(t *testing.T) {
		published = nil
		req := makeWebhookRequest(http.MethodPost, slug, "", map[string]string{
			"X-Goog-Channel-ID":     "chan-active",
			"X-Goog-Channel-Token":  "tok-secret-active",
			"X-Goog-Resource-ID":    "res-123",
			"X-Goog-Resource-State": "change",
		})
		w := httptest.NewRecorder()
		webhookIngressHandler(w, req)
		// Verified direct-push delivery must return 200 and publish one attributed message.
		if w.Code != http.StatusOK || len(published) != 1 {
			t.Fatalf("status=%d published=%d body=%s", w.Code, len(published), w.Body.String())
		}
		msg := published[0]
		if msg.Header.Get("X-Fused-Connection-ID") != connID.String() ||
			msg.Header.Get("X-Fused-User-Ref") != "user-42" ||
			msg.Header.Get("X-Fused-Channel-ID") != "chan-active" {
			t.Fatalf("unexpected attribution headers: %+v", msg.Header)
		}
		var payload map[string]any
		if err := json.Unmarshal(msg.Data, &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		fusedConn, _ := payload["fused_connection"].(map[string]any)
		if fusedConn["connection_id"] != connID.String() || fusedConn["user_ref"] != "user-42" || fusedConn["channel_id"] != "chan-active" {
			t.Fatalf("unexpected fused_connection metadata: %#v", fusedConn)
		}
	})

	// 2. Draining channel inside grace window still passes for zero-downtime rotation.
	t.Run("draining channel within drain_until passes", func(t *testing.T) {
		published = nil
		req := makeWebhookRequest(http.MethodPost, slug, "", map[string]string{
			"X-Goog-Channel-ID":     "chan-draining",
			"X-Goog-Channel-Token":  "tok-secret-draining",
			"X-Goog-Resource-ID":    "res-old",
			"X-Goog-Resource-State": "update",
		})
		w := httptest.NewRecorder()
		webhookIngressHandler(w, req)
		if w.Code != http.StatusOK || len(published) != 1 {
			t.Fatalf("expected draining channel within grace window to pass, status=%d published=%d", w.Code, len(published))
		}
	})

	// 3. Invalid token returns 401 and publishes nothing.
	t.Run("invalid token returns 401", func(t *testing.T) {
		published = nil
		req := makeWebhookRequest(http.MethodPost, slug, "", map[string]string{
			"X-Goog-Channel-ID":     "chan-active",
			"X-Goog-Channel-Token":  "wrong-token",
			"X-Goog-Resource-ID":    "res-123",
			"X-Goog-Resource-State": "change",
		})
		w := httptest.NewRecorder()
		webhookIngressHandler(w, req)
		if w.Code != http.StatusUnauthorized || len(published) != 0 {
			t.Fatalf("expected 401 and no publish, status=%d published=%d", w.Code, len(published))
		}
	})

	// 4. Mismatched resource_id returns 401.
	t.Run("mismatched resource_id returns 401", func(t *testing.T) {
		published = nil
		req := makeWebhookRequest(http.MethodPost, slug, "", map[string]string{
			"X-Goog-Channel-ID":     "chan-active",
			"X-Goog-Channel-Token":  "tok-secret-active",
			"X-Goog-Resource-ID":    "res-wrong",
			"X-Goog-Resource-State": "change",
		})
		w := httptest.NewRecorder()
		webhookIngressHandler(w, req)
		if w.Code != http.StatusUnauthorized || len(published) != 0 {
			t.Fatalf("expected 401 on resource_id mismatch, status=%d published=%d", w.Code, len(published))
		}
	})

	// 5. Expired draining channel returns 401.
	t.Run("expired draining channel returns 401", func(t *testing.T) {
		published = nil
		req := makeWebhookRequest(http.MethodPost, slug, "", map[string]string{
			"X-Goog-Channel-ID":     "chan-expired",
			"X-Goog-Channel-Token":  "tok-secret-expired",
			"X-Goog-Resource-ID":    "res-exp",
			"X-Goog-Resource-State": "change",
		})
		w := httptest.NewRecorder()
		webhookIngressHandler(w, req)
		if w.Code != http.StatusUnauthorized || len(published) != 0 {
			t.Fatalf("expected 401 for expired draining channel, status=%d published=%d", w.Code, len(published))
		}
	})

	// 6. Predictable default URL treats channel_token verification as signed.
	t.Run("predictable default route accepts channel_token config", func(t *testing.T) {
		published = nil
		defaultBW := *ww
		testWebhookConfigStore.setByServiceDefault("googledrive", &defaultBW)
		req := makePredictableWebhookRequest(http.MethodPost, "googledrive", "", map[string]string{
			"X-Goog-Channel-ID":     "chan-active",
			"X-Goog-Channel-Token":  "tok-secret-active",
			"X-Goog-Resource-ID":    "res-123",
			"X-Goog-Resource-State": "change",
		})
		w := httptest.NewRecorder()
		predictableWebhookIngressHandler(w, req)
		if w.Code != http.StatusOK || len(published) != 1 {
			t.Fatalf("expected predictable default channel_token webhook to succeed, status=%d published=%d body=%s", w.Code, len(published), w.Body.String())
		}
	})
}

// TestWebhookLifecycleIngress_IgnoreEventsAndAsyncHydrate verifies handshake event suppression
// ("sync") and non-blocking async hydration enqueueing ("change") with colon and dot header syntax.
func TestWebhookLifecycleIngress_IgnoreEventsAndAsyncHydrate(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	masterKey := testLifecycleMasterKey()
	subStore := newStubWebhookSubscriptionStore()
	wakeCalls := 0
	setupLifecycleIngressEnv(t, subStore, masterKey, func() { wakeCalls++ }, now)

	const slug = "drive-hydrate-ingress"
	// Exercise colon-prefixed header extraction path ("header:X-Goog-Resource-State") on an empty body.
	ww := seedManagedWebhook(slug, "header:X-Goog-Resource-State", nil, buildDriveLifecyclePolicy(true), "none", "")

	connID := uuid.New()
	activeID := uuid.New()
	activeSub := &store.WebhookSubscription{
		ID:               activeID,
		WebhookID:        ww.ID,
		AuthConnectionID: &connID,
		UserRef:          "user-drive",
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusActive,
		ChannelID:        "chan-live",
		ResourceID:       "res-drive-1",
		SecretCiphertext: encryptTestLifecycleSecret(t, masterKey, "tok-drive-live"),
	}
	subStore.seedChannel(activeSub)

	drainUntil := now.Add(3 * time.Minute)
	drainingSub := &store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        ww.ID,
		AuthConnectionID: &connID,
		UserRef:          "user-drive",
		Scope:            webhooklifecycle.ScopeConnection,
		Status:           store.WebhookSubscriptionStatusDraining,
		ChannelID:        "chan-prev",
		ResourceID:       "res-drive-0",
		SecretCiphertext: encryptTestLifecycleSecret(t, masterKey, "tok-drive-prev"),
		SupersededBy:     &activeID,
		DrainUntil:       &drainUntil,
	}
	subStore.seedChannel(drainingSub)

	var published int
	origPublish := webhookPublishFunc
	webhookPublishFunc = func(_ *nats.Msg) error { published++; return nil }
	t.Cleanup(func() { webhookPublishFunc = origPublish })

	capture := &captureJetStreamPublisher{}
	executionevent.SetPublisher(executionevent.NewPublisher(capture))
	t.Cleanup(func() { executionevent.SetPublisher(nil) })

	// 1. Handshake "sync" event returns 200 {"status":"ignored"} without publishing or hydrating.
	syncReq := makeWebhookRequest(http.MethodPost, slug, "", map[string]string{
		"X-Goog-Channel-ID":     "chan-live",
		"X-Goog-Channel-Token":  "tok-drive-live",
		"X-Goog-Resource-ID":    "res-drive-1",
		"X-Goog-Resource-State": "sync",
	})
	syncResp := httptest.NewRecorder()
	webhookIngressHandler(syncResp, syncReq)
	if syncResp.Code != http.StatusOK || syncResp.Body.String() != `{"status":"ignored"}` {
		t.Fatalf("sync response status=%d body=%q, want 200 ignored", syncResp.Code, syncResp.Body.String())
	}
	if published != 0 || wakeCalls != 0 || len(subStore.flaggedCalls) != 0 {
		t.Fatalf("sync must not publish or hydrate: published=%d wake=%d flagged=%d", published, wakeCalls, len(subStore.flaggedCalls))
	}
	if capture.message == nil {
		t.Fatal("expected ignored execution receipt to be recorded")
	}

	// 2. Delta "change" ping flags hydrate_pending, invokes wake, skips direct NATS publish, and ACKs 200 accepted.
	changeReq := makeWebhookRequest(http.MethodPost, slug, "", map[string]string{
		"X-Goog-Channel-ID":     "chan-prev",
		"X-Goog-Channel-Token":  "tok-drive-prev",
		"X-Goog-Resource-ID":    "res-drive-0",
		"X-Goog-Resource-State": "change",
	})
	changeResp := httptest.NewRecorder()
	webhookIngressHandler(changeResp, changeReq)
	if changeResp.Code != http.StatusOK || changeResp.Body.String() != `{"status":"accepted"}` {
		t.Fatalf("change response status=%d body=%q, want 200 accepted", changeResp.Code, changeResp.Body.String())
	}
	if published != 0 {
		t.Fatalf("hydrated ingress must not publish thin ping directly, got %d publishes", published)
	}
	if wakeCalls != 1 || len(subStore.flaggedCalls) != 1 {
		t.Fatalf("expected 1 wake and 1 hydrate flag, got wake=%d flagged=%d", wakeCalls, len(subStore.flaggedCalls))
	}
	// Draining channel ping must route its hydrate flag onto the active successor subscription.
	if subStore.flaggedCalls[0].TargetID != activeID {
		t.Fatalf("hydrate target = %s, want active successor %s", subStore.flaggedCalls[0].TargetID, activeID)
	}
}

// TestWebhookLifecycleIngress_VerifyInheritedManagedSigningSecret verifies that VerifyInherited
// with register.extract.signing_secret_path decrypts the primary workspace subscription's
// secret_ciphertext for Stripe-style HMAC-SHA256 verification.
func TestWebhookLifecycleIngress_VerifyInheritedManagedSigningSecret(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	now := time.Now().UTC()
	masterKey := testLifecycleMasterKey()
	subStore := newStubWebhookSubscriptionStore()
	setupLifecycleIngressEnv(t, subStore, masterKey, nil, now)

	const slug = "stripe-managed-secret"
	const signingSecret = "whsec_managed_test_secret_123"
	const body = `{"id":"evt_1","type":"invoice.paid"}`

	stripePolicy := &signaturepolicy.Config{
		Version: signaturepolicy.VersionStructuredHeaders,
		Rules: []signaturepolicy.Rule{{
			Name: "stripe_v1",
			Kind: signaturepolicy.RuleEvent,
			Verification: signaturepolicy.Verification{
				Kind: signaturepolicy.VerificationSignature,
				Signature: &signaturepolicy.SignatureVerification{
					SecretRef: signaturepolicy.WebhookSecretPlaceholder,
					Signature: signaturepolicy.ValueSource{
						Location: signaturepolicy.LocationHeader,
						Name:     "Stripe-Signature",
						Field:    &signaturepolicy.HeaderFieldExtraction{Key: "v1", Separator: ",", Assignment: "="},
					},
					Timestamp: &signaturepolicy.SignatureTimestamp{
						Source: &signaturepolicy.ValueSource{
							Location: signaturepolicy.LocationHeader,
							Name:     "Stripe-Signature",
							Field:    &signaturepolicy.HeaderFieldExtraction{Key: "t", Separator: ",", Assignment: "="},
						},
						MaxAgeMs:    300_000,
						MaxFutureMs: 300_000,
					},
					Components: []signaturepolicy.InputComponent{
						{
							Kind: signaturepolicy.ComponentSource,
							Source: &signaturepolicy.ValueSource{
								Location: signaturepolicy.LocationHeader,
								Name:     "Stripe-Signature",
								Field:    &signaturepolicy.HeaderFieldExtraction{Key: "t", Separator: ",", Assignment: "="},
							},
						},
						{Kind: signaturepolicy.ComponentRawBody},
					},
					ComponentSeparator: ".",
					Algorithm:          signaturepolicy.AlgorithmHMACSHA256,
					Encoding:           signaturepolicy.EncodingHex,
					Comparison:         signaturepolicy.ComparisonConstantTime,
				},
			},
		}},
	}
	lifecycle := &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeWorkspace,
		Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
		Register: webhooklifecycle.OperationStep{
			OperationID: "PostWebhookEndpoints",
			Extract: &webhooklifecycle.ResponseExtract{
				RemoteIDPath:      "id",
				SigningSecretPath: "secret",
			},
		},
	}

	ww := seedManagedWebhook(slug, "body.type", stripePolicy, lifecycle, "none", "")
	subStore.seedPrimary(&store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        ww.ID,
		Scope:            webhooklifecycle.ScopeWorkspace,
		Status:           store.WebhookSubscriptionStatusActive,
		ChannelID:        "stripe-primary",
		RemoteID:         "we_123",
		SecretCiphertext: encryptTestLifecycleSecret(t, masterKey, signingSecret),
	})

	var published []*nats.Msg
	origPublish := webhookPublishFunc
	webhookPublishFunc = func(msg *nats.Msg) error {
		published = append(published, msg)
		return nil
	}
	t.Cleanup(func() { webhookPublishFunc = origPublish })

	timestamp := strconv.FormatInt(now.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte(timestamp + "." + body))
	validHeader := "t=" + timestamp + ",v1=" + hex.EncodeToString(mac.Sum(nil))

	// Valid Stripe signature using decrypted managed signing secret publishes cleanly.
	req := makeWebhookRequest(http.MethodPost, slug, body, map[string]string{"Stripe-Signature": validHeader})
	w := httptest.NewRecorder()
	webhookIngressHandler(w, req)
	if w.Code != http.StatusOK || len(published) != 1 {
		t.Fatalf("expected valid managed inherited signature to publish, status=%d published=%d body=%s", w.Code, len(published), w.Body.String())
	}

	// Tampered signature rejects with 401 and does not publish.
	published = nil
	badReq := makeWebhookRequest(http.MethodPost, slug, body, map[string]string{"Stripe-Signature": "t=" + timestamp + ",v1=0000"})
	badResp := httptest.NewRecorder()
	webhookIngressHandler(badResp, badReq)
	if badResp.Code != http.StatusUnauthorized || len(published) != 0 {
		t.Fatalf("expected 401 on invalid managed signature, status=%d published=%d", badResp.Code, len(published))
	}
}

// TestPublishHydratedWebhookEvent_SubjectHeadersAndEnvelope verifies that hydrated
// events reuse the canonical NATS subject, attribution headers, and fused_connection metadata.
func TestPublishHydratedWebhookEvent_SubjectHeadersAndEnvelope(t *testing.T) {
	var got *nats.Msg
	origPublish := webhookPublishFunc
	webhookPublishFunc = func(msg *nats.Msg) error {
		got = msg
		return nil
	}
	t.Cleanup(func() { webhookPublishFunc = origPublish })

	accID := uuid.New()
	bucketID := uuid.New()
	svcID := uuid.New()
	verID := uuid.New()
	webhookID := uuid.New()
	connID := uuid.New()

	bw := store.BucketWebhook{
		ID:               webhookID,
		AccountID:        accID,
		BucketID:         bucketID,
		ServiceID:        svcID,
		ServiceVersionID: verID,
		Name:             "docs-sync",
		Slug:             "abc123456789",
	}
	sub := store.WebhookSubscription{
		ID:               uuid.New(),
		WebhookID:        webhookID,
		BucketID:         bucketID,
		AuthConnectionID: &connID,
		UserRef:          "user-99",
		ChannelID:        "chan-hydrated-1",
	}

	err := PublishHydratedWebhookEvent(context.Background(), bw, sub, "change", json.RawMessage(`{"fileId":"file-1"}`))
	if err != nil {
		t.Fatalf("PublishHydratedWebhookEvent() error = %v", err)
	}
	if got == nil {
		t.Fatal("expected NATS message to be published")
	}
	wantSubject := "webhooks." + accID.String() + "." + bucketID.String() + "." + svcID.String() + ".docs-sync.change"
	if got.Subject != wantSubject {
		t.Fatalf("subject = %q, want %q", got.Subject, wantSubject)
	}
	if got.Header.Get("X-Fused-Connection-ID") != connID.String() ||
		got.Header.Get("X-Fused-User-Ref") != "user-99" ||
		got.Header.Get("X-Fused-Channel-ID") != "chan-hydrated-1" ||
		got.Header.Get("X-Fused-Webhook-Provenance") != "hydrated" {
		t.Fatalf("unexpected NATS headers: %+v", got.Header)
	}
	var envelope map[string]any
	if err := json.Unmarshal(got.Data, &envelope); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	bodyMap, _ := envelope["body"].(map[string]any)
	fusedConn, _ := envelope["fused_connection"].(map[string]any)
	if bodyMap["fileId"] != "file-1" {
		t.Fatalf("unexpected envelope body: %#v", bodyMap)
	}
	if fusedConn["connection_id"] != connID.String() || fusedConn["user_ref"] != "user-99" {
		t.Fatalf("unexpected fused_connection: %#v", fusedConn)
	}
}
