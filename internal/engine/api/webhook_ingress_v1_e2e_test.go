package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/executionappvm/qjswasm"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/engine/worker"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

const webhookReconcileBillingOpsSource = `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("billing-ops", { version: "1.0.0" }, () => {
  const reconcilePaidInvoice = useFunction({
    description: "Verify a paid invoice against Acme Billing when invoice.paid arrives.",
    input: z.object({
      event: z.string(),
      payload: z.object({
        body: z.object({
          type: z.string(),
          data: z.object({
            invoice_id: z.string(),
            amount_cents: z.number(),
          }),
        }),
      }),
      trigger: z.object({
        id: z.string(),
        webhook_name: z.string(),
        event_name: z.string(),
      }),
    }),
    output: z.object({
      reconciled: z.boolean(),
      invoiceId: z.string(),
      customerEmail: z.string(),
      webhookName: z.string(),
      eventName: z.string(),
    }),
    idempotency: "off",
    async execute(input, { fused }) {
      const invoiceId = input.payload.body.data.invoice_id;
      const invoice = await fused.call("acme-billing:getInvoice", { invoiceId });
      return {
        reconciled: invoice.status === "paid",
        invoiceId: invoice.id,
        customerEmail: invoice.customerEmail,
        webhookName: input.trigger.webhook_name,
        eventName: input.trigger.event_name,
      };
    },
  });

  return { reconcilePaidInvoice };
});`

// webhookIngressE2EStore extends e2eTokenRuntimeStore with fused_bucket_webhooks,
// decoupled triggers, and atomic trigger delivery reservations for full live E2E tests.
type webhookIngressE2EStore struct {
	*e2eTokenRuntimeStore
	whMu       sync.RWMutex
	hooksByID  map[uuid.UUID]store.BucketWebhook
	triggers   map[uuid.UUID]store.Trigger
	deliveries map[string]uuid.UUID
}

// newWebhookIngressE2EStore initializes bucket-webhook, trigger, and delivery tracking over base.
func newWebhookIngressE2EStore(base *e2eTokenRuntimeStore) *webhookIngressE2EStore {
	return &webhookIngressE2EStore{
		e2eTokenRuntimeStore: base,
		hooksByID:            make(map[uuid.UUID]store.BucketWebhook),
		triggers:             make(map[uuid.UUID]store.Trigger),
		deliveries:           make(map[string]uuid.UUID),
	}
}

// BucketWebhooks exposes the in-memory fused_bucket_webhooks repository.
func (s *webhookIngressE2EStore) BucketWebhooks() store.BucketWebhookRepository { return s }

// UpsertBucketWebhook stores one bucket-owned webhook registration in memory.
func (s *webhookIngressE2EStore) UpsertBucketWebhook(_ context.Context, wh store.BucketWebhook) (*store.BucketWebhook, error) {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	copied := wh
	s.hooksByID[copied.ID] = copied
	return &copied, nil
}

// GetBucketWebhook loads a bucket-owned webhook registration by bucket and ID.
func (s *webhookIngressE2EStore) GetBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID) (*store.BucketWebhook, error) {
	s.whMu.RLock()
	defer s.whMu.RUnlock()
	hook, ok := s.hooksByID[webhookID]
	// Enforce exact bucket ownership when resolving by (bucketID, webhookID).
	if !ok || hook.BucketID != bucketID {
		return nil, store.ErrBucketWebhookNotFound
	}
	copied := hook
	return &copied, nil
}

// GetBucketWebhookByKey loads a bucket-owned webhook registration by (bucket, service, name).
func (s *webhookIngressE2EStore) GetBucketWebhookByKey(_ context.Context, bucketID, serviceID uuid.UUID, name string) (*store.BucketWebhook, error) {
	s.whMu.RLock()
	defer s.whMu.RUnlock()
	for _, hook := range s.hooksByID {
		// Match exact bucket, service, and case-insensitive webhook name.
		if hook.BucketID == bucketID && hook.ServiceID == serviceID && strings.EqualFold(hook.Name, name) {
			copied := hook
			return &copied, nil
		}
	}
	return nil, store.ErrBucketWebhookNotFound
}

