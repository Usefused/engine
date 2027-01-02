package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// authEventWebhookTestJetStream starts an isolated in-process JetStream server with Fused Engine and WEBHOOKS streams.
func authEventWebhookTestJetStream(t *testing.T) (nats.JetStreamContext, *messaging.NATSClient) {
	t.Helper()
	natsServer, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir()})
	// Real broker construction is required to exercise retention and acknowledgement semantics.
	if err != nil {
		t.Fatalf("create NATS server: %v", err)
	}
	go natsServer.Start()
	// A bounded readiness wait prevents a broken broker fixture from hanging tests.
	if !natsServer.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS server did not become ready")
	}
	t.Cleanup(natsServer.Shutdown)
	connection, err := nats.Connect(natsServer.ClientURL())
	// A network connection is needed so worker and publisher use normal JetStream APIs.
	if err != nil {
		t.Fatalf("connect NATS: %v", err)
	}
	t.Cleanup(connection.Close)
	js, err := connection.JetStream()
	// JetStream initialization failure cannot fall back to core NATS for durability tests.
	if err != nil {
		t.Fatalf("open JetStream: %v", err)
	}
	_, err = js.AddStream(&nats.StreamConfig{Name: messaging.FusedEngineStream, Subjects: messaging.FusedEngineStreamSubjects(), Storage: nats.MemoryStorage})
	// The internal stream retains canonical Engine events.
	if err != nil {
		t.Fatalf("add internal stream: %v", err)
	}
	_, err = js.AddStream(&nats.StreamConfig{Name: "WEBHOOKS", Subjects: []string{"webhooks.>"}, Storage: nats.MemoryStorage})
	// The webhook stream retains verified 6-segment bucket webhook deliveries.
	if err != nil {
		t.Fatalf("add webhook stream: %v", err)
	}
	return js, &messaging.NATSClient{Conn: connection, JS: js}
}

// inMemoryTriggerFixture provides thread-safe bucket webhooks, triggers, execution tokens,
// delivery fences, and catalog/secret state for real QuickJS WASM + JetStream trigger tests.
type inMemoryTriggerFixture struct {
	store.Store
	mu              sync.RWMutex
	webhooks        map[uuid.UUID]store.BucketWebhook
	triggers        map[uuid.UUID]store.Trigger
	tokens          map[uuid.UUID]store.ExecutionToken
	bindings        map[uuid.UUID][]store.ExecutionTokenBinding
	deliveries      map[string]uuid.UUID
	services        []store.WorkspaceService
	versions        map[uuid.UUID][]store.WorkspaceServiceVersion
	metadata        map[uuid.UUID]*fusedobject.ServiceMetadata
	endpoints       map[uuid.UUID][]fusedobject.Endpoint
	secrets         map[uuid.UUID]map[string]store.WorkspaceSecret
	apps            []sandbox.CapabilityAppSnapshot
	masterKey       []byte
	now             func() time.Time
	getTokenErr     error
	getTokenErrByID map[uuid.UUID]error
}

// newInMemoryTriggerFixture initializes an empty thread-safe trigger test fixture.
func newInMemoryTriggerFixture(masterKey []byte, nowFn func() time.Time) *inMemoryTriggerFixture {
	// Default to wall clock when callers omit a deterministic clock.
	if nowFn == nil {
		nowFn = time.Now
	}
	return &inMemoryTriggerFixture{
		webhooks:   make(map[uuid.UUID]store.BucketWebhook),
		triggers:   make(map[uuid.UUID]store.Trigger),
		tokens:     make(map[uuid.UUID]store.ExecutionToken),
		bindings:   make(map[uuid.UUID][]store.ExecutionTokenBinding),
		deliveries: make(map[string]uuid.UUID),
		versions:   make(map[uuid.UUID][]store.WorkspaceServiceVersion),
		metadata:   make(map[uuid.UUID]*fusedobject.ServiceMetadata),
		endpoints:  make(map[uuid.UUID][]fusedobject.Endpoint),
		secrets:    make(map[uuid.UUID]map[string]store.WorkspaceSecret),
		masterKey:  masterKey,
		now:        nowFn,
	}
}

// addBucketWebhook registers one named bucket webhook inside the test fixture.
func (f *inMemoryTriggerFixture) addBucketWebhook(wh store.BucketWebhook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.webhooks[wh.ID] = wh
}

// addTrigger registers one webhook or schedule trigger inside the test fixture.
func (f *inMemoryTriggerFixture) addTrigger(tr store.Trigger) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggers[tr.ID] = tr
}

// addToken registers one execution token and optional fixed bindings inside the test fixture.
func (f *inMemoryTriggerFixture) addToken(tok store.ExecutionToken, bindings ...store.ExecutionTokenBinding) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Default binding mode to dynamic unless fixed bindings are under test.
	if tok.BindingMode == "" {
		tok.BindingMode = store.ExecutionTokenBindingDynamic
	}
	f.tokens[tok.ID] = tok
	// Store optional pinned connections for fixed-binding tokens.
	if len(bindings) > 0 {
		f.bindings[tok.ID] = append([]store.ExecutionTokenBinding(nil), bindings...)
	}
}

// revokeToken marks tokenID revoked in the fixture immediately.
func (f *inMemoryTriggerFixture) revokeToken(tokenID uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Set RevokedAt on the target token row.
	if tok, ok := f.tokens[tokenID]; ok {
		now := f.now().UTC()
		tok.RevokedAt = &now
		f.tokens[tokenID] = tok
	}
}

// UpsertBucketWebhook satisfies store.BucketWebhookRepository for tests.
func (f *inMemoryTriggerFixture) UpsertBucketWebhook(_ context.Context, wh store.BucketWebhook) (*store.BucketWebhook, error) {
	f.addBucketWebhook(wh)
	return &wh, nil
}

// GetBucketWebhook satisfies store.BucketWebhookRepository for tests.
func (f *inMemoryTriggerFixture) GetBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID) (*store.BucketWebhook, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	wh, ok := f.webhooks[webhookID]
	// Enforce exact bucket isolation on lookup.
	if !ok || wh.BucketID != bucketID {
		return nil, store.ErrBucketWebhookNotFound
	}
	return &wh, nil
}

// GetBucketWebhookBySlug satisfies store.BucketWebhookRepository for tests.
func (f *inMemoryTriggerFixture) GetBucketWebhookBySlug(_ context.Context, slug string) (*store.BucketWebhook, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, wh := range f.webhooks {
		// Return exact slug match.
		if wh.Slug == slug {
			copied := wh
			return &copied, nil
		}
	}
	return nil, store.ErrBucketWebhookNotFound
}

// GetBucketWebhookByKey resolves one bucket webhook by (bucket_id, service_id, name).
func (f *inMemoryTriggerFixture) GetBucketWebhookByKey(_ context.Context, bucketID, serviceID uuid.UUID, name string) (*store.BucketWebhook, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, wh := range f.webhooks {
		// Require exact bucket, service, and normalized webhook name match.
		if wh.BucketID == bucketID && wh.ServiceID == serviceID && wh.Name == name {
			copied := wh
			return &copied, nil
		}
	}
	return nil, store.ErrBucketWebhookNotFound
}

// ListBucketWebhooks satisfies store.BucketWebhookRepository for tests.
func (f *inMemoryTriggerFixture) ListBucketWebhooks(_ context.Context, _ uuid.UUID) ([]store.BucketWebhook, error) {
	return nil, nil
}

// DeleteBucketWebhook satisfies store.BucketWebhookRepository for tests.
func (f *inMemoryTriggerFixture) DeleteBucketWebhook(_ context.Context, _, _ uuid.UUID, _ string) error {
	return nil
}

// CreateTrigger satisfies store.TriggerRepository for tests.
func (f *inMemoryTriggerFixture) CreateTrigger(_ context.Context, tr store.Trigger) (*store.Trigger, error) {
	f.addTrigger(tr)
	return &tr, nil
}

// GetTrigger satisfies store.TriggerRepository for tests.
func (f *inMemoryTriggerFixture) GetTrigger(_ context.Context, triggerID uuid.UUID) (*store.Trigger, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	tr, ok := f.triggers[triggerID]
	// Return ErrTriggerNotFound when absent.
	if !ok {
		return nil, store.ErrTriggerNotFound
	}
	return &tr, nil
}

// ListTriggers returns all triggers currently registered in the fixture.
func (f *inMemoryTriggerFixture) ListTriggers(_ context.Context) ([]store.Trigger, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]store.Trigger, 0, len(f.triggers))
	for _, tr := range f.triggers {
		out = append(out, tr)
	}
	return out, nil
}

// SetTriggerEnabled satisfies store.TriggerRepository for tests.
func (f *inMemoryTriggerFixture) SetTriggerEnabled(_ context.Context, triggerID uuid.UUID, enabled bool) (*store.Trigger, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tr, ok := f.triggers[triggerID]
	// Missing triggers fail closed.
	if !ok {
		return nil, store.ErrTriggerNotFound
	}
	tr.Enabled = enabled
	f.triggers[triggerID] = tr
	return &tr, nil
}

