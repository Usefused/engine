package sandbox

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/webhookverify"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"

	"github.com/Usefused/engine/internal/engine/store"
)

// ─── helpers ──────────────────────────────────────────────────────────────────

// withEntitlement installs a temporary RuntimeEntitlement for the duration of a test.
func withEntitlement(t *testing.T, rt models.RuntimeEntitlement) {
	t.Helper()
	old := entitlement.LiveEntitlement.Load()
	entitlement.LiveEntitlement.Store(rt)
	t.Cleanup(func() { entitlement.LiveEntitlement.Store(old) })
}

// captureJetStreamPublisher records the most recent JetStream message published by tests.
type captureJetStreamPublisher struct {
	message *nats.Msg
}

// PublishMsgJS captures the published NATS message for test assertions.
func (p *captureJetStreamPublisher) PublishMsgJS(message *nats.Msg) (*nats.PubAck, error) {
	p.message = message
	return &nats.PubAck{}, nil
}

func hmacBodySig(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

// stubWebhookConfigStore is a package-level, in-memory stand-in for the real
// Postgres-backed BucketWebhookStore, letting tests seed bucket webhooks by slug
// or (bucket_id, service_id, name) without standing up a live DB or NATS server.
type stubWebhookConfigStore struct {
	mu              sync.RWMutex
	defaultBucketID uuid.UUID
	servicesByKey   map[string]uuid.UUID
	bySlug          map[string]*store.BucketWebhook
	byKey           map[string]*store.BucketWebhook
	knownEvents     map[string]map[string]bool
	catalogErr      error
	catalogCalls    int
}

// BucketWebhooks returns the in-memory stub as a store.BucketWebhookRepository.
func (s *stubWebhookConfigStore) BucketWebhooks() store.BucketWebhookRepository {
	return s
}

// LoadDefaultBucketID returns the synthetic workspace default bucket UUID for predictable /webhook/svc/{service} lookups.
func (s *stubWebhookConfigStore) LoadDefaultBucketID(_ context.Context) (uuid.UUID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Return ErrBucketNotFound when no default bucket has been seeded yet.
	if s.defaultBucketID == uuid.Nil {
		return uuid.Nil, store.ErrBucketNotFound
	}
	return s.defaultBucketID, nil
}

// ResolveWorkspaceServiceIDsByKeys maps lowercase service slugs to seeded test service UUIDs.
func (s *stubWebhookConfigStore) ResolveWorkspaceServiceIDsByKeys(_ context.Context, keys []string) (map[string]uuid.UUID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]uuid.UUID, len(keys))
	for _, key := range keys {
		// Emit only exact seeded service slugs.
		if id, ok := s.servicesByKey[key]; ok {
			out[key] = id
		}
	}
	return out, nil
}

// HasServiceContractWebhookEvent implements store.WebhookEventCatalogChecker for in-memory ingress tests.
func (s *stubWebhookConfigStore) HasServiceContractWebhookEvent(_ context.Context, serviceID, serviceVersionID uuid.UUID, eventName string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.catalogCalls++
	// Propagate injected lookup errors so tests can verify fail-closed fallback to UNKNOWN.
	if s.catalogErr != nil {
		return false, s.catalogErr
	}
	key := serviceID.String() + ":" + serviceVersionID.String()
	return s.knownEvents[key][eventName], nil
}

// setKnownEvents seeds the allowlisted catalog event names for a seeded slug's service version.
func (s *stubWebhookConfigStore) setKnownEvents(serviceID, serviceVersionID uuid.UUID, events ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Lazily initialize the per-service-version event map for tests that configure allowlists.
	if s.knownEvents == nil {
		s.knownEvents = make(map[string]map[string]bool)
	}
	key := serviceID.String() + ":" + serviceVersionID.String()
	allowed := make(map[string]bool, len(events))
	for _, name := range events {
		allowed[name] = true
	}
	s.knownEvents[key] = allowed
}

