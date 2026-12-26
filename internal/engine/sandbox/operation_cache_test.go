package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
)

// fakeOperationCacheStore implements store.OperationCacheStore in memory with atomic generation
// CAS and lease checks so two-replica coordination tests run deterministically under -race.
type fakeOperationCacheStore struct {
	mu            sync.Mutex
	entries       map[string]store.OperationCacheEntry
	generations   map[string]int64
	readErr       error
	advanceErr    error
	genReadErr    error
	advanceCalls  int
	readCalls     int
	leaseAcquires int
	leaseReleases int
	onAcquire     func()
}

// newFakeOperationCacheStore constructs an empty in-memory durable cache stand-in.
func newFakeOperationCacheStore() *fakeOperationCacheStore {
	return &fakeOperationCacheStore{
		entries:     make(map[string]store.OperationCacheEntry),
		generations: make(map[string]int64),
	}
}

// newOperationCacheTestClock returns a mutex-guarded clock getter and advancer so
// cache TTL/SWR tests stay deterministic under -race without wall-clock sleeps.
func newOperationCacheTestClock(start time.Time) (now func() time.Time, advance func(time.Duration)) {
	var mu sync.Mutex
	current := start
	now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	advance = func(d time.Duration) {
		mu.Lock()
		current = current.Add(d)
		mu.Unlock()
	}
	return now, advance
}

// GetOperationCacheEntry returns a cloned entry or ErrOperationCacheMiss.
func (f *fakeOperationCacheStore) GetOperationCacheEntry(_ context.Context, keyDigest string, masterKey []byte) (*store.OperationCacheEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCalls++
	if len(masterKey) == 0 {
		return nil, store.ErrOperationCacheKeyRequired
	}
	if f.readErr != nil {
		return nil, f.readErr
	}
	e, ok := f.entries[keyDigest]
	if !ok {
		return nil, store.ErrOperationCacheMiss
	}
	cp := e
	cp.Response = append(json.RawMessage(nil), e.Response...)
	return &cp, nil
}

// PutOperationCacheEntryIfGenerationMatches enforces generation equality atomically before storing.
func (f *fakeOperationCacheStore) PutOperationCacheEntryIfGenerationMatches(_ context.Context, entry store.OperationCacheEntry, startingGeneration int64, operationKey string, masterKey []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(masterKey) == 0 {
		return false, store.ErrOperationCacheKeyRequired
	}
	gk := scopeOpKey(entry.ConnectionScopeKey, operationKey)
	cur := f.generations[gk]
	if cur == 0 {
		cur = 1
	}
	if cur != startingGeneration {
		return false, nil
	}
	entry.Generation = cur
	entry.RefreshLeaseOwner = nil
	entry.RefreshLeaseUntil = nil
	entry.Response = append(json.RawMessage(nil), entry.Response...)
	f.entries[entry.CacheKeyDigest] = entry
	return true, nil
}

// TryAcquireOperationCacheRefreshLease grants the refresh lease when absent, expired, or owned by owner.
func (f *fakeOperationCacheStore) TryAcquireOperationCacheRefreshLease(_ context.Context, keyDigest, owner string, now, leaseUntil time.Time) (bool, error) {
	f.mu.Lock()
	f.leaseAcquires++
	hook := f.onAcquire
	e, ok := f.entries[keyDigest]
	if !ok {
		f.mu.Unlock()
		return false, nil
	}
	if e.RefreshLeaseUntil == nil || !e.RefreshLeaseUntil.After(now) || (e.RefreshLeaseOwner != nil && *e.RefreshLeaseOwner == owner) {
		o := owner
		u := leaseUntil
		e.RefreshLeaseOwner = &o
		e.RefreshLeaseUntil = &u
		f.entries[keyDigest] = e
		f.mu.Unlock()
		// Invoke optional test hook outside lock so concurrent hits can race deterministically.
		if hook != nil {
			hook()
		}
		return true, nil
	}
	f.mu.Unlock()
	return false, nil
}

// ReleaseOperationCacheRefreshLease clears the lease only when held by owner.
func (f *fakeOperationCacheStore) ReleaseOperationCacheRefreshLease(_ context.Context, keyDigest, owner string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leaseReleases++
	e, ok := f.entries[keyDigest]
	if !ok {
		return nil
	}
	if e.RefreshLeaseOwner != nil && *e.RefreshLeaseOwner == owner {
		e.RefreshLeaseOwner = nil
		e.RefreshLeaseUntil = nil
		f.entries[keyDigest] = e
	}
	return nil
}

// GetOperationCacheGeneration returns the current generation or implicit 1.
func (f *fakeOperationCacheStore) GetOperationCacheGeneration(_ context.Context, connectionScopeKey, operationKey string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.genReadErr != nil {
		return 0, f.genReadErr
	}
	if g := f.generations[scopeOpKey(connectionScopeKey, operationKey)]; g > 0 {
		return g, nil
	}
	return 1, nil
}

// AdvanceOperationCacheGeneration bumps generations for all target operations (implicit 1 -> 2).
func (f *fakeOperationCacheStore) AdvanceOperationCacheGeneration(_ context.Context, connectionScopeKey string, operationKeys []string) (map[string]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.advanceCalls++
	if f.advanceErr != nil {
		return nil, f.advanceErr
	}
	out := make(map[string]int64, len(operationKeys))
	for _, op := range operationKeys {
		gk := scopeOpKey(connectionScopeKey, op)
		cur := f.generations[gk]
		if cur == 0 {
			cur = 1
		}
		cur++
		f.generations[gk] = cur
		out[op] = cur
	}
	return out, nil
}

// DeleteExpiredOperationCacheEntries removes expired rows up to limit.
func (f *fakeOperationCacheStore) DeleteExpiredOperationCacheEntries(_ context.Context, before time.Time, limit int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var deleted int64
	for k, e := range f.entries {
		if int(deleted) >= limit {
			break
		}
		if e.StaleUntil.Before(before) {
			delete(f.entries, k)
			deleted++
		}
	}
	return deleted, nil
}

// fakeOperationCacheSecretResolver returns a stable server-resolved connection identity
// without needing a real OAuth database row during sandbox coordinator tests.
type fakeOperationCacheSecretResolver struct {
	mu           sync.Mutex
	connectionID string
	bucketID     string
	token        string
	err          error
	onResolve    func(call int)
	resolveCalls int
}

// ResolveExecutionCredentials returns the configured stable connection/bucket identity or error.
func (r *fakeOperationCacheSecretResolver) ResolveExecutionCredentials(_ context.Context, _ CredentialRequest) (map[string]any, []store.BucketValue, error) {
	r.mu.Lock()
	r.resolveCalls++
	call := r.resolveCalls
	hook := r.onResolve
	r.mu.Unlock()
	// Run hook before snapshotting fields so tests can rotate credentials for this exact call.
	if hook != nil {
		hook(call)
	}
	r.mu.Lock()
	connID := r.connectionID
	bucketID := r.bucketID
	token := r.token
	err := r.err
	r.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	creds := map[string]any{
		"fused_connection_id": connID,
		"fused_bucket_id":     bucketID,
	}
	// Include optional token field to simulate credential rotation during background refresh.
	if token != "" {
		creds["access_token"] = token
	}
	return creds, nil, nil
}

// GetWebhookSecret is unused by operation cache tests.
func (r *fakeOperationCacheSecretResolver) GetWebhookSecret(context.Context, uuid.UUID, uuid.UUID, string) (string, error) {
	return "", nil
}

// newOperationCacheTestHarness creates a resolved physical GET/POST pair targeting srv.
func newOperationCacheTestHarness(t *testing.T, srv *httptest.Server) (auth.RuntimeIdentity, *scopedEndpoint, *scopedEndpoint, *engine.Dispatcher) {
	t.Helper()
	resolver := &fakeOperationCacheSecretResolver{
		connectionID: uuid.NewString(),
		bucketID:     uuid.NewString(),
	}
	prev := SetSecretResolver(resolver)
	t.Cleanup(func() { SetSecretResolver(prev) })
	svcID := uuid.New()
	verID := uuid.New()
	readEPID := uuid.New()
	writeEPID := uuid.New()
	appID := uuid.New()
	familyID := uuid.New()
	accountID := uuid.New()

	svc := &fusedobject.ServiceMetadata{
		ID:      svcID,
		BaseURL: srv.URL,
	}
	anonReq := authrouting.Requirements{{Schemes: []authrouting.Requirement{}}}
	jsonRes := fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}}
	readEP := fusedobject.Endpoint{
		ID:                   readEPID,
		Name:                 "getIssue",
		Method:               "GET",
		Path:                 "/issues",
		SecurityRequirements: anonReq,
		Responses:            jsonRes,
	}
	writeEP := fusedobject.Endpoint{
		ID:                   writeEPID,
		Name:                 "updateIssue",
		Method:               "POST",
		Path:                 "/issues",
		SecurityRequirements: anonReq,
		Responses:            jsonRes,
	}
	identity := auth.RuntimeIdentity{
		AccountID:   accountID,
		AppFamilyID: familyID,
		AppID:       appID,
		Kind:        store.AppKindUnifiedApp,
		PrincipalID: uuid.New(),
		TokenID:     uuid.New(),
	}
	readMatch := &scopedEndpoint{
		service:          svc,
		endpoint:         readEP,
		serviceVersionID: verID.String(),
		allowed:          true,
	}
	writeMatch := &scopedEndpoint{
		service:          svc,
		endpoint:         writeEP,
		serviceVersionID: verID.String(),
		allowed:          true,
	}
	return identity, readMatch, writeMatch, engine.NewDispatcher()
}

