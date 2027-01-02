package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// fakeOperationCacheStore provides an in-memory OperationCacheStore supporting generation CAS,
// atomic refresh leases, and fault injection for multi-replica and failure-mode tests.
type fakeOperationCacheStore struct {
	mu          sync.Mutex
	entries     map[string]store.OperationCacheEntry
	generations map[string]int64
	leases      map[string]fakeLease
	getErr      error
	genErr      error
	advanceErr  error
	putCalls    int
	getCalls    int
}

type fakeLease struct {
	owner string
	until time.Time
}

// newFakeOperationCacheStore initializes an empty in-memory OperationCacheStore.
func newFakeOperationCacheStore() *fakeOperationCacheStore {
	return &fakeOperationCacheStore{
		entries:     make(map[string]store.OperationCacheEntry),
		generations: make(map[string]int64),
		leases:      make(map[string]fakeLease),
	}
}

// GetOperationCacheGeneration returns the authoritative generation counter for (connScopeKey, opKey), defaulting to 1.
func (s *fakeOperationCacheStore) GetOperationCacheGeneration(_ context.Context, connScopeKey, opKey string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Surface injected generation read errors to test fail-open behavior.
	if s.genErr != nil {
		return 0, s.genErr
	}
	gen, ok := s.generations[scopeOpKey(connScopeKey, opKey)]
	// Uninitialized scopes start at generation 1.
	if !ok {
		return 1, nil
	}
	return gen, nil
}

// AdvanceOperationCacheGeneration atomically increments generations for all target operation keys.
func (s *fakeOperationCacheStore) AdvanceOperationCacheGeneration(_ context.Context, connScopeKey string, opKeys []string) (map[string]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Surface injected DB failures to test local invalidation scope blocking.
	if s.advanceErr != nil {
		return nil, s.advanceErr
	}
	out := make(map[string]int64, len(opKeys))
	for _, opKey := range opKeys {
		sk := scopeOpKey(connScopeKey, opKey)
		cur := s.generations[sk]
		// Initialize missing scopes at 1 before incrementing to 2.
		if cur < 1 {
			cur = 1
		}
		next := cur + 1
		s.generations[sk] = next
		out[opKey] = next
	}
	return out, nil
}

// GetOperationCacheEntry returns a defensive copy of the stored cache entry or ErrOperationCacheMiss.
func (s *fakeOperationCacheStore) GetOperationCacheEntry(_ context.Context, cacheKeyDigest string, _ []byte) (*store.OperationCacheEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getCalls++
	// Surface injected durable read errors to test graceful degradation.
	if s.getErr != nil {
		return nil, s.getErr
	}
	entry, ok := s.entries[cacheKeyDigest]
	// Return ErrOperationCacheMiss when no durable entry exists for this digest.
	if !ok {
		return nil, store.ErrOperationCacheMiss
	}
	copied := entry
	copied.Response = bytes.Clone(entry.Response)
	return &copied, nil
}

// PutOperationCacheEntryIfGenerationMatches stores entry only when the current generation equals expectedGen.
func (s *fakeOperationCacheStore) PutOperationCacheEntryIfGenerationMatches(
	_ context.Context,
	entry store.OperationCacheEntry,
	expectedGen int64,
	opKey string,
	_ []byte,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putCalls++
	sk := scopeOpKey(entry.ConnectionScopeKey, opKey)
	cur := s.generations[sk]
	// Default uninitialized generation to 1 before checking the CAS predicate.
	if cur < 1 {
		cur = 1
	}
	// Reject stale-generation repopulations after a concurrent write bumped the generation.
	if cur != expectedGen {
		return false, nil
	}
	copied := entry
	copied.Generation = expectedGen
	copied.Response = bytes.Clone(entry.Response)
	s.entries[entry.CacheKeyDigest] = copied
	return true, nil
}

// TryAcquireOperationCacheRefreshLease grants a single active lease per key until leaseUntil expires.
func (s *fakeOperationCacheStore) TryAcquireOperationCacheRefreshLease(_ context.Context, cacheKeyDigest, ownerID string, now, leaseUntil time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.leases[cacheKeyDigest]
	// Deny lease acquisition while another owner holds an unexpired lease.
	if ok && cur.owner != ownerID && now.Before(cur.until) {
		return false, nil
	}
	s.leases[cacheKeyDigest] = fakeLease{owner: ownerID, until: leaseUntil}
	return true, nil
}

// ReleaseOperationCacheRefreshLease releases the lease only if currently owned by ownerID.
func (s *fakeOperationCacheStore) ReleaseOperationCacheRefreshLease(_ context.Context, cacheKeyDigest, ownerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Guard against releasing another replica's active lease.
	if cur, ok := s.leases[cacheKeyDigest]; ok && cur.owner == ownerID {
		delete(s.leases, cacheKeyDigest)
	}
	return nil
}

