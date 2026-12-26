package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
)

const (
	// phase6InvalidationSubject carries cross-replica operation cache invalidation events over embedded NATS.
	phase6InvalidationSubject = "engine.operation_cache.invalidated.phase6"
	// phase6CacheTTL matches the 60s TTL declared inside the Phase 6 Unified App source.
	phase6CacheTTL = 60 * time.Second
	// phase6CacheStale matches the 120s stale-while-revalidate grace window declared in the app source.
	phase6CacheStale = 120 * time.Second
)

// phase6Clock provides a deterministic mutex-protected controllable clock shared by both replicas.
type phase6Clock struct {
	mu  sync.RWMutex
	now time.Time
}

// newPhase6Clock creates a fake clock anchored to the given UTC timestamp.
func newPhase6Clock(start time.Time) *phase6Clock {
	return &phase6Clock{now: start.UTC()}
}

// Now returns the current simulated UTC timestamp safely under concurrent reads.
func (c *phase6Clock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Advance moves the simulated clock forward by d.
func (c *phase6Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// phase6FaultyOpCacheStore wraps a real Postgres OperationCacheStore so tests can inject
// read/write/generation/invalidation outages and verify fallback and local blocking behavior.
type phase6FaultyOpCacheStore struct {
	delegate    store.OperationCacheStore
	failRead    atomic.Bool
	failWrite   atomic.Bool
	failGetGen  atomic.Bool
	failAdvance atomic.Bool
}

// GetOperationCacheEntry optionally injects a cache-read outage to verify fail-open fallback.
func (f *phase6FaultyOpCacheStore) GetOperationCacheEntry(ctx context.Context, keyDigest string, masterKey []byte) (*store.OperationCacheEntry, error) {
	// Return a synthetic store error when simulating a cache backend outage.
	if f.failRead.Load() {
		return nil, errors.New("simulated operation cache read outage")
	}
	return f.delegate.GetOperationCacheEntry(ctx, keyDigest, masterKey)
}

// PutOperationCacheEntryIfGenerationMatches optionally injects a cache-write outage.
func (f *phase6FaultyOpCacheStore) PutOperationCacheEntryIfGenerationMatches(ctx context.Context, entry store.OperationCacheEntry, startingGeneration int64, operationKey string, masterKey []byte) (bool, error) {
	// Return a synthetic store error when simulating cache write unavailability.
	if f.failWrite.Load() {
		return false, errors.New("simulated operation cache write outage")
	}
	return f.delegate.PutOperationCacheEntryIfGenerationMatches(ctx, entry, startingGeneration, operationKey, masterKey)
}

// TryAcquireOperationCacheRefreshLease delegates atomic lease acquisition directly to Postgres.
func (f *phase6FaultyOpCacheStore) TryAcquireOperationCacheRefreshLease(ctx context.Context, keyDigest, owner string, now, leaseUntil time.Time) (bool, error) {
	return f.delegate.TryAcquireOperationCacheRefreshLease(ctx, keyDigest, owner, now, leaseUntil)
}

// ReleaseOperationCacheRefreshLease delegates lease release directly to Postgres.
func (f *phase6FaultyOpCacheStore) ReleaseOperationCacheRefreshLease(ctx context.Context, keyDigest, owner string) error {
	return f.delegate.ReleaseOperationCacheRefreshLease(ctx, keyDigest, owner)
}

// GetOperationCacheGeneration optionally injects a generation-lookup outage.
func (f *phase6FaultyOpCacheStore) GetOperationCacheGeneration(ctx context.Context, connectionScopeKey, operationKey string) (int64, error) {
	// Return a synthetic error so reads verify fail-open fallback on generation read failures.
	if f.failGetGen.Load() {
		return 0, errors.New("simulated operation cache generation read outage")
	}
	return f.delegate.GetOperationCacheGeneration(ctx, connectionScopeKey, operationKey)
}

// AdvanceOperationCacheGeneration optionally injects an invalidation bump outage after a confirmed write.
func (f *phase6FaultyOpCacheStore) AdvanceOperationCacheGeneration(ctx context.Context, connectionScopeKey string, operationKeys []string) (map[string]int64, error) {
	// Simulate invalidation storage failure without retrying the already-confirmed provider write.
	if f.failAdvance.Load() {
		return nil, errors.New("simulated operation cache invalidation outage")
	}
	return f.delegate.AdvanceOperationCacheGeneration(ctx, connectionScopeKey, operationKeys)
}

// DeleteExpiredOperationCacheEntries delegates bounded expired-entry cleanup directly to Postgres.
func (f *phase6FaultyOpCacheStore) DeleteExpiredOperationCacheEntries(ctx context.Context, before time.Time, limit int) (int64, error) {
	return f.delegate.DeleteExpiredOperationCacheEntries(ctx, before, limit)
}

// phase6EngineReplica wraps one independent HTTP Engine replica with its own memory-bounded
// OperationCache coordinator, real NATS invalidation subscription, and shared fake clock.
type phase6EngineReplica struct {
	name         string
	cached       store.Store
	validator    *auth.CachedTokenValidator
	cache        *sandbox.LocalObjectCache
	natsClient   *messaging.NATSClient
	tokenRevoker *apptokeninvalidation.Service
	worker       *apptokeninvalidation.Worker
	opCache      *sandbox.OperationCache
	server       *EngineGRPCServer
	httpServer   *httptest.Server
	client       *http.Client
}

// newPhase6OpCache constructs an isolated OperationCache bound to a replica's own NATS
// connection so generation invalidation events cross real sockets between replicas.
func newPhase6OpCache(
	t *testing.T,
	ownerID string,
	cacheStore store.OperationCacheStore,
	masterKey []byte,
	clock *phase6Clock,
	natsConn *nats.Conn,
	maxEntryBytes int,
	maxMemoryBytes int,
) *sandbox.OperationCache {
	t.Helper()
	var publish func(sandbox.OperationCacheInvalidationEvent)
	// Publish invalidation events over the replica's real NATS connection when provided.
	if natsConn != nil {
		publish = func(ev sandbox.OperationCacheInvalidationEvent) {
			raw, err := json.Marshal(ev)
			// Skip publishing only on unreachable serialization error so writes are never blocked.
			if err != nil {
				return
			}
			_ = natsConn.Publish(phase6InvalidationSubject, raw)
			_ = natsConn.Flush()
		}
	}
	oc := sandbox.NewOperationCache(sandbox.OperationCacheConfig{
		MaxEntryBytes:       maxEntryBytes,
		MaxMemoryBytes:      maxMemoryBytes,
		RefreshLeaseTTL:     15 * time.Second,
		NowFunc:             clock.Now,
		MasterKey:           masterKey,
		Store:               cacheStore,
		PublishInvalidation: publish,
		OwnerID:             ownerID,
	})
	// Subscribe this replica's independent memory cache to cross-replica invalidation broadcasts.
	if natsConn != nil {
		sub, err := natsConn.Subscribe(phase6InvalidationSubject, func(msg *nats.Msg) {
			var ev sandbox.OperationCacheInvalidationEvent
			// Ignore malformed frames defensively without panicking inside the NATS callback.
			if err := json.Unmarshal(msg.Data, &ev); err != nil {
				return
			}
			oc.ApplyInvalidationEvent(ev.ConnectionScopeKey, ev.OperationKey, ev.NewGeneration)
		})
		// Abort setup immediately if cross-replica cache invalidation subscription fails.
		if err != nil {
			t.Fatalf("subscribe %s for %s: %v", phase6InvalidationSubject, ownerID, err)
		}
		// Flush subscription registration so peer publishes immediately reach this replica.
		if err := natsConn.Flush(); err != nil {
			t.Fatalf("flush NATS subscription for %s: %v", ownerID, err)
		}
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	return oc
}

// newPhase6ReplicaRouter mounts runtime execution, unified app, and control-plane routes behind
// middleware that attaches opCache (and optional store override) to every request context.
func newPhase6ReplicaRouter(
	core e2eReplicaCore,
	configRepo store.ConfigRepository,
	masterKey []byte,
	ownerAPIKey string,
	ownerActor accesscontrol.Actor,
	ownerRev int,
	opCache *sandbox.OperationCache,
	opCacheStoreOverride store.OperationCacheStore,
) chi.Router {
	root := chi.NewRouter()
	root.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			// Inject this replica's independent OperationCache onto every runtime and async worker context.
			if opCache != nil {
				ctx = sandbox.ContextWithOperationCache(ctx, opCache)
			}
			// Allow outage subtests to swap only the backing OperationCacheStore per HTTP server.
			if opCacheStoreOverride != nil {
				ctx = sandbox.ContextWithOperationCacheStore(ctx, opCacheStoreOverride)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	MountAppExecutionRoute(root, core.server)
	MountUnifiedAppRoutes(root, core.server)
	root.Group(func(mgmt chi.Router) {
		mgmt.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Enforce management API key authentication on control-plane routes.
				if r.Header.Get("X-API-Key") != ownerAPIKey && r.Header.Get("Authorization") != "Bearer "+ownerAPIKey {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				ctxWithAuth := ContextWithAuthorizedPlanRevision(accesscontrol.ContextWithActor(r.Context(), ownerActor), ownerRev)
				next.ServeHTTP(w, r.WithContext(ctxWithAuth))
			})
		})
		mgmt.Post("/workspace/app-tokens", GenerateAppTokenHandler(core.cached))
		mgmt.Delete("/workspace/app-tokens", RevokeAppTokenHandler(core.tokenRevoker))
		MountConfigRoutes(mgmt, configRepo, core.cached, nil, nil, nil, masterKey, "")
	})
	return root
}

// newPhase6Replica boots one independent HTTP Engine replica wired with its own OperationCache
// coordinator, NATS invalidation subscription, and shared Postgres + fake clock.
func newPhase6Replica(
	t *testing.T,
	name string,
	pool *pgxpool.Pool,
	configRepo store.ConfigRepository,
	natsURL string,
	masterKey []byte,
	ownerAPIKey string,
	ownerActor accesscontrol.Actor,
	ownerRev int,
	clock *phase6Clock,
	cacheStore store.OperationCacheStore,
) *phase6EngineReplica {
	t.Helper()
	core := newE2EReplicaCore(t, name, pool, configRepo, natsURL, masterKey)
	// Size QuickJS admission generously so concurrent contention and step-recovery tests never starve.
	if err := core.server.ConfigureUnifiedAppAdmission(config.UnifiedAppAdmissionConfig{
		MaxWorkerConcurrency: 16,
		MaxConcurrency:       16,
		QueueCapacity:        128,
		QueueTimeoutSeconds:  30,
	}); err != nil {
		t.Fatalf("replica %s ConfigureUnifiedAppAdmission: %v", name, err)
	}
	opCache := newPhase6OpCache(t, "replica-"+name, cacheStore, masterKey, clock, core.natsClient.Conn, 0, 0)
	root := newPhase6ReplicaRouter(core, configRepo, masterKey, ownerAPIKey, ownerActor, ownerRev, opCache, nil)
	httpSrv := httptest.NewServer(root)
	t.Cleanup(httpSrv.Close)

	return &phase6EngineReplica{
		name:         name,
		cached:       core.cached,
		validator:    core.validator,
		cache:        core.cache,
		natsClient:   core.natsClient,
		tokenRevoker: core.tokenRevoker,
		worker:       core.worker,
		opCache:      opCache,
		server:       core.server,
		httpServer:   httpSrv,
		client:       httpSrv.Client(),
	}
}

// phase6Provider mocks both CRM (OAuth2, dev/prod environments, reads/writes, gating, quota)
// and Catalog (bucket API key auth) endpoints for Phase 6 multi-replica E2E verification.
type phase6Provider struct {
	server *httptest.Server

	mu              sync.Mutex
	readAttempts    int
	writeAttempts   int
	catalogAttempts int
	quotaUsed       int
	quotaLimit      int
	rev             int
	nextSeq         int
	oversized       bool

	// Optional read gate pauses a provider GET after capturing rev so tests can race writes
	// or coalesce concurrent cold misses and stale-while-revalidate refreshes deterministically.
	readGateStarted chan struct{}
	readGateRelease chan struct{}
	readGateOnce    sync.Once
}

// newPhase6Provider starts a fake HTTP provider tracking attempts, quota, revisions, and gates.
func newPhase6Provider(t *testing.T) *phase6Provider {
	t.Helper()
	p := &phase6Provider{rev: 1, quotaLimit: 1000}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Route catalog bucket-authenticated reads separately from dev/prod OAuth CRM routes.
		if r.Method == http.MethodGet && r.URL.Path == "/catalog/items" {
			// Verify the bucket API key header is injected before counting catalog reads.
			if r.Header.Get("X-Catalog-Key") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"missing_catalog_key"}`))
				return
			}
			itemID := r.URL.Query().Get("itemId")
			p.mu.Lock()
			p.catalogAttempts++
			p.quotaUsed++
			p.nextSeq++
			seq := p.nextSeq
			rev := p.rev
			p.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"itemId": itemID,
				"rev":    rev,
				"seq":    seq,
				"title":  "Catalog Item " + itemID,
			})
			return
		}

		// Determine server environment from the path prefix (/dev vs /prod).
		var envName string
		switch r.URL.Path {
		case "/dev/records":
			envName = "dev"
		case "/prod/records":
			envName = "prod"
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}

		// Reject unauthenticated CRM calls so revocation tests never succeed accidentally.
		authHeader := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHeader, "Bearer ") || strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer ")) == "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"missing_bearer"}`))
			return
		}
		token := strings.TrimPrefix(authHeader, "Bearer ")

		// Handle mutating clearedBy writes by advancing revision state atomically.
		if r.Method == http.MethodPost {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			p.mu.Lock()
			p.writeAttempts++
			p.quotaUsed++
			p.rev++
			newRev := p.rev
			p.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"updated": true,
				"env":     envName,
				"rev":     newRev,
				"note":    fmt.Sprint(body["note"]),
			})
			return
		}

		// Handle GET /records with strict quota enforcement and optional read barrier.
		if r.Method == http.MethodGet {
			recordID := r.URL.Query().Get("recordId")
			p.mu.Lock()
			// Enforce provider-side quota ceiling so unexpected cache bypasses fail loudly.
			if p.quotaUsed >= p.quotaLimit {
				p.mu.Unlock()
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"quota_exceeded"}`))
				return
			}
			p.readAttempts++
			p.quotaUsed++
			p.nextSeq++
			seq := p.nextSeq
			capturedRev := p.rev
			oversized := p.oversized
			started := p.readGateStarted
			release := p.readGateRelease
			p.mu.Unlock()

			// Pause after capturing rev so a concurrent write can advance provider state while this read is in flight.
			if started != nil && release != nil {
				p.readGateOnce.Do(func() { close(started) })
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			// Emit an oversized JSON payload when verifying MaxEntryBytes rejection without caching.
			if oversized {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"env":      envName,
					"recordId": recordID,
					"rev":      capturedRev,
					"seq":      seq,
					"padding":  strings.Repeat("P", 400),
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"env":      envName,
				"recordId": recordID,
				"token":    token,
				"rev":      capturedRev,
				"seq":      seq,
			})
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	t.Cleanup(p.server.Close)
	return p
}

// snapshot returns a consistent copy of read/write/catalog attempt counters, quota usage, and rev.
func (p *phase6Provider) snapshot() (reads, writes, catalog, quotaUsed, rev int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.readAttempts, p.writeAttempts, p.catalogAttempts, p.quotaUsed, p.rev
}

// bumpRev increments provider revision directly to simulate out-of-band upstream data changes.
func (p *phase6Provider) bumpRev() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rev++
	return p.rev
}

// setQuotaLimit sets the maximum total provider calls permitted before returning HTTP 429.
func (p *phase6Provider) setQuotaLimit(limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.quotaLimit = limit
}

// setOversized toggles oversized GET response generation for MaxEntryBytes testing.
func (p *phase6Provider) setOversized(oversized bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.oversized = oversized
}

// armReadGate installs a one-shot barrier that pauses the next GET read after capturing rev.
func (p *phase6Provider) armReadGate() (started <-chan struct{}, release chan<- struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := make(chan struct{})
	rel := make(chan struct{})
	p.readGateStarted = st
	p.readGateRelease = rel
	p.readGateOnce = sync.Once{}
	return st, rel
}

// clearReadGate disarms any active read barrier after gated subtests finish.
func (p *phase6Provider) clearReadGate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readGateStarted = nil
	p.readGateRelease = nil
	p.readGateOnce = sync.Once{}
}

// phase6JSONResponses declares an application/json 200 response contract so the Engine's
// media-selection guard classifies fake provider responses as reviewed JSON.
func phase6JSONResponses() fusedobject.Responses {
	return fusedobject.Responses{
		"200": {
			Representations: []fusedobject.ResponseRepresentation{
				{MediaType: "application/json"},
			},
		},
	}
}

// seedPhase6CRMService seeds the OAuth2-protected CRM service with dev/prod servers and read/write endpoints.
func seedPhase6CRMService(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	baseStore store.Store,
	baseURL string,
	actorSubjectID uuid.UUID,
) (serviceID, versionID, getRecordEpID, updateRecordEpID uuid.UUID) {
	t.Helper()
	serviceID, versionID = uuid.New(), uuid.New()
	getRecordEpID, updateRecordEpID = uuid.New(), uuid.New()

	_, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_services (service_id, service_slug, service_name)
		VALUES ($1, 'crm', 'CRM')
	`, serviceID)
	// Abort setup if the CRM workspace service row cannot be inserted.
	if err != nil {
		t.Fatalf("insert workspace service crm: %v", err)
	}
	reqRaw := json.RawMessage(`{"type":"object","properties":{"recordId":{"type":"string"},"note":{"type":"string"}}}`)
	reqHash, err := canonicaljson.HexSchemaSHA256(reqRaw)
	// Abort setup if the write request schema hash cannot be derived.
	if err != nil {
		t.Fatalf("hash crm write request schema: %v", err)
	}
	snapshotStore := baseStore.(store.ServiceContractSnapshotStore)
	_, err = snapshotStore.UpsertServiceContractSnapshot(ctx, store.ServiceContractSnapshot{
		ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
		ServiceID:                 serviceID,
		ServiceVersionID:          versionID,
		Version:                   "1.0.0",
		Revision:                  1,
		SourceHash:                "sha256:" + strings.Repeat("c", 64),
		ServiceMetadata: fusedobject.ServiceMetadata{
			ID:               serviceID,
			ServiceVersionID: versionID,
			Name:             "CRM",
			BaseURL:          baseURL + "/dev",
			Servers: fusedobject.Servers{
				{URL: baseURL + "/dev", Name: "dev", Environment: "dev", IsDefault: true},
				{URL: baseURL + "/prod", Name: "prod", Environment: "prod"},
			},
			AuthConfigs: fusedobject.AuthConfigs{
				{Name: "oauth", Type: "oauth2", Scheme: "bearer"},
			},
			// Declare resource routing on the CRM contract so selector.resource_id passes preflight validation.
			ConnectConfig: &fusedobject.ServiceConnectConfig{
				AuthType: "oauth",
				AuthName: "oauth",
				ResourceDiscovery: &fusedobject.ResourceDiscoveryConfig{
					Version:      1,
					Stage:        "post_token",
					OperationID:  "listResources",
					IDPath:       "id",
					ResourceType: "crm_tenant",
				},
			},
		},
		Endpoints: []fusedobject.Endpoint{
			{
				ID:                   getRecordEpID,
				Name:                 "getRecord",
				Method:               http.MethodGet,
				Path:                 "/records",
				NormalizedPath:       "/records",
				StableKey:            "rest:GET:/records",
				Parameters:           fusedobject.Parameters{{Name: "recordId", In: "query", Required: true, Type: "string"}},
				Responses:            phase6JSONResponses(),
				SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "oauth"}}}},
			},
			{
				ID:             updateRecordEpID,
				Name:           "updateRecord",
				Method:         http.MethodPost,
				Path:           "/records",
				NormalizedPath: "/records",
				StableKey:      "rest:POST:/records",
				RequestContent: &fusedobject.RequestContent{
					Required: true,
					Representations: []fusedobject.RequestRepresentation{{
						MediaType:     "application/json",
						Serialization: fusedobject.RequestSerializationJSON,
						Schema: &fusedobject.SchemaContract{
							Dialect:     "draft2020-12",
							Raw:         reqRaw,
							ContentHash: reqHash,
						},
					}},
				},
				Responses:            phase6JSONResponses(),
				SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "oauth"}}}},
			},
		},
	})
	// Abort setup if the CRM contract snapshot cannot be persisted.
	if err != nil {
		t.Fatalf("upsert crm contract snapshot: %v", err)
	}
	if err := baseStore.EnableWorkspaceServiceVersion(ctx, serviceID, "1.0.0", versionID, actorSubjectID); err != nil {
		t.Fatalf("EnableWorkspaceServiceVersion crm: %v", err)
	}
	return serviceID, versionID, getRecordEpID, updateRecordEpID
}