// DeleteTrigger satisfies store.TriggerRepository for tests.
func (f *inMemoryTriggerFixture) DeleteTrigger(_ context.Context, triggerID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.triggers, triggerID)
	return nil
}

// ListActiveWebhookTriggers returns enabled webhook triggers matching (bucketWebhookID, eventName).
// Deliberately leaves final token checks to TriggerDispatchWorker as well so defense-in-depth is exercised.
func (f *inMemoryTriggerFixture) ListActiveWebhookTriggers(_ context.Context, bucketWebhookID uuid.UUID, eventName string) ([]store.Trigger, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]store.Trigger, 0)
	for _, tr := range f.triggers {
		// Match enabled webhook triggers subscribed to the exact bucket webhook and event name.
		if tr.Kind == store.TriggerKindWebhook && tr.Enabled && tr.BucketWebhookID != nil && *tr.BucketWebhookID == bucketWebhookID && tr.EventName == eventName {
			out = append(out, tr)
		}
	}
	return out, nil
}

// CreatePolicy satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) CreatePolicy(_ context.Context, p store.TokenPolicy) (*store.TokenPolicy, error) {
	return &p, nil
}

// GetPolicy satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) GetPolicy(_ context.Context, _ uuid.UUID) (*store.TokenPolicy, error) {
	return nil, store.ErrTokenPolicyNotFound
}

// GetPolicyByName satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) GetPolicyByName(_ context.Context, _ string) (*store.TokenPolicy, error) {
	return nil, store.ErrTokenPolicyNotFound
}

// ListPolicies satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) ListPolicies(_ context.Context) ([]store.TokenPolicy, error) {
	return nil, nil
}

// UpdatePolicy satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) UpdatePolicy(_ context.Context, p store.TokenPolicy) (*store.TokenPolicy, error) {
	return &p, nil
}

// DeletePolicy satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) DeletePolicy(_ context.Context, _ uuid.UUID) error { return nil }

// CreateRootToken satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) CreateRootToken(_ context.Context, i store.ExecutionTokenIssue) (*store.ExecutionToken, error) {
	f.addToken(i.Token, i.Bindings...)
	return &i.Token, nil
}

// CreateSubstituteToken satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) CreateSubstituteToken(_ context.Context, i store.ExecutionTokenIssue) (*store.ExecutionToken, error) {
	f.addToken(i.Token, i.Bindings...)
	return &i.Token, nil
}

// deliveryCount returns the total number of reserved (trigger_id, delivery_key) rows in the fixture.
func (f *inMemoryTriggerFixture) deliveryCount() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.deliveries)
}

// GetToken loads one execution token row by UUID, honoring optional test error injection.
func (f *inMemoryTriggerFixture) GetToken(ctx context.Context, tokenID uuid.UUID) (*store.ExecutionToken, error) {
	// Fail closed if caller context already expired or cancelled.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	// Allow tests to inject transient token-specific lookup errors (e.g. parent lookup timeout).
	if err, ok := f.getTokenErrByID[tokenID]; ok && err != nil {
		return nil, err
	}
	// Allow tests to inject global transient storage errors on token reads.
	if f.getTokenErr != nil {
		return nil, f.getTokenErr
	}
	tok, ok := f.tokens[tokenID]
	// Absent token IDs map to ErrExecutionTokenNotFound.
	if !ok {
		return nil, store.ErrExecutionTokenNotFound
	}
	copied := tok
	return &copied, nil
}

// ListTokens satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) ListTokens(_ context.Context, _ store.ExecutionTokenListFilter) ([]store.ExecutionToken, error) {
	return nil, nil
}

// RevokeToken satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) RevokeToken(_ context.Context, tokenID uuid.UUID) (*store.ExecutionTokenRevocation, error) {
	f.revokeToken(tokenID)
	return &store.ExecutionTokenRevocation{TokenID: tokenID, RevokedAt: f.now().UTC()}, nil
}

// ListTokenBindings returns pinned connection bindings for tokenID.
func (f *inMemoryTriggerFixture) ListTokenBindings(_ context.Context, tokenID uuid.UUID) ([]store.ExecutionTokenBinding, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return append([]store.ExecutionTokenBinding(nil), f.bindings[tokenID]...), nil
}

// ResolveServiceIdentity satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) ResolveServiceIdentity(_ context.Context, _ string) (uuid.UUID, string, error) {
	return uuid.Nil, "", store.ErrExecutionTokenBindingInvalid
}

// VerifyConnectionResource satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) VerifyConnectionResource(_ context.Context, _, _ uuid.UUID) error {
	return nil
}

// ResolveBinding satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) ResolveBinding(_ context.Context, _ store.ExecutionTokenBindingLookup) (*store.ExecutionTokenBinding, error) {
	return nil, store.ErrExecutionTokenBindingInvalid
}

// AuthorizeToken satisfies store.ExecutionTokenRepository for tests.
func (f *inMemoryTriggerFixture) AuthorizeToken(_ context.Context, _ string) (*store.AuthorizedExecutionToken, error) {
	return nil, store.ErrExecutionTokenNotFound
}

// ReserveTriggerDelivery atomically reserves (triggerID, deliveryKey) in memory matching Postgres PK semantics.
func (f *inMemoryTriggerFixture) ReserveTriggerDelivery(ctx context.Context, triggerID uuid.UUID, deliveryKey string, executionID uuid.UUID) (bool, error) {
	// Reject cancelled or timed-out callers before mutating delivery reservations.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// Mirror ON DELETE / FK presence check on fused_triggers.
	if _, exists := f.triggers[triggerID]; !exists {
		return false, store.ErrTriggerNotFound
	}
	composite := triggerID.String() + "|" + deliveryKey
	// Reject duplicate deliveries atomically so concurrent replicas run strictly once.
	if _, already := f.deliveries[composite]; already {
		return false, nil
	}
	f.deliveries[composite] = executionID
	return true, nil
}

// ListWorkspaceServices satisfies sandbox.FlatCatalogStore for real QuickJS capability dispatch.
func (f *inMemoryTriggerFixture) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	return append([]store.WorkspaceService(nil), f.services...), nil
}

// ListWorkspaceServiceVersionsForServices satisfies sandbox.FlatCatalogStore for tests.
func (f *inMemoryTriggerFixture) ListWorkspaceServiceVersionsForServices(_ context.Context, ids []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error) {
	out := make(map[uuid.UUID][]store.WorkspaceServiceVersion, len(ids))
	for _, id := range ids {
		out[id] = append([]store.WorkspaceServiceVersion(nil), f.versions[id]...)
	}
	return out, nil
}

// UpsertServiceContractSnapshot satisfies store.ServiceContractSnapshotStore for tests.
func (f *inMemoryTriggerFixture) UpsertServiceContractSnapshot(_ context.Context, snap store.ServiceContractSnapshot) (*store.ServiceContractSnapshot, error) {
	return &snap, nil
}

// GetServiceContractMetadata satisfies store.ServiceContractSnapshotStore for tests.
func (f *inMemoryTriggerFixture) GetServiceContractMetadata(_ context.Context, _, versionID uuid.UUID) (*fusedobject.ServiceMetadata, error) {
	meta, ok := f.metadata[versionID]
	// Return canonical not-found sentinel when absent.
	if !ok {
		return nil, store.ErrServiceContractSnapshotNotFound
	}
	return meta, nil
}

// GetServiceContractEndpointByName satisfies store.ServiceContractSnapshotStore for tests.
func (f *inMemoryTriggerFixture) GetServiceContractEndpointByName(_ context.Context, _, versionID uuid.UUID, name string) (*fusedobject.Endpoint, error) {
	for i := range f.endpoints[versionID] {
		// Return matching endpoint snapshot by exact operation name.
		if f.endpoints[versionID][i].Name == name {
			ep := f.endpoints[versionID][i]
			return &ep, nil
		}
	}
	return nil, store.ErrServiceContractEndpointNotFound
}

// ListServiceContractEndpointsByNames satisfies store.ServiceContractSnapshotStore for tests.
func (f *inMemoryTriggerFixture) ListServiceContractEndpointsByNames(_ context.Context, _, _ uuid.UUID, _ []string) ([]fusedobject.Endpoint, error) {
	return nil, nil
}

// ListServiceContractEndpointsForSelections satisfies store.ServiceContractSnapshotStore for tests.
func (f *inMemoryTriggerFixture) ListServiceContractEndpointsForSelections(_ context.Context, _ []store.ServiceContractEndpointSelection, _ []string) ([]store.ServiceContractEndpointMatch, error) {
	return nil, nil
}

// ListServiceContractEndpointsByIDs satisfies store.ServiceContractSnapshotStore for tests.
func (f *inMemoryTriggerFixture) ListServiceContractEndpointsByIDs(_ context.Context, _, _ uuid.UUID, _ []uuid.UUID) ([]fusedobject.Endpoint, error) {
	return nil, nil
}