// DeleteExpiredOperationCacheEntries removes entries whose stale_until is before now.
func (s *fakeOperationCacheStore) DeleteExpiredOperationCacheEntries(_ context.Context, now time.Time, limit int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var deleted int64
	for k, e := range s.entries {
		// Honor batch limit cleanly.
		if limit > 0 && int(deleted) >= limit {
			break
		}
		if e.StaleUntil.Before(now) {
			delete(s.entries, k)
			deleted++
		}
	}
	return deleted, nil
}

// baseCacheKeyInput constructs a valid authenticated OperationCacheKeyInput fixture for isolation tests.
func baseCacheKeyInput() OperationCacheKeyInput {
	return OperationCacheKeyInput{
		AccountID:      uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		ServiceID:      uuid.MustParse("22222222-2222-2222-2222-222222222222"),
		EndpointID:     uuid.MustParse("33333333-3333-3333-3333-333333333333"),
		ContractDigest: "sha256:contract-v1",
		Policy: &OperationCachePolicy{
			TTL:            60 * time.Second,
			Stale:          15 * time.Second,
			Scope:          "tenant",
			ContractDigest: "sha256:contract-v1",
		},
		CallerPrincipal: "principal-alpha",
		Credentials: map[string]any{
			"fused_bucket_id":      "44444444-4444-4444-4444-444444444444",
			"fused_connection_id":  "55555555-5555-5555-5555-555555555555",
			"fused_end_user_ref":   "user-1",
			"fused_auth_type":      "oauth2",
			"fused_auth_name":      "oauth_default",
			"fused_granted_scopes": "read:items read:profile",
			"access_token":         "secret-token-v1",
		},
		BucketValues: []store.BucketValue{
			{Location: "header", KeyName: "X-Org", Mode: "force", Value: "org-a"},
		},
		Environment: "prod",
		Params: map[string]any{
			"limit": 25,
		},
	}
}

// TestComputeOperationCachePolicyDigestValidationAndStability verifies valid scopes, invalid scope rejection,
// and deterministic hashing regardless of Key/ClearedBy slice order.
func TestComputeOperationCachePolicyDigestValidationAndStability(t *testing.T) {
	// Reject nil, non-positive TTL, and unknown scope fail-closed.
	if _, err := ComputeOperationCachePolicyDigest(nil); err == nil {
		t.Fatal("expected nil policy to fail digest computation")
	}
	if _, err := ComputeOperationCachePolicyDigest(&OperationCachePolicy{TTL: 0}); err == nil {
		t.Fatal("expected zero TTL policy to fail digest computation")
	}
	if _, err := ComputeOperationCachePolicyDigest(&OperationCachePolicy{TTL: time.Minute, Scope: "workspace_wide"}); err == nil {
		t.Fatal("expected invalid scope to fail digest computation")
	}

	p1 := &OperationCachePolicy{
		TTL:            30 * time.Second,
		Stale:          10 * time.Second,
		Scope:          "", // defaults to tenant
		Key:            []string{"b", "a"},
		ClearedBy:      []string{"svc:update", "svc:delete"},
		ContractDigest: "digest-1",
	}
	p2 := &OperationCachePolicy{
		TTL:            30 * time.Second,
		Stale:          10 * time.Second,
		Scope:          "TENANT",
		Key:            []string{"a", "b"},
		ClearedBy:      []string{"svc:delete", "svc:update"},
		ContractDigest: "digest-1",
	}
	d1, err1 := ComputeOperationCachePolicyDigest(p1)
	d2, err2 := ComputeOperationCachePolicyDigest(p2)
	// Semantically identical policies with differently ordered lists must yield the exact same digest.
	if err1 != nil || err2 != nil || d1 != d2 {
		t.Fatalf("expected matching policy digests, got (%q,%v) vs (%q,%v)", d1, err1, d2, err2)
	}

	p3 := *p2
	p3.ContractDigest = "digest-2"
	d3, err3 := ComputeOperationCachePolicyDigest(&p3)
	// Contract digest changes must produce a distinct policy digest so upgrades cannot serve stale shapes.
	if err3 != nil || d3 == d1 {
		t.Fatalf("expected different policy digest after contract digest change, got (%q,%v)", d3, err3)
	}
}