// runOperationCacheCall executes executeResolvedProviderOperation with a buffer stream and returns body + status.
func runOperationCacheCall(
	ctx context.Context,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	req PhysicalExecutionRequest,
) (string, int, error) {
	stream := &bufferResponseStream{buf: &bytes.Buffer{}}
	audit := executionAuditState{identity: identity, endpointName: match.endpoint.Name, startedAt: time.Now(), match: match}
	span := trace.SpanFromContext(ctx)
	err := executeResolvedProviderOperation(ctx, dispatcher, identity, match, req, stream, span, &audit, time.Now())
	return stream.buf.String(), audit.providerHTTPStatus, err
}

// TestOperationCache_KeyIsolationAndBypass validates key isolation dimensions, secret non-leakage,
// passthrough bypass, and identical connScopeKey derivation between reads and clearedBy writes.
func TestOperationCache_KeyIsolationAndBypass(t *testing.T) {
	basePolicy := &OperationCachePolicy{
		TTL:            time.Minute,
		Stale:          2 * time.Minute,
		Scope:          "tenant",
		ClearedBy:      []string{"updateIssue"},
		ContractDigest: "sha256:1234567890abcdef",
	}
	connID := uuid.NewString()
	base := OperationCacheKeyInput{
		AccountID:   uuid.New(),
		AppFamilyID: uuid.New(),
		AppID:       uuid.New(),
		ServiceID:   uuid.New(),
		EndpointID:  uuid.New(),
		Policy:      basePolicy,
		Credentials: map[string]any{
			"fused_connection_id": connID,
			"fused_auth_type":     "oauth",
			"access_token":        "super-secret-token-value",
			"scope":               "read write",
		},
		Environment: "prod",
		Params:      map[string]any{"id": "123", "headers": map[string]any{"Accept": "application/json", "X-Request-Id": "req-1"}},
	}

	kBase, pBase, sBase, ok := ComputeOperationCacheKey(base)
	if !ok {
		t.Fatal("expected base input to be cacheable")
	}
	// Raw secret values must never appear in derived digests.
	for _, d := range []string{kBase, pBase, sBase} {
		if strings.Contains(d, "super-secret-token-value") {
			t.Fatal("cache digest leaked raw credential secret")
		}
	}

	// Reordered scopes and varying tracing headers must yield the exact same key.
	same := base
	same.Credentials = map[string]any{
		"fused_connection_id": connID,
		"fused_auth_type":     "oauth",
		"access_token":        "super-secret-token-value",
		"scope":               "write read",
	}
	same.Params = map[string]any{"id": "123", "headers": map[string]any{"Accept": "application/json", "X-Request-Id": "req-2"}}
	kSame, _, _, ok := ComputeOperationCacheKey(same)
	if !ok || kSame != kBase {
		t.Fatalf("expected identical key despite scope order & X-Request-Id, got %q vs %q", kSame, kBase)
	}

	// Mutating credential revision, environment, varying Accept header, or params must isolate keys.
	rotated := base
	rotated.Credentials = map[string]any{
		"fused_connection_id": connID,
		"fused_auth_type":     "oauth",
		"access_token":        "rotated-secret-token-value",
		"scope":               "read write",
	}
	kRot, _, sRot, _ := ComputeOperationCacheKey(rotated)
	if kRot == kBase || sRot == sBase {
		t.Fatal("credential rotation must produce distinct cache and scope keys")
	}

	diffAccept := base
	diffAccept.Params = map[string]any{"id": "123", "headers": map[string]any{"Accept": "text/plain"}}
	if k, _, _, _ := ComputeOperationCacheKey(diffAccept); k == kBase {
		t.Fatal("varying Accept header must isolate cache keys")
	}

	diffEnv := base
	diffEnv.Environment = "staging"
	if k, _, _, _ := ComputeOperationCacheKey(diffEnv); k == kBase {
		t.Fatal("environment change must isolate cache keys")
	}

	// Passthrough credentials without connection_id or bucket_id must bypass caching.
	passthrough := base
	passthrough.Credentials = map[string]any{"access_token": "ephemeral-token"}
	if _, _, _, cacheable := ComputeOperationCacheKey(passthrough); cacheable {
		t.Fatal("passthrough-only credentials must bypass caching")
	}

	// Zero contract digest must bypass caching.
	zeroDigest := base
	zp := *basePolicy
	zp.ContractDigest = "sha256:" + strings.Repeat("0", 64)
	zeroDigest.Policy = &zp
	if _, _, _, cacheable := ComputeOperationCacheKey(zeroDigest); cacheable {
		t.Fatal("zero contract digest must bypass caching")
	}

	// A clearedBy write op on the same service & credentials must derive the exact same connScopeKey.
	writeInput := base
	writeInput.EndpointID = uuid.New()
	writeScope, stable := ComputeOperationCacheConnScope(writeInput)
	if !stable || writeScope != sBase {
		t.Fatalf("read and clearedBy write must share connScopeKey: %q vs %q", writeScope, sBase)
	}
}

// TestOperationCache_BoundedLRUAndMaxEntryBytes verifies memory bounds and entry size caps.
func TestOperationCache_BoundedLRUAndMaxEntryBytes(t *testing.T) {
	oc := NewOperationCache(OperationCacheConfig{
		MaxEntryBytes:  10,
		MaxMemoryBytes: 20,
	})
	now := time.Now().UTC()

	// Oversized entry (> MaxEntryBytes) must be skipped.
	oc.setMem(operationCacheMemEntry{keyDigest: "big", connScopeKey: "s", opKey: "op", generation: 1, body: make([]byte, 11), freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute)})
	if oc.MemoryEntries() != 0 {
		t.Fatal("oversized entry must not be stored in memory cache")
	}

	oc.setMem(operationCacheMemEntry{keyDigest: "k1", connScopeKey: "s", opKey: "op", generation: 1, body: []byte("1234567890"), freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute)})
	oc.setMem(operationCacheMemEntry{keyDigest: "k2", connScopeKey: "s", opKey: "op", generation: 1, body: []byte("abcdefghij"), freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute)})
	// Touch k1 so k2 becomes the least-recently-used entry.
	if _, ok := oc.getMem("k1"); !ok {
		t.Fatal("expected k1 hit")
	}
	oc.setMem(operationCacheMemEntry{keyDigest: "k3", connScopeKey: "s", opKey: "op", generation: 1, body: []byte("zzzzzzzzzz"), freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute)})
	if oc.MemoryBytes() > 20 || oc.MemoryEntries() != 2 {
		t.Fatalf("expected bounded cache bytes<=20 entries=2, got bytes=%d entries=%d", oc.MemoryBytes(), oc.MemoryEntries())
	}
	if _, ok := oc.getMem("k2"); ok {
		t.Fatal("expected LRU entry k2 to be evicted")
	}
	if _, ok := oc.getMem("k1"); !ok {
		t.Fatal("expected recently-used entry k1 to stay resident")
	}
}

