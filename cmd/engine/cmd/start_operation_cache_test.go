package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// newStartOpCacheDisposableDatabase provisions an isolated temporary PostgreSQL database so
// concurrent package test runs never race on CREATE OR REPLACE FUNCTION during schema bootstrap.
func newStartOpCacheDisposableDatabase(t *testing.T, baseDSN string) string {
	t.Helper()
	parsed, err := url.Parse(baseDSN)
	// Fail immediately if DATABASE_URL cannot be parsed into a valid Postgres URL.
	if err != nil {
		t.Fatalf("parse DATABASE_URL: %v", err)
	}
	adminConn, err := pgx.Connect(context.Background(), baseDSN)
	// Abort if we cannot open an admin connection to create the disposable database.
	if err != nil {
		t.Fatalf("connect admin postgres: %v", err)
	}
	defer func() { _ = adminConn.Close(context.Background()) }()

	dbName := "fused_cmd_opcache_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	// Create a dedicated database for this test run to isolate DDL bootstrap from sibling packages.
	if _, err := adminConn.Exec(context.Background(), "CREATE DATABASE "+dbName); err != nil {
		t.Fatalf("create disposable database %s: %v", dbName, err)
	}
	t.Cleanup(func() {
		cleanupConn, connErr := pgx.Connect(context.Background(), baseDSN)
		// Best-effort cleanup skips drop only if admin Postgres becomes unreachable at teardown.
		if connErr != nil {
			return
		}
		defer func() { _ = cleanupConn.Close(context.Background()) }()
		_, _ = cleanupConn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
	})
	parsed.Path = "/" + dbName
	return parsed.String()
}

// startOpCacheObjectCache provides an in-memory ObjectCache so cmd tests can resolve
// exact physical GET/POST operations through the production sandbox dispatcher.
type startOpCacheObjectCache struct {
	bucketID   string
	selections []byte
	service    *fusedobject.ServiceMetadata
	endpoints  map[string]*fusedobject.Endpoint
}

// ConnectSDK accepts any test app scope connection.
func (c *startOpCacheObjectCache) ConnectSDK(context.Context, string) error {
	return nil
}

// DisconnectSDK is a no-op for the static test fixture.
func (c *startOpCacheObjectCache) DisconnectSDK(string) {}

// GetOrFetchServiceMetadata returns the configured service metadata when the ID matches.
func (c *startOpCacheObjectCache) GetOrFetchServiceMetadata(_ context.Context, _, serviceID string) (*fusedobject.ServiceMetadata, error) {
	// Reject unknown service IDs so resolution stays faithful to production scope checks.
	if c.service == nil || c.service.ID.String() != serviceID {
		return nil, errors.New("service not found")
	}
	return c.service, nil
}

// GetEndpoint returns the named endpoint from the fixture catalog.
func (c *startOpCacheObjectCache) GetEndpoint(_ context.Context, _, serviceID, endpointName string) (*fusedobject.Endpoint, error) {
	// Enforce service identity matching before returning an endpoint definition.
	if c.service == nil || c.service.ID.String() != serviceID {
		return nil, errors.New("service not found")
	}
	ep, ok := c.endpoints[endpointName]
	// Fail closed if an unconfigured endpoint name is queried.
	if !ok {
		return nil, errors.New("endpoint not found")
	}
	return ep, nil
}

// Invalidate is a no-op for static test fixtures.
func (c *startOpCacheObjectCache) Invalidate(string) {}

// InvalidateAppRuntime is a no-op for static test fixtures.
func (c *startOpCacheObjectCache) InvalidateAppRuntime(string) {}

// GetAppRuntime returns the fixture's default bucket ID and v3 selections JSON.
func (c *startOpCacheObjectCache) GetAppRuntime(context.Context, string) (string, []byte, error) {
	return c.bucketID, c.selections, nil
}

// ListExactBindingEndpoints resolves exact endpoint snapshots by binding index from the fixture catalog.
func (c *startOpCacheObjectCache) ListExactBindingEndpoints(_ context.Context, _ []models.SDKSelection, bindings []sandbox.ExactOperationBinding) (map[int]fusedobject.Endpoint, error) {
	out := make(map[int]fusedobject.Endpoint, len(bindings))
	for i, b := range bindings {
		ep, ok := c.endpoints[b.EndpointName]
		// Fail closed if any requested exact binding cannot be matched by name and UUID.
		if !ok || ep == nil || ep.ID != b.EndpointID {
			return nil, errors.New("exact endpoint snapshot not found")
		}
		out[i] = *ep
	}
	return out, nil
}