// seedPhase6CatalogService seeds a bucket-API-key-authenticated Catalog service used by the
// recoverable v2 app function (stepRecovery: true) to verify cached reads record saved steps.
func seedPhase6CatalogService(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	baseStore store.Store,
	masterKey []byte,
	bucketID uuid.UUID,
	baseURL string,
	actorSubjectID uuid.UUID,
) (serviceID, versionID, getItemEpID uuid.UUID) {
	t.Helper()
	serviceID, versionID, getItemEpID = uuid.New(), uuid.New(), uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_services (service_id, service_slug, service_name)
		VALUES ($1, 'catalog', 'Catalog')
	`, serviceID)
	// Abort setup if the Catalog workspace service row cannot be inserted.
	if err != nil {
		t.Fatalf("insert workspace service catalog: %v", err)
	}
	snapshotStore := baseStore.(store.ServiceContractSnapshotStore)
	_, err = snapshotStore.UpsertServiceContractSnapshot(ctx, store.ServiceContractSnapshot{
		ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
		ServiceID:                 serviceID,
		ServiceVersionID:          versionID,
		Version:                   "1.0.0",
		Revision:                  1,
		SourceHash:                "sha256:" + strings.Repeat("d", 64),
		ServiceMetadata: fusedobject.ServiceMetadata{
			ID:               serviceID,
			ServiceVersionID: versionID,
			Name:             "Catalog",
			BaseURL:          baseURL + "/catalog",
			AuthConfigs: fusedobject.AuthConfigs{
				{Name: "apiKey", Type: "apiKey", Location: "header", KeyName: "X-Catalog-Key"},
			},
		},
		Endpoints: []fusedobject.Endpoint{
			{
				ID:                   getItemEpID,
				Name:                 "getItem",
				Method:               http.MethodGet,
				Path:                 "/items",
				NormalizedPath:       "/items",
				StableKey:            "rest:GET:/items",
				Parameters:           fusedobject.Parameters{{Name: "itemId", In: "query", Required: true, Type: "string"}},
				Responses:            phase6JSONResponses(),
				SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "apiKey"}}}},
			},
		},
	})
	// Abort setup if the Catalog contract snapshot cannot be persisted.
	if err != nil {
		t.Fatalf("upsert catalog contract snapshot: %v", err)
	}
	if err := baseStore.EnableWorkspaceServiceVersion(ctx, serviceID, "1.0.0", versionID, actorSubjectID); err != nil {
		t.Fatalf("EnableWorkspaceServiceVersion catalog: %v", err)
	}
	// Seed the bucket API key secret so catalog calls resolve fused_bucket_id and become cache-eligible.
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK catalog apiKey: %v", err)
	}
	encVal, err := store.EncryptWithDEK(dek, "phase6-catalog-secret-key")
	if err != nil {
		t.Fatalf("EncryptWithDEK catalog apiKey: %v", err)
	}
	if err := baseStore.UpsertSecrets(ctx, []store.WorkspaceSecret{{
		WorkspaceSecretMeta: store.WorkspaceSecretMeta{
			BucketID:       bucketID,
			ServiceID:      serviceID,
			KeyName:        "apiKey",
			CredentialType: "api_key",
		},
		EncryptedDEK:   wrappedDEK,
		EncryptedValue: encVal,
	}}); err != nil {
		t.Fatalf("UpsertSecrets catalog apiKey: %v", err)
	}
	return serviceID, versionID, getItemEpID
}

// seedPhase6OAuthConnection encrypts token and persists an OAuth AuthConnection along with
// optional provider resources so isolation, rotation, and revocation tests use real DB rows.
func seedPhase6OAuthConnection(
	t *testing.T,
	ctx context.Context,
	baseStore store.Store,
	masterKey []byte,
	bucketID, serviceID, versionID uuid.UUID,
	endUserRef, accessToken string,
	scopes []string,
	resourceProviderIDs ...string,
) (*store.AuthConnection, []store.ConnectionResource) {
	t.Helper()
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK oauth (%s): %v", endUserRef, err)
	}
	encAccess, err := store.EncryptWithDEK(dek, accessToken)
	if err != nil {
		t.Fatalf("EncryptWithDEK oauth (%s): %v", endUserRef, err)
	}
	expiresAt := time.Now().UTC().Add(2 * time.Hour)
	resources := make([]store.ConnectionResource, 0, len(resourceProviderIDs))
	for i, pid := range resourceProviderIDs {
		resources = append(resources, store.ConnectionResource{
			BucketID:           bucketID,
			ServiceID:          serviceID,
			ProviderResourceID: pid,
			ResourceType:       "crm_tenant",
			DisplayName:        pid,
			IsDefault:          i == 0,
			IsActive:           true,
		})
	}
	conn, savedRes, err := baseStore.UpsertAuthConnectionAndReconcileResources(ctx, store.AuthConnection{
		BucketID:             bucketID,
		ServiceID:            serviceID,
		ServiceVersionID:     versionID,
		EndUserRef:           endUserRef,
		AuthType:             "oauth",
		AuthName:             "oauth",
		EncryptedDEK:         wrappedDEK,
		EncryptedAccessToken: encAccess,
		TokenType:            "Bearer",
		Scopes:               scopes,
		ScopeSource:          "token",
		ExpiresAt:            &expiresAt,
		RefreshState:         "ok",
	}, resources)
	// Abort setup if the OAuth connection and its resources cannot be persisted atomically.
	if err != nil {
		t.Fatalf("UpsertAuthConnectionAndReconcileResources(%s): %v", endUserRef, err)
	}
	return conn, savedRes
}

// buildPhase6AppSource renders the v2 Unified App declaring cached CRM reads (with clearedBy:
// ["updateRecord"]), cached Catalog reads, and a step-recoverable function (stepRecovery: true).
func buildPhase6AppSource() string {
	return `import * as z from "zod/mini";
import { app, useFunction, useBucket } from "@fused/unified-app";
import { cache, useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("p6-cache", { version: "1.0.0", team: "incident-ops", bucket: "support-bucket", idempotency: "on" }, () => {
  useBucket("support-bucket");
  const crm = useService("crm", {
    policies: [cache("60s", { stale: "120s", scope: "tenant", clearedBy: ["updateRecord"] })],
  });
  const catalog = useService("catalog", {
    policies: [cache("60s", { stale: "120s", scope: "tenant" })],
  });

  const readAndTag = useFunction({
    stepRecovery: true,
    input: z.object({ itemId: z.string(), tag: z.string() }),
    output: z.object({ itemId: z.string(), rev: z.number(), seq: z.number(), tag: z.string() }),
    async execute({ input }) {
      const item = await fused.fetch({ service: "catalog", operation: "getItem", input: { itemId: input.itemId } }) as { itemId?: string; rev?: number; seq?: number };
      return {
        itemId: String(item.itemId ?? input.itemId),
        rev: Number(item.rev ?? 0),
        seq: Number(item.seq ?? 0),
        tag: input.tag,
      };
    },
  });

  return {
    crm: {
      getRecord: crm.getRecord,
      updateRecord: crm.updateRecord,
    },
    catalog: {
      getItem: catalog.getItem,
    },
    readAndTag,
  };
});
`
}

// phase6CRMRecord decodes the JSON output payload returned by crm.getRecord.
type phase6CRMRecord struct {
	Env      string `json:"env"`
	RecordID string `json:"recordId"`
	Token    string `json:"token"`
	Rev      int    `json:"rev"`
	Seq      int    `json:"seq"`
	Padding  string `json:"padding"`
}

// decodePhase6CRMRecord parses a Phase 6 execution envelope's output JSON as a CRM record.
// canonicaljson encodes integers >= 10 in scientific notation (e.g. 1.5e1), so Rev and Seq
// decode through float64 before normalizing to int.
func decodePhase6CRMRecord(t *testing.T, body []byte) phase6CRMRecord {
	t.Helper()
	env := decodePhase4Envelope(t, body)
	var wire struct {
		Env      string  `json:"env"`
		RecordID string  `json:"recordId"`
		Token    string  `json:"token"`
		Rev      float64 `json:"rev"`
		Seq      float64 `json:"seq"`
		Padding  string  `json:"padding"`
	}
	// Fail loudly when execution output does not match the fake CRM provider schema.
	if err := json.Unmarshal(env.Output, &wire); err != nil {
		t.Fatalf("decode crm record output %s: %v", string(body), err)
	}
	return phase6CRMRecord{
		Env:      wire.Env,
		RecordID: wire.RecordID,
		Token:    wire.Token,
		Rev:      int(wire.Rev),
		Seq:      int(wire.Seq),
		Padding:  wire.Padding,
	}
}

// decodePhase6RunID extracts runId (falling back to executionId when omitted) from a capability envelope.
func decodePhase6RunID(t *testing.T, body []byte) string {
	t.Helper()
	var env struct {
		RunID       string `json:"runId"`
		ExecutionID string `json:"executionId"`
	}
	// Fail loudly if the function execution envelope cannot be parsed.
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode run envelope %s: %v", string(body), err)
	}
	// Prefer explicit runId because fused_unified_app_steps is keyed by run_id.
	if env.RunID != "" {
		return env.RunID
	}
	return env.ExecutionID
}

// phase6OAuthSelector builds the shared OAuth routing selector for Phase 6 read/write requests,
// populating optional scope fields only when supplied so default resolution paths remain testable.
func phase6OAuthSelector(env, endUserRef, resourceID string) map[string]any {
	sel := map[string]any{
		"auth_type": "oauth",
		"auth_name": "oauth",
	}
	// Include environment only when explicitly requested so default-env resolution is also exercised.
	if env != "" {
		sel["environment"] = env
	}
	// Scope to an end user only when testing connected-user isolation.
	if endUserRef != "" {
		sel["end_user_ref"] = endUserRef
	}
	// Scope to a resource only when verifying per-resource cache separation.
	if resourceID != "" {
		sel["resource_id"] = resourceID
	}
	return sel
}

// phase6ReadPayload builds the REST execution request body for crm.getRecord with optional
// routing selector and force_refresh flags.
func phase6ReadPayload(recordID, env, endUserRef, resourceID string, forceRefresh bool) map[string]any {
	payload := map[string]any{
		"operation": "crm.getRecord",
		"input":     map[string]any{"recordId": recordID},
		"selector":  phase6OAuthSelector(env, endUserRef, resourceID),
	}
	// Omit force_refresh when false so callers exercise the default cacheable read path.
	if forceRefresh {
		payload["force_refresh"] = true
	}
	return payload
}

// phase6WritePayload builds the REST execution request body for crm.updateRecord.
func phase6WritePayload(note, env, endUserRef, resourceID string) map[string]any {
	return map[string]any{
		"operation": "crm.updateRecord",
		"input":     map[string]any{"note": note},
		"selector":  phase6OAuthSelector(env, endUserRef, resourceID),
	}
}

// TestFusedAsCodePhase6E2E boots two real Engine HTTP replicas sharing one disposable Postgres
// database, one embedded NATS JetStream broker, and a controllable fake clock, verifying all
// 9 Phase 6 operation-cache exit invariants end to end.
func TestFusedAsCodePhase6E2E(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	// Fail explicitly instead of skipping when DATABASE_URL is missing so DB tests never hide regressions.
	if baseDSN == "" {
		t.Fatal("DATABASE_URL is required for TestFusedAsCodePhase6E2E (no silent skip)")
	}
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	t.Cleanup(cancel)

	// Fail loudly if the real QuickJS confined capability worker is unavailable.
	if !sandbox.IsCapabilityWorkerAvailable(ctx) {
		t.Fatal("confined capability worker unavailable for Phase 6 E2E test")
	}

	dsn := newPhase1DisposableDatabase(t, baseDSN)
	pool, err := db.InitEnginePostgres(ctx, dsn)
	// Abort immediately if schema bootstrap fails on the disposable database.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	masterKey := bytes.Repeat([]byte{6}, 32)
	accountID := uuid.New()
	ownerAPIKey := "fsk_p6e2e_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))
	ws := bootstrapE2EWorkspace(t, ctx, pool, baseStore, accountID,
		"Phase 6 E2E Workspace", "p6-e2e-owner", "Phase 6 E2E Owner",
		"trace-p6e2e-", ownerAPIKey, "support-bucket")

	provider := newPhase6Provider(t)
	crmSvcID, crmVerID, _, _ := seedPhase6CRMService(t, ctx, pool, baseStore, provider.server.URL, ws.owner.SubjectID)
	catSvcID, catVerID, _ := seedPhase6CatalogService(t, ctx, pool, baseStore, masterKey, ws.buckets["support-bucket"].ID, provider.server.URL, ws.owner.SubjectID)

	// Grant explicit operation access for both owner subject and incident-ops team so Pass 2 plans succeed.
	grantRepo := baseStore.(store.OperationGrantRepository)
	for _, g := range []struct {
		svcID uuid.UUID
		verID uuid.UUID
		key   string
	}{
		{crmSvcID, crmVerID, "rest:GET:/records"},
		{crmSvcID, crmVerID, "rest:POST:/records"},
		{catSvcID, catVerID, "rest:GET:/items"},
	} {
		// Abort setup if actor-level operation grants cannot be seeded for Pass 2 planning.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, ws.mutActor, store.OperationGrantInput{
			AccountID: accountID, SubjectID: &ws.owner.SubjectID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(subject, %s): %v", g.key, err)
		}
		// Abort setup if team-level operation grants cannot be seeded for Pass 2 planning.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, ws.mutActor, store.OperationGrantInput{
			AccountID: accountID, TeamID: &ws.teamID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(team, %s): %v", g.key, err)
		}
	}

	// Seed real OAuth connections and resources for Alice and Bob in support-bucket.
	bucketID := ws.buckets["support-bucket"].ID
	_, aliceRes := seedPhase6OAuthConnection(t, ctx, baseStore, masterKey, bucketID, crmSvcID, crmVerID, "alice", "tok-alice-v1", []string{"records.read"}, "tenant-alice-a", "tenant-alice-b")
	_, bobRes := seedPhase6OAuthConnection(t, ctx, baseStore, masterKey, bucketID, crmSvcID, crmVerID, "bob", "tok-bob-v1", []string{"records.read"}, "tenant-bob-a")
	aliceResA := aliceRes[0].ID.String()
	aliceResB := aliceRes[1].ID.String()
	bobResA := bobRes[0].ID.String()

	// Start embedded NATS JetStream, shared fake clock, and global sandbox dependencies.
	natsURL := newPhase1EmbeddedJetStream(t)
	// Anchor fake clock 20 minutes behind wall-clock NOW() so DeleteExpiredOperationCacheEntries'
	// LEAST($1, NOW()) guard evaluates the fake clock across all advances (~10m total).
	clock := newPhase6Clock(time.Now().UTC().Add(-20 * time.Minute))
	sharedLocalCache := sandbox.NewLocalObjectCache(baseStore)
	sandbox.InitSandbox(chi.NewRouter(), nil, &config.Config{}, sharedLocalCache, auth.NewTokenValidator(baseStore), nil, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, "", nil)
	sandbox.SetIdempotencyStore(baseStore)
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })

	// Assert the real Postgres store implements OperationCacheStore for cross-replica persistence.
	opCacheStore, ok := baseStore.(store.OperationCacheStore)
	if !ok {
		t.Fatal("postgres store does not implement store.OperationCacheStore")
	}

	// Boot TWO independent Engine HTTP replicas sharing only Postgres, NATS, and the fake clock.
	replicaA := newPhase6Replica(t, "A", pool, configRepo, natsURL, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), clock, opCacheStore)
	replicaB := newPhase6Replica(t, "B", pool, configRepo, natsURL, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), clock, opCacheStore)

	// Plan, apply, and promote p6-cache@1.0.0 on Replica A.
	applyStatus, applyResp, applyBody := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/cache.ts", buildPhase6AppSource())
	if applyStatus != http.StatusOK {
		t.Fatalf("apply p6-cache status=%d body=%s", applyStatus, string(applyBody))
	}
	familyID, _ := applyResp["app_family_id"].(string)
	appID, _ := applyResp["app_id"].(string)
	execToken, _ := applyResp["execution_token"].(string)
	if familyID == "" || appID == "" || execToken == "" {
		t.Fatalf("apply response missing identifiers: %s", string(applyBody))
	}
	promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, appID, "")

	// Helper invoking crm.getRecord against a target replica and asserting HTTP 200.
	mustRead := func(t *testing.T, rep *phase6EngineReplica, headers map[string]string, recordID, env, user, resID string, force bool) (phase6CRMRecord, phase4ExecEnvelope) {
		t.Helper()
		st, _, body, reqErr := doPhase4Exec(ctx, rep.client, rep.httpServer.URL, familyID, execToken, headers, phase6ReadPayload(recordID, env, user, resID, force))
		if reqErr != nil || st != http.StatusOK {
			t.Fatalf("read(%s, %s, %s, %s, force=%v) failed: err=%v status=%d body=%s", rep.name, recordID, env, user, force, reqErr, st, string(body))
		}
		return decodePhase6CRMRecord(t, body), decodePhase4Envelope(t, body)
	}

	// Helper invoking crm.updateRecord against a target replica and asserting HTTP 200.
	mustWrite := func(t *testing.T, rep *phase6EngineReplica, note, env, user, resID string) {
		t.Helper()
		st, _, body, reqErr := doPhase4Exec(ctx, rep.client, rep.httpServer.URL, familyID, execToken, nil, phase6WritePayload(note, env, user, resID))
		if reqErr != nil || st != http.StatusOK {
			t.Fatalf("write(%s, %s) failed: err=%v status=%d body=%s", rep.name, note, reqErr, st, string(body))
		}
	}

	// -------------------------------------------------------------------------
	// 1. isolation
	// -------------------------------------------------------------------------
	t.Run("isolation", func(t *testing.T) {
		r0, _, _, _, _ := provider.snapshot()

		// Baseline: Alice, dev, resA, rec-1, scope=[records.read], tok-alice-v1.
		recAlice1, _ := mustRead(t, replicaA, nil, "rec-1", "dev", "alice", aliceResA, false)
		// Repeat exact same dimensions -> cache hit (0 extra attempts, identical seq).
		recAlice1Hit, _ := mustRead(t, replicaA, nil, "rec-1", "dev", "alice", aliceResA, false)
		if recAlice1Hit.Seq != recAlice1.Seq {
			t.Fatalf("expected identical cached seq for repeat Alice read, got %d vs %d", recAlice1Hit.Seq, recAlice1.Seq)
		}

		// Dimension 1: different user (bob).
		recBob, _ := mustRead(t, replicaA, nil, "rec-1", "dev", "bob", bobResA, false)
		if recBob.Token != "tok-bob-v1" || recBob.Seq == recAlice1.Seq {
			t.Fatalf("bob leaked alice cached payload: bob=%+v alice=%+v", recBob, recAlice1)
		}

		// Dimension 2: different resource (aliceResB).
		recResB, _ := mustRead(t, replicaA, nil, "rec-1", "dev", "alice", aliceResB, false)
		if recResB.Seq == recAlice1.Seq {
			t.Fatalf("resource B leaked resource A cached payload: resB=%+v resA=%+v", recResB, recAlice1)
		}

		// Dimension 3: different environment (prod).
		recProd, _ := mustRead(t, replicaA, nil, "rec-1", "prod", "alice", aliceResA, false)
		if recProd.Env != "prod" || recProd.Seq == recAlice1.Seq {
			t.Fatalf("prod leaked dev cached payload: prod=%+v dev=%+v", recProd, recAlice1)
		}

		// Dimension 4: different query variant (rec-2).
		recQuery2, _ := mustRead(t, replicaA, nil, "rec-2", "dev", "alice", aliceResA, false)
		if recQuery2.RecordID != "rec-2" || recQuery2.Seq == recAlice1.Seq {
			t.Fatalf("rec-2 leaked rec-1 cached payload: q2=%+v q1=%+v", recQuery2, recAlice1)
		}

		// Dimension 5: different granted scopes on Alice's connection.
		seedPhase6OAuthConnection(t, ctx, baseStore, masterKey, bucketID, crmSvcID, crmVerID, "alice", "tok-alice-v1", []string{"records.read", "records.admin"}, "tenant-alice-a", "tenant-alice-b")
		recScope2, _ := mustRead(t, replicaA, nil, "rec-1", "dev", "alice", aliceResA, false)
		if recScope2.Seq == recAlice1.Seq {
			t.Fatalf("changed granted scopes leaked prior cached payload: scope2=%+v scope1=%+v", recScope2, recAlice1)
		}

		// Dimension 6: rotated credential/token on Alice's connection.
		seedPhase6OAuthConnection(t, ctx, baseStore, masterKey, bucketID, crmSvcID, crmVerID, "alice", "tok-alice-v2", []string{"records.read", "records.admin"}, "tenant-alice-a", "tenant-alice-b")
		recRot, _ := mustRead(t, replicaA, nil, "rec-1", "dev", "alice", aliceResA, false)
		if recRot.Token != "tok-alice-v2" || recRot.Seq == recScope2.Seq {
			t.Fatalf("rotated token leaked prior cached payload: rot=%+v prev=%+v", recRot, recScope2)
		}

		r1, _, _, _, _ := provider.snapshot()
		// Expect strictly 7 distinct provider reads (baseline + 6 isolation dimensions; repeat hit = 0).
		if got := r1 - r0; got != 7 {
			t.Fatalf("expected 7 distinct provider reads across isolation matrix, got %d", got)
		}
		// Restore Alice's baseline scopes/token for subsequent subtests.
		seedPhase6OAuthConnection(t, ctx, baseStore, masterKey, bucketID, crmSvcID, crmVerID, "alice", "tok-alice-v1", []string{"records.read"}, "tenant-alice-a", "tenant-alice-b")
	})

	// -------------------------------------------------------------------------
	// 2. fresh_hit_zero_attempts_and_step_recovery
	// -------------------------------------------------------------------------
	t.Run("fresh_hit_zero_attempts_and_step_recovery", func(t *testing.T) {
		r0, _, c0, q0, _ := provider.snapshot()
		// Enforce a strict quota allowing strictly 1 CRM miss + 1 Catalog miss; hits must consume 0 quota.
		provider.setQuotaLimit(q0 + 2)
		t.Cleanup(func() { provider.setQuotaLimit(1000) })
		// Warm on Replica A (1 attempt, 1 quota unit).
		first, _ := mustRead(t, replicaA, nil, "rec-fresh", "dev", "alice", aliceResA, false)
		r1, _, _, q1, _ := provider.snapshot()
		if r1-r0 != 1 || q1-q0 != 1 {
			t.Fatalf("expected 1 miss attempt/quota on warm, got reads=%d quota=%d", r1-r0, q1-q0)
		}

		// Replica B hits shared Postgres cache -> 0 provider attempts, 0 quota consumed.
		fromDB, _ := mustRead(t, replicaB, nil, "rec-fresh", "dev", "alice", aliceResA, false)
		// Replica B repeats -> hits Replica B's local LRU memory cache -> 0 attempts, 0 quota.
		fromMem, _ := mustRead(t, replicaB, nil, "rec-fresh", "dev", "alice", aliceResA, false)
		r2, _, _, q2, _ := provider.snapshot()
		if fromDB.Seq != first.Seq || fromMem.Seq != first.Seq {
			t.Fatalf("expected identical cached payload across replicas: first=%d db=%d mem=%d", first.Seq, fromDB.Seq, fromMem.Seq)
		}
		if r2-r1 != 0 || q2-q1 != 0 {
			t.Fatalf("expected 0 provider attempts and 0 quota on fresh hits, got reads=%d quota=%d", r2-r1, q2-q1)
		}
		if replicaB.opCache.MemoryEntries() == 0 {
			t.Fatal("expected Replica B local LRU memory cache to be populated after DB hit")
		}

		// Recoverable v2 app function (stepRecovery: true) calling cached catalog.getItem:
		// Run 1 warms the cache and records a succeeded step in fused_unified_app_steps.
		st1, _, body1, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, familyID, execToken, nil, map[string]any{
			"operation": "readAndTag",
			"input":     map[string]any{"itemId": "item-42", "tag": "warm"},
		})
		if err != nil || st1 != http.StatusOK {
			t.Fatalf("readAndTag run 1 failed: err=%v status=%d body=%s", err, st1, string(body1))
		}
		runID1 := decodePhase6RunID(t, body1)
		// Run 2 on Replica B hits operation cache (0 extra catalog provider attempts) while still saving its step.
		st2, _, body2, err := doPhase4Exec(ctx, replicaB.client, replicaB.httpServer.URL, familyID, execToken, nil, map[string]any{
			"operation": "readAndTag",
			"input":     map[string]any{"itemId": "item-42", "tag": "cached"},
		})
		if err != nil || st2 != http.StatusOK {
			t.Fatalf("readAndTag run 2 failed: err=%v status=%d body=%s", err, st2, string(body2))
		}
		runID2 := decodePhase6RunID(t, body2)
		_, _, c1, _, _ := provider.snapshot()
		if got := c1 - c0; got != 1 {
			t.Fatalf("expected strictly 1 catalog provider call across 2 readAndTag runs, got %d", got)
		}
		// Verify both runs recorded succeeded steps inside fused_unified_app_steps.
		for _, runID := range []string{runID1, runID2} {
			// Require a real UUID run identifier before querying saved step checkpoints.
			if runID == "" {
				t.Fatalf("readAndTag envelope missing runId/executionId")
			}
			var stepCount int
			if qErr := pool.QueryRow(ctx, `
				SELECT COUNT(*) FROM fused_unified_app_steps
				WHERE app_id = $1 AND run_id = $2 AND status = 'succeeded'
			`, uuid.MustParse(appID), uuid.MustParse(runID)).Scan(&stepCount); qErr != nil || stepCount < 1 {
				t.Fatalf("expected >= 1 succeeded step in fused_unified_app_steps for run %s, got %d (err=%v)", runID, stepCount, qErr)
			}
		}
	})

	// -------------------------------------------------------------------------
	// 3. contention_single_refresh
	// -------------------------------------------------------------------------
	t.Run("contention_single_refresh", func(t *testing.T) {
		r0, _, _, _, _ := provider.snapshot()
		started, release := provider.armReadGate()
		const callers = 8
		var wg sync.WaitGroup
		wg.Add(callers)
		seqs := make([]int, callers)
		errs := make([]error, callers)
		for i := 0; i < callers; i++ {
			go func(idx int) {
				defer wg.Done()
				st, _, body, reqErr := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, familyID, execToken, nil, phase6ReadPayload("rec-swr", "dev", "alice", aliceResA, false))
				if reqErr != nil || st != http.StatusOK {
					errs[idx] = fmt.Errorf("status=%d err=%v body=%s", st, reqErr, string(body))
					return
				}
				seqs[idx] = decodePhase6CRMRecord(t, body).Seq
			}(i)
		}
		// Wait until the single coalesced leader enters the provider before releasing all followers.
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for cold-miss leader to enter provider")
		}
		time.Sleep(100 * time.Millisecond)
		close(release)
		wg.Wait()
		provider.clearReadGate()

		for i := 0; i < callers; i++ {
			if errs[i] != nil {
				t.Fatalf("cold-miss caller %d failed: %v", i, errs[i])
			}
			if seqs[i] != seqs[0] {
				t.Fatalf("cold-miss caller %d diverged seq: %d vs %d", i, seqs[i], seqs[0])
			}
		}
		r1, _, _, _, _ := provider.snapshot()
		if got := r1 - r0; got != 1 {
			t.Fatalf("expected strictly 1 provider call for %d concurrent cold misses, got %d", callers, got)
		}
		staleRev := provider.bumpRev()

		// Warm Replica B before entering stale window so both replicas hold stale entries locally.
		warmB, _ := mustRead(t, replicaB, nil, "rec-swr", "dev", "alice", aliceResA, false)
		if warmB.Seq != seqs[0] {
			t.Fatalf("expected Replica B to hit warmed entry before SWR, got seq %d vs %d", warmB.Seq, seqs[0])
		}

		// Advance clock past TTL (60s) into stale-while-revalidate grace window (60s..180s).
		clock.Advance(phase6CacheTTL + 30*time.Second)
		swrStarted, swrRelease := provider.armReadGate()
		// Both replicas immediately return stale value while competing for the single DB refresh lease.
		staleA, _ := mustRead(t, replicaA, nil, "rec-swr", "dev", "alice", aliceResA, false)
		staleB, _ := mustRead(t, replicaB, nil, "rec-swr", "dev", "alice", aliceResA, false)
		if staleA.Seq != seqs[0] || staleB.Seq != seqs[0] {
			t.Fatalf("expected immediate stale hits (seq=%d), got A=%d B=%d", seqs[0], staleA.Seq, staleB.Seq)
		}
		select {
		case <-swrStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for single SWR background refresh")
		}
		time.Sleep(100 * time.Millisecond)
		close(swrRelease)
		replicaA.opCache.WaitPendingRefreshes()
		replicaB.opCache.WaitPendingRefreshes()
		provider.clearReadGate()

		r2, _, _, _, _ := provider.snapshot()
		if got := r2 - r1; got != 1 {
			t.Fatalf("expected strictly 1 background SWR refresh across 2 replicas, got %d", got)
		}
		// Subsequent reads on both replicas must serve the refreshed revision with 0 extra provider attempts.
		afterA, _ := mustRead(t, replicaA, nil, "rec-swr", "dev", "alice", aliceResA, false)
		afterB, _ := mustRead(t, replicaB, nil, "rec-swr", "dev", "alice", aliceResA, false)
		r3, _, _, _, _ := provider.snapshot()
		if afterA.Rev != staleRev || afterB.Rev != staleRev {
			t.Fatalf("expected both replicas refreshed to rev=%d, got A=%d B=%d", staleRev, afterA.Rev, afterB.Rev)
		}
		if r3-r2 != 0 {
			t.Fatalf("expected 0 extra provider calls after SWR completed, got %d", r3-r2)
		}
	})

	// -------------------------------------------------------------------------
	// 4. concurrent_write_cleared_by
	// -------------------------------------------------------------------------
	t.Run("concurrent_write_cleared_by", func(t *testing.T) {
		// Warm fresh entry on both replicas at current revision.
		warmA, _ := mustRead(t, replicaA, nil, "rec-race", "dev", "alice", aliceResA, false)
		warmB, _ := mustRead(t, replicaB, nil, "rec-race", "dev", "alice", aliceResA, false)
		if warmB.Seq != warmA.Seq {
			t.Fatalf("expected Replica B to hit warmed rec-race, got %d vs %d", warmB.Seq, warmA.Seq)
		}

		// Move into stale window so Replica B's background refresh captures the OLD revision behind the gate.
		clock.Advance(phase6CacheTTL + 30*time.Second)
		gateStarted, gateRelease := provider.armReadGate()
		staleHit, _ := mustRead(t, replicaB, nil, "rec-race", "dev", "alice", aliceResA, false)
		if staleHit.Rev != warmA.Rev {
			t.Fatalf("expected stale hit rev=%d, got %d", warmA.Rev, staleHit.Rev)
		}
		select {
		case <-gateStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for slow stale refresh to enter provider")
		}

		// While the stale refresh is held open, execute clearedBy write on Replica A.
		mustWrite(t, replicaA, "concurrent-bump", "dev", "alice", aliceResA)
		_, _, _, _, wantRev := provider.snapshot()
		if wantRev <= warmA.Rev {
			t.Fatalf("expected write to advance provider rev beyond %d, got %d", warmA.Rev, wantRev)
		}

		// Poll until NATS invalidation raises Replica B's memory floor and evicts the old entry.
		opKey := crmSvcID.String() + ":getRecord"
		deadline := time.Now().Add(3 * time.Second)
		var genFloorB int64
		for time.Now().Before(deadline) {
			var floor int64
			// Check the generation table directly and Replica B's memory state indirectly.
			if err := pool.QueryRow(ctx, `
				SELECT MAX(generation) FROM fused_operation_cache_generations WHERE operation_key = $1
			`, opKey).Scan(&floor); err == nil && floor >= 2 {
				genFloorB = floor
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if genFloorB < 2 {
			t.Fatalf("expected generation bump >= 2 for %s in DB, got %d", opKey, genFloorB)
		}
		// Give NATS a brief moment to deliver the invalidation frame to Replica B.
		time.Sleep(100 * time.Millisecond)

		// Release the slow stale refresh returning old rev; DB generation CAS must refuse to store it.
		close(gateRelease)
		replicaB.opCache.WaitPendingRefreshes()
		provider.clearReadGate()

		// Next read on Replica B MUST fetch the post-write revision (never the late stale response).
		postB, _ := mustRead(t, replicaB, nil, "rec-race", "dev", "alice", aliceResA, false)
		if postB.Rev != wantRev {
			t.Fatalf("late stale refresh repopulated old rev=%d, want %d", postB.Rev, wantRev)
		}
		// Next read on Replica A must hit the newly cached post-write revision cleanly.
		rBefore, _, _, _, _ := provider.snapshot()
		postA, _ := mustRead(t, replicaA, nil, "rec-race", "dev", "alice", aliceResA, false)
		rAfter, _, _, _, _ := provider.snapshot()
		if postA.Rev != wantRev || rAfter != rBefore {
			t.Fatalf("expected Replica A to hit post-write rev=%d with 0 extra reads, got rev=%d delta=%d", wantRev, postA.Rev, rAfter-rBefore)
		}
	})

	// -------------------------------------------------------------------------
	// 5. forced_refresh_and_idempotency_replay
	// -------------------------------------------------------------------------
	t.Run("forced_refresh_and_idempotency_replay", func(t *testing.T) {
		warm, _ := mustRead(t, replicaA, nil, "rec-force", "dev", "alice", aliceResA, false)
		rev2 := provider.bumpRev()
		r0, _, _, q0, _ := provider.snapshot()

		// force_refresh: true with key-1 bypasses memory and DB cache, hitting provider and quota.
		forced1, _ := mustRead(t, replicaB, map[string]string{"Idempotency-Key": "p6-force-key-1"}, "rec-force", "dev", "alice", aliceResA, true)
		r1, _, _, q1, _ := provider.snapshot()
		if forced1.Rev != rev2 || forced1.Seq == warm.Seq || r1-r0 != 1 || q1-q0 != 1 {
			t.Fatalf("expected force_refresh to fetch rev=%d (delta=1), got rev=%d reads=%d quota=%d", rev2, forced1.Rev, r1-r0, q1-q0)
		}

		// Bump provider to rev3; repeating SAME Idempotency-Key with force_refresh: true MUST replay rev2.
		rev3 := provider.bumpRev()
		replayed, _ := mustRead(t, replicaA, map[string]string{"Idempotency-Key": "p6-force-key-1"}, "rec-force", "dev", "alice", aliceResA, true)
		r2, _, _, q2, _ := provider.snapshot()
		if replayed.Rev != rev2 || replayed.Seq != forced1.Seq || r2-r1 != 0 || q2-q1 != 0 {
			t.Fatalf("expected idempotency replay of rev=%d seq=%d (0 attempts), got rev=%d seq=%d reads=%d quota=%d", rev2, forced1.Seq, replayed.Rev, replayed.Seq, r2-r1, q2-q1)
		}

		// NEW Idempotency-Key with force_refresh: true executes fresh and returns rev3.
		forced2, _ := mustRead(t, replicaA, map[string]string{"Idempotency-Key": "p6-force-key-2"}, "rec-force", "dev", "alice", aliceResA, true)
		r3, _, _, q3, _ := provider.snapshot()
		if forced2.Rev != rev3 || r3-r2 != 1 || q3-q2 != 1 {
			t.Fatalf("expected new Idempotency-Key force_refresh to fetch rev=%d (delta=1), got rev=%d reads=%d quota=%d", rev3, forced2.Rev, r3-r2, q3-q2)
		}
	})

	// -------------------------------------------------------------------------
	// 6. stale_deadline_revocation_and_rotation
	// -------------------------------------------------------------------------
	t.Run("stale_deadline_revocation_and_rotation", func(t *testing.T) {
		warm, _ := mustRead(t, replicaA, nil, "rec-deadline", "dev", "bob", bobResA, false)
		revAfter := provider.bumpRev()

		// Advance clock past stale_until (ttl=60s + stale=120s = 180s) -> must refuse stale and fetch live.
		clock.Advance(phase6CacheTTL + phase6CacheStale + 10*time.Second)
		r0, _, _, _, _ := provider.snapshot()
		live, _ := mustRead(t, replicaB, nil, "rec-deadline", "dev", "bob", bobResA, false)
		r1, _, _, _, _ := provider.snapshot()
		if live.Rev != revAfter || live.Seq == warm.Seq || r1-r0 != 1 {
			t.Fatalf("expected live fetch after stale deadline (rev=%d delta=1), got rev=%d delta=%d", revAfter, live.Rev, r1-r0)
		}

		// Rotate Bob's access token -> cached entry must not be served; fetch live with new token.
		seedPhase6OAuthConnection(t, ctx, baseStore, masterKey, bucketID, crmSvcID, crmVerID, "bob", "tok-bob-v2", []string{"records.read"}, "tenant-bob-a")
		rotated, _ := mustRead(t, replicaA, nil, "rec-deadline", "dev", "bob", bobResA, false)
		if rotated.Token != "tok-bob-v2" || rotated.Seq == live.Seq {
			t.Fatalf("expected rotated token to bypass prior cache, got %+v", rotated)
		}

		// Revoke Bob's OAuth connection completely -> must fail closed with 0 leaked cached bytes and 0 provider calls.
		bobConn, err := baseStore.GetAuthConnection(ctx, bucketID, crmSvcID, "bob", "oauth")
		if err != nil {
			t.Fatalf("GetAuthConnection(bob): %v", err)
		}
		if err := baseStore.DeleteAuthConnection(ctx, bucketID, bobConn.ID); err != nil {
			t.Fatalf("DeleteAuthConnection(bob): %v", err)
		}
		r2, _, _, _, _ := provider.snapshot()
		stRevoked, _, bodyRevoked, reqErr := doPhase4Exec(ctx, replicaB.client, replicaB.httpServer.URL, familyID, execToken, nil, phase6ReadPayload("rec-deadline", "dev", "bob", bobResA, false))
		r3, _, _, _, _ := provider.snapshot()
		if reqErr != nil || stRevoked == http.StatusOK || strings.Contains(string(bodyRevoked), "tok-bob-v2") {
			t.Fatalf("expected revoked connection to fail closed without leaking cached token: err=%v status=%d body=%s", reqErr, stRevoked, string(bodyRevoked))
		}
		if r3 != r2 {
			t.Fatalf("expected 0 provider attempts for revoked connection, got %d", r3-r2)
		}
	})

	// -------------------------------------------------------------------------
	// 7. store_outage_vs_app_requests_outage
	// -------------------------------------------------------------------------
	t.Run("store_outage_vs_app_requests_outage", func(t *testing.T) {
		// 7a. Cache-store outage gracefully falls back to an authorized live provider read (HTTP 200).
		brokenCacheStore := &phase6FaultyOpCacheStore{delegate: opCacheStore}
		brokenCacheStore.failRead.Store(true)
		brokenCacheStore.failWrite.Store(true)
		brokenCacheStore.failGetGen.Store(true)

		cacheOutageOC := newPhase6OpCache(t, "replica-cache-outage", brokenCacheStore, masterKey, clock, nil, 0, 0)
		outageCore := newE2EReplicaCore(t, "CacheOutage", pool, configRepo, natsURL, masterKey)
		outageRouter := newPhase6ReplicaRouter(outageCore, configRepo, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), cacheOutageOC, brokenCacheStore)
		outageHTTP := httptest.NewServer(outageRouter)
		t.Cleanup(outageHTTP.Close)

		r0, _, _, _, _ := provider.snapshot()
		stFallback, _, bodyFallback, err := doPhase4Exec(ctx, outageHTTP.Client(), outageHTTP.URL, familyID, execToken, nil, phase6ReadPayload("rec-outage", "dev", "alice", aliceResA, false))
		r1, _, _, _, _ := provider.snapshot()
		if err != nil || stFallback != http.StatusOK || r1-r0 != 1 {
			t.Fatalf("cache-store outage must fall back to live authorized read (200, 1 attempt): err=%v status=%d delta=%d body=%s", err, stFallback, r1-r0, string(bodyFallback))
		}

		// 7b. fused_app_requests outage stays strictly fail-closed (HTTP 503) with 0 provider attempts.
		brokenAppReqStore := &phase4BrokenAppRequestStore{
			phase4TrafficTargetForwarder: phase4TrafficTargetForwarder{
				Store:  baseStore,
				target: baseStore.(phase4TrafficTarget),
			},
			delegate: baseStore.(store.AppRequestStore),
		}
		brokenSrv := NewEngineGRPCServer(brokenAppReqStore, nil, masterKey, configRepo, replicaA.natsClient, replicaA.validator, nil)
		t.Cleanup(brokenSrv.capabilityWorkerManager().Close)
		brokenRouter := chi.NewRouter()
		MountAppExecutionRoute(brokenRouter, brokenSrv)
		brokenHTTP := httptest.NewServer(brokenRouter)
		t.Cleanup(brokenHTTP.Close)

		stClosed, _, bodyClosed, err := doPhase4Exec(ctx, brokenHTTP.Client(), brokenHTTP.URL, familyID, execToken, map[string]string{
			"Idempotency-Key": "p6-app-req-outage",
		}, phase6ReadPayload("rec-outage", "dev", "alice", aliceResA, false))
		r2, _, _, _, _ := provider.snapshot()
		if err != nil || stClosed != http.StatusServiceUnavailable || r2-r1 != 0 {
			t.Fatalf("fused_app_requests outage must fail closed (503, 0 attempts): err=%v status=%d delta=%d body=%s", err, stClosed, r2-r1, string(bodyClosed))
		}
	})

	// -------------------------------------------------------------------------
	// 8. invalidation_outage_blocks_locally_without_retry
	// -------------------------------------------------------------------------
	t.Run("invalidation_outage_blocks_locally_without_retry", func(t *testing.T) {
		faultyInvStore := &phase6FaultyOpCacheStore{delegate: opCacheStore}
		invOC := newPhase6OpCache(t, "replica-inv-outage", faultyInvStore, masterKey, clock, nil, 0, 0)
		invCore := newE2EReplicaCore(t, "InvOutage", pool, configRepo, natsURL, masterKey)
		invRouter := newPhase6ReplicaRouter(invCore, configRepo, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), invOC, faultyInvStore)
		invHTTP := httptest.NewServer(invRouter)
		t.Cleanup(invHTTP.Close)

		// Warm cached entry on invHTTP.
		st0, _, body0, err := doPhase4Exec(ctx, invHTTP.Client(), invHTTP.URL, familyID, execToken, nil, phase6ReadPayload("rec-inv", "dev", "alice", aliceResA, false))
		if err != nil || st0 != http.StatusOK {
			t.Fatalf("warm inv read failed: err=%v status=%d body=%s", err, st0, string(body0))
		}
		warmRec := decodePhase6CRMRecord(t, body0)

		// Fail AdvanceOperationCacheGeneration after a confirmed write -> write succeeds once, scope blocked locally.
		faultyInvStore.failAdvance.Store(true)
		_, w0, _, _, _ := provider.snapshot()
		stW1, _, bodyW1, err := doPhase4Exec(ctx, invHTTP.Client(), invHTTP.URL, familyID, execToken, nil, phase6WritePayload("inv-outage-write", "dev", "alice", aliceResA))
		_, w1, _, _, revAfterW1 := provider.snapshot()
		if err != nil || stW1 != http.StatusOK {
			t.Fatalf("write must preserve 200 outcome despite invalidation outage: err=%v status=%d body=%s", err, stW1, string(bodyW1))
		}
		if got := w1 - w0; got != 1 {
			t.Fatalf("write must NEVER retry provider on invalidation failure: got %d attempts, want 1", got)
		}

		// Subsequent read on the affected replica bypasses cache and fetches revAfterW1 live.
		r0, _, _, _, _ := provider.snapshot()
		stR1, _, bodyR1, err := doPhase4Exec(ctx, invHTTP.Client(), invHTTP.URL, familyID, execToken, nil, phase6ReadPayload("rec-inv", "dev", "alice", aliceResA, false))
		r1, _, _, _, _ := provider.snapshot()
		if err != nil || stR1 != http.StatusOK {
			t.Fatalf("bypass read failed: err=%v status=%d body=%s", err, stR1, string(bodyR1))
		}
		bypassRec := decodePhase6CRMRecord(t, bodyR1)
		if bypassRec.Rev != revAfterW1 || bypassRec.Seq == warmRec.Seq || r1-r0 != 1 {
			t.Fatalf("expected live bypass read at rev=%d (delta=1), got rev=%d delta=%d", revAfterW1, bypassRec.Rev, r1-r0)
		}
		// While still blocked, a repeat read must continue hitting live (never caching old/unreconciled state).
		stR2, _, bodyR2, err := doPhase4Exec(ctx, invHTTP.Client(), invHTTP.URL, familyID, execToken, nil, phase6ReadPayload("rec-inv", "dev", "alice", aliceResA, false))
		r2, _, _, _, _ := provider.snapshot()
		if err != nil || stR2 != http.StatusOK || r2-r1 != 1 || decodePhase6CRMRecord(t, bodyR2).Seq == bypassRec.Seq {
			t.Fatalf("expected local block to keep bypassing cache until reconciled: reads delta=%d", r2-r1)
		}

		// Recover invalidation storage and issue a new write -> clears local block and re-enables caching.
		faultyInvStore.failAdvance.Store(false)
		stW2, _, bodyW2, err := doPhase4Exec(ctx, invHTTP.Client(), invHTTP.URL, familyID, execToken, nil, phase6WritePayload("inv-recover-write", "dev", "alice", aliceResA))
		_, _, _, _, revAfterW2 := provider.snapshot()
		if err != nil || stW2 != http.StatusOK {
			t.Fatalf("recovery write failed: err=%v status=%d body=%s", err, stW2, string(bodyW2))
		}
		// First read after recovery populates cache; second hits cache with 0 extra provider attempts.
		r3, _, _, _, _ := provider.snapshot()
		stR3, _, bodyR3, err := doPhase4Exec(ctx, invHTTP.Client(), invHTTP.URL, familyID, execToken, nil, phase6ReadPayload("rec-inv", "dev", "alice", aliceResA, false))
		stR4, _, bodyR4, err2 := doPhase4Exec(ctx, invHTTP.Client(), invHTTP.URL, familyID, execToken, nil, phase6ReadPayload("rec-inv", "dev", "alice", aliceResA, false))
		r4, _, _, _, _ := provider.snapshot()
		if err != nil || err2 != nil || stR3 != http.StatusOK || stR4 != http.StatusOK {
			t.Fatalf("post-recovery reads failed: st3=%d err1=%v st4=%d err2=%v", stR3, err, stR4, err2)
		}
		rec3 := decodePhase6CRMRecord(t, bodyR3)
		rec4 := decodePhase6CRMRecord(t, bodyR4)
		if rec3.Rev != revAfterW2 || rec4.Seq != rec3.Seq || r4-r3 != 1 {
			t.Fatalf("expected caching restored after invalidation recovery (rev=%d, 1 miss + 1 hit): rec3=%+v rec4=%+v delta=%d", revAfterW2, rec3, rec4, r4-r3)
		}
	})

	// -------------------------------------------------------------------------
	// 9. bounds_lru_retention_and_cleanup
	// -------------------------------------------------------------------------
	t.Run("bounds_lru_retention_and_cleanup", func(t *testing.T) {
		// Isolate a dedicated cache DB slate so row-count assertions measure only this subtest.
		if _, err := pool.Exec(ctx, `DELETE FROM fused_operation_cache`); err != nil {
			t.Fatalf("clear fused_operation_cache before bounds subtest: %v", err)
		}
		boundedOC := newPhase6OpCache(t, "replica-bounded", opCacheStore, masterKey, clock, nil, 256, 350)
		boundedCore := newE2EReplicaCore(t, "Bounded", pool, configRepo, natsURL, masterKey)
		boundedRouter := newPhase6ReplicaRouter(boundedCore, configRepo, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), boundedOC, nil)
		boundedHTTP := httptest.NewServer(boundedRouter)
		t.Cleanup(boundedHTTP.Close)

		// 9a. Oversized entry (> MaxEntryBytes=256) is served live and NEVER stored in memory or DB.
		provider.setOversized(true)
		stBig, _, bodyBig, err := doPhase4Exec(ctx, boundedHTTP.Client(), boundedHTTP.URL, familyID, execToken, nil, phase6ReadPayload("rec-big", "dev", "alice", aliceResA, false))
		provider.setOversized(false)
		if err != nil || stBig != http.StatusOK || len(decodePhase6CRMRecord(t, bodyBig).Padding) != 400 {
			t.Fatalf("oversized response must still serve live intact: err=%v status=%d body=%s", err, stBig, string(bodyBig))
		}
		if boundedOC.MemoryEntries() != 0 {
			t.Fatalf("oversized entry must not enter memory cache, got %d entries", boundedOC.MemoryEntries())
		}
		var dbRowsAfterBig int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_operation_cache`).Scan(&dbRowsAfterBig); err != nil || dbRowsAfterBig != 0 {
			t.Fatalf("oversized entry must not persist in DB, got %d rows (err=%v)", dbRowsAfterBig, err)
		}

		// 9b. LRU memory eviction under MaxMemoryBytes=350 (each small response is ~85-100 bytes).
		for i := 1; i <= 5; i++ {
			id := fmt.Sprintf("rec-lru-%d", i)
			st, _, body, reqErr := doPhase4Exec(ctx, boundedHTTP.Client(), boundedHTTP.URL, familyID, execToken, nil, phase6ReadPayload(id, "dev", "alice", aliceResA, false))
			if reqErr != nil || st != http.StatusOK {
				t.Fatalf("lru read %s failed: err=%v status=%d body=%s", id, reqErr, st, string(body))
			}
		}
		if boundedOC.MemoryBytes() > 350 || boundedOC.MemoryEntries() >= 5 {
			t.Fatalf("expected LRU eviction within 350 bytes and <5 entries, got bytes=%d entries=%d", boundedOC.MemoryBytes(), boundedOC.MemoryEntries())
		}

		// 9c. Retention deadline + bounded batch cleanup via DeleteExpiredOperationCacheEntries.
		clock.Advance(phase6CacheTTL + phase6CacheStale + 60*time.Second)
		// Insert one fresh survivor entry after advancing past the earlier entries' stale_until.
		stKeep, _, bodyKeep, err := doPhase4Exec(ctx, boundedHTTP.Client(), boundedHTTP.URL, familyID, execToken, nil, phase6ReadPayload("rec-keep", "dev", "alice", aliceResA, false))
		if err != nil || stKeep != http.StatusOK {
			t.Fatalf("insert survivor cache entry failed: err=%v status=%d body=%s", err, stKeep, string(bodyKeep))
		}
		var totalDeleted int64
		for i := 0; i < 10; i++ {
			deleted, delErr := opCacheStore.DeleteExpiredOperationCacheEntries(ctx, clock.Now(), 2)
			if delErr != nil {
				t.Fatalf("DeleteExpiredOperationCacheEntries batch %d: %v", i, delErr)
			}
			// Every cleanup sweep must respect the requested batch cap.
			if deleted > 2 {
				t.Fatalf("cleanup batch exceeded limit 2: deleted=%d", deleted)
			}
			totalDeleted += deleted
			if deleted == 0 {
				break
			}
		}
		if totalDeleted != 5 {
			t.Fatalf("expected 5 expired cache rows deleted, got %d", totalDeleted)
		}
		var remainingRows int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_operation_cache`).Scan(&remainingRows); err != nil || remainingRows != 1 {
			t.Fatalf("expected strictly 1 non-expired survivor row remaining, got %d (err=%v)", remainingRows, err)
		}
	})
}