// TestOperationCache_FreshStaleRefreshAndForceRefresh verifies hit_fresh, hit_stale background
// refresh with fake clock, and force_refresh live bypass.
func TestOperationCache_FreshStaleRefreshAndForceRefresh(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"version":%d}`, n)
	}))
	defer srv.Close()

	nowFn, advance := newOperationCacheTestClock(time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC))

	backing := newFakeOperationCacheStore()
	masterKey := []byte(strings.Repeat("k", 32))
	oc := NewOperationCache(OperationCacheConfig{
		NowFunc:   nowFn,
		Store:     backing,
		MasterKey: masterKey,
	})
	identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
	policy := &OperationCachePolicy{
		TTL:            10 * time.Second,
		Stale:          20 * time.Second,
		Scope:          "tenant",
		ContractDigest: "sha256:abcdef123456",
	}
	baseCtx := ContextWithOperationCache(context.Background(), oc)
	baseCtx = ContextWithOperationCachePolicy(baseCtx, policy)

	// 1. Cold miss calls provider once.
	body, status, err := runOperationCacheCall(baseCtx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || status != 200 || body != `{"version":1}` || hits.Load() != 1 {
		t.Fatalf("cold miss unexpected: body=%s status=%d hits=%d err=%v", body, status, hits.Load(), err)
	}

	// 2. Within TTL: fresh hit serves version 1 without touching provider.
	advance(5 * time.Second)
	body, status, err = runOperationCacheCall(baseCtx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || status != 200 || body != `{"version":1}` || hits.Load() != 1 {
		t.Fatalf("fresh hit unexpected: body=%s status=%d hits=%d err=%v", body, status, hits.Load(), err)
	}

	// 3. Inside stale window: returns stale immediately and refreshes in background under lease.
	advance(10 * time.Second) // now = +15s (TTL 10s, stale until 30s)
	body, status, err = runOperationCacheCall(baseCtx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || status != 200 || body != `{"version":1}` {
		t.Fatalf("stale hit unexpected: body=%s status=%d err=%v", body, status, err)
	}
	oc.WaitPendingRefreshes()
	if hits.Load() != 2 {
		t.Fatalf("expected 1 background refresh hit (total 2), got %d", hits.Load())
	}
	body, _, err = runOperationCacheCall(baseCtx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || body != `{"version":2}` || hits.Load() != 2 {
		t.Fatalf("post-refresh fresh hit unexpected: body=%s hits=%d err=%v", body, hits.Load(), err)
	}

	// 4. ForceRefresh bypasses fresh cache and hits provider.
	body, _, err = runOperationCacheCall(baseCtx, dispatcher, identity, readMatch, PhysicalExecutionRequest{ForceRefresh: true})
	if err != nil || body != `{"version":3}` || hits.Load() != 3 {
		t.Fatalf("force refresh unexpected: body=%s hits=%d err=%v", body, hits.Load(), err)
	}
}

// TestOperationCache_SingleflightMissCoalescing verifies concurrent misses on one replica
// issue strictly one provider request.
func TestOperationCache_SingleflightMissCoalescing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"n":%d}`, n)
	}))
	defer srv.Close()

	oc := NewOperationCache(OperationCacheConfig{})
	identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
	policy := &OperationCachePolicy{TTL: time.Minute, Scope: "tenant", ContractDigest: "sha256:coalesce"}
	ctx := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), policy)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	bodies := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, _, err := runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
			if err != nil {
				errs <- err
				return
			}
			bodies <- body
		}()
	}
	wg.Wait()
	close(errs)
	close(bodies)
	for err := range errs {
		t.Fatalf("coalesced call failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected strictly 1 provider call for 8 concurrent misses, got %d", hits.Load())
	}
	for b := range bodies {
		if b != `{"n":1}` {
			t.Fatalf("unexpected coalesced body %s", b)
		}
	}
}

// TestOperationCache_TwoReplicasAndWriteInvalidation verifies cross-replica DB sharing,
// clearedBy write generation bumps, NATS event fan-out, and local blocking on invalidation failure.
func TestOperationCache_TwoReplicasAndWriteInvalidation(t *testing.T) {
	var readHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"updated":true}`))
			return
		}
		n := readHits.Add(1)
		_, _ = fmt.Fprintf(w, `{"rev":%d}`, n)
	}))
	defer srv.Close()

	sharedStore := newFakeOperationCacheStore()
	masterKey := []byte(strings.Repeat("m", 32))
	var replicaA, replicaB *OperationCache
	replicaA = NewOperationCache(OperationCacheConfig{
		Store:     sharedStore,
		MasterKey: masterKey,
		OwnerID:   "replica-a",
		PublishInvalidation: func(ev OperationCacheInvalidationEvent) {
			replicaB.ApplyInvalidationEvent(ev.ConnectionScopeKey, ev.OperationKey, ev.NewGeneration)
		},
	})
	replicaB = NewOperationCache(OperationCacheConfig{
		Store:     sharedStore,
		MasterKey: masterKey,
		OwnerID:   "replica-b",
	})

	identity, readMatch, writeMatch, dispatcher := newOperationCacheTestHarness(t, srv)
	opKey := readMatch.service.ID.String() + ":" + readMatch.endpoint.Name
	policy := &OperationCachePolicy{
		TTL:            time.Minute,
		Stale:          time.Minute,
		Scope:          "tenant",
		ClearedBy:      []string{"updateIssue"},
		ContractDigest: "sha256:tworeplicas",
	}
	readCtxA := ContextWithOperationCacheKey(ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), replicaA), policy), opKey)
	readCtxB := ContextWithOperationCacheKey(ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), replicaB), policy), opKey)
	writeCtxA := ContextWithOperationCacheInvalidations(ContextWithOperationCache(context.Background(), replicaA), []string{opKey})

	// Replica A populates shared cache (hit 1); Replica B serves from shared cache without calling provider.
	body, _, err := runOperationCacheCall(readCtxA, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || body != `{"rev":1}` || readHits.Load() != 1 {
		t.Fatalf("replica A cold read failed: body=%s hits=%d err=%v", body, readHits.Load(), err)
	}
	body, _, err = runOperationCacheCall(readCtxB, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || body != `{"rev":1}` || readHits.Load() != 1 {
		t.Fatalf("replica B should hit shared cache: body=%s hits=%d err=%v", body, readHits.Load(), err)
	}

	// Replica A runs clearedBy write -> advances generation to 2 and notifies Replica B.
	if wBody, wStatus, wErr := runOperationCacheCall(writeCtxA, dispatcher, identity, writeMatch, PhysicalExecutionRequest{}); wErr != nil || wStatus != 200 || wBody != `{"updated":true}` {
		t.Fatalf("write failed: body=%s status=%d err=%v", wBody, wStatus, wErr)
	}
	// Replica B must miss cache and observe rev 2.
	body, _, err = runOperationCacheCall(readCtxB, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || body != `{"rev":2}` || readHits.Load() != 2 {
		t.Fatalf("replica B must refresh after invalidation: body=%s hits=%d err=%v", body, readHits.Load(), err)
	}

	// When AdvanceOperationCacheGeneration fails, write outcome is preserved and affected scope is blocked locally.
	sharedStore.mu.Lock()
	sharedStore.advanceErr = errors.New("db unavailable")
	sharedStore.mu.Unlock()
	if wBody, wStatus, wErr := runOperationCacheCall(writeCtxA, dispatcher, identity, writeMatch, PhysicalExecutionRequest{}); wErr != nil || wStatus != 200 || wBody != `{"updated":true}` {
		t.Fatalf("write must succeed even when invalidation DB fails: body=%s status=%d err=%v", wBody, wStatus, wErr)
	}
	// Subsequent read on Replica A must bypass cache locally and fetch rev 3.
	body, _, err = runOperationCacheCall(readCtxA, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || body != `{"rev":3}` || readHits.Load() != 3 {
		t.Fatalf("locally blocked scope must bypass cache: body=%s hits=%d err=%v", body, readHits.Load(), err)
	}
}

// TestOperationCache_ReadStoreOutageFailsOpen verifies cache-store outages fall open to
// authorized provider reads instead of returning 503.
func TestOperationCache_ReadStoreOutageFailsOpen(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"live":%d}`, n)
	}))
	defer srv.Close()

	brokenStore := newFakeOperationCacheStore()
	brokenStore.genReadErr = errors.New("postgres timeout")
	oc := NewOperationCache(OperationCacheConfig{
		Store:     brokenStore,
		MasterKey: []byte(strings.Repeat("x", 32)),
	})
	identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
	policy := &OperationCachePolicy{TTL: time.Minute, Scope: "tenant", ContractDigest: "sha256:failopen"}
	ctx := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), policy)

	body, status, err := runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
	if err != nil || status != 200 || body != `{"live":1}` || hits.Load() != 1 {
		t.Fatalf("expected fail-open live provider read, got body=%s status=%d hits=%d err=%v", body, status, hits.Load(), err)
	}
}