// GetBucketWebhookBySlug resolves an inbound /webhook/{urlSlug} registration directly from fused_bucket_webhooks.
func (s *webhookIngressE2EStore) GetBucketWebhookBySlug(_ context.Context, urlSlug string) (*store.BucketWebhook, error) {
	s.whMu.RLock()
	defer s.whMu.RUnlock()
	for _, hook := range s.hooksByID {
		// Match the exact opaque inbound URL slug.
		if hook.Slug == urlSlug {
			copied := hook
			return &copied, nil
		}
	}
	return nil, store.ErrBucketWebhookNotFound
}

// ListBucketWebhooks returns all webhook registrations owned by bucketID.
func (s *webhookIngressE2EStore) ListBucketWebhooks(_ context.Context, bucketID uuid.UUID) ([]store.BucketWebhook, error) {
	s.whMu.RLock()
	defer s.whMu.RUnlock()
	var out []store.BucketWebhook
	for _, hook := range s.hooksByID {
		// Return only registrations owned by the requested bucket.
		if hook.BucketID == bucketID {
			out = append(out, hook)
		}
	}
	return out, nil
}

// DeleteBucketWebhook removes a bucket-owned webhook registration matching owningConfigKey.
func (s *webhookIngressE2EStore) DeleteBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID, owningConfigKey string) error {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	hook, ok := s.hooksByID[webhookID]
	// Reject deletions targeting missing, foreign-bucket, or mismatched-owner webhooks.
	if !ok || hook.BucketID != bucketID || hook.OwningConfigKey != owningConfigKey {
		return store.ErrBucketWebhookNotFound
	}
	delete(s.hooksByID, webhookID)
	return nil
}

// CreateTrigger persists one decoupled trigger in memory.
func (s *webhookIngressE2EStore) CreateTrigger(_ context.Context, tr store.Trigger) (*store.Trigger, error) {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	copied := tr
	s.triggers[copied.ID] = copied
	return &copied, nil
}

// GetTrigger loads a persisted trigger by ID.
func (s *webhookIngressE2EStore) GetTrigger(_ context.Context, id uuid.UUID) (*store.Trigger, error) {
	s.whMu.RLock()
	defer s.whMu.RUnlock()
	tr, ok := s.triggers[id]
	// Return standard sentinel when the trigger does not exist.
	if !ok {
		return nil, store.ErrTriggerNotFound
	}
	copied := tr
	return &copied, nil
}

// ListTriggers lists all triggers stored in the fixture.
func (s *webhookIngressE2EStore) ListTriggers(_ context.Context) ([]store.Trigger, error) {
	s.whMu.RLock()
	defer s.whMu.RUnlock()
	out := make([]store.Trigger, 0, len(s.triggers))
	for _, tr := range s.triggers {
		out = append(out, tr)
	}
	return out, nil
}

// ListActiveWebhookTriggers returns enabled webhook triggers subscribing to bucketWebhookID and eventName.
func (s *webhookIngressE2EStore) ListActiveWebhookTriggers(_ context.Context, bucketWebhookID uuid.UUID, eventName string) ([]store.Trigger, error) {
	s.whMu.RLock()
	defer s.whMu.RUnlock()
	var out []store.Trigger
	for _, tr := range s.triggers {
		// Admit only enabled webhook triggers bound to the exact bucket_webhook_id and matching event or "*".
		if tr.Kind != store.TriggerKindWebhook || !tr.Enabled || tr.BucketWebhookID == nil || *tr.BucketWebhookID != bucketWebhookID {
			continue
		}
		if tr.EventName == "*" || tr.EventName == eventName {
			out = append(out, tr)
		}
	}
	return out, nil
}

// DeleteTrigger removes a persisted trigger by ID.
func (s *webhookIngressE2EStore) DeleteTrigger(_ context.Context, id uuid.UUID) error {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	delete(s.triggers, id)
	return nil
}