// ListServiceContractOperations satisfies store.ServiceContractSnapshotStore for tests.
func (f *inMemoryTriggerFixture) ListServiceContractOperations(_ context.Context, _, versionID uuid.UUID) ([]fusedobject.Endpoint, error) {
	eps, ok := f.endpoints[versionID]
	// Return canonical not-found sentinel when absent.
	if !ok {
		return nil, store.ErrServiceContractSnapshotNotFound
	}
	return append([]fusedobject.Endpoint(nil), eps...), nil
}

// ListServiceContractWebhooksForSelections satisfies sandbox.FlatCatalogStore for tests.
func (f *inMemoryTriggerFixture) ListServiceContractWebhooksForSelections(_ context.Context, _ []store.ServiceContractWebhookSelection) ([]store.ServiceContractWebhookMatch, error) {
	return nil, nil
}

// ListCapabilityApps satisfies sandbox.CapabilityAppCatalogStore for tests.
func (f *inMemoryTriggerFixture) ListCapabilityApps(_ context.Context) ([]sandbox.CapabilityAppSnapshot, error) {
	return append([]sandbox.CapabilityAppSnapshot(nil), f.apps...), nil
}

// GetFirstCompleteSecretSet supplies encrypted bucket credentials to sandbox.TokenPhysicalExecutor.
func (f *inMemoryTriggerFixture) GetFirstCompleteSecretSet(_ context.Context, bucketID, serviceID uuid.UUID, alts []store.SecretKeyAlternative) ([]store.WorkspaceSecret, error) {
	bucketSecrets := f.secrets[bucketID]
	for _, alt := range alts {
		found := make([]store.WorkspaceSecret, 0, len(alt.Required))
		complete := true
		for _, k := range alt.Required {
			sec, ok := bucketSecrets[k]
			// Require exact bucket and service ownership for each required key in the alternative set.
			if !ok || sec.ServiceID != serviceID {
				complete = false
				break
			}
			found = append(found, sec)
		}
		// Return the first credential alternative whose required keys are all populated for this bucket and service.
		if complete {
			return found, nil
		}
	}
	return nil, nil
}

// GetBucketValues satisfies sandbox.TokenPhysicalExecutor secret resolution cleanly.
func (f *inMemoryTriggerFixture) GetBucketValues(_ context.Context, _, _ uuid.UUID, _ []string) ([]store.BucketValue, error) {
	return nil, nil
}

// recordingTriggerExecutor captures every TokenExecuteRequest invoked by TriggerDispatchWorker for assertions.
type recordingTriggerExecutor struct {
	mu       sync.Mutex
	requests []sandbox.TokenExecuteRequest
	delay    time.Duration
	err      error
	hook     func(ctx context.Context, req sandbox.TokenExecuteRequest) error
}

// Execute records req (after optional delay or test synchronization hook) and returns a completed result.
func (e *recordingTriggerExecutor) Execute(ctx context.Context, req sandbox.TokenExecuteRequest) (sandbox.TokenExecuteResult, error) {
	// Optional synchronization hook enables deterministic barrier and cancellation testing.
	if e.hook != nil {
		// Propagate test hook errors while still recording that dispatch reached Execute.
		if hookErr := e.hook(ctx, req); hookErr != nil {
			e.mu.Lock()
			e.requests = append(e.requests, req)
			e.mu.Unlock()
			return sandbox.TokenExecuteResult{}, hookErr
		}
	}
	// Optional delay widens concurrency windows during multi-replica race assertions.
	if e.delay > 0 {
		time.Sleep(e.delay)
	}
	e.mu.Lock()
	e.requests = append(e.requests, req)
	e.mu.Unlock()
	// Allow tests to simulate failed capability execution cleanly.
	if e.err != nil {
		return sandbox.TokenExecuteResult{}, e.err
	}
	return sandbox.TokenExecuteResult{
		Operation:  req.Operation,
		Kind:       sandbox.FlatCatalogKindApp,
		Output:     json.RawMessage(`{"ok":true}`),
		StatusCode: http.StatusOK,
	}, nil
}

// fakeWebhookAckControls records InProgress, Ack, and NakWithDelay calls to verify heartbeat ordering and NAK backoff.
type fakeWebhookAckControls struct {
	mu              sync.Mutex
	numDelivered    uint64
	inProgressCount int
	acked           bool
	nakDelays       []time.Duration
	inProgressAfter bool
}

// InProgress records one lease heartbeat and detects any heartbeat racing after finalization.
func (f *fakeWebhookAckControls) InProgress(_ ...nats.AckOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Flag a race bug if a heartbeat fires after Ack or NakWithDelay has already finalized the delivery.
	if f.acked || len(f.nakDelays) > 0 {
		f.inProgressAfter = true
	}
	f.inProgressCount++
	return nil
}

// Ack records positive acknowledgement of a processed webhook message.
func (f *fakeWebhookAckControls) Ack(_ ...nats.AckOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acked = true
	return nil
}

// NakWithDelay records negative acknowledgement alongside the requested retry delay.
func (f *fakeWebhookAckControls) NakWithDelay(delay time.Duration, _ ...nats.AckOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nakDelays = append(f.nakDelays, delay)
	return nil
}

// Metadata returns synthetic JetStream delivery attempt metadata for backoff tests.
func (f *fakeWebhookAckControls) Metadata() (*nats.MsgMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &nats.MsgMetadata{NumDelivered: f.numDelivered}, nil
}

// snapshotRequests returns a thread-safe copy of recorded execution requests.
func (e *recordingTriggerExecutor) snapshotRequests() []sandbox.TokenExecuteRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]sandbox.TokenExecuteRequest(nil), e.requests...)
}

// waitForTriggerCondition polls cond until true or timeout expires.
func waitForTriggerCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		// Return immediately once the expected asynchronous state becomes visible.
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