// startOpCacheSecretResolver returns a deterministic server-managed bucket credential identity.
type startOpCacheSecretResolver struct {
	connectionID string
	bucketID     string
}

// ResolveExecutionCredentials supplies stable server-resolved identifiers for cache key derivation.
func (r *startOpCacheSecretResolver) ResolveExecutionCredentials(context.Context, sandbox.CredentialRequest) (map[string]any, []store.BucketValue, error) {
	return map[string]any{
		"fused_connection_id": r.connectionID,
		"fused_bucket_id":     r.bucketID,
	}, nil, nil
}

// GetWebhookSecret is unused by operation cache startup wiring tests.
func (r *startOpCacheSecretResolver) GetWebhookSecret(context.Context, uuid.UUID, uuid.UUID, string) (string, error) {
	return "", nil
}

// startEmbeddedNATSForOpCacheTest launches an isolated in-process NATS server on localhost.
func startEmbeddedNATSForOpCacheTest(t *testing.T) string {
	t.Helper()
	srv, err := natsserver.NewServer(&natsserver.Options{
		Host:   "127.0.0.1",
		Port:   -1,
		NoLog:  true,
		NoSigs: true,
	})
	// Abort immediately if the embedded NATS broker cannot be constructed.
	if err != nil {
		t.Fatalf("natsserver.NewServer: %v", err)
	}
	go srv.Start()
	// Wait boundedly for listener readiness so client connections never race startup.
	if !srv.ReadyForConnections(5 * time.Second) {
		srv.Shutdown()
		t.Fatal("embedded NATS server failed to become ready")
	}
	t.Cleanup(srv.Shutdown)
	return srv.ClientURL()
}

// buildStartOpCachePhysicalFixture constructs resolved physical read/write operations targeting providerURL.
func buildStartOpCachePhysicalFixture(
	t *testing.T,
	ctx context.Context,
	providerURL string,
) (auth.RuntimeIdentity, sandbox.ResolvedPhysicalOperation, sandbox.ResolvedPhysicalOperation, sandbox.InternalEntryInvocation, string) {
	t.Helper()
	accountID := uuid.New()
	familyID := uuid.New()
	appID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	readEPID := uuid.New()
	writeEPID := uuid.New()
	bucketID := uuid.NewString()

	prevResolver := sandbox.SetSecretResolver(&startOpCacheSecretResolver{
		connectionID: uuid.NewString(),
		bucketID:     bucketID,
	})
	t.Cleanup(func() { sandbox.SetSecretResolver(prevResolver) })

	anonReq := authrouting.Requirements{{Schemes: []authrouting.Requirement{}}}
	jsonRes := fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}}
	readEP := &fusedobject.Endpoint{
		ID:                   readEPID,
		Name:                 "getIssue",
		Method:               http.MethodGet,
		Path:                 "/issues",
		SecurityRequirements: anonReq,
		Responses:            jsonRes,
	}
	writeEP := &fusedobject.Endpoint{
		ID:                   writeEPID,
		Name:                 "updateIssue",
		Method:               http.MethodPost,
		Path:                 "/issues",
		SecurityRequirements: anonReq,
		Responses:            jsonRes,
	}
	selectionsRaw, err := json.Marshal([]models.SDKSelection{{
		SchemaVersion:    models.AppSelectionSchemaVersion,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		EndpointIDs:      []uuid.UUID{readEPID, writeEPID},
		OperationNames:   []string{"getIssue", "updateIssue"},
	}})
	// Fail immediately if the synthetic v3 selection document fails to serialize.
	if err != nil {
		t.Fatalf("marshal selections: %v", err)
	}
	objCache := &startOpCacheObjectCache{
		bucketID:   bucketID,
		selections: selectionsRaw,
		service: &fusedobject.ServiceMetadata{
			ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
			ID:                        serviceID,
			ServiceVersionID:          versionID,
			BaseURL:                   providerURL,
		},
		endpoints: map[string]*fusedobject.Endpoint{"getIssue": readEP, "updateIssue": writeEP},
	}
	readBinding := sandbox.ExactOperationBinding{
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		EndpointID:       readEPID,
		EndpointName:     "getIssue",
	}
	writeBinding := sandbox.ExactOperationBinding{
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		EndpointID:       writeEPID,
		EndpointName:     "updateIssue",
	}
	resolved, err := sandbox.ResolveExactPhysicalOperations(ctx, objCache, appID, []sandbox.ExactOperationBinding{readBinding, writeBinding})
	// Require both exact bindings to resolve cleanly before testing cache coordination.
	if err != nil || len(resolved) != 2 {
		t.Fatalf("ResolveExactPhysicalOperations: len=%d err=%v", len(resolved), err)
	}
	identity := auth.RuntimeIdentity{
		AccountID:   accountID,
		AppFamilyID: familyID,
		AppID:       appID,
		Kind:        store.AppKindUnifiedApp,
		PrincipalID: uuid.New(),
		TokenID:     uuid.New(),
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}
	invocation := sandbox.InternalEntryInvocation{
		EntryID:    "entry_issues",
		PublicPath: "issues",
		AllowedOperationPins: map[string]sandbox.ExactOperationBinding{
			"jira:getIssue":    readBinding,
			"jira:updateIssue": writeBinding,
		},
	}
	opKey := serviceID.String() + ":getIssue"
	return identity, resolved[0], resolved[1], invocation, opKey
}