// SetTriggerEnabled pauses or resumes a persisted trigger in memory.
func (s *webhookIngressE2EStore) SetTriggerEnabled(_ context.Context, triggerID uuid.UUID, enabled bool) (*store.Trigger, error) {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	tr, ok := s.triggers[triggerID]
	// Return standard sentinel when the target trigger does not exist.
	if !ok {
		return nil, store.ErrTriggerNotFound
	}
	tr.Enabled = enabled
	s.triggers[triggerID] = tr
	return &tr, nil
}

// ReserveTriggerDelivery atomically enforces at-most-once execution per (triggerID, deliveryKey).
func (s *webhookIngressE2EStore) ReserveTriggerDelivery(_ context.Context, triggerID uuid.UUID, deliveryKey string, executionID uuid.UUID) (bool, error) {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	// Missing triggers cannot reserve new deliveries.
	if _, ok := s.triggers[triggerID]; !ok {
		return false, store.ErrTriggerNotFound
	}
	key := triggerID.String() + "|" + deliveryKey
	// Already-reserved deliveries return claimed=false so duplicates never re-run.
	if _, exists := s.deliveries[key]; exists {
		return false, nil
	}
	s.deliveries[key] = executionID
	return true, nil
}

// reservedDeliveryCount reports how many unique trigger deliveries were claimed.
func (s *webhookIngressE2EStore) reservedDeliveryCount() int {
	s.whMu.RLock()
	defer s.whMu.RUnlock()
	return len(s.deliveries)
}

// e2eWebhookSecretResolver resolves HMAC-SHA256 webhook signing secrets pinned to exact (accountID, bucketID, secretRef).
type e2eWebhookSecretResolver struct {
	accountID uuid.UUID
	bucketID  uuid.UUID
	secretRef string
	secret    string
}

// ResolveExecutionCredentials is unused by inbound webhook HMAC verification.
func (r *e2eWebhookSecretResolver) ResolveExecutionCredentials(context.Context, sandbox.CredentialRequest) (map[string]any, []store.BucketValue, error) {
	return nil, nil, nil
}

// GetWebhookSecret returns the configured signing secret only for the exact registered bucket and reference.
func (r *e2eWebhookSecretResolver) GetWebhookSecret(_ context.Context, accountID, bucketID uuid.UUID, secretRef string) (string, error) {
	// Pin signing-secret lookup strictly to the owning account, bucket, and secret reference.
	if accountID != r.accountID || bucketID != r.bucketID || secretRef != r.secretRef {
		return "", store.ErrBucketWebhookNotFound
	}
	return r.secret, nil
}

// recordingTriggerCapabilityExecutor wraps the real sandbox.TokenRuntimeExecutor to observe
// every completed QuickJS WASM capability result invoked by TriggerDispatchWorker.
type recordingTriggerCapabilityExecutor struct {
	inner   *sandbox.TokenRuntimeExecutor
	mu      sync.Mutex
	results []sandbox.TokenExecuteResult
	errs    []error
}

// Execute forwards execution to the real TokenRuntimeExecutor and records its exact outcome.
func (e *recordingTriggerCapabilityExecutor) Execute(ctx context.Context, req sandbox.TokenExecuteRequest) (sandbox.TokenExecuteResult, error) {
	res, err := e.inner.Execute(ctx, req)
	e.mu.Lock()
	defer e.mu.Unlock()
	// Capture both successful capability results and unexpected errors for deterministic E2E assertions.
	if err != nil {
		e.errs = append(e.errs, err)
	} else {
		e.results = append(e.results, res)
	}
	return res, err
}

// snapshot returns copies of recorded successful results and execution errors.
func (e *recordingTriggerCapabilityExecutor) snapshot() ([]sandbox.TokenExecuteResult, []error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]sandbox.TokenExecuteResult(nil), e.results...), append([]error(nil), e.errs...)
}