// TestComputeOperationCacheKeyIsolationAndFailClosed proves every tenant, credential, scope, header,
// and pagination boundary isolates cache keys while unsafe/ambiguous inputs fail closed.
func TestComputeOperationCacheKeyIsolationAndFailClosed(t *testing.T) {
	base := baseCacheKeyInput()
	baseKey, _, baseScope, ok := ComputeOperationCacheKey(base)
	// Valid authenticated fixture must produce deterministic cache and scope keys.
	if !ok || baseKey == "" || baseScope == "" {
		t.Fatalf("expected valid cache key, got key=%q scope=%q ok=%v", baseKey, baseScope, ok)
	}

	// Verify transient tracing/idempotency/auth headers do NOT split keys while varying headers DO.
	withTransient := baseCacheKeyInput()
	withTransient.Params = map[string]any{
		"limit": 25,
		"_headers": map[string]any{
			"X-Request-Id":              "req-999",
			"Idempotency-Key":           "idem-123",
			"X-Fused-Request-Body-Hash": "abc",
			"Authorization":             "Bearer leak-check",
		},
	}
	transientKey, _, _, ok := ComputeOperationCacheKey(withTransient)
	if !ok || transientKey != baseKey {
		t.Fatalf("transient headers must not split cache keys: got %q want %q", transientKey, baseKey)
	}

	withVarying := baseCacheKeyInput()
	withVarying.Params = map[string]any{
		"limit":   25,
		"headers": map[string]any{"Accept-Language": "de-DE"},
	}
	varyingKey, _, _, ok := ComputeOperationCacheKey(withVarying)
	if !ok || varyingKey == baseKey {
		t.Fatal("varying Accept-Language header must isolate cache keys")
	}

	// Verify environment casing normalizes cleanly while distinct environments isolate both key and scope.
	upperEnv := baseCacheKeyInput()
	upperEnv.Environment = "  PROD  "
	upperKey, _, upperScope, ok := ComputeOperationCacheKey(upperEnv)
	if !ok || upperKey != baseKey || upperScope != baseScope {
		t.Fatalf("environment casing must normalize cleanly: got (%q,%q) vs (%q,%q)", upperKey, upperScope, baseKey, baseScope)
	}
	staging := baseCacheKeyInput()
	staging.Environment = "staging"
	stagingKey, _, stagingScope, ok := ComputeOperationCacheKey(staging)
	if !ok || stagingKey == baseKey || stagingScope == baseScope {
		t.Fatal("distinct environments must isolate both cache key and connection scope")
	}

	// Verify every security boundary mutates the cache key.
	mutations := []struct {
		name   string
		mutate func(*OperationCacheKeyInput)
	}{
		{"account_id", func(in *OperationCacheKeyInput) { in.AccountID = uuid.New() }},
		{"service_id", func(in *OperationCacheKeyInput) { in.ServiceID = uuid.New() }},
		{"endpoint_id", func(in *OperationCacheKeyInput) { in.EndpointID = uuid.New() }},
		{"bucket_id", func(in *OperationCacheKeyInput) { in.Credentials["fused_bucket_id"] = uuid.NewString() }},
		{"connection_id", func(in *OperationCacheKeyInput) { in.Credentials["fused_connection_id"] = uuid.NewString() }},
		{"end_user_ref", func(in *OperationCacheKeyInput) { in.Credentials["fused_end_user_ref"] = "user-2" }},
		{"granted_scopes", func(in *OperationCacheKeyInput) { in.Credentials["fused_granted_scopes"] = "read:items" }},
		{"secret_rotation", func(in *OperationCacheKeyInput) { in.Credentials["access_token"] = "secret-token-v2" }},
		{"bucket_values", func(in *OperationCacheKeyInput) {
			in.BucketValues = []store.BucketValue{{Location: "header", KeyName: "X-Org", Mode: "force", Value: "org-b"}}
		}},
		{"pagination", func(in *OperationCacheKeyInput) {
			in.Pagination = &engine.PaginationIntent{MaxPages: 3}
		}},
		{"params", func(in *OperationCacheKeyInput) { in.Params["limit"] = 50 }},
	}
	for _, tc := range mutations {
		in := baseCacheKeyInput()
		tc.mutate(&in)
		mutKey, _, _, mutOK := ComputeOperationCacheKey(in)
		// Every security and input dimension must produce a distinct cache key.
		if !mutOK || mutKey == baseKey {
			t.Fatalf("mutation %s failed to isolate cache key (ok=%v)", tc.name, mutOK)
		}
	}

	// Verify scope="user" isolates distinct caller principals and fails closed when principal is empty.
	userA := baseCacheKeyInput()
	userA.Policy.Scope = "user"
	userA.CallerPrincipal = "alice"
	keyA, _, _, okA := ComputeOperationCacheKey(userA)
	userB := baseCacheKeyInput()
	userB.Policy.Scope = "user"
	userB.CallerPrincipal = "bob"
	keyB, _, _, okB := ComputeOperationCacheKey(userB)
	if !okA || !okB || keyA == keyB {
		t.Fatalf("scope=user must isolate distinct principals: (%q,%v) vs (%q,%v)", keyA, okA, keyB, okB)
	}
	userMissing := baseCacheKeyInput()
	userMissing.Policy.Scope = "user"
	userMissing.CallerPrincipal = ""
	delete(userMissing.Credentials, "fused_end_user_ref")
	delete(userMissing.Credentials, "fused_connection_id")
	if _, _, _, ok := ComputeOperationCacheKey(userMissing); ok {
		t.Fatal("scope=user on shared workspace credentials without CallerPrincipal must fail closed")
	}

	// Verify fail-closed cases: missing contract digest or unauthenticated call (no bucket/connection).
	noDigest := baseCacheKeyInput()
	noDigest.ContractDigest = ""
	noDigest.Policy.ContractDigest = ""
	if _, _, _, ok := ComputeOperationCacheKey(noDigest); ok {
		t.Fatal("missing contract digest must fail closed")
	}
	anon := baseCacheKeyInput()
	anon.Credentials = map[string]any{}
	if _, _, _, ok := ComputeOperationCacheKey(anon); ok {
		t.Fatal("unauthenticated call with no bucket or connection must fail closed")
	}
}