// TestInitEngineOperationCache_GlobalRegistrationNATSAndShutdownDrain verifies that
// initEngineOperationCache registers the process-default coordinator, propagates NATS
// invalidation events across two replicas backed by PostgreSQL, and drains in-flight
// background stale-while-revalidate refreshes before returning from cleanup.
func TestInitEngineOperationCache_GlobalRegistrationNATSAndShutdownDrain(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	// Require a configured PostgreSQL test instance when verifying durable store + NATS coordination.
	if dsn == "" {
		t.Skip("DATABASE_URL is not set")
	}
	sandbox.ResetOperationCache()
	t.Cleanup(sandbox.ResetOperationCache)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	isolatedDSN := newStartOpCacheDisposableDatabase(t, dsn)
	pool, err := db.InitEnginePostgres(ctx, isolatedDSN)
	// Fail immediately if Engine PostgreSQL schema bootstrap fails.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	natsURL := startEmbeddedNATSForOpCacheTest(t)
	ncA, err := nats.Connect(natsURL)
	// Abort if Replica A cannot connect to the embedded NATS broker.
	if err != nil {
		t.Fatalf("nats.Connect(A): %v", err)
	}
	defer ncA.Close()
	ncB, err := nats.Connect(natsURL)
	// Abort if Replica B cannot connect to the embedded NATS broker.
	if err != nil {
		t.Fatalf("nats.Connect(B): %v", err)
	}
	defer ncB.Close()

	masterKey := bytes.Repeat([]byte{0x42}, 32)
	pgStore := store.NewPostgresStore(pool)
	engineStoreA := store.NewCachedStore(pgStore, &messaging.NATSClient{Conn: ncA})
	engineStoreB := store.NewCachedStore(pgStore, &messaging.NATSClient{Conn: ncB})

	// 1. Verify initEngineOperationCache registers the global process-default coordinator.
	ocA, cleanupA, err := initEngineOperationCache(ctx, engineStoreA, masterKey, &messaging.NATSClient{Conn: ncA})
	// Fail if Replica A's operation cache coordinator cannot initialize.
	if err != nil || ocA == nil {
		t.Fatalf("initEngineOperationCache(A): oc=%v err=%v", ocA, err)
	}
	defer cleanupA()
	// Confirm OperationCacheFromContext resolves ocA without any per-request context override.
	if got := sandbox.OperationCacheFromContext(context.Background()); got != ocA {
		t.Fatalf("global OperationCache = %p, want ocA %p", got, ocA)
	}

	ocB, cleanupB, err := initEngineOperationCache(ctx, engineStoreB, masterKey, &messaging.NATSClient{Conn: ncB})
	// Fail if Replica B's operation cache coordinator cannot initialize.
	if err != nil || ocB == nil {
		t.Fatalf("initEngineOperationCache(B): oc=%v err=%v", ocB, err)
	}
	defer cleanupB()
	// Flush both NATS connections so subscriptions are registered on the broker before publishing.
	if err := ncA.Flush(); err != nil {
		t.Fatalf("ncA.Flush: %v", err)
	}
	if err := ncB.Flush(); err != nil {
		t.Fatalf("ncB.Flush: %v", err)
	}

	var readHits atomic.Int32
	var gateRefresh atomic.Bool
	refreshEntered := make(chan struct{})
	releaseRefresh := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Return deterministic write acknowledgement on POST mutations.
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"updated":true}`))
			return
		}
		// Pause the background SWR refresh when armed so shutdown drain blocking can be proven.
		if gateRefresh.CompareAndSwap(true, false) {
			close(refreshEntered)
			<-releaseRefresh
		}
		n := readHits.Add(1)
		_, _ = fmt.Fprintf(w, `{"rev":%d}`, n)
	}))
	defer provider.Close()

	identity, readOp, writeOp, invocation, opKey := buildStartOpCachePhysicalFixture(t, ctx, provider.URL)
	dispatcher := engine.NewDispatcher()
	policy := &sandbox.OperationCachePolicy{
		TTL:            30 * time.Second,
		Stale:          30 * time.Second,
		Scope:          "tenant",
		ClearedBy:      []string{"updateIssue"},
		ContractDigest: "sha256:c1-startup-wiring-digest",
	}

	baseCallCtx := sandbox.WithInternalEntryInvocation(ctx, invocation)
	readCtxA := sandbox.ContextWithOperationCacheKey(
		sandbox.ContextWithOperationCachePolicy(sandbox.ContextWithOperationCache(baseCallCtx, ocA), policy),
		opKey,
	)
	readCtxB := sandbox.ContextWithOperationCacheKey(
		sandbox.ContextWithOperationCachePolicy(sandbox.ContextWithOperationCache(baseCallCtx, ocB), policy),
		opKey,
	)
	writeCtxA := sandbox.ContextWithOperationCacheInvalidations(
		sandbox.ContextWithOperationCache(baseCallCtx, ocA),
		[]string{opKey},
	)

	// 2. Cold read on Replica A populates Postgres; Replica B warms its local LRU memory from Postgres (1 total provider hit).
	resA1, err := sandbox.ExecuteResolvedPhysicalJSON(readCtxA, dispatcher, identity, readOp, sandbox.PhysicalExecutionRequest{})
	// Abort if Replica A's cold cached read fails.
	if err != nil || string(resA1.Body) != `{"rev":1}` || readHits.Load() != 1 {
		t.Fatalf("Replica A cold read: body=%s hits=%d err=%v", string(resA1.Body), readHits.Load(), err)
	}
	resB1, err := sandbox.ExecuteResolvedPhysicalJSON(readCtxB, dispatcher, identity, readOp, sandbox.PhysicalExecutionRequest{})
	// Abort if Replica B fails to hydrate its LRU entry from the shared durable row.
	if err != nil || string(resB1.Body) != `{"rev":1}` || readHits.Load() != 1 || ocB.MemoryEntries() != 1 {
		t.Fatalf("Replica B shared hit: body=%s hits=%d memEntries=%d err=%v", string(resB1.Body), readHits.Load(), ocB.MemoryEntries(), err)
	}

	// 3. Execute clearedBy write on Replica A -> advances DB generation and publishes NATS invalidation to evict Replica B's LRU memory!
	writeRes, err := sandbox.ExecuteResolvedPhysicalJSON(writeCtxA, dispatcher, identity, writeOp, sandbox.PhysicalExecutionRequest{})
	// Abort if the mutating write fails.
	if err != nil || string(writeRes.Body) != `{"updated":true}` {
		t.Fatalf("Replica A write failed: body=%s err=%v", string(writeRes.Body), err)
	}
	if err := ncA.Flush(); err != nil {
		t.Fatalf("ncA.Flush after write: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for ocB.MemoryEntries() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// Replica B's resident LRU cache must be evicted via NATS before any new read arrives on Replica B.
	if ocB.MemoryEntries() != 0 {
		t.Fatalf("expected NATS invalidation to evict Replica B memory entry, still got %d entries", ocB.MemoryEntries())
	}
	resB2, err := sandbox.ExecuteResolvedPhysicalJSON(readCtxB, dispatcher, identity, readOp, sandbox.PhysicalExecutionRequest{})
	// Confirm Replica B fetches fresh rev=2 after invalidation.
	if err != nil || string(resB2.Body) != `{"rev":2}` || readHits.Load() != 2 {
		t.Fatalf("Replica B post-invalidation read: body=%s hits=%d err=%v", string(resB2.Body), readHits.Load(), err)
	}

	// 4. Trigger an in-flight background SWR refresh on Replica B (using a short-TTL policy) and prove cleanupB drains it.
	swrPolicy := &sandbox.OperationCachePolicy{
		TTL:            25 * time.Millisecond,
		Stale:          5 * time.Second,
		Scope:          "tenant",
		ContractDigest: "sha256:c1-swr-drain-digest",
	}
	// Restore global coordinator to ocB and call WITHOUT ContextWithOperationCache to prove default global resolution works end-to-end.
	sandbox.SetOperationCache(ocB)
	swrCtx := sandbox.ContextWithOperationCacheKey(
		sandbox.ContextWithOperationCachePolicy(baseCallCtx, swrPolicy),
		opKey+":swr",
	)
	if _, err := sandbox.ExecuteResolvedPhysicalJSON(swrCtx, dispatcher, identity, readOp, sandbox.PhysicalExecutionRequest{}); err != nil {
		t.Fatalf("seed SWR entry via global OperationCache: %v", err)
	}
	// Wait past the 25ms TTL so the next read enters the stale-while-revalidate window.
	time.Sleep(45 * time.Millisecond)
	gateRefresh.Store(true)

	staleRes, err := sandbox.ExecuteResolvedPhysicalJSON(swrCtx, dispatcher, identity, readOp, sandbox.PhysicalExecutionRequest{})
	// Stale hit must return immediately while launching the gated background refresh goroutine.
	if err != nil || string(staleRes.Body) != `{"rev":3}` {
		t.Fatalf("stale SWR read: body=%s err=%v", string(staleRes.Body), err)
	}
	select {
	case <-refreshEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background SWR refresh to enter provider")
	}

	cleanupDone := make(chan struct{})
	go func() {
		cleanupB()
		close(cleanupDone)
	}()

	// cleanupB must remain blocked in WaitPendingRefreshes while the SWR goroutine is still running.
	select {
	case <-cleanupDone:
		t.Fatal("cleanupB returned before in-flight SWR refresh completed")
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseRefresh)
	select {
	case <-cleanupDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanupB did not finish after SWR refresh completed")
	}

	// Confirm cleanupB cleared the global OperationCache since ocB owned it.
	if got := sandbox.OperationCacheFromContext(context.Background()); got != nil {
		t.Fatalf("expected global OperationCache cleared to nil after cleanupB, got %p", got)
	}
}

// TestInitEngineOperationCache_WithoutNATSFailsOpen verifies initEngineOperationCache
// succeeds without a NATS connection and resets the global coordinator cleanly on cleanup.
func TestInitEngineOperationCache_WithoutNATSFailsOpen(t *testing.T) {
	sandbox.ResetOperationCache()
	t.Cleanup(sandbox.ResetOperationCache)

	oc, cleanup, err := initEngineOperationCache(context.Background(), nil, bytes.Repeat([]byte{1}, 32), nil)
	// Nil store and nil NATS must degrade cleanly to in-memory caching rather than failing.
	if err != nil || oc == nil {
		t.Fatalf("initEngineOperationCache without NATS/store failed: oc=%v err=%v", oc, err)
	}
	// Global coordinator must point to the newly initialized instance.
	if got := sandbox.OperationCacheFromContext(context.Background()); got != oc {
		t.Fatalf("global OperationCache = %p, want %p", got, oc)
	}
	cleanup()
	// Idempotent second cleanup call must be a safe no-op and leave global coordinator nil.
	cleanup()
	if got := sandbox.OperationCacheFromContext(context.Background()); got != nil {
		t.Fatalf("expected nil global OperationCache after cleanup, got %p", got)
	}
}