// startEmbeddedJetStreamForWebhookE2E boots an isolated in-process NATS JetStream broker
// with both the WEBHOOKS and FUSED_ENGINE_EVENTS streams required by live webhook ingress.
func startEmbeddedJetStreamForWebhookE2E(t *testing.T) (nats.JetStreamContext, *messaging.NATSClient) {
	t.Helper()
	srv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	// Real embedded NATS is required to prove 6-segment JetStream publish and dual fanout live.
	if err != nil {
		t.Fatalf("create embedded NATS server: %v", err)
	}
	go srv.Start()
	// Fail promptly if the local broker does not become ready.
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("embedded NATS server did not become ready")
	}
	t.Cleanup(srv.Shutdown)

	conn, err := nats.Connect(srv.ClientURL())
	// Connect through a real TCP loopback client so pub-sub and JetStream paths match production.
	if err != nil {
		t.Fatalf("connect embedded NATS: %v", err)
	}
	t.Cleanup(conn.Close)

	js, err := conn.JetStream()
	// JetStream is required for durable webhook ingestion and TriggerDispatchWorker pull consumption.
	if err != nil {
		t.Fatalf("open JetStream context: %v", err)
	}
	if _, err := js.AddStream(&nats.StreamConfig{
		Name:     messaging.FusedEngineStream,
		Subjects: messaging.FusedEngineStreamSubjects(),
		Storage:  nats.MemoryStorage,
	}); err != nil {
		t.Fatalf("create FUSED_ENGINE_EVENTS stream: %v", err)
	}
	if _, err := js.AddStream(&nats.StreamConfig{
		Name:     "WEBHOOKS",
		Subjects: []string{"webhooks.>"},
		Storage:  nats.MemoryStorage,
	}); err != nil {
		t.Fatalf("create WEBHOOKS stream: %v", err)
	}
	return js, &messaging.NATSClient{Conn: conn, JS: js}
}