// UpsertBucketWebhook stores a bucket webhook in memory for stub repository completeness.
func (s *stubWebhookConfigStore) UpsertBucketWebhook(_ context.Context, webhook store.BucketWebhook) (*store.BucketWebhook, error) {
	cp := webhook
	s.set(cp.Slug, &cp)
	return &cp, nil
}

// GetBucketWebhook returns a bucket webhook by bucket and ID for stub repository completeness.
func (s *stubWebhookConfigStore) GetBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID) (*store.BucketWebhook, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, bw := range s.bySlug {
		if bw.BucketID == bucketID && bw.ID == webhookID {
			return bw, nil
		}
	}
	return nil, store.ErrBucketWebhookNotFound
}

// GetBucketWebhookBySlug looks up a seeded bucket webhook by its exact opaque URL slug.
func (s *stubWebhookConfigStore) GetBucketWebhookBySlug(_ context.Context, slug string) (*store.BucketWebhook, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	bw, ok := s.bySlug[slug]
	if !ok {
		return nil, store.ErrBucketWebhookNotFound
	}
	return bw, nil
}

// GetBucketWebhookByKey looks up a seeded bucket webhook by (bucket_id, service_id, name).
func (s *stubWebhookConfigStore) GetBucketWebhookByKey(_ context.Context, bucketID, serviceID uuid.UUID, name string) (*store.BucketWebhook, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := bucketID.String() + ":" + serviceID.String() + ":" + name
	bw, ok := s.byKey[key]
	if !ok {
		return nil, store.ErrBucketWebhookNotFound
	}
	return bw, nil
}

// ListBucketWebhooks lists seeded bucket webhooks belonging to bucketID.
func (s *stubWebhookConfigStore) ListBucketWebhooks(_ context.Context, bucketID uuid.UUID) ([]store.BucketWebhook, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []store.BucketWebhook
	for _, bw := range s.bySlug {
		if bw.BucketID == bucketID {
			out = append(out, *bw)
		}
	}
	return out, nil
}

// DeleteBucketWebhook removes a seeded bucket webhook for stub repository completeness.
func (s *stubWebhookConfigStore) DeleteBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for slug, bw := range s.bySlug {
		if bw.BucketID == bucketID && bw.ID == webhookID {
			delete(s.bySlug, slug)
			return nil
		}
	}
	return store.ErrBucketWebhookNotFound
}

// set seeds one bucket webhook under its opaque slug and canonical (bucket, service, name) key.
func (s *stubWebhookConfigStore) set(slug string, bw *store.BucketWebhook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bySlug == nil {
		s.bySlug = make(map[string]*store.BucketWebhook)
	}
	if s.byKey == nil {
		s.byKey = make(map[string]*store.BucketWebhook)
	}
	s.bySlug[slug] = bw
	s.byKey[bw.BucketID.String()+":"+bw.ServiceID.String()+":"+bw.Name] = bw
}

// setByServiceDefault seeds the predictable default-bucket registration for serviceSlug.
func (s *stubWebhookConfigStore) setByServiceDefault(serviceSlug string, bw *store.BucketWebhook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.defaultBucketID == uuid.Nil {
		s.defaultBucketID = uuid.New()
	}
	if s.servicesByKey == nil {
		s.servicesByKey = make(map[string]uuid.UUID)
	}
	if s.byKey == nil {
		s.byKey = make(map[string]*store.BucketWebhook)
	}
	bw.BucketID = s.defaultBucketID
	bw.Name = messaging.DefaultBucketWebhookName
	s.servicesByKey[serviceSlug] = bw.ServiceID
	s.byKey[bw.BucketID.String()+":"+bw.ServiceID.String()+":"+bw.Name] = bw
}

var testWebhookConfigStore = &stubWebhookConfigStore{}

type webhookMockSecretResolver struct {
	secrets map[string]string // key: "<accountID>:<bucketID>:<secretRef>"
}

func (m *webhookMockSecretResolver) ResolveExecutionCredentials(_ context.Context, request CredentialRequest) (map[string]any, []store.BucketValue, error) {
	return request.Passthrough, nil, nil
}