// TestOperationCacheBoundedLRUEvictionAndMaxEntryCap verifies LRU byte budgets evict oldest entries
// and oversized responses are never stored in memory.
func TestOperationCacheBoundedLRUEvictionAndMaxEntryCap(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	oc := NewOperationCache(OperationCacheConfig{
		MaxEntryBytes:  20,
		MaxMemoryBytes: 30,
		NowFunc:        func() time.Time { return now },
	})

	// Entry exceeding MaxEntryBytes must be ignored completely.
	oc.setMem(operationCacheMemEntry{
		keyDigest: "oversized", connScopeKey: "scope", opKey: "svc:op",
		generation: 1, status: 200, body: bytes.Repeat([]byte("a"), 25),
		freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute),
	})
	if oc.MemoryEntries() != 0 || oc.MemoryBytes() != 0 {
		t.Fatalf("oversized entry must not be stored: entries=%d bytes=%d", oc.MemoryEntries(), oc.MemoryBytes())
	}

	// Store two 15-byte entries (30 bytes total), promote k1, then add k3 (15 bytes) -> k2 evicted.
	oc.setMem(operationCacheMemEntry{
		keyDigest: "k1", connScopeKey: "scope", opKey: "svc:op",
		generation: 1, status: 200, body: bytes.Repeat([]byte("1"), 15),
		freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute),
	})
	oc.setMem(operationCacheMemEntry{
		keyDigest: "k2", connScopeKey: "scope", opKey: "svc:op",
		generation: 1, status: 200, body: bytes.Repeat([]byte("2"), 15),
		freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute),
	})
	if _, ok := oc.getMem("k1"); !ok {
		t.Fatal("expected k1 hit")
	}
	oc.setMem(operationCacheMemEntry{
		keyDigest: "k3", connScopeKey: "scope", opKey: "svc:op",
		generation: 1, status: 200, body: bytes.Repeat([]byte("3"), 15),
		freshUntil: now.Add(time.Minute), staleUntil: now.Add(time.Minute),
	})
	if oc.MemoryBytes() > 30 || oc.MemoryEntries() != 2 {
		t.Fatalf("expected bounded 2 entries <= 30 bytes, got entries=%d bytes=%d", oc.MemoryEntries(), oc.MemoryBytes())
	}
	if _, ok := oc.getMem("k2"); ok {
		t.Fatal("expected least-recently-used k2 to be evicted")
	}
	if _, ok := oc.getMem("k1"); !ok {
		t.Fatal("expected promoted k1 to remain resident")
	}
}

// TestOperationCacheCoalescingSingleflightMiss verifies 12 concurrent identical cache misses invoke
// LiveDispatch strictly once while all callers receive isolated response copies.
func TestOperationCacheCoalescingSingleflightMiss(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	oc := NewOperationCache(OperationCacheConfig{
		NowFunc: func() time.Time { return now },
	})
	in := baseCacheKeyInput()
	var calls atomic.Int32
	gate := make(chan struct{})

	const concurrency = 12
	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	bodies := make(chan string, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, handled, err := oc.ExecuteNativeRead(context.Background(), OperationCacheNativeReadRequest{
				AccountID:       in.AccountID,
				ServiceID:       in.ServiceID,
				EndpointID:      in.EndpointID,
				Obj:             &models.IntegrationObject{Method: "GET"},
				Policy:          in.Policy,
				OperationKey:    "acme:listItems",
				CallerPrincipal: in.CallerPrincipal,
				Environment:     in.Environment,
				Params:          in.Params,
				Credentials:     in.Credentials,
				BucketValues:    in.BucketValues,
				LiveDispatch: func(_ context.Context, _ map[string]any, _ []store.BucketValue) (OperationCacheNativeResult, error) {
					calls.Add(1)
					<-gate
					return OperationCacheNativeResult{
						Body:      json.RawMessage(`{"items":[1,2,3]}`),
						Status:    200,
						MediaType: "json",
						Cacheable: true,
					}, nil
				},
			})
			if err != nil {
				errs <- err
				return
			}
			if !handled {
				errs <- errors.New("expected read to be handled by cache")
				return
			}
			bodies <- string(res.Body)
		}()
	}

	// Wait briefly until the single leader reaches LiveDispatch, then release it.
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(gate)
	wg.Wait()
	close(errs)
	close(bodies)

	for err := range errs {
		t.Fatalf("unexpected concurrent read error: %v", err)
	}
	// Singleflight must collapse all concurrent misses into exactly one upstream call.
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected strictly 1 provider call across %d concurrent misses, got %d", concurrency, got)
	}
	count := 0
	for body := range bodies {
		count++
		if body != `{"items":[1,2,3]}` {
			t.Fatalf("unexpected coalesced body: %s", body)
		}
	}
	if count != concurrency {
		t.Fatalf("expected %d responses, got %d", concurrency, count)
	}
}