// signWebhookHMAC computes the lowercase hex HMAC-SHA256 digest expected by webhookverify.VerifyHMAC.
func signWebhookHMAC(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// TestInboundWebhookIngressToEventStreamAndTriggerWorkerE2E proves the complete v1 webhook pipeline:
// POST /webhook/{urlSlug} -> fused_bucket_webhooks HMAC-SHA256 verification -> 6-segment NATS JetStream
// subject -> BOTH live GET /v1/events/stream SSE delivery AND TriggerDispatchWorker executing a real
// QuickJS WASM compiled billing-ops Capability App that calls an authenticated downstream billing API.
func TestInboundWebhookIngressToEventStreamAndTriggerWorkerE2E(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_ENV", "development")
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	accountID := uuid.New()
	masterKey := []byte("01234567890123456789012345678901")
	const (
		acmeAPIKey          = "acme-billing-live-key-e2e"
		webhookSigningKey   = "whsec-acme-billing-hmac-2026"
		webhookURLSlug      = "wh_acme_billing_hooks_live_e2e"
		webhookName         = "billing-hooks"
		webhookSecretRef    = "acme_webhook_secret"
		webhookSignatureHdr = "X-Acme-Signature"
	)

	// 1. Compile the v1 TypeScript billing-ops Capability App via the clean v1 compiler + QuickJS WASM inspector.
	compiled, err := runExecutionCompiler(context.Background(), webhookReconcileBillingOpsSource)
	if err != nil {
		t.Fatalf("runExecutionCompiler(billing-ops): %v", err)
	}
	manifest, err := executionappvm.ParseCapabilityAppManifest(compiled.Manifest)
	if err != nil || manifest.App.Name != "billing-ops" {
		t.Fatalf("unexpected compiled billing-ops manifest: %+v (err=%v)", manifest, err)
	}

	// 2. Start embedded NATS JetStream, QuickJS WASM pool, and fake downstream Acme Billing API.
	js, natsClient := startEmbeddedJetStreamForWebhookE2E(t)

	qjsEng, err := qjswasm.NewEngine(context.Background(), 4)
	if err != nil {
		t.Fatalf("qjswasm.NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = qjsEng.Close(context.Background()) })

	fakeAcme := startFakeAcmeBillingServer(t, acmeAPIKey)
	baseStore, billingProdBucketID, acmeServiceID := buildE2EAcmeBillingStore(t, qjsEng, masterKey, fakeAcme.server.URL, acmeAPIKey)
	// Replace the static fixture bundle with our freshly compiled v1 billing-ops Capability App bundle.
	baseStore.apps[0].Versions[0].Bundle = &store.UnifiedAppBundle{
		AppID:    baseStore.apps[0].Versions[0].AppID,
		BundleJS: compiled.BundleJS,
		Manifest: compiled.Manifest,
	}
	acmeVersionID := baseStore.versions[acmeServiceID][0].ServiceVersionID

	e2eStore := newWebhookIngressE2EStore(baseStore)
	hookID := uuid.New()
	if _, err := e2eStore.UpsertBucketWebhook(context.Background(), store.BucketWebhook{
		ID:                  hookID,
		AccountID:           accountID,
		BucketID:            billingProdBucketID,
		ServiceID:           acmeServiceID,
		ServiceVersionID:    acmeVersionID,
		Name:                webhookName,
		Slug:                webhookURLSlug,
		EventExtractionPath: "body.type",
		AuthType:            "hmac_signature",
		SignatureHeader:     webhookSignatureHdr,
		SecretRef:           webhookSecretRef,
	}); err != nil {
		t.Fatalf("seed fused_bucket_webhooks row: %v", err)
	}

	// Mint one Execution Token authorized for SSE webhooks + runtime capability execution on billing-prod.
	tokenPlaintext, tokenHash, err := auth.NewRootExecutionToken()
	if err != nil {
		t.Fatalf("NewRootExecutionToken: %v", err)
	}
	createdToken, err := e2eStore.ExecutionTokens().CreateRootToken(context.Background(), store.ExecutionTokenIssue{
		Token: store.ExecutionToken{
			Name:              "billing-webhook-e2e-token",
			DefaultBucketID:   &billingProdBucketID,
			WebhookBuckets:    map[string]uuid.UUID{"acme-billing": billingProdBucketID},
			AllowedOperations: []string{"billing-ops:reconcilePaidInvoice"},
			AllowedEvents:     []string{"acme-billing/" + webhookName + ":invoice.paid"},
			AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportWebhooks},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
		TokenHash: tokenHash,
	})
	if err != nil {
		t.Fatalf("CreateRootToken: %v", err)
	}

	// Seed a decoupled webhook Trigger firing billing-ops:reconcilePaidInvoice on invoice.paid.
	triggerID := uuid.New()
	if _, err := e2eStore.CreateTrigger(context.Background(), store.Trigger{
		ID:               triggerID,
		Name:             "reconcile-paid-invoice",
		Kind:             store.TriggerKindWebhook,
		BucketWebhookID:  &hookID,
		EventName:        "invoice.paid",
		AppSlug:          "billing-ops",
		EntryName:        "reconcilePaidInvoice",
		ExecutionTokenID: createdToken.ID,
		Enabled:          true,
	}); err != nil {
		t.Fatalf("CreateTrigger: %v", err)
	}

	// 3. Enable webhook ingestion entitlement and wire sandbox ingress globals with deterministic LIFO teardown.
	prevEntitlement := entitlement.LiveEntitlement.Load()
	enabledEntitlement := prevEntitlement
	enabledEntitlement.WebhookIngestionEnabled = true
	entitlement.LiveEntitlement.Store(enabledEntitlement)
	t.Cleanup(func() { entitlement.LiveEntitlement.Store(prevEntitlement) })

	secretResolver := &e2eWebhookSecretResolver{
		accountID: accountID,
		bucketID:  billingProdBucketID,
		secretRef: webhookSecretRef,
		secret:    webhookSigningKey,
	}
	prevResolver := sandbox.SetSecretResolver(nil)
	prevNATS := sandbox.SetNATSClient(nil)
	sandbox.InitSandboxRuntime(natsClient, &config.Config{}, nil, secretResolver, nil)
	sandbox.SetWebhookConfigStore(e2eStore)
	t.Cleanup(func() {
		sandbox.SetWebhookConfigStore(nil)
		sandbox.SetNATSClient(prevNATS)
		sandbox.SetSecretResolver(prevResolver)
	})

	// 4. Wire real production runtime executors, EventStreamHandler (NATS), and HTTP router.
	validator := auth.NewExecutionTokenValidator(e2eStore.ExecutionTokens())
	flatCatalog := sandbox.NewFlatCatalogResolver(e2eStore, accountID)
	tokenPhysical := sandbox.NewTokenPhysicalExecutor(e2eStore, masterKey, engine.NewDispatcher(), nil, accountID)
	tokenCapability := sandbox.NewTokenCapabilityExecutor(qjsEng, flatCatalog, tokenPhysical)
	runtimeExecutor := sandbox.NewTokenRuntimeExecutor(flatCatalog, tokenPhysical, tokenCapability, auth.NewTokenQuotaLimiter())
	recordedExec := &recordingTriggerCapabilityExecutor{inner: runtimeExecutor}

	eventStreamHandler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		Validator:         validator,
		ServiceResolver:   NewStoreEventStreamServiceResolver(e2eStore),
		Broker:            NewNATSEventStreamBroker(natsClient),
		KeepaliveInterval: 5 * time.Second,
	})

	router := chi.NewRouter()
	sandbox.InitWebhookRoutes(router)
	MountEventStreamRoutes(router, eventStreamHandler)

	engineSrv := httptest.NewServer(router)
	t.Cleanup(engineSrv.Close)

	// 5. Connect live SSE client to GET /v1/events/stream and wait until NATS subscription is ready.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	t.Cleanup(sseCancel)
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, engineSrv.URL+"/v1/events/stream", nil)
	if err != nil {
		t.Fatalf("build SSE request: %v", err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+tokenPlaintext)
	sseResp, err := engineSrv.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("connect GET /v1/events/stream: %v", err)
	}
	t.Cleanup(func() {
		sseCancel()
		_, _ = io.Copy(io.Discard, sseResp.Body)
		_ = sseResp.Body.Close()
	})
	if sseResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(sseResp.Body)
		t.Fatalf("GET /v1/events/stream status = %d body=%s, want 200", sseResp.StatusCode, raw)
	}
	sseReader := bufio.NewReader(sseResp.Body)
	connectedLine, err := sseReader.ReadString('\n')
	// Reading ': connected' guarantees the NATS subscription is active before POST /webhook/{urlSlug} runs.
	if err != nil || !strings.Contains(connectedLine, ": connected") {
		t.Fatalf("expected ': connected' SSE banner, got %q (err=%v)", connectedLine, err)
	}

	// 6. Start real TriggerDispatchWorker consuming the JetStream WEBHOOKS stream.
	triggerWorker, err := worker.NewTriggerDispatchWorker(worker.TriggerDispatchOptions{
		AccountID:            accountID,
		BucketWebhooks:       e2eStore,
		Triggers:             e2eStore,
		ExecutionTokens:      e2eStore.ExecutionTokens(),
		Deliveries:           e2eStore,
		Executor:             recordedExec,
		JetStream:            js,
		MasterKey:            masterKey,
		SchedulePollInterval: time.Hour,
		ExecutionTimeout:     15 * time.Second,
		StartFromBeginning:   true,
	})
	if err != nil {
		t.Fatalf("NewTriggerDispatchWorker: %v", err)
	}
	if err := triggerWorker.Start(context.Background()); err != nil {
		t.Fatalf("TriggerDispatchWorker.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		triggerWorker.Stop(stopCtx)
	})

	// 7. Negative check: tampered HMAC signature MUST fail closed with 401 and produce zero broker/trigger activity.
	payloadBytes := []byte(`{"type":"invoice.paid","data":{"invoice_id":"inv_42","amount_cents":1999}}`)
	badReq, err := http.NewRequest(http.MethodPost, engineSrv.URL+"/webhook/"+webhookURLSlug, bytes.NewReader(payloadBytes))
	if err != nil {
		t.Fatalf("build tampered webhook request: %v", err)
	}
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set(webhookSignatureHdr, "sha256="+strings.Repeat("0", 64))
	badResp, err := engineSrv.Client().Do(badReq)
	if err != nil {
		t.Fatalf("send tampered webhook: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered HMAC webhook status = %d, want 401", badResp.StatusCode)
	}

	// 8. Happy path: valid HMAC-SHA256 signed POST /webhook/{urlSlug} -> 200 OK -> 6-segment JetStream publish.
	goodReq, err := http.NewRequest(http.MethodPost, engineSrv.URL+"/webhook/"+webhookURLSlug, bytes.NewReader(payloadBytes))
	if err != nil {
		t.Fatalf("build signed webhook request: %v", err)
	}
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set(webhookSignatureHdr, signWebhookHMAC(webhookSigningKey, payloadBytes))
	goodResp, err := engineSrv.Client().Do(goodReq)
	if err != nil {
		t.Fatalf("send signed webhook: %v", err)
	}
	goodRespBody, _ := io.ReadAll(goodResp.Body)
	_ = goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK {
		t.Fatalf("signed POST /webhook/%s status = %d body=%s, want 200", webhookURLSlug, goodResp.StatusCode, goodRespBody)
	}

	// 9. Assert Consumer #1: live GET /v1/events/stream receives the verified 6-segment invoice.paid SSE frame.
	sseDataCh := make(chan string, 1)
	sseErrCh := make(chan error, 1)
	go func() {
		for {
			line, readErr := sseReader.ReadString('\n')
			// Surface unexpected SSE transport errors to the test goroutine.
			if readErr != nil {
				sseErrCh <- readErr
				return
			}
			// Ignore keepalive comments and blank separator lines between SSE frames.
			if strings.HasPrefix(line, ":") || strings.TrimSpace(line) == "" {
				continue
			}
			// Capture the JSON data line carrying the verified EventStreamEnvelope.
			if strings.HasPrefix(line, "data:") {
				sseDataCh <- strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				return
			}
		}
	}()
	var sseDataLine string
	select {
	case sseDataLine = <-sseDataCh:
	case readErr := <-sseErrCh:
		t.Fatalf("read SSE event frame: %v", readErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for live invoice.paid SSE frame from GET /v1/events/stream")
	}
	var env EventStreamEnvelope
	if err := json.Unmarshal([]byte(sseDataLine), &env); err != nil {
		t.Fatalf("unmarshal SSE envelope (%q): %v", sseDataLine, err)
	}
	if env.BucketID != billingProdBucketID || env.ServiceID != acmeServiceID ||
		env.ServiceSlug != "acme-billing" || env.WebhookName != webhookName ||
		env.Event != "invoice.paid" || !strings.Contains(string(env.Payload), `"inv_42"`) {
		t.Fatalf("unexpected SSE event envelope: %+v payload=%s", env, env.Payload)
	}

	// 10. Assert Consumer #2: TriggerDispatchWorker executes real QuickJS WASM billing-ops:reconcilePaidInvoice
	// and calls the authenticated downstream Acme Billing API for inv_42.
	waitForCondition(t, 10*time.Second, "TriggerDispatchWorker billing-ops execution completion", func() bool {
		results, errs := recordedExec.snapshot()
		// Surface execution errors immediately instead of waiting for timeout.
		if len(errs) > 0 {
			return true
		}
		return len(results) >= 1
	})
	results, errs := recordedExec.snapshot()
	if len(errs) > 0 {
		t.Fatalf("TriggerDispatchWorker capability execution failed: %v", errs[0])
	}
	if len(results) != 1 || e2eStore.reservedDeliveryCount() != 1 || fakeAcme.getHits.Load() != 1 {
		t.Fatalf("expected 1 trigger result, 1 delivery reservation, and 1 downstream billing hit; got results=%d deliveries=%d hits=%d",
			len(results), e2eStore.reservedDeliveryCount(), fakeAcme.getHits.Load())
	}
	var reconciledOut struct {
		Reconciled    bool   `json:"reconciled"`
		InvoiceID     string `json:"invoiceId"`
		CustomerEmail string `json:"customerEmail"`
		WebhookName   string `json:"webhookName"`
		EventName     string `json:"eventName"`
	}
	if err := json.Unmarshal(results[0].Output, &reconciledOut); err != nil {
		t.Fatalf("decode QuickJS capability output (%s): %v", results[0].Output, err)
	}
	if !reconciledOut.Reconciled || reconciledOut.InvoiceID != "inv_42" ||
		reconciledOut.CustomerEmail != "billing@acme.test" ||
		reconciledOut.WebhookName != webhookName || reconciledOut.EventName != "invoice.paid" {
		t.Fatalf("unexpected QuickJS billing-ops output: %+v", reconciledOut)
	}
}