func (m *webhookMockSecretResolver) GetWebhookSecret(ctx context.Context, accountID, bucketID uuid.UUID, secretRef string) (string, error) {
	key := accountID.String() + ":" + bucketID.String() + ":" + secretRef
	return m.secrets[key], nil
}

var testSecretResolver = &webhookMockSecretResolver{secrets: make(map[string]string)}

func init() {
	globalWebhookConfigStore = testWebhookConfigStore
	globalSecretResolver = testSecretResolver
}

// seedConfig registers a synthetic bucket webhook route in the in-memory ingress store for tests.
func seedConfig(slug string, cfg *webhookConfig, signingSecret string) *store.BucketWebhook {
	accID := uuid.New()
	svcID := uuid.New()
	bucketID := cfg.BucketID
	// Populate a synthetic owning bucket UUID when callers omit one so 6-segment NATS routing succeeds.
	if bucketID == uuid.Nil {
		bucketID = uuid.New()
	}
	svcVerID := cfg.ServiceVersionID
	// Populate a synthetic service version ID when callers omit one so catalog lookups have a valid key.
	if svcVerID == uuid.Nil {
		svcVerID = uuid.New()
	}
	hookName := cfg.Name
	// Default synthetic webhook name to "test-label" when callers omit an explicit bucket webhook name.
	if hookName == "" {
		hookName = "test-label"
	}
	const secretRef = "${bucket.default.secret.test-label}"
	bw := &store.BucketWebhook{
		ID:                  uuid.New(),
		AccountID:           accID,
		BucketID:            bucketID,
		ServiceID:           svcID,
		ServiceVersionID:    svcVerID,
		Name:                hookName,
		Slug:                slug,
		EventExtractionPath: cfg.EventExtractionPath,
		AuthType:            cfg.AuthType,
		AuthLocation:        cfg.AuthLocation,
		AuthKeyName:         cfg.AuthKeyName,
		SignatureHeader:     cfg.SignatureHeader,
		VerificationHeaders: cfg.VerificationHeaders,
		SignaturePolicy:     cfg.SignaturePolicy,
		CallbackURL:         cfg.CallbackURL,
	}
	// Seed the test secret resolver under the owning bucket UUID when signing is configured.
	if signingSecret != "" {
		bw.SecretRef = secretRef
		key := accID.String() + ":" + bucketID.String() + ":" + secretRef
		testSecretResolver.secrets[key] = signingSecret
	}
	testWebhookConfigStore.set(slug, bw)
	return bw
}