// TestOperationCacheStaleWhileRevalidateAndCredentialRotationAbort verifies stale serving launches
// one background refresh, commits on matching credentials, and aborts when credentials rotate or fail.
func TestOperationCacheStaleWhileRevalidateAndCredentialRotationAbort(t *testing.T) {
	fakeStore := newFakeOperationCacheStore()
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	var clockMu sync.Mutex
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	oc := NewOperationCache(OperationCacheConfig{
		Store:     fakeStore,
		MasterKey: masterKey,
		NowFunc:   getNow,
	})

	in := baseCacheKeyInput()
	var version atomic.Int32
	version.Store(1)

	dispatch := func(_ context.Context, _ map[string]any, _ []store.BucketValue) (OperationCacheNativeResult, error) {
		v := version.Load()
		body, _ := json.Marshal(map[string]int32{"version": v})
		return OperationCacheNativeResult{Body: body, Status: 200, MediaType: "json", Cacheable: true}, nil
	}

	// 1. Seed cache with version=1 (TTL=60s, Stale=15s).
	res, handled, err := oc.ExecuteNativeRead(context.Background(), OperationCacheNativeReadRequest{
		AccountID:       in.AccountID,
		ServiceID:       in.ServiceID,
		EndpointID:      in.EndpointID,
		Obj:             &models.IntegrationObject{Method: "GET"},
		Policy:          in.Policy,
		OperationKey:    "acme:listItems",
		CallerPrincipal: in.CallerPrincipal,
		Environment:     in.Environment,
		Params:          in.Params,
		Credentials:     in.Credentials,
		BucketValues:    in.BucketValues,
		LiveDispatch:    dispatch,
	})
	if err != nil || !handled || string(res.Body) != `{"version":1}` {
		t.Fatalf("seed read failed: res=%s handled=%v err=%v", string(res.Body), handled, err)
	}

	// 2. Advance into stale window (t+65s); serve stale immediately and refresh to version=2 in background.
	advance(65 * time.Second)
	version.Store(2)
	res, handled, err = oc.ExecuteNativeRead(context.Background(), OperationCacheNativeReadRequest{
		AccountID:       in.AccountID,
		ServiceID:       in.ServiceID,
		EndpointID:      in.EndpointID,
		Obj:             &models.IntegrationObject{Method: "GET"},
		Policy:          in.Policy,
		OperationKey:    "acme:listItems",
		CallerPrincipal: in.CallerPrincipal,
		Environment:     in.Environment,
		Params:          in.Params,
		Credentials:     in.Credentials,
		BucketValues:    in.BucketValues,
		LiveDispatch:    dispatch,
		RefreshResolve: func(_ context.Context) (map[string]any, []store.BucketValue, error) {
			return in.Credentials, in.BucketValues, nil
		},
	})
	if err != nil || !handled || string(res.Body) != `{"version":1}` {
		t.Fatalf("expected immediate stale hit with version=1, got %s (err=%v)", string(res.Body), err)
	}
	oc.WaitPendingRefreshes()

	// Next read must observe the refreshed version=2 from cache.
	res, handled, err = oc.ExecuteNativeRead(context.Background(), OperationCacheNativeReadRequest{
		AccountID:       in.AccountID,
		ServiceID:       in.ServiceID,
		EndpointID:      in.EndpointID,
		Obj:             &models.IntegrationObject{Method: "GET"},
		Policy:          in.Policy,
		OperationKey:    "acme:listItems",
		CallerPrincipal: in.CallerPrincipal,
		Environment:     in.Environment,
		Params:          in.Params,
		Credentials:     in.Credentials,
		BucketValues:    in.BucketValues,
		LiveDispatch: func(_ context.Context, _ map[string]any, _ []store.BucketValue) (OperationCacheNativeResult, error) {
			t.Fatal("refreshed cache entry should be served without live dispatch")
			return OperationCacheNativeResult{}, nil
		},
	})
	if err != nil || !handled || string(res.Body) != `{"version":2}` {
		t.Fatalf("expected refreshed version=2, got %s (err=%v)", string(res.Body), err)
	}

	// 3. Advance into next stale window; rotate credentials during RefreshResolve -> refresh must abort commit.
	advance(65 * time.Second)
	version.Store(3)
	var rotatedDispatchCalls atomic.Int32
	_, _, err = oc.ExecuteNativeRead(context.Background(), OperationCacheNativeReadRequest{
		AccountID:       in.AccountID,
		ServiceID:       in.ServiceID,
		EndpointID:      in.EndpointID,
		Obj:             &models.IntegrationObject{Method: "GET"},
		Policy:          in.Policy,
		OperationKey:    "acme:listItems",
		CallerPrincipal: in.CallerPrincipal,
		Environment:     in.Environment,
		Params:          in.Params,
		Credentials:     in.Credentials,
		BucketValues:    in.BucketValues,
		LiveDispatch: func(_ context.Context, _ map[string]any, _ []store.BucketValue) (OperationCacheNativeResult, error) {
			rotatedDispatchCalls.Add(1)
			return OperationCacheNativeResult{Body: json.RawMessage(`{"version":3}`), Status: 200, Cacheable: true}, nil
		},
		RefreshResolve: func(_ context.Context) (map[string]any, []store.BucketValue, error) {
			rotated := make(map[string]any, len(in.Credentials))
			for k, v := range in.Credentials {
				rotated[k] = v
			}
			rotated["access_token"] = "rotated-secret-token"
			return rotated, in.BucketValues, nil
		},
	})
	if err != nil {
		t.Fatalf("stale hit returned unexpected error: %v", err)
	}
	oc.WaitPendingRefreshes()
	// Rotated credentials produce a different key digest, so background refresh must abort BEFORE dispatching.
	if got := rotatedDispatchCalls.Load(); got != 0 {
		t.Fatalf("expected 0 live dispatches after credential rotation, got %d", got)
	}
}