// TestOperationCache_NoPolicyZeroImpact confirms calls without a cache policy (such as kind: sdk
// and kind: mcp) never invoke the operation cache store or memory cache.
func TestOperationCache_NoPolicyZeroImpact(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"n":%d}`, n)
	}))
	defer srv.Close()

	backing := newFakeOperationCacheStore()
	backing.genReadErr = errors.New("must not be called")
	oc := NewOperationCache(OperationCacheConfig{
		Store:     backing,
		MasterKey: []byte(strings.Repeat("z", 32)),
	})
	identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
	ctx := ContextWithOperationCache(context.Background(), oc)

	for i := 1; i <= 2; i++ {
		body, status, err := runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
		if err != nil || status != 200 || body != fmt.Sprintf(`{"n":%d}`, i) {
			t.Fatalf("call %d unexpected: body=%s status=%d err=%v", i, body, status, err)
		}
	}
	if oc.MemoryEntries() != 0 {
		t.Fatal("calls without OperationCachePolicy must not populate memory cache")
	}
}

// TestOperationCache_SingleflightNonCacheableFollowerDispatchesLive verifies that when a
// coalesced leader receives an oversized (overflow) or SSE response, followers dispatch live
// instead of emitting an empty 200.
func TestOperationCache_SingleflightNonCacheableFollowerDispatchesLive(t *testing.T) {
	t.Run("overflow", func(t *testing.T) {
		var hits atomic.Int32
		largeBody := fmt.Sprintf(`{"data":"%s"}`, strings.Repeat("x", 64))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			time.Sleep(30 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(largeBody))
		}))
		defer srv.Close()

		oc := NewOperationCache(OperationCacheConfig{MaxEntryBytes: 16, MaxMemoryBytes: 1024})
		identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
		policy := &OperationCachePolicy{TTL: time.Minute, Scope: "tenant", ContractDigest: "sha256:overflow"}
		ctx := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), policy)

		var wg sync.WaitGroup
		results := make([]string, 3)
		statuses := make([]int, 3)
		errs := make([]error, 3)
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], statuses[idx], errs[idx] = runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
			}(i)
		}
		wg.Wait()
		for i := 0; i < 3; i++ {
			if errs[i] != nil || statuses[i] != 200 || results[i] != largeBody {
				t.Fatalf("caller %d got status=%d bodyLen=%d err=%v, want full live body len=%d", i, statuses[i], len(results[i]), errs[i], len(largeBody))
			}
		}
		if hits.Load() < 2 {
			t.Fatalf("expected followers to dispatch live after overflow leader, hits=%d", hits.Load())
		}
	})

	t.Run("sse", func(t *testing.T) {
		var hits atomic.Int32
		sseBody := "data: hello\n\n"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			time.Sleep(30 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(sseBody))
		}))
		defer srv.Close()

		oc := NewOperationCache(OperationCacheConfig{MaxEntryBytes: 1024, MaxMemoryBytes: 4096})
		identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
		// Declare text/event-stream so the dispatcher selects the SSE media contract.
		readMatch.endpoint.Responses = fusedobject.Responses{
			"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "text/event-stream"}}},
		}
		policy := &OperationCachePolicy{TTL: time.Minute, Scope: "tenant", ContractDigest: "sha256:sse"}
		ctx := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), policy)

		var wg sync.WaitGroup
		results := make([]string, 2)
		statuses := make([]int, 2)
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], statuses[idx], errs[idx] = runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
			}(i)
		}
		wg.Wait()
		for i := 0; i < 2; i++ {
			if errs[i] != nil || statuses[i] != 200 || results[i] != sseBody {
				t.Fatalf("caller %d got status=%d body=%q err=%v, want %q", i, statuses[i], results[i], errs[i], sseBody)
			}
		}
		if hits.Load() < 2 {
			t.Fatalf("expected SSE follower to dispatch live, hits=%d", hits.Load())
		}
	})
}

// TestOperationCache_UnderscoreHeadersStrippingAndVarying verifies _headers strips transient
// Idempotency-Key / X-Fused-Request-Body-Hash while preserving varying headers even when policy.Key is set.
func TestOperationCache_UnderscoreHeadersStrippingAndVarying(t *testing.T) {
	basePolicy := &OperationCachePolicy{
		TTL:            time.Minute,
		Scope:          "tenant",
		Key:            []string{"id"},
		ContractDigest: "sha256:headers-key",
	}
	base := OperationCacheKeyInput{
		AccountID:   uuid.New(),
		AppFamilyID: uuid.New(),
		AppID:       uuid.New(),
		ServiceID:   uuid.New(),
		EndpointID:  uuid.New(),
		Policy:      basePolicy,
		Credentials: map[string]any{"fused_connection_id": uuid.NewString()},
		Environment: "prod",
	}

	// Default params (no policy.Key) must ignore _headers transient idempotency & body-hash headers.
	noSubsetPolicy := *basePolicy
	noSubsetPolicy.Key = nil
	a := base
	a.Policy = &noSubsetPolicy
	a.Params = map[string]any{
		"id":       "1",
		"_headers": map[string]any{"Idempotency-Key": "k1", "X-Fused-Request-Body-Hash": "h1", "Accept": "application/json"},
	}
	b := a
	b.Params = map[string]any{
		"id":       "1",
		"_headers": map[string]any{"Idempotency-Key": "k2", "X-Fused-Request-Body-Hash": "h2", "Accept": "application/json"},
	}
	ka, _, _, ok := ComputeOperationCacheKey(a)
	kb, _, _, ok2 := ComputeOperationCacheKey(b)
	if !ok || !ok2 || ka != kb {
		t.Fatalf("transient _headers must not split default cache keys: %q vs %q", ka, kb)
	}

	// With policy.Key set, varying headers inside _headers (e.g. Accept, X-Tenant-Region) must still isolate keys.
	c := base
	c.Params = map[string]any{
		"id":       "1",
		"_headers": map[string]any{"Idempotency-Key": "k1", "X-Fused-Request-Body-Hash": "h1", "Accept": "application/json", "X-Tenant-Region": "us"},
	}
	d := base
	d.Params = map[string]any{
		"id":       "1",
		"_headers": map[string]any{"Idempotency-Key": "k2", "X-Fused-Request-Body-Hash": "h2", "Accept": "application/json", "X-Tenant-Region": "us"},
	}
	e := base
	e.Params = map[string]any{
		"id":       "1",
		"_headers": map[string]any{"Accept": "text/plain", "X-Tenant-Region": "us"},
	}
	f := base
	f.Params = map[string]any{
		"id":       "1",
		"_headers": map[string]any{"Accept": "application/json", "X-Tenant-Region": "eu"},
	}
	kc, _, _, _ := ComputeOperationCacheKey(c)
	kd, _, _, _ := ComputeOperationCacheKey(d)
	ke, _, _, _ := ComputeOperationCacheKey(e)
	kf, _, _, _ := ComputeOperationCacheKey(f)
	if kc != kd {
		t.Fatalf("transient _headers must not split policy.Key cache keys: %q vs %q", kc, kd)
	}
	if kc == ke || kc == kf {
		t.Fatal("varying Accept or X-* header in _headers must isolate cache keys when policy.Key is set")
	}
}

// TestOperationCache_StaleRefreshSingleflightAndCredentialRotation verifies that:
// (1) local singleflight is claimed before DB lease acquisition so a concurrent stale hit cannot release the winner's lease;
// (2) background refresh aborts commit when re-resolved credentials change keyDigest/connScopeKey.
func TestOperationCache_StaleRefreshSingleflightAndCredentialRotation(t *testing.T) {
	t.Run("local_flight_before_db_lease", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			time.Sleep(25 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"v":%d}`, n)
		}))
		defer srv.Close()

		nowFn, advance := newOperationCacheTestClock(time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC))

		backing := newFakeOperationCacheStore()
		masterKey := []byte(strings.Repeat("l", 32))
		oc := NewOperationCache(OperationCacheConfig{NowFunc: nowFn, Store: backing, MasterKey: masterKey})
		identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
		policy := &OperationCachePolicy{TTL: 5 * time.Second, Stale: 30 * time.Second, Scope: "tenant", ContractDigest: "sha256:lease-race"}
		ctx := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), policy)

		if _, _, err := runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{}); err != nil {
			t.Fatalf("seed call failed: %v", err)
		}
		advance(10 * time.Second) // inside stale window

		// Hold first acquirer inside onAcquire while second stale hit arrives.
		acquired := make(chan struct{})
		releaseAcquire := make(chan struct{})
		var once sync.Once
		backing.mu.Lock()
		backing.onAcquire = func() {
			once.Do(func() {
				close(acquired)
				<-releaseAcquire
			})
		}
		backing.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, _ = runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
		}()
		<-acquired
		// Second concurrent stale hit must exit on local inflight check without touching the DB lease.
		go func() {
			defer wg.Done()
			_, _, _ = runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
		}()
		time.Sleep(20 * time.Millisecond)
		close(releaseAcquire)
		wg.Wait()
		oc.WaitPendingRefreshes()

		backing.mu.Lock()
		acquires := backing.leaseAcquires
		releases := backing.leaseReleases
		backing.mu.Unlock()
		if acquires != 1 || releases != 1 {
			t.Fatalf("expected exactly 1 DB lease acquire and 1 release, got acquires=%d releases=%d", acquires, releases)
		}
	})

	t.Run("abort_commit_on_credential_rotation", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"v":%d}`, n)
		}))
		defer srv.Close()

		nowFn, advance := newOperationCacheTestClock(time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC))

		backing := newFakeOperationCacheStore()
		masterKey := []byte(strings.Repeat("r", 32))
		oc := NewOperationCache(OperationCacheConfig{NowFunc: nowFn, Store: backing, MasterKey: masterKey})
		identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
		var resolver *fakeOperationCacheSecretResolver
		resolver = &fakeOperationCacheSecretResolver{
			connectionID: uuid.NewString(),
			bucketID:     uuid.NewString(),
			token:        "tok_initial",
			// Rotate the token on the 3rd resolve (inside background refresh) after the foreground stale hit.
			onResolve: func(call int) {
				if call == 3 {
					resolver.mu.Lock()
					resolver.token = "tok_rotated"
					resolver.mu.Unlock()
				}
			},
		}
		prev := SetSecretResolver(resolver)
		t.Cleanup(func() { SetSecretResolver(prev) })

		policy := &OperationCachePolicy{TTL: 5 * time.Second, Stale: 30 * time.Second, Scope: "tenant", ContractDigest: "sha256:rot-guard"}
		ctx := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), policy)

		body, _, err := runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"v":1}` {
			t.Fatalf("seed call failed: body=%s err=%v", body, err)
		}

		advance(10 * time.Second)

		// Serve stale v1 while background refresh re-resolves rotated token and aborts before dispatch/commit.
		body, _, err = runOperationCacheCall(ctx, dispatcher, identity, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"v":1}` {
			t.Fatalf("expected stale v1 served, got body=%s err=%v", body, err)
		}
		oc.WaitPendingRefreshes()

		// Confirm provider was NOT called for background refresh and DB lease was released.
		if hits.Load() != 1 {
			t.Fatalf("rotated refresh must abort before dispatch, provider hits=%d", hits.Load())
		}
		backing.mu.Lock()
		releases := backing.leaseReleases
		backing.mu.Unlock()
		if releases != 1 {
			t.Fatalf("expected DB lease released on abort, got %d", releases)
		}
	})
}

// TestOperationCache_ScopeAlignmentAndRotation verifies read/write connScopeKey alignment across
// default vs explicit env, canonical auth_type/auth_name, legacy end_user_ref, BucketValues rotation,
// zero policy.ContractDigest fallback, and passthrough bypass with fused_bucket_id present.
func TestOperationCache_ScopeAlignmentAndRotation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// 1. Default env vs explicit env must resolve to the same canonical environment name.
	meta := &fusedobject.ServiceMetadata{
		Servers: fusedobject.Servers{
			{Name: "Production", URL: srv.URL, IsDefault: true},
			{Name: "Sandbox", URL: srv.URL},
		},
	}
	if got := canonicalOperationCacheEnvironment(meta, ""); got != "production" {
		t.Fatalf("expected default env 'production', got %q", got)
	}
	if got := canonicalOperationCacheEnvironment(meta, "PRODUCTION"); got != "production" {
		t.Fatalf("expected explicit env 'production', got %q", got)
	}

	// 2. Canonical auth_type/auth_name and legacy end_user_ref must align read and write connScopeKey.
	acct, fam, app, svc, ep := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	bucketID := uuid.NewString()
	auths := fusedobject.AuthConfigs{{Name: "mainOAuth", Type: "oauth2"}}
	readIn := OperationCacheKeyInput{
		AccountID: acct, AppFamilyID: fam, AppID: app, ServiceID: svc, EndpointID: ep,
		AuthConfigs: auths,
		Credentials: map[string]any{
			"fused_bucket_id": bucketID,
			"fused_auth_name": "mainOAuth",
			"end_user_ref":    "user-42",
		},
		Environment: canonicalOperationCacheEnvironment(meta, ""),
	}
	writeIn := OperationCacheKeyInput{
		AccountID: acct, AppFamilyID: fam, AppID: app, ServiceID: svc, EndpointID: uuid.New(),
		AuthConfigs: auths,
		Credentials: map[string]any{
			"fused_bucket_id":    bucketID,
			"fused_auth_type":    "oauth2",
			"fused_auth_name":    " mainOAuth ",
			"fused_end_user_ref": "user-42",
		},
		Environment: canonicalOperationCacheEnvironment(meta, "Production"),
	}
	rs, rok := ComputeOperationCacheConnScope(readIn)
	ws, wok := ComputeOperationCacheConnScope(writeIn)
	if !rok || !wok || rs != ws {
		t.Fatalf("read and write connScopeKey must align: %q (ok=%v) vs %q (ok=%v)", rs, rok, ws, wok)
	}

	// 3. BucketValues rotation must change connScopeKey and cache key.
	bv1 := readIn
	bv1.BucketValues = []store.BucketValue{{Location: "header", KeyName: "X-Org", Value: "org-1"}}
	bv2 := readIn
	bv2.BucketValues = []store.BucketValue{{Location: "header", KeyName: "X-Org", Value: "org-2"}}
	s1, _ := ComputeOperationCacheConnScope(bv1)
	s2, _ := ComputeOperationCacheConnScope(bv2)
	if s1 == s2 || s1 == rs {
		t.Fatal("BucketValues rotation must produce distinct connection scope keys")
	}

	// 4. Zero policy.ContractDigest must fall back to valid in.ContractDigest.
	fallbackIn := readIn
	fallbackIn.ContractDigest = "sha256:valid-input-digest"
	fallbackIn.Policy = &OperationCachePolicy{
		TTL:            time.Minute,
		ContractDigest: "sha256:" + strings.Repeat("0", 64),
	}
	if k, _, _, ok := ComputeOperationCacheKey(fallbackIn); !ok || k == "" {
		t.Fatal("expected zero policy.ContractDigest to fall back to valid in.ContractDigest")
	}

	// 5. Passthrough override must bypass cache even when fused_bucket_id is also set.
	if !hasPassthroughCredentialOverrides(map[string]any{"fused_bucket_id": bucketID, "api_key": "override"}) {
		t.Fatal("expected passthrough override with fused_bucket_id to trigger cache bypass")
	}
	if hasPassthroughCredentialOverrides(map[string]any{"fused_end_user_ref": "u", "end_user_ref": "u", "fused_auth_type": "oauth", "fused_auth_name": "a", "fused_resource_id": uuid.NewString()}) {
		t.Fatal("pure routing selectors must not be classified as passthrough overrides")
	}

	var hits atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"n":%d}`, n)
	}))
	defer srv2.Close()
	oc := NewOperationCache(OperationCacheConfig{})
	identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv2)
	ctx := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), &OperationCachePolicy{TTL: time.Minute, ContractDigest: "sha256:pt"})
	req := PhysicalExecutionRequest{Credentials: map[string]any{"fused_bucket_id": bucketID, "api_key": "secret-override"}}
	for i := 1; i <= 2; i++ {
		body, _, err := runOperationCacheCall(ctx, dispatcher, identity, readMatch, req)
		if err != nil || body != fmt.Sprintf(`{"n":%d}`, i) {
			t.Fatalf("passthrough call %d should bypass cache, got body=%s err=%v", i, body, err)
		}
	}
}