// TestTriggerDispatchWorkerWebhookRealWASMAndIdempotency verifies end-to-end JetStream webhook delivery
// triggering a REAL QuickJS WASM Capability App (billing-ops:summarizeOpenInvoices) authenticated
// strictly via the trigger's bound Execution Token (ZERO AllowAll bypass), plus duplicate event deduplication.
func TestTriggerDispatchWorkerWebhookRealWASMAndIdempotency(t *testing.T) {
	qjsEng, err := sandbox.SharedCapabilityWasmEngine()
	// Abort if the embedded QuickJS WASM runtime failed to initialize.
	if err != nil {
		t.Fatalf("SharedCapabilityWasmEngine: %v", err)
	}
	bundleBytes, err := os.ReadFile(filepath.Join("..", "executionappvm", "testdata", "billing_ops.bundle.js"))
	// Load the real compiled billing_ops Capability App fixture.
	if err != nil {
		t.Fatalf("read billing_ops.bundle.js: %v", err)
	}
	manifest, err := qjsEng.InspectCapabilityAppSource(context.Background(), bundleBytes)
	// Extract the sealed CapabilityAppManifest from the real WASM bundle.
	if err != nil {
		t.Fatalf("InspectCapabilityAppSource: %v", err)
	}
	manifestRaw, err := json.Marshal(manifest)
	// Fail immediately if manifest encoding fails unexpectedly.
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}

	var providerHits atomic.Int32
	const expectedAPIKey = "acme-trigger-live-secret-99"
	acmeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Prove outbound provider requests carry the exact decrypted credential from the trigger token's bound bucket.
		if r.Header.Get("X-Acme-Key") != expectedAPIKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// Serve GET /v1/invoices invoked by billing-ops:summarizeOpenInvoices inside QuickJS WASM.
		if r.Method == http.MethodGet && r.URL.Path == "/v1/invoices" {
			providerHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":"inv_1","amountCents":1500,"status":"open"},{"id":"inv_2","amountCents":2500,"status":"open"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer acmeSrv.Close()

	masterKey := make([]byte, 32)
	_, _ = rand.Read(masterKey)
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	// Abort if envelope key wrapping fails.
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encAPIKey, err := store.EncryptWithDEK(dek, expectedAPIKey)
	// Abort if bucket secret encryption fails.
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}

	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	appFamilyID := uuid.New()
	appID := uuid.New()
	webhookID := uuid.New()
	triggerID := uuid.New()
	tokenID := uuid.New()

	fixture := newInMemoryTriggerFixture(masterKey, time.Now)
	fixture.services = []store.WorkspaceService{{ServiceID: serviceID, ServiceSlug: "acme-billing"}}
	fixture.versions[serviceID] = []store.WorkspaceServiceVersion{{
		ID: uuid.New(), ServiceID: serviceID, Version: "1.0.0", ServiceVersionID: serviceVersionID, Status: "active",
	}}
	fixture.metadata[serviceVersionID] = &fusedobject.ServiceMetadata{
		ID: serviceID, ServiceVersionID: serviceVersionID, Name: "Acme Billing", BaseURL: acmeSrv.URL,
		AuthConfigs: fusedobject.AuthConfigs{{
			Name: "acme_api_key", Type: "api_key", Location: "header", KeyName: "X-Acme-Key",
		}},
	}
	fixture.endpoints[serviceVersionID] = []fusedobject.Endpoint{{
		ID: uuid.New(), Name: "listInvoices", Method: "GET", Path: "/v1/invoices",
		Parameters:           fusedobject.Parameters{{Name: "status", In: "query", Required: false, Type: "string"}},
		Responses:            fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}},
		SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "acme_api_key"}}}},
	}}
	fixture.secrets[bucketID] = map[string]store.WorkspaceSecret{
		"acme_api_key": {
			ID: uuid.New(), BucketID: bucketID, ServiceID: serviceID, KeyName: "acme_api_key",
			EncryptedValue: encAPIKey, EncryptedDEK: wrappedDEK,
		},
	}
	fixture.apps = []sandbox.CapabilityAppSnapshot{{
		AppFamilyID: appFamilyID,
		Slug:        "billing-ops",
		Versions: []sandbox.CapabilityAppVersionSnapshot{{
			AppID: appID, Version: "1.0.0", Status: store.AppStatusActive,
			Bundle: &store.UnifiedAppBundle{AppID: appID, BundleJS: string(bundleBytes), Manifest: manifestRaw},
		}},
	}}
	fixture.addBucketWebhook(store.BucketWebhook{
		ID: webhookID, BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: serviceVersionID,
		Name: messaging.DefaultBucketWebhookName, Slug: "bwh_trigger_e2e",
	})
	fixture.addToken(store.ExecutionToken{
		ID:                tokenID,
		Name:              "billing-trigger-tok",
		PrincipalID:       uuid.New(),
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"billing-ops:summarizeOpenInvoices"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	fixture.addTrigger(store.Trigger{
		ID: triggerID, Name: "invoice-paid-summary", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "summarizeOpenInvoices",
		ExecutionTokenID: tokenID, Enabled: true,
	})

	flatCatalog := sandbox.NewFlatCatalogResolver(fixture, accountID)
	physical := sandbox.NewTokenPhysicalExecutor(fixture, masterKey, engine.NewDispatcher(), nil, accountID)
	capExec := sandbox.NewTokenCapabilityExecutor(qjsEng, flatCatalog, physical)
	runtimeExec := sandbox.NewTokenRuntimeExecutor(flatCatalog, physical, capExec, auth.NewTokenQuotaLimiter())

	js, _ := authEventWebhookTestJetStream(t)
	worker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		AccountID:          accountID,
		BucketWebhooks:     fixture,
		Triggers:           fixture,
		ExecutionTokens:    fixture,
		Deliveries:         fixture,
		Executor:           runtimeExec,
		JetStream:          js,
		MasterKey:          masterKey,
		StartFromBeginning: true,
	})
	// Fail immediately if worker construction rejects valid dependencies.
	if err != nil {
		t.Fatalf("NewTriggerDispatchWorker: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Fail immediately if JetStream worker startup fails.
	if err := worker.Start(ctx); err != nil {
		t.Fatalf("worker.Start: %v", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		worker.Stop(stopCtx)
	}()

	subject, err := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, messaging.DefaultBucketWebhookName, "invoice.paid")
	// Fail immediately if canonical bucket webhook subject construction fails.
	if err != nil {
		t.Fatalf("BuildBucketWebhookSubject: %v", err)
	}

	// Publish one concrete bucket-isolated webhook event onto JetStream.
	msg := nats.NewMsg(subject)
	msg.Data = []byte(`{"invoiceId":"inv_paid_1"}`)
	msg.Header.Set("X-Webhook-Msg-ID", "evt_wasm_001")
	if _, err := js.PublishMsg(msg); err != nil {
		t.Fatalf("js.PublishMsg first: %v", err)
	}

	// Wait until the real QuickJS WASM capability calls Acme Billing through the trigger token's bucket secret!
	waitForTriggerCondition(t, 5*time.Second, "real QuickJS WASM capability executed via webhook trigger", func() bool {
		return providerHits.Load() == 1
	})

	// Deliver a duplicate JetStream message carrying the EXACT SAME event_id ("evt_wasm_001") and prove at-most-once execution!
	dupMsg := nats.NewMsg(subject)
	dupMsg.Data = []byte(`{"invoiceId":"inv_paid_1"}`)
	dupMsg.Header.Set("X-Webhook-Msg-ID", "evt_wasm_001")
	if _, err := js.PublishMsg(dupMsg); err != nil {
		t.Fatalf("js.PublishMsg duplicate: %v", err)
	}

	// Also invoke HandleWebhookMessage directly with the duplicate event_id to verify synchronous dedup immediately.
	if err := worker.HandleWebhookMessage(ctx, subject, "evt_wasm_001", dupMsg.Data); err != nil {
		t.Fatalf("duplicate HandleWebhookMessage: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if providerHits.Load() != 1 {
		t.Fatalf("duplicate webhook delivery executed provider %d times, want strictly 1", providerHits.Load())
	}

	// Legacy 5-segment and foreign-account subjects must be ignored cleanly without triggering any execution.
	legacySubject := fmt.Sprintf("webhooks.%s.%s.default.invoice.paid", accountID, serviceID)
	if err := worker.HandleWebhookMessage(ctx, legacySubject, "evt_legacy_1", []byte(`{}`)); err != nil {
		t.Fatalf("legacy subject returned error: %v", err)
	}
	foreignSubject, _ := messaging.BuildBucketWebhookSubject(uuid.New(), bucketID, serviceID, messaging.DefaultBucketWebhookName, "invoice.paid")
	if err := worker.HandleWebhookMessage(ctx, foreignSubject, "evt_foreign_1", []byte(`{}`)); err != nil {
		t.Fatalf("foreign account subject returned error: %v", err)
	}
	if providerHits.Load() != 1 {
		t.Fatalf("legacy/foreign subjects unexpectedly triggered provider: %d", providerHits.Load())
	}
}

// TestTriggerDispatchWorkerTokenSecurityGates verifies deterministic idempotency keys,
// revoked root token blocking, revoked parent token blocking depth-1 substitutes,
// expired token blocking, and MCP-only token rejection (ZERO AllowAll bypass).
func TestTriggerDispatchWorkerTokenSecurityGates(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 15, 0, 0, time.UTC)
	fixture := newInMemoryTriggerFixture(nil, func() time.Time { return now })
	execSpy := &recordingTriggerExecutor{}

	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	webhookID := uuid.New()
	fixture.addBucketWebhook(store.BucketWebhook{
		ID: webhookID, BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: uuid.New(),
		Name: "default", Slug: "bwh_sec_gates",
	})

	// 1. Active root + depth-1 substitute token granting billing-ops:handleEvent on runtime transport.
	rootID := uuid.New()
	subID := uuid.New()
	mcpOnlyID := uuid.New()
	expiredID := uuid.New()
	revokedRootID := uuid.New()

	future := now.Add(time.Hour)
	past := now.Add(-time.Minute)
	revokedAt := now.Add(-time.Second)

	fixture.addToken(store.ExecutionToken{
		ID: rootID, Name: "root-active", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
		CanDelegate: true, ExpiresAt: &future,
	})
	fixture.addToken(store.ExecutionToken{
		ID: subID, Name: "sub-active", ParentTokenID: &rootID, PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
		ExpiresAt: &future,
	})
	fixture.addToken(store.ExecutionToken{
		ID: mcpOnlyID, Name: "mcp-only", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportMCP},
	})
	fixture.addToken(store.ExecutionToken{
		ID: expiredID, Name: "expired", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
		ExpiresAt: &past,
	})
	fixture.addToken(store.ExecutionToken{
		ID: revokedRootID, Name: "revoked-root", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
		RevokedAt: &revokedAt,
	})

	subTriggerID := uuid.New()
	mcpTriggerID := uuid.New()
	expTriggerID := uuid.New()
	revTriggerID := uuid.New()
	fixture.addTrigger(store.Trigger{
		ID: subTriggerID, Name: "sub-wh", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "handleEvent", ExecutionTokenID: subID, Enabled: true,
	})
	fixture.addTrigger(store.Trigger{
		ID: mcpTriggerID, Name: "mcp-wh", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "handleEvent", ExecutionTokenID: mcpOnlyID, Enabled: true,
	})
	fixture.addTrigger(store.Trigger{
		ID: expTriggerID, Name: "exp-wh", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "handleEvent", ExecutionTokenID: expiredID, Enabled: true,
	})
	fixture.addTrigger(store.Trigger{
		ID: revTriggerID, Name: "rev-wh", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "handleEvent", ExecutionTokenID: revokedRootID, Enabled: true,
	})

	worker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		AccountID:       accountID,
		BucketWebhooks:  fixture,
		Triggers:        fixture,
		ExecutionTokens: fixture,
		Deliveries:      fixture,
		Executor:        execSpy,
		Now:             func() time.Time { return now },
	})
	// Require clean worker construction.
	if err != nil {
		t.Fatalf("NewTriggerDispatchWorker: %v", err)
	}

	subject, err := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "invoice.paid")
	// Fail immediately if subject construction fails.
	if err != nil {
		t.Fatalf("BuildBucketWebhookSubject: %v", err)
	}

	// First delivery: ONLY subTriggerID (active runtime substitute) executes; MCP-only, expired, and revoked root are ALL blocked!
	if err := worker.HandleWebhookMessage(context.Background(), subject, "evt_sec_1", []byte(`{"id":"inv_1"}`)); err != nil {
		t.Fatalf("HandleWebhookMessage: %v", err)
	}
	reqs := execSpy.snapshotRequests()
	if len(reqs) != 1 {
		t.Fatalf("executed %d triggers, want strictly 1 (only active runtime substitute)", len(reqs))
	}
	wantIdem := fmt.Sprintf("trigger:%s:evt_sec_1", subTriggerID)
	if reqs[0].Identity.TokenID != subID || reqs[0].IdempotencyKey != wantIdem || reqs[0].Operation != "billing-ops:handleEvent" {
		t.Fatalf("unexpected executed trigger request: token=%s idem=%q op=%q", reqs[0].Identity.TokenID, reqs[0].IdempotencyKey, reqs[0].Operation)
	}

	// Revoke the root PARENT token; subsequent events for subTriggerID MUST be blocked immediately!
	fixture.revokeToken(rootID)
	if err := worker.HandleWebhookMessage(context.Background(), subject, "evt_sec_2", []byte(`{"id":"inv_2"}`)); err != nil {
		t.Fatalf("HandleWebhookMessage post-parent-revoke: %v", err)
	}
	if got := len(execSpy.snapshotRequests()); got != 1 {
		t.Fatalf("parent token revocation failed to block substitute trigger: executed=%d, want 1", got)
	}
}