// TestOperationCacheClearedByWriteInvalidationAndDBFailureBlock verifies 2xx/5xx/transport write invalidation,
// 4xx non-invalidation, peer event broadcast, generation CAS protection, and local blocking on DB failure.
func TestOperationCacheClearedByWriteInvalidationAndDBFailureBlock(t *testing.T) {
	fakeStore := newFakeOperationCacheStore()
	masterKey := bytes.Repeat([]byte{0x33}, 32)
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	var peerEvents []OperationCacheInvalidationEvent
	var peerMu sync.Mutex

	replicaA := NewOperationCache(OperationCacheConfig{
		Store:     fakeStore,
		MasterKey: masterKey,
		NowFunc:   func() time.Time { return now },
		PublishInvalidation: func(evt OperationCacheInvalidationEvent) {
			peerMu.Lock()
			peerEvents = append(peerEvents, evt)
			peerMu.Unlock()
		},
	})
	replicaB := NewOperationCache(OperationCacheConfig{
		Store:     fakeStore,
		MasterKey: masterKey,
		NowFunc:   func() time.Time { return now },
	})

	in := baseCacheKeyInput()
	_, _, connScopeKey, ok := ComputeOperationCacheKey(in)
	if !ok {
		t.Fatal("expected valid scope key")
	}
	opKey := "acme:listItems"

	// Seed both replicas at generation 1.
	seed := func(oc *OperationCache, body string) {
		t.Helper()
		_, handled, err := oc.ExecuteNativeRead(context.Background(), OperationCacheNativeReadRequest{
			AccountID:       in.AccountID,
			ServiceID:       in.ServiceID,
			EndpointID:      in.EndpointID,
			Obj:             &models.IntegrationObject{Method: "GET"},
			Policy:          in.Policy,
			OperationKey:    opKey,
			CallerPrincipal: in.CallerPrincipal,
			Environment:     in.Environment,
			Params:          in.Params,
			Credentials:     in.Credentials,
			BucketValues:    in.BucketValues,
			LiveDispatch: func(_ context.Context, _ map[string]any, _ []store.BucketValue) (OperationCacheNativeResult, error) {
				return OperationCacheNativeResult{Body: json.RawMessage(body), Status: 200, Cacheable: true}, nil
			},
		})
		if err != nil || !handled {
			t.Fatalf("seed read failed: handled=%v err=%v", handled, err)
		}
	}
	seed(replicaA, `{"v":1}`)
	seed(replicaB, `{"v":1}`)

	// 1. Definite 4xx rejection must NOT invalidate or advance generation.
	replicaA.InvalidateTargetsAfterWrite(context.Background(), connScopeKey, []string{opKey}, nil, 422)
	if replicaA.MemoryEntries() != 1 || replicaA.GenerationFloor(connScopeKey, opKey) != 0 {
		t.Fatalf("4xx write must not evict or bump generation: entries=%d floor=%d", replicaA.MemoryEntries(), replicaA.GenerationFloor(connScopeKey, opKey))
	}

	// 2. Confirmed 2xx write advances generation to 2, evicts replicaA, and publishes peer event.
	replicaA.InvalidateTargetsAfterWrite(context.Background(), connScopeKey, []string{opKey}, nil, 200)
	if replicaA.MemoryEntries() != 0 || replicaA.GenerationFloor(connScopeKey, opKey) != 2 {
		t.Fatalf("2xx write must evict local entry and advance floor to 2: entries=%d floor=%d", replicaA.MemoryEntries(), replicaA.GenerationFloor(connScopeKey, opKey))
	}
	peerMu.Lock()
	if len(peerEvents) != 1 || peerEvents[0].NewGeneration != 2 || peerEvents[0].OperationKey != opKey {
		t.Fatalf("unexpected peer invalidation events: %#v", peerEvents)
	}
	evt := peerEvents[0]
	peerMu.Unlock()

	// Applying the broadcast event on replicaB must evict its resident copy and raise its generation floor.
	replicaB.ApplyInvalidationEvent(evt.ConnectionScopeKey, evt.OperationKey, evt.NewGeneration)
	if replicaB.MemoryEntries() != 0 || replicaB.GenerationFloor(connScopeKey, opKey) != 2 {
		t.Fatalf("peer invalidation failed on replicaB: entries=%d floor=%d", replicaB.MemoryEntries(), replicaB.GenerationFloor(connScopeKey, opKey))
	}

	// 3. Ambiguous 5xx failure must ALSO advance generation (from 2 to 3).
	replicaA.InvalidateTargetsAfterWrite(context.Background(), connScopeKey, []string{opKey}, nil, 503)
	if gen, _ := fakeStore.GetOperationCacheGeneration(context.Background(), connScopeKey, opKey); gen != 3 {
		t.Fatalf("5xx ambiguous failure must advance generation to 3, got %d", gen)
	}

	// 4. Generation CAS rejects a stale-generation commit (gen=2 when current is 3).
	keyDigest, policyDigest, _, _ := ComputeOperationCacheKey(in)
	replicaA.commitCacheEntry(context.Background(), fakeStore, masterKey, in.AccountID, in.ServiceID, in.EndpointID, in.Policy, keyDigest, policyDigest, connScopeKey, opKey, 2, 200, "json", []byte(`{"stale":true}`))
	if replicaA.MemoryEntries() != 0 {
		t.Fatal("stale-generation commit rejected by DB CAS must not populate local memory")
	}

	// 5. DB failure during invalidation blocks scope locally without failing the write; subsequent DB success unblocks it.
	fakeStore.advanceErr = errors.New("postgres unavailable")
	replicaA.InvalidateTargetsAfterWrite(context.Background(), connScopeKey, []string{opKey}, nil, 200)
	if !replicaA.IsScopeBlocked(connScopeKey, opKey) {
		t.Fatal("DB invalidation failure must locally block affected scope")
	}
	fakeStore.advanceErr = nil
	replicaA.InvalidateTargetsAfterWrite(context.Background(), connScopeKey, []string{opKey}, nil, 200)
	if replicaA.IsScopeBlocked(connScopeKey, opKey) {
		t.Fatal("subsequent durable invalidation success must clear local block")
	}
}