// TestOperationCache_SetMemByteCountAndUnblockScope verifies setMem derives byteCount from
// len(body) before budget checks and UnblockScope clears local blocks after a successful bump.
func TestOperationCache_SetMemByteCountAndUnblockScope(t *testing.T) {
	oc := NewOperationCache(OperationCacheConfig{MaxEntryBytes: 100, MaxMemoryBytes: 10})
	now := time.Now().UTC()

	// Stale/zero caller-provided byteCount must not bypass MaxMemoryBytes.
	oc.setMem(operationCacheMemEntry{keyDigest: "too-big", connScopeKey: "s", opKey: "op", generation: 1, body: make([]byte, 12), byteCount: 0, freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute)})
	if oc.MemoryEntries() != 0 {
		t.Fatal("entry exceeding MaxMemoryBytes must be rejected even when caller byteCount is 0")
	}

	// Small body with inflated caller byteCount must still be stored using len(body).
	oc.setMem(operationCacheMemEntry{keyDigest: "ok", connScopeKey: "s", opKey: "op", generation: 1, body: []byte("12345"), byteCount: 999999, freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute)})
	if oc.MemoryEntries() != 1 || oc.MemoryBytes() != 5 {
		t.Fatalf("expected entry stored with byteCount=5, got entries=%d bytes=%d", oc.MemoryEntries(), oc.MemoryBytes())
	}

	// UnblockScope must clear a prior block once AdvanceOperationCacheGeneration succeeds.
	backing := newFakeOperationCacheStore()
	backing.advanceErr = errors.New("temporary outage")
	oc2 := NewOperationCache(OperationCacheConfig{Store: backing, MasterKey: []byte(strings.Repeat("u", 32))})
	oc2.invalidateTargetsAfterWrite(context.Background(), "scope-u", []string{"svc:op"}, nil, 200)
	if !oc2.IsScopeBlocked("scope-u", "svc:op") {
		t.Fatal("expected scope to be blocked after invalidation DB failure")
	}
	backing.mu.Lock()
	backing.advanceErr = nil
	backing.mu.Unlock()
	oc2.invalidateTargetsAfterWrite(context.Background(), "scope-u", []string{"svc:op"}, nil, 200)
	if oc2.IsScopeBlocked("scope-u", "svc:op") {
		t.Fatal("expected scope to be unblocked after subsequent successful generation advance")
	}
}