// TestTriggerDispatchWorkerConcurrentScheduleReplicasExecuteStrictlyOnce proves that two independent
// TriggerDispatchWorker instances polling the same cron tick race atomically on fused_trigger_deliveries
// and execute the scheduled capability strictly once with key schedule:<trigger_id>:<minute_unix>.
func TestTriggerDispatchWorkerConcurrentScheduleReplicasExecuteStrictlyOnce(t *testing.T) {
	tickTime := time.Date(2026, 12, 29, 14, 15, 22, 0, time.UTC) // Matches "*/5 * * * *" on 14:15:00 UTC
	nonMatchTime := time.Date(2026, 12, 29, 14, 16, 5, 0, time.UTC)

	fixture := newInMemoryTriggerFixture(nil, func() time.Time { return tickTime })
	execSpy := &recordingTriggerExecutor{delay: 25 * time.Millisecond}

	bucketID := uuid.New()
	activeTokenID := uuid.New()
	mcpOnlyTokenID := uuid.New()
	revokedParentID := uuid.New()
	childOfRevokedID := uuid.New()
	revokedAt := tickTime.Add(-time.Minute)

	fixture.addToken(store.ExecutionToken{
		ID: activeTokenID, Name: "sched-active", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:reconcile"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
	})
	fixture.addToken(store.ExecutionToken{
		ID: mcpOnlyTokenID, Name: "sched-mcp-only", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:reconcile"}, AllowedTransports: []string{auth.ExecutionTransportMCP},
	})
	fixture.addToken(store.ExecutionToken{
		ID: revokedParentID, Name: "sched-revoked-parent", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:reconcile"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
		CanDelegate: true, RevokedAt: &revokedAt,
	})
	fixture.addToken(store.ExecutionToken{
		ID: childOfRevokedID, Name: "sched-child-revoked", ParentTokenID: &revokedParentID, PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:reconcile"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
	})

	dueTriggerID := uuid.New()
	fixture.addTrigger(store.Trigger{
		ID: dueTriggerID, Name: "every-5m-reconcile", Kind: store.TriggerKindSchedule,
		CronExpr: "*/5 * * * *", AppSlug: "billing-ops", EntryName: "reconcile",
		ExecutionTokenID: activeTokenID, Enabled: true,
	})
	// Add disabled, MCP-only, and revoked-parent schedule triggers to confirm all three fail closed.
	fixture.addTrigger(store.Trigger{
		ID: uuid.New(), Name: "disabled-sched", Kind: store.TriggerKindSchedule,
		CronExpr: "* * * * *", AppSlug: "billing-ops", EntryName: "reconcile",
		ExecutionTokenID: activeTokenID, Enabled: false,
	})
	fixture.addTrigger(store.Trigger{
		ID: uuid.New(), Name: "mcp-only-sched", Kind: store.TriggerKindSchedule,
		CronExpr: "* * * * *", AppSlug: "billing-ops", EntryName: "reconcile",
		ExecutionTokenID: mcpOnlyTokenID, Enabled: true,
	})
	fixture.addTrigger(store.Trigger{
		ID: uuid.New(), Name: "revoked-parent-sched", Kind: store.TriggerKindSchedule,
		CronExpr: "* * * * *", AppSlug: "billing-ops", EntryName: "reconcile",
		ExecutionTokenID: childOfRevokedID, Enabled: true,
	})

	newReplicaWorker := func() *TriggerDispatchWorker {
		w, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
			Triggers:        fixture,
			ExecutionTokens: fixture,
			Deliveries:      fixture,
			Executor:        execSpy,
			Now:             func() time.Time { return tickTime },
		})
		// Fail immediately if replica worker construction errors.
		if err != nil {
			t.Fatalf("NewTriggerDispatchWorker: %v", err)
		}
		return w
	}

	workerA := newReplicaWorker()
	workerB := newReplicaWorker()

	// 1. Non-matching cron minute (14:16) executes zero triggers across both replicas.
	workerA.RunSchedulePass(context.Background(), nonMatchTime)
	workerB.RunSchedulePass(context.Background(), nonMatchTime)
	if got := len(execSpy.snapshotRequests()); got != 0 {
		t.Fatalf("non-matching cron minute fired %d triggers, want 0", got)
	}

	// 2. Two independent Engine replicas race simultaneously on matching minute 14:15 -> strictly 1 execution!
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	for _, w := range []*TriggerDispatchWorker{workerA, workerB} {
		wg.Add(1)
		go func(replica *TriggerDispatchWorker) {
			defer wg.Done()
			<-barrier
			replica.RunSchedulePass(context.Background(), tickTime)
		}(w)
	}
	close(barrier)
	wg.Wait()

	// Also verify a subsequent poll later in the SAME minute (14:15:45) does NOT re-execute!
	workerA.RunSchedulePass(context.Background(), tickTime.Add(23*time.Second))

	reqs := execSpy.snapshotRequests()
	if len(reqs) != 1 {
		t.Fatalf("two concurrent schedule workers executed %d times for one tick, want strictly 1", len(reqs))
	}
	wantBucketKey := fmt.Sprintf("schedule:%s:%d", dueTriggerID, tickTime.Truncate(time.Minute).Unix())
	if reqs[0].IdempotencyKey != wantBucketKey || reqs[0].Identity.TokenID != activeTokenID || reqs[0].Operation != "billing-ops:reconcile" {
		t.Fatalf("unexpected scheduled execution request: %+v (want key=%q)", reqs[0], wantBucketKey)
	}
	if !strings.HasPrefix(reqs[0].IdempotencyKey, "schedule:") {
		t.Fatalf("expected canonical schedule:* idempotency key, got %q", reqs[0].IdempotencyKey)
	}
}

// TestDecodeTriggerEncryptedInputEnforcesFailClosed verifies AES-GCM envelope decryption and
// fail-closed rejection of tampered ciphertext, missing master keys, and non-object JSON payloads.
func TestDecodeTriggerEncryptedInputEnforcesFailClosed(t *testing.T) {
	masterKey := make([]byte, 32)
	_, _ = rand.Read(masterKey)

	// Empty encrypted_input decodes cleanly to an empty map even without a master key.
	empty, err := decodeTriggerEncryptedInput("", nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty encrypted_input = %v, %v; want empty map, nil", empty, err)
	}

	// Envelope JSON encrypted with WrapDEK + EncryptWithDEK decrypts into the original object.
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	cipherText, err := store.EncryptWithDEK(dek, `{"region":"eu-west","dryRun":false}`)
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}
	envJSON, _ := json.Marshal(map[string]string{
		"encrypted_dek": wrappedDEK,
		"ciphertext":    cipherText,
	})
	decoded, err := decodeTriggerEncryptedInput(string(envJSON), masterKey)
	if err != nil || decoded["region"] != "eu-west" || decoded["dryRun"] != false {
		t.Fatalf("decoded envelope = %v, err=%v", decoded, err)
	}

	// Tampered ciphertext, raw plaintext, and missing master key must fail closed with errTriggerInputInvalid.
	for _, bad := range []struct {
		raw string
		key []byte
	}{
		{raw: string(envJSON), key: nil},
		{raw: `{"plain":"not-encrypted"}`, key: masterKey},
		{raw: "v1:corrupted-base64", key: masterKey},
		{raw: "enc:v1:opaque", key: masterKey},
	} {
		// Each unsafe input must fail closed without returning partial data.
		if _, err := decodeTriggerEncryptedInput(bad.raw, bad.key); !errors.Is(err, errTriggerInputInvalid) {
			t.Fatalf("decodeTriggerEncryptedInput(%q) err = %v, want errTriggerInputInvalid", bad.raw, err)
		}
	}
}