// TestTokenPhysicalExecutorOperationCacheAndPIIVaultIntegration verifies end-to-end TokenPhysicalExecutor
// wiring: PolicyResolver read caching, per-session PII tokenization after cache hits, ForceRefresh bypass,
// 4xx non-invalidation, and 2xx clearedBy invalidation.
func TestTokenPhysicalExecutorOperationCacheAndPIIVaultIntegration(t *testing.T) {
	var readHits atomic.Int32
	var writeStatus atomic.Int32
	writeStatus.Store(http.StatusBadRequest)

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/items":
			hit := readHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hit":   hit,
				"email": "alice@example.com",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/items":
			st := int(writeStatus.Load())
			w.WriteHeader(st)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": st})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()

	accountID := uuid.New()
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	bucketID := uuid.New()
	masterKey := bytes.Repeat([]byte{0x77}, 32)

	secStore := &nativeExecSecretStore{
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			bucketID: {
				"api_key": encryptTestSecret(t, masterKey, bucketID, serviceID, "api_key", "super-secret-key"),
			},
		},
	}

	mcpOnlyFalse := false
	metadata := &fusedobject.ServiceMetadata{
		ID:               serviceID,
		ServiceVersionID: serviceVersionID,
		BaseURL:          provider.URL,
		AuthConfigs: fusedobject.AuthConfigs{
			{Name: "api_key", Type: "api_key", Location: "header", KeyName: "X-API-Key"},
		},
		AfterHooks: []fusedobject.AfterHookPolicy{
			{
				Kind:    fusedobject.AfterHookKindPII,
				MCPOnly: &mcpOnlyFalse,
				Fields:  map[string]bool{"$.email": true},
			},
		},
	}
	readEndpoint := &fusedobject.Endpoint{
		ID:     uuid.New(),
		Name:   "listItems",
		Method: http.MethodGet,
		Path:   "/items",
		Responses: fusedobject.Responses{
			"200": {
				Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}},
			},
		},
		SecurityRequirements: authrouting.Requirements{{
			Schemes: []authrouting.Requirement{{Scheme: "api_key"}},
		}},
	}
	writeEndpoint := &fusedobject.Endpoint{
		ID:     uuid.New(),
		Name:   "createItem",
		Method: http.MethodPost,
		Path:   "/items",
		Responses: fusedobject.Responses{
			"200": {
				Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}},
			},
		},
		SecurityRequirements: authrouting.Requirements{{
			Schemes: []authrouting.Requirement{{Scheme: "api_key"}},
		}},
	}

	exec := NewTokenPhysicalExecutor(secStore, masterKey, engine.NewDispatcher(), nil, accountID)
	vault := NewPIIVault()
	defer vault.Close()
	exec.SetPIIRuntime(vault, nil)

	fakeCacheStore := newFakeOperationCacheStore()
	opCache := NewOperationCache(OperationCacheConfig{
		Store:     fakeCacheStore,
		MasterKey: masterKey,
	})
	exec.SetOperationCache(opCache)

	var forceNextRead atomic.Bool
	exec.SetCachePolicyResolver(func(_ context.Context, req TokenNativeExecutionRequest) (*OperationCachePlan, error) {
		switch req.Operation.Operation {
		case "acme:listItems":
			return &OperationCachePlan{
				OperationKey: "acme:listItems",
				ForceRefresh: forceNextRead.Swap(false),
				Policy: &OperationCachePolicy{
					TTL:            time.Minute,
					Stale:          10 * time.Second,
					Scope:          "tenant",
					ClearedBy:      []string{"acme:createItem"},
					ContractDigest: "contract-v1",
				},
			}, nil
		case "acme:createItem":
			return &OperationCachePlan{
				Invalidates: []string{"acme:listItems"},
			}, nil
		default:
			return nil, nil
		}
	})

	identity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"acme:listItems", "acme:createItem"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	})

	callRead := func(sessionID string) map[string]any {
		t.Helper()
		res, err := exec.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
			Identity: identity,
			Operation: ResolvedFlatOperation{
				Operation:        "acme:listItems",
				Kind:             FlatCatalogKindService,
				ServiceSlug:      "acme",
				ServiceID:        serviceID,
				ServiceVersionID: serviceVersionID,
				ServiceMetadata:  metadata,
				Endpoint:         readEndpoint,
			},
			Input:     map[string]any{},
			Transport: "http",
			SessionID: sessionID,
		})
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(res.Output, &parsed); err != nil {
			t.Fatalf("unmarshal read output: %v", err)
		}
		return parsed
	}

	// 1. Session A misses cache, invokes HTTP server once, and receives a tokenized PII email.
	outA := callRead("sess-A")
	emailA, _ := outA["email"].(string)
	if readHits.Load() != 1 || outA["hit"] != float64(1) {
		t.Fatalf("expected initial live hit=1, got hits=%d body=%v", readHits.Load(), outA)
	}
	if emailA == "alice@example.com" || !strings.HasPrefix(emailA, piiTokenPrefix) {
		t.Fatalf("expected tokenized PII email for sess-A, got %q", emailA)
	}

	// 2. Session B hits cache (0 new HTTP requests) AND receives its own distinct session-scoped PII token!
	outB := callRead("sess-B")
	emailB, _ := outB["email"].(string)
	if readHits.Load() != 1 || outB["hit"] != float64(1) {
		t.Fatalf("expected cached hit=1 with zero new HTTP requests, got hits=%d body=%v", readHits.Load(), outB)
	}
	if emailB == "alice@example.com" || !strings.HasPrefix(emailB, piiTokenPrefix) || emailB == emailA {
		t.Fatalf("expected distinct session-scoped PII token on cache hit for sess-B, got emailA=%q emailB=%q", emailA, emailB)
	}

	// 3. ForceRefresh bypasses cache and advances hit counter to 2.
	forceNextRead.Store(true)
	outForced := callRead("sess-A")
	if readHits.Load() != 2 || outForced["hit"] != float64(2) {
		t.Fatalf("expected force refresh hit=2, got hits=%d body=%v", readHits.Load(), outForced)
	}

	// 4. Write returning 400 Bad Request must NOT invalidate cached hit=2.
	writeReq := TokenNativeExecutionRequest{
		Identity: identity,
		Operation: ResolvedFlatOperation{
			Operation:        "acme:createItem",
			Kind:             FlatCatalogKindService,
			ServiceSlug:      "acme",
			ServiceID:        serviceID,
			ServiceVersionID: serviceVersionID,
			ServiceMetadata:  metadata,
			Endpoint:         writeEndpoint,
		},
		Input:     map[string]any{},
		Transport: "http",
		SessionID: "sess-A",
	}
	if _, err := exec.ExecuteTokenNativeOperation(context.Background(), writeReq); err == nil {
		t.Fatal("expected 400 write to return PhysicalResponseStatusError")
	}
	outAfter400 := callRead("sess-A")
	if readHits.Load() != 2 || outAfter400["hit"] != float64(2) {
		t.Fatalf("400 write must not invalidate cached read, got hits=%d body=%v", readHits.Load(), outAfter400)
	}

	// 5. Write returning 200 OK MUST invalidate cached read so next read hits server (hit=3).
	writeStatus.Store(http.StatusOK)
	if _, err := exec.ExecuteTokenNativeOperation(context.Background(), writeReq); err != nil {
		t.Fatalf("200 write failed unexpectedly: %v", err)
	}
	outAfter200 := callRead("sess-A")
	if readHits.Load() != 3 || outAfter200["hit"] != float64(3) {
		t.Fatalf("200 write must invalidate cached read, got hits=%d body=%v", readHits.Load(), outAfter200)
	}
}