// TestOperationCache_GrantedScopesPropagationAndRotation verifies resolveConnectedAuth copies
// normalized conn.Scopes into credentials["fused_granted_scopes"], strips spoofed caller values,
// clears stale entries when empty, and isolates connScopeKey across scope changes.
func TestOperationCache_GrantedScopesPropagationAndRotation(t *testing.T) {
	ctx := context.Background()
	masterKey := bytes.Repeat([]byte{7}, 32)
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encTok, err := store.EncryptWithDEK(dek, "tok-scope-test")
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}

	accountID := uuid.New()
	appFamilyID := uuid.New()
	appID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	connID := uuid.New()
	future := time.Now().UTC().Add(time.Hour)
	auths := fusedobject.AuthConfigs{{Name: "oauth", Type: "oauth2"}}
	reqs := singleAuthRequirement("oauth")

	// Spoofed caller-supplied fused_granted_scopes must be stripped before resolution.
	cleaned := withConnectedResourceRequirement(map[string]any{
		"fused_end_user_ref":   "alice",
		"fused_granted_scopes": []string{"admin"},
	}, nil)
	if _, exists := cleaned["fused_granted_scopes"]; exists {
		t.Fatalf("caller fused_granted_scopes survived resolver boundary: %#v", cleaned)
	}

	// resolveWithScopes runs resolveConnectedAuth against a minimal mock store with caller-specified
	// OAuth scopes and optional seed credentials to exercise scope normalization and isolation.
	resolveWithScopes := func(scopes []string, seed map[string]any) map[string]any {
		t.Helper()
		mock := &resolverMockStore{
			serviceMetadata: refreshServiceMetadata("oauth"),
			authConnection: &store.AuthConnection{
				ID:                   connID,
				BucketID:             bucketID,
				ServiceID:            serviceID,
				ServiceVersionID:     serviceVersionID,
				EndUserRef:           "alice",
				AuthType:             "oauth2",
				AuthName:             "oauth",
				EncryptedDEK:         wrappedDEK,
				EncryptedAccessToken: encTok,
				Scopes:               scopes,
				ExpiresAt:            &future,
			},
		}
		resolver := &secretResolver{db: mock, masterKey: masterKey}
		creds := map[string]any{
			"fused_end_user_ref": "alice",
			"fused_auth_type":    "oauth",
			"fused_auth_name":    "oauth",
		}
		for k, v := range seed {
			creds[k] = v
		}
		if err := resolver.resolveConnectedAuth(ctx, bucketID, serviceID, auths, reqs, creds); err != nil {
			t.Fatalf("resolveConnectedAuth(scopes=%v): %v", scopes, err)
		}
		return creds
	}

	srcScopes := []string{" records.write ", "records.read", "records.write", ""}
	credsV1 := resolveWithScopes(srcScopes, nil)
	gotScopes, ok := credsV1["fused_granted_scopes"].([]string)
	wantScopes := []string{"records.read", "records.write"}
	if !ok || !reflect.DeepEqual(gotScopes, wantScopes) {
		t.Fatalf("fused_granted_scopes = %#v, want %#v", credsV1["fused_granted_scopes"], wantScopes)
	}
	// Mutating the caller slice must not mutate the resolved credential metadata.
	srcScopes[1] = "mutated"
	if credsV1["fused_granted_scopes"].([]string)[0] != "records.read" {
		t.Fatalf("fused_granted_scopes aliased conn.Scopes: %#v", credsV1["fused_granted_scopes"])
	}

	// Empty conn.Scopes must omit fused_granted_scopes and clear any pre-existing value.
	credsEmpty := resolveWithScopes(nil, map[string]any{"fused_granted_scopes": []string{"stale.scope"}})
	if _, exists := credsEmpty["fused_granted_scopes"]; exists {
		t.Fatalf("expected empty conn.Scopes to delete fused_granted_scopes, got %#v", credsEmpty["fused_granted_scopes"])
	}

	// Scope order/duplicates yield the same connScopeKey; adding a scope rotates connScopeKey.
	credsReordered := resolveWithScopes([]string{"records.write", "records.read", "records.read"}, nil)
	credsRotated := resolveWithScopes([]string{"records.read", "records.write", "records.admin"}, nil)
	baseIn := OperationCacheKeyInput{
		AccountID:   accountID,
		AppFamilyID: appFamilyID,
		AppID:       appID,
		ServiceID:   serviceID,
		AuthConfigs: auths,
		Environment: "prod",
	}
	inV1 := baseIn
	inV1.Credentials = credsV1
	inReordered := baseIn
	inReordered.Credentials = credsReordered
	inRotated := baseIn
	inRotated.Credentials = credsRotated
	inEmpty := baseIn
	inEmpty.Credentials = credsEmpty

	sV1, ok1 := ComputeOperationCacheConnScope(inV1)
	sReordered, ok2 := ComputeOperationCacheConnScope(inReordered)
	sRotated, ok3 := ComputeOperationCacheConnScope(inRotated)
	sEmpty, ok4 := ComputeOperationCacheConnScope(inEmpty)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		t.Fatalf("expected all scopes to be stable: %v %v %v %v", ok1, ok2, ok3, ok4)
	}
	if sV1 != sReordered {
		t.Fatalf("reordered duplicate scopes diverged connScopeKey: %q vs %q", sV1, sReordered)
	}
	if sV1 == sRotated || sV1 == sEmpty {
		t.Fatalf("scope rotation must change connScopeKey: v1=%q rotated=%q empty=%q", sV1, sRotated, sEmpty)
	}
}