// TestTriggerDispatchWorkerSaturationDoesNotOrphanDeliveriesOnCancel verifies BLOCKER #2:
// acquiring w.sem BEFORE ReserveTriggerDelivery guarantees shutdown/cancellation while saturated
// never orphans fused_trigger_deliveries rows and propagates ctx.Err() for JetStream NAK redelivery.
func TestTriggerDispatchWorkerSaturationDoesNotOrphanDeliveriesOnCancel(t *testing.T) {
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	webhookID := uuid.New()
	tokenID := uuid.New()
	webhookTriggerID := uuid.New()
	scheduleTriggerID := uuid.New()

	fixture := newInMemoryTriggerFixture(nil, func() time.Time { return now })
	fixture.addBucketWebhook(store.BucketWebhook{
		ID: webhookID, BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: uuid.New(),
		Name: "default", Slug: "bwh_sat_test",
	})
	fixture.addToken(store.ExecutionToken{
		ID: tokenID, Name: "sat-tok", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent", "billing-ops:reconcile"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime},
	})
	fixture.addTrigger(store.Trigger{
		ID: webhookTriggerID, Name: "sat-wh", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "handleEvent", ExecutionTokenID: tokenID, Enabled: true,
	})
	fixture.addTrigger(store.Trigger{
		ID: scheduleTriggerID, Name: "sat-sched", Kind: store.TriggerKindSchedule,
		CronExpr: "* * * * *", AppSlug: "billing-ops", EntryName: "reconcile",
		ExecutionTokenID: tokenID, Enabled: true,
	})

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	execSpy := &recordingTriggerExecutor{
		hook: func(_ context.Context, req sandbox.TokenExecuteRequest) error {
			// Hold the worker's single slot open ONLY while evt_sat_1 is executing.
			if strings.HasSuffix(req.IdempotencyKey, ":evt_sat_1") {
				close(firstStarted)
				<-releaseFirst
			}
			return nil
		},
	}

	worker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		AccountID:       accountID,
		BucketWebhooks:  fixture,
		Triggers:        fixture,
		ExecutionTokens: fixture,
		Deliveries:      fixture,
		Executor:        execSpy,
		Now:             func() time.Time { return now },
		MaxConcurrency:  1,
	})
	// Require clean worker construction.
	if err != nil {
		t.Fatalf("NewTriggerDispatchWorker: %v", err)
	}
	subject, err := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "invoice.paid")
	// Fail immediately if subject construction fails.
	if err != nil {
		t.Fatalf("BuildBucketWebhookSubject: %v", err)
	}

	// 1. Occupy the single execution slot with evt_sat_1.
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- worker.HandleWebhookMessage(context.Background(), subject, "evt_sat_1", []byte(`{"n":1}`))
	}()
	<-firstStarted

	// 2. While saturated, invoke evt_sat_2 and cancel its context before w.sem frees up.
	ctx2, cancel2 := context.WithCancel(context.Background())
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- worker.HandleWebhookMessage(ctx2, subject, "evt_sat_2", []byte(`{"n":2}`))
	}()
	// Give evt_sat_2 a brief window to pass token validation and park on acquireExecutionSlot.
	time.Sleep(35 * time.Millisecond)
	cancel2()

	err2 := <-secondDone
	// Cancelled saturated webhook must return context.Canceled so JetStream NAKs instead of dropping it.
	if !errors.Is(err2, context.Canceled) {
		t.Fatalf("saturated cancelled webhook err = %v, want context.Canceled", err2)
	}
	// Crucially, evt_sat_2 must NOT have inserted a row in fused_trigger_deliveries while waiting on w.sem!
	if got := fixture.deliveryCount(); got != 1 {
		t.Fatalf("deliveryCount while saturated = %d, want strictly 1 (evt_sat_1 only)", got)
	}

	// 3. Also prove a saturated schedule pass cancelled while waiting for w.sem leaves its tick unclaimed.
	schedCtx, schedCancel := context.WithCancel(context.Background())
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		worker.RunSchedulePass(schedCtx, now)
	}()
	time.Sleep(35 * time.Millisecond)
	schedCancel()
	<-schedDone
	// Schedule delivery must remain unclaimed so a peer replica can execute this cron minute.
	if got := fixture.deliveryCount(); got != 1 {
		t.Fatalf("deliveryCount after saturated cancelled schedule = %d, want strictly 1", got)
	}

	// 4. Release the first execution slot; redelivered evt_sat_2 and a peer schedule pass must both claim and execute cleanly!
	close(releaseFirst)
	// Confirm the first webhook completed without error.
	if err1 := <-firstDone; err1 != nil {
		t.Fatalf("first webhook failed: %v", err1)
	}
	// Redeliver evt_sat_2 after slot frees up -> must succeed and execute!
	if err := worker.HandleWebhookMessage(context.Background(), subject, "evt_sat_2", []byte(`{"n":2}`)); err != nil {
		t.Fatalf("redelivered evt_sat_2 failed: %v", err)
	}
	peerWorker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		Triggers:        fixture,
		ExecutionTokens: fixture,
		Deliveries:      fixture,
		Executor:        execSpy,
		Now:             func() time.Time { return now },
	})
	// Fail immediately if peer worker construction fails.
	if err != nil {
		t.Fatalf("peer NewTriggerDispatchWorker: %v", err)
	}
	peerWorker.RunSchedulePass(context.Background(), now)

	// Expect all 3 distinct deliveries (evt_sat_1, evt_sat_2, schedule tick) to have executed cleanly.
	if got := fixture.deliveryCount(); got != 3 {
		t.Fatalf("final deliveryCount = %d, want 3", got)
	}
	// Verify every claimed delivery executed exactly once.
	if got := len(execSpy.snapshotRequests()); got != 3 {
		t.Fatalf("final executed requests = %d, want 3", got)
	}
}

// TestTriggerDispatchWorkerTransientTokenErrorsRetryAndPureIdentityBuilder verifies MAJOR #3:
// transient token lookup errors (context.DeadlineExceeded, context.Canceled, transient DB faults)
// propagate for JetStream NAK retry rather than mapping to permanent errTriggerTokenDenied,
// and auth.BuildExecutionTokenIdentity enforces revocation and parent/token expiry synchronously.
func TestTriggerDispatchWorkerTransientTokenErrorsRetryAndPureIdentityBuilder(t *testing.T) {
	now := time.Date(2026, 12, 29, 15, 30, 0, 0, time.UTC)
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	webhookID := uuid.New()
	rootID := uuid.New()
	subID := uuid.New()
	triggerID := uuid.New()

	fixture := newInMemoryTriggerFixture(nil, func() time.Time { return now })
	fixture.addBucketWebhook(store.BucketWebhook{
		ID: webhookID, BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: uuid.New(),
		Name: "default", Slug: "bwh_transient_tok",
	})
	future := now.Add(time.Hour)
	fixture.addToken(store.ExecutionToken{
		ID: rootID, Name: "root", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
		CanDelegate: true, ExpiresAt: &future,
	})
	fixture.addToken(store.ExecutionToken{
		ID: subID, Name: "sub", ParentTokenID: &rootID, PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
		ExpiresAt: &future,
	})
	fixture.addTrigger(store.Trigger{
		ID: triggerID, Name: "transient-wh", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "handleEvent", ExecutionTokenID: subID, Enabled: true,
	})

	execSpy := &recordingTriggerExecutor{}
	worker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		AccountID:       accountID,
		BucketWebhooks:  fixture,
		Triggers:        fixture,
		ExecutionTokens: fixture,
		Deliveries:      fixture,
		Executor:        execSpy,
		Now:             func() time.Time { return now },
	})
	// Fail immediately on invalid worker setup.
	if err != nil {
		t.Fatalf("NewTriggerDispatchWorker: %v", err)
	}
	subject, err := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "invoice.paid")
	// Fail immediately if subject build errors.
	if err != nil {
		t.Fatalf("BuildBucketWebhookSubject: %v", err)
	}

	// 1. Transient child-token GetToken failures (DeadlineExceeded, Canceled, DB error) must NOT drop the event.
	transientCases := []error{
		context.DeadlineExceeded,
		context.Canceled,
		errors.New("pg connection reset"),
	}
	for idx, wantErr := range transientCases {
		fixture.mu.Lock()
		fixture.getTokenErr = wantErr
		fixture.mu.Unlock()

		ackFake := &fakeWebhookAckControls{numDelivered: uint64(idx + 1)}
		worker.processWebhookDelivery(context.Background(), ackFake, subject, fmt.Sprintf("evt_tok_err_%d", idx), []byte(`{}`))
		// Transient token error must trigger NakWithDelay instead of Ack.
		if ackFake.acked || len(ackFake.nakDelays) != 1 {
			t.Fatalf("case %d (%v): acked=%v nakDelays=%v, want 1 NAK and 0 ACK", idx, wantErr, ackFake.acked, ackFake.nakDelays)
		}
		// Verify HandleWebhookMessage directly returns the underlying transient error, never nil.
		gotErr := worker.HandleWebhookMessage(context.Background(), subject, fmt.Sprintf("evt_tok_direct_%d", idx), []byte(`{}`))
		if !errors.Is(gotErr, wantErr) {
			t.Fatalf("case %d: HandleWebhookMessage err = %v, want %v", idx, gotErr, wantErr)
		}
	}

	// 2. Transient parent-token GetToken timeout must also propagate as retryable instead of permanent denial.
	fixture.mu.Lock()
	fixture.getTokenErr = nil
	fixture.getTokenErrByID = map[uuid.UUID]error{rootID: context.DeadlineExceeded}
	fixture.mu.Unlock()
	parentErr := worker.HandleWebhookMessage(context.Background(), subject, "evt_parent_timeout", []byte(`{}`))
	// Parent lookup timeout must return context.DeadlineExceeded so JetStream retries cleanly.
	if !errors.Is(parentErr, context.DeadlineExceeded) {
		t.Fatalf("parent lookup timeout err = %v, want context.DeadlineExceeded", parentErr)
	}
	// None of the transient token failures may have executed the capability or claimed deliveries.
	if fixture.deliveryCount() != 0 || len(execSpy.snapshotRequests()) != 0 {
		t.Fatalf("transient errors unexpectedly claimed/executed: deliveries=%d execs=%d", fixture.deliveryCount(), len(execSpy.snapshotRequests()))
	}

	// 3. Directly verify pure synchronous auth.BuildExecutionTokenIdentity invariants.
	past := now.Add(-time.Second)
	revoked := now.Add(-time.Second)
	activeAuthz := &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                subID,
			ParentTokenID:     &rootID,
			PrincipalID:       uuid.New(),
			AllowedOperations: []string{"billing-ops:handleEvent"},
			AllowedTransports: []string{auth.ExecutionTransportRuntime},
			ExpiresAt:         &future,
		},
		ParentExpiresAt: &future,
	}
	id, buildErr := auth.BuildExecutionTokenIdentity(activeAuthz, now)
	// Active token with active parent must construct cleanly with O(1) authorization sets populated.
	if buildErr != nil || !id.AllowsTransport(auth.ExecutionTransportRuntime) || !id.AllowsOperation("billing-ops:handleEvent") {
		t.Fatalf("BuildExecutionTokenIdentity(active) = %+v, err=%v", id, buildErr)
	}
	// Nil projection, revoked token, expired token, and expired parent must all fail closed.
	badProjections := []*store.AuthorizedExecutionToken{
		nil,
		{Token: store.ExecutionToken{ID: uuid.Nil}},
		{Token: store.ExecutionToken{ID: subID, RevokedAt: &revoked}},
		{Token: store.ExecutionToken{ID: subID, ExpiresAt: &past}},
		{Token: store.ExecutionToken{ID: subID, ExpiresAt: &future}, ParentExpiresAt: &past},
	}
	for i, bad := range badProjections {
		// Every invalid projection must fail closed with ErrExecutionTokenUnauthorized.
		if _, err := auth.BuildExecutionTokenIdentity(bad, now); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
			t.Fatalf("BuildExecutionTokenIdentity(bad[%d]) err = %v, want ErrExecutionTokenUnauthorized", i, err)
		}
	}
}