// makeWebhookRequest constructs a chi-routed request matching the Engine's
// /webhook/{urlSlug} pattern so chi.URLParam resolves correctly in tests.
func makeWebhookRequest(method, slug, body string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(method, "/webhook/"+slug, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// Wire chi route context so URLParam("urlSlug") resolves.
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("urlSlug", slug)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

// ─── Auth gate: bad HMAC → event must NOT be published ────────────────────────

// TestWebhookHandler_BadHMAC_EventDropped proves that a request with a tampered
// body (HMAC mismatch) is rejected before publishWebhookEvent is reached.
func TestWebhookHandler_BadHMAC_EventDropped(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	const slug = "slug-bad-hmac"
	seedConfig(slug, &webhookConfig{
		AuthType:        "hmac_signature",
		SignatureHeader: "X-Signature",
		AccountID:       "acc-1",
		ServiceID:       "svc-1",
	}, "real-secret")

	// Sign a DIFFERENT body to create a mismatch.
	sig := hmacBodySig("real-secret", `{"original":"body"}`)
	req := makeWebhookRequest(http.MethodPost, slug, `{"tampered":"body"}`, map[string]string{
		"X-Signature": sig,
	})
	w := httptest.NewRecorder()

	webhookIngressHandler(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized, got %d", w.Code)
	}
}

func TestWebhookHandler_RejectionEventDeniesConfiguredHeaderName(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	const slug = "slug-bounded"
	const headerName = "X-Customer-Secret-Header"
	seedConfig(slug, &webhookConfig{
		AuthType: "signature_header", VerificationHeaders: []string{headerName},
	}, "")
	capture := &captureJetStreamPublisher{}
	executionevent.SetPublisher(executionevent.NewPublisher(capture))
	t.Cleanup(func() { executionevent.SetPublisher(nil) })

	w := httptest.NewRecorder()
	webhookIngressHandler(w, makeWebhookRequest(http.MethodPost, slug, `{}`, nil))
	if w.Code != http.StatusUnauthorized || capture.message == nil {
		t.Fatalf("expected rejected request and audit event, status=%d event=%v", w.Code, capture.message != nil)
	}
	var envelope models.EngineExecutionEventEnvelope
	if err := json.Unmarshal(capture.message.Data, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Event.FailureReason != webhookverify.CodeVerificationHeaderMiss {
		t.Fatalf("failure reason = %q", envelope.Event.FailureReason)
	}
	if bytes.Contains(capture.message.Data, []byte(headerName)) {
		t.Fatal("configured header name leaked into durable execution event")
	}
}

// ─── Auth gate: valid HMAC → event IS published ───────────────────────────────

// TestWebhookHandler_ValidHMAC_EventPublished proves that a correctly signed
// request flows through auth, supports full-length bwh_ slugs without truncation,
// and publishes strictly onto the 6-segment bucket-isolated NATS subject.
func TestWebhookHandler_ValidHMAC_EventPublished(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	const slug = "bwh_0123456789abcdef0123456789abcdef"
	const body = `{"event":"charge.succeeded"}`
	sig := hmacBodySig("real-secret", body)

	bw := seedConfig(slug, &webhookConfig{
		AuthType:            "hmac_signature",
		SignatureHeader:     "X-Signature",
		EventExtractionPath: "body.event",
		Name:                "eu-prod",
	}, "real-secret")

	// Capture published NATS message; restore after the test.
	var published []*nats.Msg
	orig := webhookPublishFunc
	webhookPublishFunc = func(msg *nats.Msg) error { published = append(published, msg); return nil }
	defer func() { webhookPublishFunc = orig }()

	req := makeWebhookRequest(http.MethodPost, slug, body, map[string]string{
		"X-Signature": sig,
	})
	w := httptest.NewRecorder()

	webhookIngressHandler(w, req)

	// Auth passed — rejection codes must NOT appear.
	if w.Code != http.StatusOK {
		t.Errorf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}
	if len(published) != 1 {
		t.Fatalf("expected publishWebhookEvent to be called once, got %d", len(published))
	}
	wantSubject, err := messaging.BuildBucketWebhookSubject(bw.AccountID, bw.BucketID, bw.ServiceID, "eu-prod", "charge.succeeded")
	if err != nil {
		t.Fatalf("BuildBucketWebhookSubject: %v", err)
	}
	// Verify canonical 6-segment NATS subject and deduplication headers match EventStreamHandler and TriggerDispatchWorker.
	if published[0].Subject != wantSubject {
		t.Fatalf("published subject = %q, want %q", published[0].Subject, wantSubject)
	}
	if published[0].Header.Get(nats.MsgIdHdr) == "" || published[0].Header.Get("X-Fused-Bucket-ID") != bw.BucketID.String() {
		t.Fatalf("missing canonical bucket/dedupe headers: %+v", published[0].Header)
	}
}

func TestWebhookHandler_StructuredCallbackSignatureIgnoresSpoofedHost(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	const slug = "structured-callback"
	const callbackURL = "https://trusted.example/webhook/structured-callback"
	const secretRef = "${bucket.default.secret.test-label}"
	const body = `{"event":"updated"}`
	policy := &signaturepolicy.Config{Version: 1, Rules: []signaturepolicy.Rule{{
		Name: "event", Kind: signaturepolicy.RuleEvent, Verification: signaturepolicy.Verification{
			Kind: signaturepolicy.VerificationSignature, Signature: &signaturepolicy.SignatureVerification{
				SecretRef: secretRef, Signature: signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Signature"},
				Components: []signaturepolicy.InputComponent{{Kind: signaturepolicy.ComponentRawBody}, {Kind: signaturepolicy.ComponentExactCallbackURL}},
				Algorithm:  signaturepolicy.AlgorithmHMACSHA1, Encoding: signaturepolicy.EncodingBase64, Comparison: signaturepolicy.ComparisonConstantTime,
			},
		},
	}}}
	seedConfig(slug, &webhookConfig{SignaturePolicy: policy, CallbackURL: callbackURL, EventExtractionPath: "body.event"}, "secret")
	mac := hmac.New(sha1.New, []byte("secret"))
	_, _ = mac.Write([]byte(body + callbackURL))
	req := makeWebhookRequest(http.MethodPost, slug, body, map[string]string{
		"X-Signature": base64.StdEncoding.EncodeToString(mac.Sum(nil)), "X-Forwarded-Host": "attacker.invalid",
	})
	req.Host = "attacker.invalid"
	previous := webhookPublishFunc
	webhookPublishFunc = func(*nats.Msg) error { return nil }
	t.Cleanup(func() { webhookPublishFunc = previous })
	w := httptest.NewRecorder()
	webhookIngressHandler(w, req)
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("trusted callback signature rejected: %s", w.Body.String())
	}
}

// ─── Unknown slug gate ──────────────────────────────────────────────────────

// TestWebhookHandler_UnknownSlug_404 proves that a slug with no matching
// fused_bucket_webhooks row (never registered, or already removed) 404s
// before any auth logic runs -- there's no config to validate against.
func TestWebhookHandler_UnknownSlug_404(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	req := makeWebhookRequest(http.MethodPost, "slug-never-registered", `{}`, nil)
	w := httptest.NewRecorder()

	webhookIngressHandler(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 for an unregistered slug, got %d", w.Code)
	}
}

// ─── Static token gate ────────────────────────────────────────────────────────

// TestWebhookHandler_StaticToken_MissingToken_Rejects proves that a request
// without the required token header is rejected before publish.
func TestWebhookHandler_StaticToken_MissingToken_Rejects(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	const slug = "slug-static-token"
	seedConfig(slug, &webhookConfig{
		AuthType:     "static_token",
		AuthLocation: "header",
		AuthKeyName:  "X-Webhook-Token",
		AccountID:    "acc-4",
		ServiceID:    "svc-4",
	}, "secret")

	req := makeWebhookRequest(http.MethodPost, slug, `{}`, nil) // no token header
	w := httptest.NewRecorder()

	webhookIngressHandler(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

// TestWebhookHandler_StaticToken_ValidToken_PassesAuth proves that a correctly
// supplied token passes the auth gate and reaches the publish step.
func TestWebhookHandler_StaticToken_ValidToken_PassesAuth(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	const slug = "slug-static-valid"
	seedConfig(slug, &webhookConfig{
		AuthType:     "static_token",
		AuthLocation: "header",
		AuthKeyName:  "X-Webhook-Token",
		AccountID:    "acc-5",
		ServiceID:    "svc-5",
	}, "good-secret")

	// Replace the real NATS publish with a no-op; restore after the test.
	var published int
	orig := webhookPublishFunc
	webhookPublishFunc = func(_ *nats.Msg) error { published++; return nil }
	defer func() { webhookPublishFunc = orig }()

	req := makeWebhookRequest(http.MethodPost, slug, `{}`, map[string]string{
		"X-Webhook-Token": "good-secret",
	})
	w := httptest.NewRecorder()

	webhookIngressHandler(w, req)

	if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
		t.Errorf("expected auth to pass, got %d: %s", w.Code, w.Body.String())
	}
	if published != 1 {
		t.Errorf("expected publishWebhookEvent to be called once, got %d", published)
	}
}

func TestShouldObserveWebhookSchemaUsesDeploymentMode(t *testing.T) {
	t.Setenv("FUSED_ENV", "development")
	if shouldObserveWebhookSchema() {
		t.Fatal("development engines should not publish schema observations")
	}

	t.Setenv("FUSED_ENV", "production")
	if !shouldObserveWebhookSchema() {
		t.Fatal("production engines should publish schema observations")
	}
}

// makePredictableWebhookRequest constructs a chi-routed request for the
// /webhook/svc/{service} predictable-default route.
func makePredictableWebhookRequest(method, service, body string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(method, "/webhook/svc/"+service, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("service", service)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

// seedDefaultConfig seeds the predictable default-bucket lookup key with a
// canonical "default" bucket webhook registration.
func seedDefaultConfig(serviceSlug string, cfg *webhookConfig, signingSecret string) *store.BucketWebhook {
	accID := uuid.New()
	svcID := uuid.New()
	const secretRef = "${bucket.default.secret.default-signing}"
	bw := &store.BucketWebhook{
		ID:                  uuid.New(),
		AccountID:           accID,
		ServiceID:           svcID,
		ServiceVersionID:    uuid.New(),
		Name:                messaging.DefaultBucketWebhookName,
		Slug:                "bwh_default_" + serviceSlug,
		EventExtractionPath: cfg.EventExtractionPath,
		AuthType:            cfg.AuthType,
		AuthLocation:        cfg.AuthLocation,
		AuthKeyName:         cfg.AuthKeyName,
		SignatureHeader:     cfg.SignatureHeader,
		VerificationHeaders: cfg.VerificationHeaders,
		SignaturePolicy:     cfg.SignaturePolicy,
		CallbackURL:         cfg.CallbackURL,
	}
	testWebhookConfigStore.setByServiceDefault(serviceSlug, bw)
	// Register the signing secret under the resolved default bucket UUID when signing is configured.
	if signingSecret != "" {
		bw.SecretRef = secretRef
		testSecretResolver.secrets[accID.String()+":"+bw.BucketID.String()+":"+secretRef] = signingSecret
	}
	return bw
}

// TestWebhookHandler_PredictableDefault_UnsignedRejected proves the guessable
// default URL never accepts a registration without signature verification.
func TestWebhookHandler_PredictableDefault_UnsignedRejected(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	seedDefaultConfig("github", &webhookConfig{}, "")
	w := httptest.NewRecorder()
	predictableWebhookIngressHandler(w, makePredictableWebhookRequest(http.MethodPost, "github", `{}`, nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unsigned default webhook, got %d", w.Code)
	}
}

// TestWebhookHandler_PredictableDefault_SignedPublishes proves a signed default
// registration ingests through the shared verification/publish path.
func TestWebhookHandler_PredictableDefault_SignedPublishes(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	const body = `{"event":"charge.succeeded"}`
	sig := hmacBodySig("real-secret", body)
	seedDefaultConfig("github", &webhookConfig{
		AuthType:        "hmac_signature",
		SignatureHeader: "X-Signature",
	}, "real-secret")

	var published int
	orig := webhookPublishFunc
	webhookPublishFunc = func(_ *nats.Msg) error { published++; return nil }
	defer func() { webhookPublishFunc = orig }()

	w := httptest.NewRecorder()
	predictableWebhookIngressHandler(w, makePredictableWebhookRequest(http.MethodPost, "github", body, map[string]string{"X-Signature": sig}))
	if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
		t.Fatalf("expected signed default webhook to publish, got %d: %s", w.Code, w.Body.String())
	}
	if published != 1 {
		t.Fatalf("expected publish once, got %d", published)
	}
}

// TestWebhookRoutesPredictableDefaultTakesPrecedence proves /webhook/svc/{service}
// routes to the predictable-default handler rather than the two-segment token
// route (urlSlug="svc", eventName="{service}"), which would 404 on slug "svc".
func TestWebhookRoutesPredictableDefaultTakesPrecedence(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	seedDefaultConfig("github", &webhookConfig{}, "")

	r := chi.NewRouter()
	InitWebhookRoutes(r)
	req := httptest.NewRequest(http.MethodPost, "/webhook/svc/github", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	// The predictable handler rejects the unsigned default with 403; a token
	// route misroute would look up slug "svc" and return 404 instead.
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected predictable default route (403), got %d", w.Code)
	}
}

// TestWebhookPublishFailureReturnsOpaqueError proves raw NATS/broker errors never leak to external webhook senders.
func TestWebhookPublishFailureReturnsOpaqueError(t *testing.T) {
	withEntitlement(t, models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	const slug = "slug-publish-failure"
	seedConfig(slug, &webhookConfig{
		AuthType:            "static_token",
		AuthLocation:        "header",
		AuthKeyName:         "X-Token",
		EventExtractionPath: "body.event",
	}, "good-token")

	orig := webhookPublishFunc
	webhookPublishFunc = func(_ *nats.Msg) error {
		return errors.New("nats://internal-jetstream-node-1:4222 stream quota exceeded")
	}
	t.Cleanup(func() { webhookPublishFunc = orig })

	req := makeWebhookRequest(http.MethodPost, slug, `{"event":"invoice.paid"}`, map[string]string{"X-Token": "good-token"})
	w := httptest.NewRecorder()
	webhookIngressHandler(w, req)
	// Publish failures must return HTTP 500 with an opaque message and zero broker details.
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on broker publish failure, got %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	// Confirm raw NATS connection details are stripped from the HTTP response body.
	if strings.Contains(body, "nats://") || strings.Contains(body, "quota") || !strings.Contains(body, "internal server error") {
		t.Fatalf("expected opaque internal server error without broker details, got %q", body)
	}
}

// TestWebhookSecretResolutionFailsClosedWithoutPanicking verifies nil resolver and invalid AccountID
// fail closed instead of panicking with nil dereferences or uuid.MustParse.
func TestWebhookSecretResolutionFailsClosedWithoutPanicking(t *testing.T) {
	ctx := context.Background()
	validCfg := &webhookConfig{
		AccountID:      uuid.NewString(),
		SecretBucketID: uuid.New(),
		SecretRef:      "whsec_signing",
	}
	badAccountCfg := &webhookConfig{
		AccountID:      "not-a-uuid",
		SecretBucketID: uuid.New(),
		SecretRef:      "whsec_signing",
	}

	prevResolver := SetSecretResolver(nil)
	t.Cleanup(func() { SetSecretResolver(prevResolver) })

	var sub *store.WebhookSubscription
	// Nil globalSecretResolver must fail closed on managed signature resolution.
	if _, err := resolveManagedSignatureSecret(ctx, validCfg, validCfg.SecretRef, &sub); err == nil {
		t.Fatal("expected error when globalSecretResolver is nil in resolveManagedSignatureSecret")
	}
	// Nil globalSecretResolver must fail closed on legacy auth secret resolution.
	if _, _, status, _, err := resolveLegacyAuthSecret(ctx, validCfg); err == nil || status != http.StatusInternalServerError {
		t.Fatalf("expected 500 error when globalSecretResolver is nil, got status=%d err=%v", status, err)
	}

	// Restore a non-nil stub resolver so AccountID parsing is exercised explicitly.
	SetSecretResolver(&webhookMockSecretResolver{secrets: map[string]string{}})
	// Malformed AccountID must return an error rather than panicking in resolveManagedSignatureSecret.
	if _, err := resolveManagedSignatureSecret(ctx, badAccountCfg, badAccountCfg.SecretRef, &sub); err == nil {
		t.Fatal("expected error for malformed AccountID in resolveManagedSignatureSecret")
	}
	// Malformed AccountID must return a 500 error rather than panicking in resolveLegacyAuthSecret.
	if _, _, status, _, err := resolveLegacyAuthSecret(ctx, badAccountCfg); err == nil || status != http.StatusInternalServerError {
		t.Fatalf("expected 500 error for malformed AccountID, got status=%d err=%v", status, err)
	}
}