// TestOperationCache_StaleMemoryRefreshesFromDB verifies replica B refreshes its stale local LRU
// entry from a fresher durable DB row committed by replica A with 0 extra provider calls, keeps
// fresh memory hits free of DB entry reads, and falls back to stale memory on transient DB errors.
func TestOperationCache_StaleMemoryRefreshesFromDB(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"rev":%d}`, n)
	}))
	defer srv.Close()

	start := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	clockFn, advance := newOperationCacheTestClock(start)

	backing := newFakeOperationCacheStore()
	masterKey := []byte(strings.Repeat("s", 32))
	ocA := NewOperationCache(OperationCacheConfig{Store: backing, MasterKey: masterKey, OwnerID: "rep-a", NowFunc: clockFn})
	ocB := NewOperationCache(OperationCacheConfig{Store: backing, MasterKey: masterKey, OwnerID: "rep-b", NowFunc: clockFn})
	identity, readMatch, _, dispatcher := newOperationCacheTestHarness(t, srv)
	policy := &OperationCachePolicy{
		TTL:            time.Minute,
		Stale:          2 * time.Minute,
		Scope:          "tenant",
		ContractDigest: "sha256:swr-cross-replica",
	}
	ctxA := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), ocA), policy)
	ctxB := ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), ocB), policy)
	req := PhysicalExecutionRequest{Credentials: map[string]any{"fused_end_user_ref": "alice"}}

	// Warm replica A and replica B so both hold rev=1 in local LRU memory.
	bodyA1, _, err := runOperationCacheCall(ctxA, dispatcher, identity, readMatch, req)
	if err != nil || bodyA1 != `{"rev":1}` {
		t.Fatalf("replica A warm failed: body=%s err=%v", bodyA1, err)
	}
	bodyB1, _, err := runOperationCacheCall(ctxB, dispatcher, identity, readMatch, req)
	if err != nil || bodyB1 != `{"rev":1}` {
		t.Fatalf("replica B warm failed: body=%s err=%v", bodyB1, err)
	}

	// Fresh memory hit on replica B must perform 0 DB entry reads and 0 provider calls.
	backing.mu.Lock()
	readsBeforeFresh := backing.readCalls
	backing.mu.Unlock()
	bodyBFresh, _, err := runOperationCacheCall(ctxB, dispatcher, identity, readMatch, req)
	backing.mu.Lock()
	readsAfterFresh := backing.readCalls
	backing.mu.Unlock()
	if err != nil || bodyBFresh != `{"rev":1}` || readsAfterFresh != readsBeforeFresh || hits.Load() != 1 {
		t.Fatalf("fresh memory hit must skip DB reads: body=%s err=%v dbReads=%d providerHits=%d", bodyBFresh, err, readsAfterFresh-readsBeforeFresh, hits.Load())
	}

	// Advance into stale window and have replica A win the single SWR refresh (rev=2 in DB).
	advance(policy.TTL + 30*time.Second)
	bodyAStale, _, err := runOperationCacheCall(ctxA, dispatcher, identity, readMatch, req)
	if err != nil || bodyAStale != `{"rev":1}` {
		t.Fatalf("replica A stale hit failed: body=%s err=%v", bodyAStale, err)
	}
	ocA.WaitPendingRefreshes()
	if hits.Load() != 2 {
		t.Fatalf("expected exactly 1 background refresh from replica A, got hits=%d", hits.Load())
	}

	// Replica B's resident entry is stale, so it must inspect DB, adopt rev=2 as fresh, and skip provider calls.
	bodyBRefreshed, _, err := runOperationCacheCall(ctxB, dispatcher, identity, readMatch, req)
	if err != nil || bodyBRefreshed != `{"rev":2}` {
		t.Fatalf("replica B must refresh stale memory from DB rev=2: body=%s err=%v", bodyBRefreshed, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 0 extra provider calls after replica B adopted DB refresh, got hits=%d", hits.Load())
	}
	ocB.WaitPendingRefreshes()

	// Subsequent hit on replica B is now fresh in local memory -> 0 DB entry reads.
	backing.mu.Lock()
	readsBeforeFresh2 := backing.readCalls
	backing.mu.Unlock()
	bodyBMem2, _, err := runOperationCacheCall(ctxB, dispatcher, identity, readMatch, req)
	backing.mu.Lock()
	readsAfterFresh2 := backing.readCalls
	backing.mu.Unlock()
	if err != nil || bodyBMem2 != `{"rev":2}` || readsAfterFresh2 != readsBeforeFresh2 {
		t.Fatalf("replica B refreshed entry should be fresh in memory (0 DB reads): body=%s err=%v dbReads=%d", bodyBMem2, err, readsAfterFresh2-readsBeforeFresh2)
	}

	// Advance into stale window again while DB entry reads fail; replica B must serve still-valid stale rev=2
	// synchronously without calling the provider inline (SWR refresh still runs asynchronously afterwards).
	advance(policy.TTL + 30*time.Second)
	backing.mu.Lock()
	backing.readErr = errors.New("db read blip")
	readsBeforeFallback := backing.readCalls
	backing.mu.Unlock()
	hitsBeforeFallback := hits.Load()
	bodyBStaleFallback, _, err := runOperationCacheCall(ctxB, dispatcher, identity, readMatch, req)
	backing.mu.Lock()
	readsAfterFallback := backing.readCalls
	backing.mu.Unlock()
	if err != nil || bodyBStaleFallback != `{"rev":2}` {
		t.Fatalf("stale memory hit must fall back cleanly on DB read error: body=%s err=%v", bodyBStaleFallback, err)
	}
	// Confirm the stale lookup actually queried the durable store and hit the injected error path.
	if readsAfterFallback <= readsBeforeFallback {
		t.Fatalf("expected stale memory hit to query DB before falling back, readsBefore=%d readsAfter=%d", readsBeforeFallback, readsAfterFallback)
	}
	// Confirm the provider was not called synchronously to serve the stale fallback response.
	if hits.Load() != hitsBeforeFallback {
		t.Fatalf("stale memory fallback must not call provider synchronously: before=%d after=%d", hitsBeforeFallback, hits.Load())
	}
	ocB.WaitPendingRefreshes()
	ocA.WaitPendingRefreshes()

	t.Run("rejects_stale_mem_on_db_generation_mismatch", func(t *testing.T) {
		genStore := newFakeOperationCacheStore()
		ocGen := NewOperationCache(OperationCacheConfig{Store: genStore, MasterKey: masterKey, OwnerID: "rep-gen", NowFunc: clockFn})
		const keyDigest = "digest-gen-mismatch"
		ocGen.setMem(operationCacheMemEntry{
			keyDigest:    keyDigest,
			connScopeKey: "scope-gen",
			opKey:        "op.get",
			policyDigest: "pol-gen",
			generation:   2,
			status:       http.StatusOK,
			mediaType:    "application/json",
			body:         []byte(`{"rev":2}`),
			byteCount:    len(`{"rev":2}`),
			freshUntil:   start.Add(time.Minute),
			staleUntil:   start.Add(3 * time.Minute),
		})
		// Seed a durable row with an older generation so lookupEntry must reject both DB and staleMem.
		genStore.entries[keyDigest] = store.OperationCacheEntry{
			CacheKeyDigest:     keyDigest,
			ConnectionScopeKey: "scope-gen",
			PolicyDigest:       "pol-gen",
			Generation:         1,
			ResponseStatus:     http.StatusOK,
			ResponseMediaType:  "application/json",
			Response:           json.RawMessage(`{"rev":1}`),
			FreshUntil:         start.Add(2 * time.Minute),
			StaleUntil:         start.Add(4 * time.Minute),
		}
		got, found, err := ocGen.lookupEntry(context.Background(), genStore, masterKey, keyDigest, "op.get", 2, start.Add(90*time.Second))
		if err != nil {
			t.Fatalf("lookupEntry returned unexpected error: %v", err)
		}
		// Mismatched durable generation must cause a cache miss instead of falling back to staleMem.
		if found || len(got.body) != 0 {
			t.Fatalf("expected staleMem rejection on DB generation mismatch, got found=%v body=%s", found, string(got.body))
		}
		// Confirm the durable store row was actually inspected before rejecting.
		if genStore.readCalls != 1 {
			t.Fatalf("expected 1 DB entry read, got %d", genStore.readCalls)
		}
	})
}

// TestOperationCache_ScopePartitioningUserTenantGlobal verifies distinct partitioning rules for
// "user", "tenant", and "global" cache scopes across caller principals, app versions, app families,
// accounts, connected end_user_ref identities, and cross-scope clearedBy write invalidation.
func TestOperationCache_ScopePartitioningUserTenantGlobal(t *testing.T) {
	accountA := uuid.New()
	accountB := uuid.New()
	familyA := uuid.New()
	familyB := uuid.New()
	appA1 := uuid.New()
	appA2 := uuid.New()
	appB1 := uuid.New()
	serviceID := uuid.New()
	endpointID := uuid.New()
	principal1 := uuid.New()
	principal2 := uuid.New()
	bucketID := uuid.NewString()
	contractDigest := "sha256:l1-scope-contract-digest"

	// makeKeyInput builds a workspace-credential cache key input parameterized by scope and caller identifiers.
	makeKeyInput := func(acct, fam, app, principal uuid.UUID, scope string, creds map[string]any) OperationCacheKeyInput {
		c := map[string]any{"fused_bucket_id": bucketID}
		for k, v := range creds {
			c[k] = v
		}
		return OperationCacheKeyInput{
			AccountID:      acct,
			AppFamilyID:    fam,
			AppID:          app,
			ServiceID:      serviceID,
			EndpointID:     endpointID,
			ContractDigest: contractDigest,
			Policy: &OperationCachePolicy{
				TTL:            time.Minute,
				Stale:          time.Minute,
				Scope:          scope,
				ClearedBy:      []string{"updateIssue"},
				ContractDigest: contractDigest,
			},
			Identity: auth.RuntimeIdentity{
				AccountID:   acct,
				AppFamilyID: fam,
				AppID:       app,
				PrincipalID: principal,
			},
			Credentials: c,
			Environment: "prod",
			Params:      map[string]any{"id": "42"},
		}
	}

	t.Run("unknown_scope_fails_closed", func(t *testing.T) {
		bad := makeKeyInput(accountA, familyA, appA1, principal1, "universe", nil)
		// Unrecognized scope names must never fall back to global or tenant sharing.
		if _, _, _, ok := ComputeOperationCacheKey(bad); ok {
			t.Fatal("expected unknown cache scope to fail closed")
		}
	})

	t.Run("user_scope_principal_isolation_and_fail_closed", func(t *testing.T) {
		// Shared workspace credentials without end_user_ref or caller principal must fail closed.
		unattributed := makeKeyInput(accountA, familyA, appA1, uuid.Nil, "user", nil)
		if _, _, _, ok := ComputeOperationCacheKey(unattributed); ok {
			t.Fatal("expected scope=user without end_user_ref or caller principal to fail closed")
		}

		// Distinct caller principals on shared workspace credentials must derive distinct cache keys.
		u1, _, s1, ok1 := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA1, principal1, "user", nil))
		u2, _, s2, ok2 := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA1, principal2, "user", nil))
		if !ok1 || !ok2 {
			t.Fatalf("expected attributed user-scope inputs to be cacheable: %v %v", ok1, ok2)
		}
		if u1 == u2 {
			t.Fatalf("expected scope=user to isolate distinct PrincipalIDs, both got %q", u1)
		}
		// Both principals share the underlying workspace credential generation scope for clearedBy writes.
		if s1 != s2 {
			t.Fatalf("expected shared workspace credential connScopeKey to align for clearedBy: %q vs %q", s1, s2)
		}

		// Different app families for the same caller principal must also stay isolated under scope=user.
		uFamB, _, _, okB := ComputeOperationCacheKey(makeKeyInput(accountA, familyB, appB1, principal1, "user", nil))
		if !okB || uFamB == u1 {
			t.Fatalf("expected scope=user to isolate distinct app families: ok=%v %q vs %q", okB, uFamB, u1)
		}
	})

	t.Run("tenant_scope_shares_principals_and_versions_isolates_families", func(t *testing.T) {
		t1, _, _, ok1 := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA1, principal1, "tenant", nil))
		t2, _, _, ok2 := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA1, principal2, "tenant", nil))
		tV2, _, _, okV2 := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA2, principal1, "tenant", nil))
		tFamB, _, _, okFamB := ComputeOperationCacheKey(makeKeyInput(accountA, familyB, appB1, principal1, "tenant", nil))
		if !ok1 || !ok2 || !okV2 || !okFamB {
			t.Fatal("expected all tenant-scope inputs to be cacheable")
		}
		// Distinct caller principals and compatible promoted versions in the same app family share tenant cache entries.
		if t1 != t2 || t1 != tV2 {
			t.Fatalf("expected scope=tenant to share across principals and family versions: p1=%q p2=%q v2=%q", t1, t2, tV2)
		}
		// Sibling app families in the same account must remain isolated under scope=tenant.
		if t1 == tFamB {
			t.Fatalf("expected scope=tenant to isolate across app families, both got %q", t1)
		}
	})

	t.Run("global_scope_shares_workspace_across_families_never_accounts_or_users", func(t *testing.T) {
		gFamA, _, sFamA, okA := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA1, principal1, "global", nil))
		gFamB, _, sFamB, okB := ComputeOperationCacheKey(makeKeyInput(accountA, familyB, appB1, principal2, "global", nil))
		gAcctB, _, sAcctB, okAcctB := ComputeOperationCacheKey(makeKeyInput(accountB, familyA, appA1, principal1, "global", nil))
		if !okA || !okB || !okAcctB {
			t.Fatal("expected all global-scope inputs to be cacheable")
		}
		// Sibling app families in the same account sharing the identical non-user workspace bucket share global entries.
		if gFamA != gFamB || sFamA != sFamB {
			t.Fatalf("expected scope=global to share across app families in same account: keys=(%q,%q) scopes=(%q,%q)", gFamA, gFamB, sFamA, sFamB)
		}
		// Cross-account sharing is strictly prohibited even if bucket/family UUIDs were identical.
		if gFamA == gAcctB || sFamA == sAcctB {
			t.Fatal("scope=global must never share cache keys or connection scopes across accounts")
		}

		// Connected-user OAuth credentials (endUserRef != "") must NEVER share across users or app families even under scope=global.
		connAlice := uuid.NewString()
		connBob := uuid.NewString()
		res1 := uuid.NewString()
		res2 := uuid.NewString()
		gAliceFamA, _, sAliceA, okAA := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA1, principal1, "global", map[string]any{
			"fused_end_user_ref":  "alice",
			"fused_connection_id": connAlice,
			"fused_resource_id":   res1,
		}))
		gBobFamA, _, sBobA, okBA := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA1, principal1, "global", map[string]any{
			"fused_end_user_ref":  "bob",
			"fused_connection_id": connBob,
			"fused_resource_id":   res1,
		}))
		gAliceRes2, _, sAliceRes2, okAR2 := ComputeOperationCacheKey(makeKeyInput(accountA, familyA, appA1, principal1, "global", map[string]any{
			"fused_end_user_ref":  "alice",
			"fused_connection_id": connAlice,
			"fused_resource_id":   res2,
		}))
		gAliceFamB, _, _, okAB := ComputeOperationCacheKey(makeKeyInput(accountA, familyB, appB1, principal1, "global", map[string]any{
			"fused_end_user_ref":  "alice",
			"fused_connection_id": connAlice,
			"fused_resource_id":   res1,
		}))
		if !okAA || !okBA || !okAR2 || !okAB {
			t.Fatal("expected connected-user global inputs to be cacheable within their isolated user/app boundary")
		}
		// Alice and Bob must never share keys or generation scopes.
		if gAliceFamA == gBobFamA || sAliceA == sBobA {
			t.Fatal("connected-user OAuth cache leaked across distinct end_user_ref values under scope=global")
		}
		// Different connected resources for Alice must stay isolated.
		if gAliceFamA == gAliceRes2 || sAliceA == sAliceRes2 {
			t.Fatal("connected-user OAuth cache leaked across distinct resource_id values under scope=global")
		}
		// Different app families must not share Alice's connected-user OAuth response even under scope=global.
		if gAliceFamA == gAliceFamB {
			t.Fatal("connected-user OAuth cache must remain isolated per app_family_id even when scope=global")
		}
	})

	t.Run("runtime_execution_sharing_and_cross_scope_cleared_by_invalidation", func(t *testing.T) {
		var readHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// Acknowledge mutating POST calls without advancing the read counter.
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			n := readHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"seq":%d}`, n)
		}))
		defer srv.Close()

		backing := newFakeOperationCacheStore()
		masterKey := bytes.Repeat([]byte{0x33}, 32)
		oc := NewOperationCache(OperationCacheConfig{Store: backing, MasterKey: masterKey})
		baseID, readMatch, writeMatch, dispatcher := newOperationCacheTestHarness(t, srv)
		opKey := readMatch.service.ID.String() + ":" + readMatch.endpoint.Name

		idFamAPrincipal1 := baseID
		idFamAPrincipal2 := baseID
		idFamAPrincipal2.PrincipalID = uuid.New()
		idFamBPrincipal2 := idFamAPrincipal2
		idFamBPrincipal2.AppFamilyID = uuid.New()
		idFamBPrincipal2.AppID = uuid.New()

		globalPolicy := &OperationCachePolicy{TTL: time.Minute, Stale: time.Minute, Scope: "global", ClearedBy: []string{"updateIssue"}, ContractDigest: "sha256:l1-live"}
		tenantPolicy := &OperationCachePolicy{TTL: time.Minute, Stale: time.Minute, Scope: "tenant", ClearedBy: []string{"updateIssue"}, ContractDigest: "sha256:l1-live"}
		userPolicy := &OperationCachePolicy{TTL: time.Minute, Stale: time.Minute, Scope: "user", ClearedBy: []string{"updateIssue"}, ContractDigest: "sha256:l1-live"}

		globalCtx := ContextWithOperationCacheKey(ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), globalPolicy), opKey)
		tenantCtx := ContextWithOperationCacheKey(ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), tenantPolicy), opKey)
		userCtx := ContextWithOperationCacheKey(ContextWithOperationCachePolicy(ContextWithOperationCache(context.Background(), oc), userPolicy), opKey)
		writeCtx := ContextWithOperationCacheInvalidations(ContextWithOperationCache(context.Background(), oc), []string{opKey})

		// 1. Global scope: Family A seeds seq=1; Family B hits seq=1 with 0 extra provider calls!
		body, _, err := runOperationCacheCall(globalCtx, dispatcher, idFamAPrincipal1, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"seq":1}` || readHits.Load() != 1 {
			t.Fatalf("global seed failed: body=%s hits=%d err=%v", body, readHits.Load(), err)
		}
		body, _, err = runOperationCacheCall(globalCtx, dispatcher, idFamBPrincipal2, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"seq":1}` || readHits.Load() != 1 {
			t.Fatalf("global sibling family should hit cached seq=1: body=%s hits=%d err=%v", body, readHits.Load(), err)
		}

		// 2. Tenant scope: Family A Principal 1 seeds seq=2; Principal 2 hits seq=2; Family B misses and fetches seq=3.
		body, _, err = runOperationCacheCall(tenantCtx, dispatcher, idFamAPrincipal1, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"seq":2}` || readHits.Load() != 2 {
			t.Fatalf("tenant seed failed: body=%s hits=%d err=%v", body, readHits.Load(), err)
		}
		body, _, err = runOperationCacheCall(tenantCtx, dispatcher, idFamAPrincipal2, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"seq":2}` || readHits.Load() != 2 {
			t.Fatalf("tenant second principal should share seq=2: body=%s hits=%d err=%v", body, readHits.Load(), err)
		}
		body, _, err = runOperationCacheCall(tenantCtx, dispatcher, idFamBPrincipal2, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"seq":3}` || readHits.Load() != 3 {
			t.Fatalf("tenant different family must isolate and fetch seq=3: body=%s hits=%d err=%v", body, readHits.Load(), err)
		}

		// 3. User scope: Principal 1 fetches seq=4; Principal 2 misses and fetches seq=5; EntryInvocation attribution fallback works when PrincipalID is nil.
		body, _, err = runOperationCacheCall(userCtx, dispatcher, idFamAPrincipal1, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"seq":4}` || readHits.Load() != 4 {
			t.Fatalf("user principal 1 failed: body=%s hits=%d err=%v", body, readHits.Load(), err)
		}
		body, _, err = runOperationCacheCall(userCtx, dispatcher, idFamAPrincipal2, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"seq":5}` || readHits.Load() != 5 {
			t.Fatalf("user principal 2 must isolate and fetch seq=5: body=%s hits=%d err=%v", body, readHits.Load(), err)
		}
		idViaEntryAttr := idFamAPrincipal1
		idViaEntryAttr.PrincipalID = uuid.Nil
		attrCtx := WithInternalEntryInvocation(userCtx, InternalEntryInvocation{
			EntryID:           "entry_read",
			PublicPath:        "getIssue",
			CallerAttribution: idFamAPrincipal1.PrincipalID.String(),
		})
		body, _, err = runOperationCacheCall(attrCtx, dispatcher, idViaEntryAttr, readMatch, PhysicalExecutionRequest{})
		if err != nil || body != `{"seq":4}` || readHits.Load() != 5 {
			t.Fatalf("entry invocation attribution fallback should hit principal 1's seq=4: body=%s hits=%d err=%v", body, readHits.Load(), err)
		}

		// 4. ClearedBy write on Family B's shared workspace credential invalidates global, tenant, AND user cached reads!
		if _, wStatus, wErr := runOperationCacheCall(writeCtx, dispatcher, idFamBPrincipal2, writeMatch, PhysicalExecutionRequest{}); wErr != nil || wStatus != http.StatusOK {
			t.Fatalf("clearedBy write failed: status=%d err=%v", wStatus, wErr)
		}
		if body, _, err = runOperationCacheCall(globalCtx, dispatcher, idFamAPrincipal1, readMatch, PhysicalExecutionRequest{}); err != nil || body != `{"seq":6}` {
			t.Fatalf("global cache was not invalidated by clearedBy write: body=%s err=%v", body, err)
		}
		if body, _, err = runOperationCacheCall(tenantCtx, dispatcher, idFamAPrincipal1, readMatch, PhysicalExecutionRequest{}); err != nil || body != `{"seq":7}` {
			t.Fatalf("tenant cache was not invalidated by clearedBy write: body=%s err=%v", body, err)
		}
		if body, _, err = runOperationCacheCall(userCtx, dispatcher, idFamAPrincipal1, readMatch, PhysicalExecutionRequest{}); err != nil || body != `{"seq":8}` {
			t.Fatalf("user cache was not invalidated by clearedBy write: body=%s err=%v", body, err)
		}
	})
}