// TestTriggerDispatchWorkerConcurrentWebhookBatchHeartbeatAndNakBackoff verifies MAJOR #4 (webhook side):
// concurrent JetStream message dispatch, periodic InProgress heartbeats stopped strictly before Ack/Nak,
// AckWait > ExecutionTimeout, and attempt-scaled NAK backoff capped at 60s.
func TestTriggerDispatchWorkerConcurrentWebhookBatchHeartbeatAndNakBackoff(t *testing.T) {
	// 1. Pure formula assertions: AckWait > ExecutionTimeout and capped attempt-scaled NAK backoff.
	if got := computeWebhookAckWait(2 * time.Minute); got <= 2*time.Minute {
		t.Fatalf("computeWebhookAckWait(2m) = %s, want strictly > 2m", got)
	}
	backoffCases := []struct {
		attempts uint64
		want     time.Duration
	}{
		{attempts: 0, want: 5 * time.Second},
		{attempts: 1, want: 5 * time.Second},
		{attempts: 2, want: 10 * time.Second},
		{attempts: 3, want: 15 * time.Second},
		{attempts: 12, want: 60 * time.Second},
		{attempts: 1_000_000_000_000, want: 60 * time.Second},
	}
	for _, tc := range backoffCases {
		// Each delivery attempt must compute exact linear backoff capped at 60s without overflow.
		if got := computeWebhookNakDelay(5*time.Second, 60*time.Second, tc.attempts); got != tc.want {
			t.Fatalf("computeWebhookNakDelay(5s, 60s, %d) = %s, want %s", tc.attempts, got, tc.want)
		}
	}

	// 2. Concurrent JetStream batch dispatch: 2 messages synchronize on a 2-party barrier inside Execute.
	// Serial dispatch would deadlock until timeout; completing proves concurrent webhook processing.
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	webhookID := uuid.New()
	tokenID := uuid.New()
	triggerID := uuid.New()

	fixture := newInMemoryTriggerFixture(nil, func() time.Time { return now })
	fixture.addBucketWebhook(store.BucketWebhook{
		ID: webhookID, BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: uuid.New(),
		Name: "default", Slug: "bwh_conc_batch",
	})
	fixture.addToken(store.ExecutionToken{
		ID: tokenID, Name: "conc-tok", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
	})
	fixture.addTrigger(store.Trigger{
		ID: triggerID, Name: "conc-wh", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "handleEvent", ExecutionTokenID: tokenID, Enabled: true,
	})

	var inBarrier atomic.Int32
	bothEntered := make(chan struct{})
	var closeOnce sync.Once
	execSpy := &recordingTriggerExecutor{
		hook: func(ctx context.Context, req sandbox.TokenExecuteRequest) error {
			// For the 2 JetStream concurrency events, block until BOTH are executing concurrently.
			if strings.Contains(req.IdempotencyKey, ":evt_conc_") {
				// Release both goroutines once the second concurrent handler enters Execute.
				if inBarrier.Add(1) == 2 {
					closeOnce.Do(func() { close(bothEntered) })
				}
				// Wait for the peer message goroutine or fail fast on shutdown cancellation.
				select {
				case <-bothEntered:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}

	js, _ := authEventWebhookTestJetStream(t)
	subject, err := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "invoice.paid")
	// Fail immediately if subject build fails.
	if err != nil {
		t.Fatalf("BuildBucketWebhookSubject: %v", err)
	}
	for _, evtID := range []string{"evt_conc_1", "evt_conc_2"} {
		msg := nats.NewMsg(subject)
		msg.Data = []byte(`{"id":"` + evtID + `"}`)
		msg.Header.Set("X-Webhook-Msg-ID", evtID)
		// Publish both messages before starting so JetStream delivers them in a batch.
		if _, err := js.PublishMsg(msg); err != nil {
			t.Fatalf("js.PublishMsg(%s): %v", evtID, err)
		}
	}

	worker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		AccountID:                accountID,
		BucketWebhooks:           fixture,
		Triggers:                 fixture,
		ExecutionTokens:          fixture,
		Deliveries:               fixture,
		Executor:                 execSpy,
		JetStream:                js,
		Now:                      func() time.Time { return now },
		MaxConcurrency:           2,
		StartFromBeginning:       true,
		WebhookHeartbeatInterval: 15 * time.Millisecond,
	})
	// Fail immediately on invalid worker setup.
	if err != nil {
		t.Fatalf("NewTriggerDispatchWorker: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Fail immediately if JetStream worker startup fails.
	if err := worker.Start(ctx); err != nil {
		t.Fatalf("worker.Start: %v", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		worker.Stop(stopCtx)
	}()

	waitForTriggerCondition(t, 4*time.Second, "both webhook messages executed concurrently", func() bool {
		return len(execSpy.snapshotRequests()) == 2
	})

	// 3. Verify periodic InProgress heartbeats fire while executing and stop strictly BEFORE Ack/Nak.
	slowExec := &recordingTriggerExecutor{delay: 75 * time.Millisecond}
	hbWorker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		AccountID:                accountID,
		BucketWebhooks:           fixture,
		Triggers:                 fixture,
		ExecutionTokens:          fixture,
		Deliveries:               fixture,
		Executor:                 slowExec,
		Now:                      func() time.Time { return now },
		WebhookHeartbeatInterval: 15 * time.Millisecond,
	})
	// Fail immediately on invalid worker setup.
	if err != nil {
		t.Fatalf("hbWorker NewTriggerDispatchWorker: %v", err)
	}
	ackFake := &fakeWebhookAckControls{numDelivered: 1}
	hbWorker.processWebhookDelivery(context.Background(), ackFake, subject, "evt_hb_1", []byte(`{"slow":true}`))
	// Healthy slow execution must emit >= 2 InProgress heartbeats, finalize with Ack, and never heartbeat after Ack.
	if !ackFake.acked || ackFake.inProgressCount < 2 || ackFake.inProgressAfter {
		t.Fatalf("heartbeat ack state: acked=%v inProgress=%d inProgressAfter=%v", ackFake.acked, ackFake.inProgressCount, ackFake.inProgressAfter)
	}

	// Verify attempt-2 transient failure calls NakWithDelay(10s) and never heartbeats after NAK.
	fixture.mu.Lock()
	fixture.getTokenErr = errors.New("temporary db outage")
	fixture.mu.Unlock()
	nakFake := &fakeWebhookAckControls{numDelivered: 2}
	hbWorker.processWebhookDelivery(context.Background(), nakFake, subject, "evt_hb_nak", []byte(`{}`))
	// Attempt 2 must back off to 10s (2 * 5s) with zero post-NAK heartbeats.
	if nakFake.acked || len(nakFake.nakDelays) != 1 || nakFake.nakDelays[0] != 10*time.Second || nakFake.inProgressAfter {
		t.Fatalf("heartbeat nak state: acked=%v nakDelays=%v inProgressAfter=%v", nakFake.acked, nakFake.nakDelays, nakFake.inProgressAfter)
	}
}

// TestTriggerDispatchWorkerSlowScheduleDoesNotBlockNextCronMinuteAndDrainsOnStop verifies MAJOR #4 (schedule side):
// a slow scheduled capability run spanning past the next cron minute never blocks runScheduleLoop from
// firing the next minute tick, and Stop() waits for the slow run to drain cleanly.
func TestTriggerDispatchWorkerSlowScheduleDoesNotBlockNextCronMinuteAndDrainsOnStop(t *testing.T) {
	minuteZero := time.Date(2026, 12, 29, 17, 0, 5, 0, time.UTC)
	minuteOne := minuteZero.Add(time.Minute)

	var clockUnix atomic.Int64
	clockUnix.Store(minuteZero.Unix())

	bucketID := uuid.New()
	tokenID := uuid.New()
	triggerID := uuid.New()
	minuteZeroKey := fmt.Sprintf("schedule:%s:%d", triggerID, minuteZero.Truncate(time.Minute).Unix())
	minuteOneKey := fmt.Sprintf("schedule:%s:%d", triggerID, minuteOne.Truncate(time.Minute).Unix())

	fixture := newInMemoryTriggerFixture(nil, func() time.Time { return time.Unix(clockUnix.Load(), 0).UTC() })
	fixture.addToken(store.ExecutionToken{
		ID: tokenID, Name: "slow-sched-tok", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:reconcile"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
	})
	fixture.addTrigger(store.Trigger{
		ID: triggerID, Name: "every-minute-slow", Kind: store.TriggerKindSchedule,
		CronExpr: "* * * * *", AppSlug: "billing-ops", EntryName: "reconcile",
		ExecutionTokenID: tokenID, Enabled: true,
	})

	minuteZeroStarted := make(chan struct{})
	minuteZeroObservedCancel := make(chan struct{})
	releaseMinuteZeroCleanup := make(chan struct{})
	minuteOneCompleted := make(chan struct{})
	var zeroStartOnce, zeroCancelOnce, oneDoneOnce sync.Once

	execSpy := &recordingTriggerExecutor{
		hook: func(ctx context.Context, req sandbox.TokenExecuteRequest) error {
			// Hold minute 0 open past minute 1 and past Stop cancellation to verify both non-blocking ticks and Stop drain.
			if req.IdempotencyKey == minuteZeroKey {
				zeroStartOnce.Do(func() { close(minuteZeroStarted) })
				<-ctx.Done()
				zeroCancelOnce.Do(func() { close(minuteZeroObservedCancel) })
				<-releaseMinuteZeroCleanup
				return ctx.Err()
			}
			// Minute 1 completes immediately while minute 0 is still running!
			if req.IdempotencyKey == minuteOneKey {
				oneDoneOnce.Do(func() { close(minuteOneCompleted) })
			}
			return nil
		},
	}

	worker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		Triggers:             fixture,
		ExecutionTokens:      fixture,
		Deliveries:           fixture,
		Executor:             execSpy,
		Now:                  func() time.Time { return time.Unix(clockUnix.Load(), 0).UTC() },
		SchedulePollInterval: 15 * time.Millisecond,
		MaxConcurrency:       2,
	})
	// Fail immediately on invalid worker setup.
	if err != nil {
		t.Fatalf("NewTriggerDispatchWorker: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Fail immediately if JetStream worker startup fails.
	if err := worker.Start(ctx); err != nil {
		t.Fatalf("worker.Start: %v", err)
	}

	// 1. Wait until minute 0 is actively running and blocked.
	select {
	case <-minuteZeroStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for minute 0 scheduled execution to start")
	}

	// 2. Advance wall clock to minute 1 while minute 0 is STILL blocked -> minute 1 MUST fire promptly!
	clockUnix.Store(minuteOne.Unix())
	select {
	case <-minuteOneCompleted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow minute 0 scheduled job blocked minute 1 cron tick from firing")
	}

	// 3. Call Stop() while minute 0 is still holding its cleanup gate -> Stop() MUST cancel and wait for drain.
	stopFinished := make(chan struct{})
	go func() {
		defer close(stopFinished)
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		worker.Stop(stopCtx)
	}()
	// Confirm Stop() immediately propagates cancellation into the slow in-flight scheduled job.
	select {
	case <-minuteZeroObservedCancel:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop() failed to cancel slow in-flight scheduled job")
	}
	// Stop() must remain blocked until minute 0 completes its final cleanup!
	select {
	case <-stopFinished:
		t.Fatal("Stop() returned before slow in-flight scheduled job drained")
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseMinuteZeroCleanup)
	// Confirm Stop() returns promptly once the slow scheduled job finishes cleanup.
	select {
	case <-stopFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop() did not return after slow in-flight scheduled job finished cleanup")
	}
}

// TestTriggerDispatchWorkerDoubleStartIsIdempotent verifies MINOR #9:
// calling Start(ctx) multiple times (including concurrently) binds the JetStream consumer strictly once
// without leaking duplicate subscriptions or duplicating trigger deliveries.
func TestTriggerDispatchWorkerDoubleStartIsIdempotent(t *testing.T) {
	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	webhookID := uuid.New()
	tokenID := uuid.New()
	triggerID := uuid.New()

	fixture := newInMemoryTriggerFixture(nil, func() time.Time { return now })
	fixture.addBucketWebhook(store.BucketWebhook{
		ID: webhookID, BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: uuid.New(),
		Name: "default", Slug: "bwh_double_start",
	})
	fixture.addToken(store.ExecutionToken{
		ID: tokenID, Name: "dbl-tok", PrincipalID: uuid.New(), DefaultBucketID: &bucketID,
		AllowedOperations: []string{"billing-ops:handleEvent"}, AllowedTransports: []string{auth.ExecutionTransportRuntime},
	})
	fixture.addTrigger(store.Trigger{
		ID: triggerID, Name: "dbl-wh", Kind: store.TriggerKindWebhook,
		BucketWebhookID: &webhookID, EventName: "invoice.paid",
		AppSlug: "billing-ops", EntryName: "handleEvent", ExecutionTokenID: tokenID, Enabled: true,
	})

	execSpy := &recordingTriggerExecutor{}
	js, _ := authEventWebhookTestJetStream(t)
	worker, err := NewTriggerDispatchWorker(TriggerDispatchOptions{
		AccountID:          accountID,
		BucketWebhooks:     fixture,
		Triggers:           fixture,
		ExecutionTokens:    fixture,
		Deliveries:         fixture,
		Executor:           execSpy,
		JetStream:          js,
		Now:                func() time.Time { return now },
		StartFromBeginning: true,
	})
	// Fail immediately on invalid worker setup.
	if err != nil {
		t.Fatalf("NewTriggerDispatchWorker: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Call Start concurrently twice and sequentially a third time; every call must succeed cleanly.
	var startWG sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		startWG.Add(1)
		go func(idx int) {
			defer startWG.Done()
			errs[idx] = worker.Start(ctx)
		}(i)
	}
	startWG.Wait()
	// Both concurrent Start calls and a third sequential Start call must return nil.
	if errs[0] != nil || errs[1] != nil || worker.Start(ctx) != nil {
		t.Fatalf("double Start errors = %v, %v", errs[0], errs[1])
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		worker.Stop(stopCtx)
	}()

	subject, err := messaging.BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "invoice.paid")
	// Fail immediately if subject build fails.
	if err != nil {
		t.Fatalf("BuildBucketWebhookSubject: %v", err)
	}
	msg := nats.NewMsg(subject)
	msg.Data = []byte(`{"id":"evt_dbl_1"}`)
	msg.Header.Set("X-Webhook-Msg-ID", "evt_dbl_1")
	// Publish one webhook event and confirm the single bound consumer delivers it cleanly.
	if _, err := js.PublishMsg(msg); err != nil {
		t.Fatalf("js.PublishMsg: %v", err)
	}
	waitForTriggerCondition(t, 4*time.Second, "double-started worker processed webhook once", func() bool {
		return len(execSpy.snapshotRequests()) == 1
	})
}
