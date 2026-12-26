package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// phase1RBACQueryTracer counts every SQL statement touching team-RBAC or
// operation-grant tables so warm live traffic can prove zero hot-path queries.
type phase1RBACQueryTracer struct {
	mu                sync.Mutex
	roleBindings      int64
	operationGrants   int64
	appEntryGrants    int64
	matchedStatements []string
}

// TraceQueryStart inspects each SQL statement before execution and increments
// per-table counters when RBAC or operation-grant tables are referenced.
func (tr *phase1RBACQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	lower := strings.ToLower(data.SQL)
	touchesRole := strings.Contains(lower, "fused_role_bindings")
	touchesGrant := strings.Contains(lower, "fused_operation_grants")
	touchesEntry := strings.Contains(lower, "fused_app_entry_grants")
	// Skip locking entirely for ordinary non-RBAC statements on the hot path.
	if !touchesRole && !touchesGrant && !touchesEntry {
		return ctx
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	// Record each referenced table separately so failures name the exact leak.
	if touchesRole {
		tr.roleBindings++
	}
	if touchesGrant {
		tr.operationGrants++
	}
	if touchesEntry {
		tr.appEntryGrants++
	}
	tr.matchedStatements = append(tr.matchedStatements, strings.TrimSpace(data.SQL))
	return ctx
}

// TraceQueryEnd satisfies pgx.QueryTracer; counting occurs at statement start.
func (tr *phase1RBACQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// reset clears all accumulated counters right before a hot-path measurement window.
func (tr *phase1RBACQueryTracer) reset() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.roleBindings = 0
	tr.operationGrants = 0
	tr.appEntryGrants = 0
	tr.matchedStatements = nil
}

// snapshot returns the current counts and captured SQL statements atomically.
func (tr *phase1RBACQueryTracer) snapshot() (int64, int64, int64, []string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	stmts := append([]string(nil), tr.matchedStatements...)
	return tr.roleBindings, tr.operationGrants, tr.appEntryGrants, stmts
}

// phase1ReplicaInvalidator mirrors cmd/engine/cmd/start.go's runtimeLifecycleInvalidator
// for a single isolated Engine replica inside the multi-replica E2E test.
type phase1ReplicaInvalidator struct {
	tokens  atomic.Pointer[auth.CachedTokenValidator]
	objects atomic.Pointer[sandbox.LocalObjectCache]
}

// InvalidateAppRuntime evicts both cached token identities and compiled scopes for appID.
func (inv *phase1ReplicaInvalidator) InvalidateAppRuntime(appID uuid.UUID) int {
	total := 0
	// Clear cached bearer identities before dropping the compiled object scope.
	if validator := inv.tokens.Load(); validator != nil {
		total += validator.InvalidateApp(appID)
	}
	// Evict compiled runtime metadata so subsequent calls re-validate against durable state.
	if cache := inv.objects.Load(); cache != nil {
		cache.InvalidateAppRuntime(appID.String())
	}
	return total
}

// InvalidateAppFamilyRuntime evicts cached token identities bound to an archived family.
func (inv *phase1ReplicaInvalidator) InvalidateAppFamilyRuntime(familyID uuid.UUID) int {
	validator := inv.tokens.Load()
	// Guard against calls during early replica teardown before validator initialization.
	if validator == nil {
		return 0
	}
	return validator.InvalidateAppFamily(familyID)
}

// InvalidateWorkspaceService marks a removed workspace service disabled in memory.
func (inv *phase1ReplicaInvalidator) InvalidateWorkspaceService(serviceID uuid.UUID) {
	// Evict metadata and reject subsequent warm calls without querying Postgres RBAC tables.
	if cache := inv.objects.Load(); cache != nil {
		cache.MarkServiceDisabled(serviceID)
	}
}

// ClearWorkspaceServiceDisabled removes the in-memory disabled marker on re-enablement.
func (inv *phase1ReplicaInvalidator) ClearWorkspaceServiceDisabled(serviceID uuid.UUID) {
	// Allow newly re-enabled services to resolve snapshots again.
	if cache := inv.objects.Load(); cache != nil {
		cache.ClearServiceDisabled(serviceID)
	}
}

// phase1EngineReplica holds one independent Engine runtime stack sharing only
// Postgres and embedded JetStream with its peer replica.
type phase1EngineReplica struct {
	name         string
	store        store.Store
	validator    *auth.CachedTokenValidator
	cache        *sandbox.LocalObjectCache
	natsClient   *messaging.NATSClient
	tokenRevoker *apptokeninvalidation.Service
	worker       *apptokeninvalidation.Worker
	server       *EngineGRPCServer
	router       chi.Router
	sandboxMu    *sync.Mutex
	appCfg       *config.Config
}

// invoke executes one HTTP request through this replica's real chi router after
// binding sandbox globals under sandboxMu to simulate separate OS processes.
func (r *phase1EngineReplica) invoke(t *testing.T, familyID uuid.UUID, bearerToken string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(body)
	// Abort immediately if the synthetic request body cannot serialize.
	if err != nil {
		t.Fatalf("marshal execution body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/apps/"+familyID.String()+"/executions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	// Attach bearer auth only when the caller supplies a token.
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	rec := httptest.NewRecorder()
	// Serialize process-global sandbox bindings so Replica A and Replica B keep isolated caches.
	r.sandboxMu.Lock()
	defer r.sandboxMu.Unlock()
	sandbox.InitSandbox(chi.NewRouter(), r.natsClient, r.appCfg, r.cache, r.validator, nil, nil, nil, nil, nil, "", nil)
	r.router.ServeHTTP(rec, req)
	return rec
}

// newPhase1EmbeddedJetStream starts a real in-process NATS JetStream server with
// the production FusedEngineStream configured for token invalidation fanout.
func newPhase1EmbeddedJetStream(t *testing.T) string {
	t.Helper()
	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	// Fail immediately if the embedded broker cannot be constructed.
	if err != nil {
		t.Fatalf("create embedded NATS server: %v", err)
	}
	go ns.Start()
	// Register shutdown before waiting so a readiness timeout cannot leak the broker goroutine.
	t.Cleanup(ns.Shutdown)
	// Require readiness within 5s rather than racing subsequent JetStream subscriptions.
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("embedded NATS server did not become ready")
	}

	conn, err := nats.Connect(ns.ClientURL())
	// Abort if the stream bootstrap connection fails.
	if err != nil {
		t.Fatalf("connect NATS for stream setup: %v", err)
	}
	defer conn.Close()
	js, err := conn.JetStream()
	// Abort if JetStream context cannot be acquired on the embedded server.
	if err != nil {
		t.Fatalf("create JetStream context: %v", err)
	}
	_, err = js.AddStream(&nats.StreamConfig{
		Name:     messaging.FusedEngineStream,
		Subjects: messaging.FusedEngineStreamSubjects(),
		Storage:  nats.MemoryStorage,
	})
	// Abort if the canonical engine stream cannot be provisioned.
	if err != nil {
		t.Fatalf("add stream %s: %v", messaging.FusedEngineStream, err)
	}
	return ns.ClientURL()
}

// e2eReplicaCore bundles the runtime dependencies shared by independent Engine replicas
// in multi-replica E2E tests (Phase 1 and Phase 4).
type e2eReplicaCore struct {
	cached       store.Store
	validator    *auth.CachedTokenValidator
	cache        *sandbox.LocalObjectCache
	natsClient   *messaging.NATSClient
	tokenRevoker *apptokeninvalidation.Service
	worker       *apptokeninvalidation.Worker
	server       *EngineGRPCServer
}

// newE2EReplicaCore wires an isolated NATS JetStream client, cached store with runtime
// invalidation hooks, token validator, local object cache, service invalidation subscriptions,
// token revocation service/worker, and EngineGRPCServer sharing only Postgres and NATS.
func newE2EReplicaCore(
	t *testing.T,
	name string,
	pool *pgxpool.Pool,
	configRepo store.ConfigRepository,
	natsURL string,
	masterKey []byte,
) e2eReplicaCore {
	t.Helper()
	conn, err := nats.Connect(natsURL)
	// Give each replica its own NATS connection so JetStream fanout crosses real wire sockets.
	if err != nil {
		t.Fatalf("replica %s connect NATS: %v", name, err)
	}
	t.Cleanup(conn.Close)
	js, err := conn.JetStream()
	// Abort if JetStream is unavailable on this replica's connection.
	if err != nil {
		t.Fatalf("replica %s JetStream: %v", name, err)
	}
	nc := &messaging.NATSClient{Conn: conn, JS: js}
	baseStore := store.NewPostgresStore(pool)
	invalidator := &phase1ReplicaInvalidator{}
	cached := store.NewCachedStoreWithAppRuntimeInvalidator(baseStore, nc, invalidator)
	validator := auth.NewTokenValidator(cached)
	localCache := sandbox.NewLocalObjectCache(cached)
	invalidator.tokens.Store(validator)
	invalidator.objects.Store(localCache)

	// Mirror cmd/engine/cmd/start.go subscriptions for cross-replica service disable fanout.
	subscribePhase1ServiceInvalidations(t, conn, localCache)

	fanout := apptokeninvalidation.NewFanoutInvalidator(validator, sandbox.MCPSessionTokenInvalidator{})
	revoker, err := apptokeninvalidation.NewService(cached, fanout, apptokeninvalidation.NewPublisher(nc))
	// Abort if the real token revocation service cannot initialize.
	if err != nil {
		t.Fatalf("replica %s NewService: %v", name, err)
	}
	worker, err := apptokeninvalidation.StartWorker(js, fanout)
	// Abort if this replica cannot subscribe to JetStream token invalidations.
	if err != nil {
		t.Fatalf("replica %s StartWorker: %v", name, err)
	}
	t.Cleanup(worker.Stop)

	server := NewEngineGRPCServer(cached, nil, masterKey, configRepo, nc, validator, nil)
	// Defer worker manager lookup until teardown so callers like Phase 4 can configure admission first.
	t.Cleanup(func() { server.capabilityWorkerManager().Close() })

	return e2eReplicaCore{
		cached:       cached,
		validator:    validator,
		cache:        localCache,
		natsClient:   nc,
		tokenRevoker: revoker,
		worker:       worker,
		server:       server,
	}
}

// newPhase1Replica builds one complete Engine runtime replica connected to the
// shared Postgres pool and embedded NATS server URL.
func newPhase1Replica(
	t *testing.T,
	name string,
	pool *pgxpool.Pool,
	configRepo store.ConfigRepository,
	natsURL string,
	masterKey []byte,
	sandboxMu *sync.Mutex,
) *phase1EngineReplica {
	t.Helper()
	core := newE2EReplicaCore(t, name, pool, configRepo, natsURL, masterKey)
	appCfg := &config.Config{}
	router := chi.NewRouter()
	MountAppExecutionRoute(router, core.server)

	return &phase1EngineReplica{
		name:         name,
		store:        core.cached,
		validator:    core.validator,
		cache:        core.cache,
		natsClient:   core.natsClient,
		tokenRevoker: core.tokenRevoker,
		worker:       core.worker,
		server:       core.server,
		router:       router,
		sandboxMu:    sandboxMu,
		appCfg:       appCfg,
	}
}

// subscribePhase1ServiceSubject subscribes one replica to a wildcard workspace-service
// invalidation subject and invokes apply only for valid non-nil service UUIDs.
func subscribePhase1ServiceSubject(t *testing.T, conn *nats.Conn, subject string, apply func(uuid.UUID)) {
	t.Helper()
	sub, err := conn.Subscribe(subject, func(msg *nats.Msg) {
		parts := strings.Split(msg.Subject, ".")
		// Ignore malformed subjects rather than mutating unrelated service entries.
		if len(parts) != 5 {
			return
		}
		serviceID, parseErr := uuid.Parse(parts[4])
		// Apply only valid non-nil service UUIDs matching production handling.
		if parseErr == nil && serviceID != uuid.Nil {
			apply(serviceID)
		}
	})
	// Fail setup immediately if the peer invalidation subscription fails.
	if err != nil {
		t.Fatalf("subscribe %s: %v", subject, err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
}

// subscribePhase1ServiceInvalidations wires peer workspace-service removal and
// re-enablement events on this replica's NATS connection.
func subscribePhase1ServiceInvalidations(t *testing.T, conn *nats.Conn, localCache *sandbox.LocalObjectCache) {
	t.Helper()
	subscribePhase1ServiceSubject(t, conn, "engine.cache.invalidate.workspace_service.>", localCache.MarkServiceDisabled)
	subscribePhase1ServiceSubject(t, conn, "engine.cache.invalidate.workspace_service_enabled.>", localCache.ClearServiceDisabled)
	// Flush ensures both peer subscriptions are registered on the broker before mutations run.
	if err := conn.Flush(); err != nil {
		t.Fatalf("flush NATS subscriptions: %v", err)
	}
}

// phase1FakeProvider counts HTTP hits per "METHOD /path" on a local httptest server.
type phase1FakeProvider struct {
	server *httptest.Server
	mu     sync.Mutex
	counts map[string]int64
}

// newPhase1FakeProvider starts an httptest server returning deterministic JSON payloads
// while recording exact request method and path counts.
func newPhase1FakeProvider(t *testing.T, handler func(r *http.Request) any) *phase1FakeProvider {
	t.Helper()
	fp := &phase1FakeProvider{counts: make(map[string]int64)}
	fp.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fp.mu.Lock()
		fp.counts[r.Method+" "+r.URL.Path]++
		fp.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(handler(r))
	}))
	t.Cleanup(fp.server.Close)
	return fp
}

// count returns the exact number of HTTP requests observed for method and path.
func (fp *phase1FakeProvider) count(method, path string) int64 {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return fp.counts[method+" "+path]
}

// newPhase1BearerToken generates a fresh random app execution token and its SHA-256 hex digest.
func newPhase1BearerToken(t *testing.T, prefix string) (string, string) {
	t.Helper()
	var buf [24]byte
	// Fail fast if CSPRNG entropy cannot be read for synthetic credentials.
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	raw := prefix + "_" + hex.EncodeToString(buf[:])
	return raw, auth.HashToken(raw)
}

// buildPhase1JiraSlackManifest constructs a Manifest v2 document with exported
// jira.getIssue, escalate, and readOnly entries while keeping slack.postMessage private.
func buildPhase1JiraSlackManifest(
	t *testing.T,
	jiraSvcID, jiraVerID, jiraGetEpID uuid.UUID,
	slackSvcID, slackVerID, slackPostEpID uuid.UUID,
) json.RawMessage {
	t.Helper()
	digest := func(tag byte) string { return "sha256:" + strings.Repeat(fmt.Sprintf("%x", tag), 64)[:64] }
	doc := map[string]any{
		"schemaVersion": 2,
		"app": map[string]any{
			"name":             "incident-escalator",
			"version":          "1.0.0",
			"sourceSetDigest":  digest(1),
			"compilerRevision": "compiler-v2.0.0",
			"ownerRef":         "team:incident-ops",
		},
		"services": []any{
			map[string]any{
				"localId":          "svc_jira",
				"serviceKey":       "jira",
				"serviceId":        jiraSvcID.String(),
				"serviceVersionId": jiraVerID.String(),
				"contractDigest":   digest(2),
				"authPolicy":       map[string]any{"mode": "none"},
			},
			map[string]any{
				"localId":          "svc_slack",
				"serviceKey":       "slack",
				"serviceId":        slackSvcID.String(),
				"serviceVersionId": slackVerID.String(),
				"contractDigest":   digest(3),
				"authPolicy":       map[string]any{"mode": "none"},
			},
		},
		"operations": []any{
			map[string]any{
				"id":               "op_jira_get_issue",
				"serviceLocalId":   "svc_jira",
				"service":          "jira",
				"operation":        "getIssue",
				"stableKey":        "rest:GET:/issue",
				"serviceId":        jiraSvcID.String(),
				"serviceVersionId": jiraVerID.String(),
				"endpointId":       jiraGetEpID.String(),
				"protocol":         "http",
				"contractDigest":   digest(4),
			},
			map[string]any{
				"id":               "op_slack_post_message",
				"serviceLocalId":   "svc_slack",
				"service":          "slack",
				"operation":        "postMessage",
				"stableKey":        "rest:POST:/chat.postMessage",
				"serviceId":        slackSvcID.String(),
				"serviceVersionId": slackVerID.String(),
				"endpointId":       slackPostEpID.String(),
				"protocol":         "http",
				"contractDigest":   digest(5),
			},
		},
		"apps": []any{},
		"entries": []any{
			map[string]any{
				"id":                     "entry_jira_get_issue",
				"kind":                   "native",
				"nativeOperationId":      "op_jira_get_issue",
				"inputSchema":            map[string]any{"type": "object"},
				"outputSchema":           map[string]any{"type": "object"},
				"idempotency":            "on",
				"directOperationIds":     []string{"op_jira_get_issue"},
				"transitiveOperationIds": []string{"op_jira_get_issue"},
				"calledAppExports":       []string{},
				"approvedEntryCalls":     []string{},
				"sourceSpan":             map[string]any{"file": "src/incident.ts", "line": 10, "column": 1},
			},
			map[string]any{
				"id":                     "entry_slack_post",
				"kind":                   "function",
				"handlerId":              "h_slack_post",
				"inputSchema":            map[string]any{"type": "object"},
				"outputSchema":           map[string]any{"type": "object"},
				"idempotency":            "on",
				"directOperationIds":     []string{"op_slack_post_message"},
				"transitiveOperationIds": []string{"op_slack_post_message"},
				"calledAppExports":       []string{},
				"approvedEntryCalls":     []string{},
				"sourceSpan":             map[string]any{"file": "src/incident.ts", "line": 22, "column": 1},
			},
			map[string]any{
				"id":                     "entry_escalate",
				"kind":                   "function",
				"handlerId":              "h_escalate",
				"inputSchema":            map[string]any{"type": "object"},
				"outputSchema":           map[string]any{"type": "object"},
				"idempotency":            "on",
				"directOperationIds":     []string{"op_jira_get_issue"},
				"transitiveOperationIds": []string{"op_jira_get_issue", "op_slack_post_message"},
				"calledAppExports":       []string{},
				"approvedEntryCalls":     []string{"entry_slack_post"},
				"sourceSpan":             map[string]any{"file": "src/incident.ts", "line": 35, "column": 1},
			},
			map[string]any{
				"id":                     "entry_read_only",
				"kind":                   "function",
				"handlerId":              "h_read_only",
				"inputSchema":            map[string]any{"type": "object"},
				"outputSchema":           map[string]any{"type": "object"},
				"idempotency":            "on",
				"directOperationIds":     []string{"op_jira_get_issue"},
				"transitiveOperationIds": []string{"op_jira_get_issue"},
				"calledAppExports":       []string{},
				"approvedEntryCalls":     []string{},
				"sourceSpan":             map[string]any{"file": "src/incident.ts", "line": 48, "column": 1},
			},
		},
		"exports": map[string]string{
			"jira.getIssue": "entry_jira_get_issue",
			"escalate":      "entry_escalate",
			"readOnly":      "entry_read_only",
		},
		"triggers":  []any{},
		"lifecycle": []any{},
		"delivery": map[string]any{
			"rest":                 true,
			"publicContractDigest": digest(9),
		},
	}
	raw, err := json.Marshal(doc)
	// Abort setup if the manifest fixture fails serialization.
	if err != nil {
		t.Fatalf("marshal v2 manifest: %v", err)
	}
	return raw
}

// phase1TestBundleJS implements the v2 guest bundle exposing exact Manifest v2 entry IDs
// (entry_escalate, entry_read_only, entry_jira_get_issue) calling __fusedHost.fetch.
const phase1TestBundleJS = `globalThis.FusedExecutionManifest = { schemaVersion: 2 };
async function phase1Dispatch(args) {
  const input = args && args.input ? args.input : args;
  const mode = input && input.mode ? input.mode : "readOnly";
  if (mode === "escalate") {
    const issue = JSON.parse(await __fusedHost.fetch(JSON.stringify({
      service: "jira",
      operation: "getIssue",
      input: { issueKey: input.issueKey || "OPS-1" },
      selector: { environment: "", endUserRef: "", authType: "", authName: "", resourceId: "" }
    })));
    const posted = JSON.parse(await __fusedHost.fetch(JSON.stringify({
      service: "slack",
      operation: "postMessage",
      input: { channel: input.channel || "alerts", text: "Escalated " + (issue.key || "OPS-1") },
      selector: { environment: "", endUserRef: "", authType: "", authName: "", resourceId: "" }
    })));
    return { issue, posted };
  }
  if (mode === "forgeSlack") {
    const posted = JSON.parse(await __fusedHost.fetch(JSON.stringify({
      service: "slack",
      operation: "postMessage",
      input: { channel: "alerts", text: "Forged" },
      selector: { environment: "", endUserRef: "", authType: "", authName: "", resourceId: "" }
    })));
    return { posted };
  }
  const issue = JSON.parse(await __fusedHost.fetch(JSON.stringify({
    service: "jira",
    operation: "getIssue",
    input: { issueKey: input.issueKey || "OPS-1" },
    selector: { environment: "", endUserRef: "", authType: "", authName: "", resourceId: "" }
  })));
  return { issue };
}
const phase1Entry = {
  input: { parse(v) { return v; } },
  output: { parse(v) { return v; } },
  execute: phase1Dispatch
};
globalThis.FusedUnifiedApp = {
  name: "incident-router",
  version: "1.0.0",
  entries: {
    entry_escalate: phase1Entry,
    entry_read_only: phase1Entry,
    entry_jira_get_issue: phase1Entry
  },
  exports: {
    "escalate": "entry_escalate",
    "readOnly": "entry_read_only",
    "jira.getIssue": "entry_jira_get_issue"
  }
};`

// preparePhase1ApplyParams creates a pending config plan, acquires its apply lease,
// and wires live OperationGrantCheck with SealUnifiedAppApprovalRecord.
func preparePhase1ApplyParams(
	t *testing.T,
	ctx context.Context,
	configRepo store.ConfigRepository,
	accountID, actorSubjectID, ownerTeamID uuid.UUID,
	bucketID uuid.UUID,
	bucketName string,
	selections json.RawMessage,
	manifestRaw json.RawMessage,
	parsedManifest *UnifiedAppManifestV2,
	reqs []store.OperationGrantRequirement,
	configKey, appName, version, sourceHash, tokenHash string,
	approvalRevision int64,
) store.ApplyAppConfigPlanParams {
	t.Helper()
	requiredPerms, err := accesscontrol.MarshalRequiredPermissions([]accesscontrol.Requirement{{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID},
	}})
	// Abort setup if required permissions cannot serialize for the synthetic plan.
	if err != nil {
		t.Fatalf("MarshalRequiredPermissions: %v", err)
	}
	plan, err := configRepo.CreateConfigPlan(ctx, store.CreateConfigPlanParams{
		ConfigKey:           configKey,
		ConfigType:          store.ConfigTypeUnifiedApp,
		OwnerTeamID:         &ownerTeamID,
		SourceHash:          sourceHash,
		BaseGeneration:      0,
		Actions:             json.RawMessage(`[]`),
		DesiredState:        json.RawMessage(`{}`),
		ResolvedPayload:     json.RawMessage(`{}`),
		Blockers:            json.RawMessage(`[]`),
		Warnings:            json.RawMessage(`[]`),
		RequiredPermissions: requiredPerms,
		CreatedBy:           accountID,
	})
	// Abort setup if the pending config plan cannot be persisted.
	if err != nil {
		t.Fatalf("CreateConfigPlan: %v", err)
	}
	lease, err := configRepo.ReserveConfigPlanApply(ctx, plan.ID, plan.Revision)
	// Abort setup if the apply lease cannot be acquired for the plan.
	if err != nil {
		t.Fatalf("ReserveConfigPlanApply: %v", err)
	}
	manifestDigest, err := CanonicalManifestV2Digest(manifestRaw)
	// Abort setup if the v2 manifest fails canonical digest computation.
	if err != nil {
		t.Fatalf("CanonicalManifestV2Digest: %v", err)
	}
	bundleDigest := store.UnifiedAppBundleDigest([]byte(phase1TestBundleJS))
	appID := uuid.New()
	return store.ApplyAppConfigPlanParams{
		Plan: store.ApplyConfigPlanParams{
			State: store.UpsertConfigStateParams{
				ConfigKey:        configKey,
				ConfigType:       store.ConfigTypeUnifiedApp,
				SourceHash:       sourceHash,
				DesiredState:     json.RawMessage(`{}`),
				ManagedResources: json.RawMessage(`{}`),
				LatestResourceID: &appID,
				UpdatedBy:        accountID,
			},
			PlanID:           plan.ID,
			BaseGeneration:   plan.BaseGeneration,
			ExpectedRevision: plan.Revision,
			ApplyLeaseID:     lease.ID,
		},
		Scope: store.AppRuntime{
			AppID:              appID,
			AccountID:          accountID,
			OwnerTeamID:        ownerTeamID,
			BucketID:           bucketID,
			Kind:               store.AppKindUnifiedApp,
			Name:               appName,
			Version:            version,
			BundleDigest:       bundleDigest,
			ScopeSchemaVersion: models.AppScopeSchemaVersion,
			Selections:         selections,
		},
		AuthorizedBucketName: bucketName,
		TokenHash:            tokenHash,
		TokenName:            "default",
		TokenPolicy:          store.AppTokenPolicy{AllowAll: true},
		TargetLanguage:       "typescript",
		ExecutionBundle: &store.UnifiedAppBundle{
			AppID:      appID,
			SourceHash: sourceHash,
			BundleJS:   phase1TestBundleJS,
			Manifest:   manifestRaw,
		},
		OperationGrantCheck: &store.OperationGrantApplyInput{
			ActorSubjectID:   actorSubjectID,
			Requirements:     reqs,
			ManifestDigest:   manifestDigest,
			ApprovalRevision: approvalRevision,
			SealApproval: func(checkResult *store.OperationGrantCheckResult, ownerTeam, ownerSubject *uuid.UUID) (json.RawMessage, string, error) {
				ownerType := "subject"
				ownerID := ""
				// Match the locked plan owner returned by ApplyAppConfigPlan.
				if ownerTeam != nil {
					ownerType = "team"
					ownerID = ownerTeam.String()
				} else if ownerSubject != nil {
					ownerID = ownerSubject.String()
				}
				grants := make([]UnifiedAppApprovalGrant, 0, len(checkResult.AuditEntries))
				for _, entry := range checkResult.AuditEntries {
					grantID := ""
					// Preserve the exact grant UUID when authorization relied on a narrow operation grant.
					if entry.GrantID != nil {
						grantID = entry.GrantID.String()
					}
					grants = append(grants, UnifiedAppApprovalGrant{
						EntryID:            entry.EntryID,
						OperationID:        entry.OperationID,
						ServiceID:          entry.ServiceID.String(),
						StableOperationKey: entry.StableOperationKey,
						GrantSource:        entry.GrantSource,
						GrantID:            grantID,
					})
				}
				return SealUnifiedAppApprovalRecord(UnifiedAppApprovalRecord{
					SchemaVersion:    UnifiedAppManifestV2SchemaVersion,
					ManifestDigest:   manifestDigest,
					BundleDigest:     bundleDigest,
					SourceSetDigest:  parsedManifest.App.SourceSetDigest,
					LockDigest:       parsedManifest.Delivery.PublicContractDigest,
					CompilerRevision: parsedManifest.App.CompilerRevision,
					OwnerType:        ownerType,
					OwnerID:          ownerID,
					ApprovalRevision: int(checkResult.ApprovalRevision),
					Grants:           grants,
				})
			},
		},
	}
}

// seedTestServiceWithEndpoints persists a workspace service row and an immutable contract
// snapshot with one or more endpoints, activating version 1.0.0 when actorSubjectID is non-nil.
func seedTestServiceWithEndpoints(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	baseStore store.Store,
	slug, name, baseURL string,
	actorSubjectID uuid.UUID,
	endpoints []fusedobject.Endpoint,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	serviceID, versionID := uuid.New(), uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_services (service_id, service_slug, service_name)
		VALUES ($1, $2, $3)
	`, serviceID, slug, name)
	// Abort setup if the workspace service row cannot be created.
	if err != nil {
		t.Fatalf("insert workspace service %s: %v", slug, err)
	}
	snapshotStore, ok := baseStore.(store.ServiceContractSnapshotStore)
	// Require snapshot persistence because execution must never fall back to a Registry.
	if !ok {
		t.Fatal("postgres store does not implement ServiceContractSnapshotStore")
	}
	_, err = snapshotStore.UpsertServiceContractSnapshot(ctx, store.ServiceContractSnapshot{
		ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
		ServiceID:                 serviceID,
		ServiceVersionID:          versionID,
		Version:                   "1.0.0",
		Revision:                  1,
		SourceHash:                "sha256:" + strings.Repeat("a", 64),
		ServiceMetadata: fusedobject.ServiceMetadata{
			ID:               serviceID,
			ServiceVersionID: versionID,
			Name:             name,
			BaseURL:          baseURL,
		},
		Endpoints: endpoints,
	})
	// Abort setup if the immutable service snapshot cannot be persisted.
	if err != nil {
		t.Fatalf("upsert service contract snapshot %s: %v", slug, err)
	}
	// Activate version 1.0.0 immediately only when an actor subject ID is supplied; callers
	// testing visibility transitions pass uuid.Nil and enable the version explicitly.
	if actorSubjectID != uuid.Nil {
		if err := baseStore.EnableWorkspaceServiceVersion(ctx, serviceID, "1.0.0", versionID, actorSubjectID); err != nil {
			t.Fatalf("EnableWorkspaceServiceVersion %s: %v", slug, err)
		}
	}
	return serviceID, versionID
}

// seedPhase1Service delegates single-endpoint anonymous service seeding to seedTestServiceWithEndpoints
// without activating the version so Phase 1 tests keep explicit control over enablement timing.
func seedPhase1Service(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	baseStore store.Store,
	slug, name, baseURL string,
	endpoint fusedobject.Endpoint,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	return seedTestServiceWithEndpoints(t, ctx, pool, baseStore, slug, name, baseURL, uuid.Nil, []fusedobject.Endpoint{endpoint})
}

// newPhase1DisposableDatabase creates a uniquely named Postgres database derived
// from baseDSN and registers forced teardown so each E2E run starts completely isolated.
func newPhase1DisposableDatabase(t *testing.T, baseDSN string) string {
	t.Helper()
	parsed, err := url.Parse(baseDSN)
	// Abort early when DATABASE_URL cannot be parsed into a valid Postgres URL.
	if err != nil {
		t.Fatalf("parse DATABASE_URL: %v", err)
	}
	var suffix [6]byte
	// Fail fast if CSPRNG entropy is unavailable for generating a unique DB name.
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatalf("rand.Read for disposable DB suffix: %v", err)
	}
	dbName := "fused_fac_p1e2e_" + hex.EncodeToString(suffix[:])
	setupCtx, setupCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer setupCancel()
	adminConn, err := pgx.Connect(setupCtx, baseDSN)
	// Abort if the base Postgres endpoint cannot be reached to provision isolation.
	if err != nil {
		t.Fatalf("connect base DATABASE_URL for disposable DB: %v", err)
	}
	defer adminConn.Close(setupCtx)
	// Create an isolated database so workspace bootstrap never collides with prior runs.
	if _, err := adminConn.Exec(setupCtx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
		t.Fatalf("create disposable database %s: %v", dbName, err)
	}
	// Register drop before pool creation so LIFO cleanup closes the pool before dropping.
	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer dropCancel()
		dropConn, dropErr := pgx.Connect(dropCtx, baseDSN)
		// Report teardown connection errors without masking the primary test failure.
		if dropErr != nil {
			t.Errorf("connect base DATABASE_URL to drop %s: %v", dbName, dropErr)
			return
		}
		defer dropConn.Close(dropCtx)
		// WITH (FORCE) terminates any lingering pool sessions before removing the DB.
		if _, dropErr = dropConn.Exec(dropCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)"); dropErr != nil {
			t.Errorf("drop disposable database %s: %v", dbName, dropErr)
		}
	})
	isolated := *parsed
	isolated.Path = "/" + dbName
	return isolated.String()
}

// waitForCondition polls check at 15ms intervals until it returns true or timeout elapses,
// centralizing deadline-bounded waits for asynchronous NATS and JetStream fanout.
func waitForCondition(timeout time.Duration, check func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		// Exit on the first successful probe to keep async convergence assertions fast.
		if check() {
			return true
		}
		time.Sleep(15 * time.Millisecond)
	}
	return check()
}

// waitForPhase1HTTPStatus polls replica requests until wantStatus is observed or deadline expires,
// used for asynchronous JetStream and NATS fanout assertions.
func waitForPhase1HTTPStatus(t *testing.T, r *phase1EngineReplica, familyID uuid.UUID, token string, body map[string]any, wantStatus int) *httptest.ResponseRecorder {
	t.Helper()
	var last *httptest.ResponseRecorder
	waitForCondition(3*time.Second, func() bool {
		last = r.invoke(t, familyID, token, body)
		return last.Code == wantStatus
	})
	return last
}

// assertPhase1RunOutcome decodes a Unified App capabilityExecutionEnvelope and asserts
// HTTP 200 plus the exact execution status and optional error code/message.
func assertPhase1RunOutcome(t *testing.T, label string, rec *httptest.ResponseRecorder, wantStatus, wantErrCode, wantErrMsg string) {
	t.Helper()
	var envelope struct {
		Status string `json:"status"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	// Unified App runs always return a structured JSON envelope over HTTP 200.
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status=%d want 200 body=%s", label, rec.Code, rec.Body.String())
	}
	// Reject malformed or non-JSON bodies immediately so downstream field checks report real contract drift.
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("%s: decode execution envelope (body=%s): %v", label, rec.Body.String(), err)
	}
	// Verify logical execution status because HTTP 200 alone covers both succeeded and failed runs.
	if envelope.Status != wantStatus {
		t.Fatalf("%s: envelope status=%q want %q body=%s", label, envelope.Status, wantStatus, rec.Body.String())
	}
	// For expected failures, pin both canonical error code and message to detect silent contract drift.
	if wantErrCode != "" {
		if envelope.Error == nil || envelope.Error.Code != wantErrCode || envelope.Error.Message != wantErrMsg {
			t.Fatalf("%s: envelope error=%#v want code=%q message=%q body=%s", label, envelope.Error, wantErrCode, wantErrMsg, rec.Body.String())
		}
	} else if envelope.Error != nil {
		// Ensure successful envelopes never carry an unexpected error object.
		t.Fatalf("%s: unexpected envelope error=%#v body=%s", label, envelope.Error, rec.Body.String())
	}
}

// TestFusedAsCodePhase1E2E exercises real Postgres, embedded NATS JetStream, two
// Engine runtime replicas, fake Jira/Slack HTTP providers, and a Manifest v2 bundle
// end-to-end across publication, isolation, hot-path RBAC avoidance, and revocation.
func TestFusedAsCodePhase1E2E(t *testing.T) {
	baseDSN := os.Getenv("DATABASE_URL")
	// Real Postgres integration is opt-in when DATABASE_URL is absent.
	if baseDSN == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Explicit DB-backed E2E runs must execute the real confined worker rather than skipping silently.
	if !sandbox.IsCapabilityWorkerAvailable(ctx) {
		t.Fatal("confined capability worker unavailable for Phase 1 E2E test")
	}

	// Provision a fresh isolated database so workspace bootstrap and RBAC checks never see leftover state.
	dsn := newPhase1DisposableDatabase(t, baseDSN)

	// Run production schema initialization via db.InitEnginePostgres first.
	initPool, err := db.InitEnginePostgres(ctx, dsn)
	// Abort immediately if Engine schema initialization fails.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	initPool.Close()

	// Open the working pool with our RBAC SQL tracer attached so every statement is counted.
	tracer := &phase1RBACQueryTracer{}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	// Abort if DATABASE_URL cannot be parsed into a pgxpool config.
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig: %v", err)
	}
	poolCfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	// Abort if the traced Postgres pool cannot be opened.
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	// Register pool close before row-cleanup callbacks so LIFO teardown deletes rows before closing connections.
	t.Cleanup(pool.Close)

	natsURL := newPhase1EmbeddedJetStream(t)
	masterKey := bytes.Repeat([]byte{9}, 32)
	var sandboxMu sync.Mutex

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	grantRepo := baseStore.(store.OperationGrantRepository)
	grantChecker := baseStore.(store.OperationGrantChecker)
	teamRepo := baseStore.(store.TeamRepository)

	replicaA := newPhase1Replica(t, "replica-a", pool, configRepo, natsURL, masterKey, &sandboxMu)
	replicaB := newPhase1Replica(t, "replica-b", pool, configRepo, natsURL, masterKey, &sandboxMu)

	// Start fake local Jira and Slack HTTP providers counting every received request.
	jira := newPhase1FakeProvider(t, func(r *http.Request) any {
		return map[string]any{"key": r.URL.Query().Get("issueKey"), "summary": "Outage in eu-west"}
	})
	slack := newPhase1FakeProvider(t, func(r *http.Request) any {
		return map[string]any{"ok": true, "ts": "1700000000.0001"}
	})

	jiraEpID, slackEpID := uuid.New(), uuid.New()
	jiraSvcID, jiraVerID := seedPhase1Service(t, ctx, pool, baseStore, "jira-"+uuid.NewString()[:8], "Jira", jira.server.URL, fusedobject.Endpoint{
		ID: jiraEpID, Name: "getIssue", Method: http.MethodGet, Path: "/issue", NormalizedPath: "/issue", StableKey: "rest:GET:/issue",
		Parameters:           fusedobject.Parameters{{Name: "issueKey", In: "query", Required: false, Type: "string"}},
		SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
	})
	slackSvcID, slackVerID := seedPhase1Service(t, ctx, pool, baseStore, "slack-"+uuid.NewString()[:8], "Slack", slack.server.URL, fusedobject.Endpoint{
		ID: slackEpID, Name: "postMessage", Method: http.MethodPost, Path: "/chat.postMessage", NormalizedPath: "/chat.postMessage", StableKey: "rest:POST:/chat.postMessage",
		Parameters: fusedobject.Parameters{
			{Name: "channel", In: "body", Required: false, Type: "string"},
			{Name: "text", In: "body", Required: false, Type: "string"},
		},
		SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
	})

	// Bootstrap an isolated account, admin owner, active owner team, and non-owner builder actor.
	accountID := uuid.New()
	// Abort if the fresh isolated workspace cannot bind to the test account ID.
	if _, err := baseStore.BootstrapWorkspace(ctx, accountID, "Phase 1 E2E Workspace"); err != nil {
		t.Fatalf("BootstrapWorkspace: %v", err)
	}
	bootstrapRepo, ok := baseStore.(accesscontrol.BootstrapRepository)
	// Require bootstrap repository support to seed the isolated owner credential.
	if !ok {
		t.Fatal("postgres store does not implement accesscontrol.BootstrapRepository")
	}
	owner, err := accesscontrol.BootstrapOwner(ctx, bootstrapRepo, accountID, "fsk_e2e_"+uuid.NewString()[:8])
	// Abort if workspace owner bootstrap fails.
	if err != nil {
		t.Fatalf("BootstrapOwner: %v", err)
	}
	adminActor := store.MutationActor{SubjectID: owner.SubjectID, CredentialID: owner.CredentialID, TraceID: "trace-e2e-" + uuid.NewString()[:8]}
	createdTeam, err := teamRepo.CreateTeam(ctx, store.TeamMutation{Name: "Incident Ops", Slug: "incident-ops-" + uuid.NewString()[:8], Actor: adminActor})
	// Abort if the owner team cannot be persisted.
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	teamID := createdTeam.Team.ID

	actorSubjectID := uuid.New()
	// Seed a distinct non-owner subject so narrow-grant checks cannot inherit owner privileges.
	if _, err := pool.Exec(ctx, `INSERT INTO fused_subjects (id, kind, display_name, status) VALUES ($1, 'user', 'Builder Actor', 'active')`, actorSubjectID); err != nil {
		t.Fatalf("insert builder actor subject: %v", err)
	}

	bucket, err := baseStore.CreateBucket(ctx, "e2e-bucket-"+uuid.NewString()[:8], false)
	// Abort if the credential bucket cannot be persisted.
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}

	manifestRaw := buildPhase1JiraSlackManifest(t, jiraSvcID, jiraVerID, jiraEpID, slackSvcID, slackVerID, slackEpID)
	parsedManifest, reqs, isV2, err := extractManifestV2OperationGrantRequirements(manifestRaw)
	// Require strict Manifest v2 extraction before running grant checks.
	if err != nil || !isV2 || parsedManifest == nil || len(reqs) == 0 {
		t.Fatalf("extractManifestV2OperationGrantRequirements: isV2=%v reqs=%d err=%v", isV2, len(reqs), err)
	}
	selectionsRaw, err := json.Marshal([]models.SDKSelection{
		{
			ServiceID: jiraSvcID, ServiceVersionID: jiraVerID, SchemaVersion: models.AppSelectionSchemaVersion,
			EndpointIDs: []uuid.UUID{jiraEpID}, OperationNames: []string{"getIssue"},
		},
		{
			ServiceID: slackSvcID, ServiceVersionID: slackVerID, SchemaVersion: models.AppSelectionSchemaVersion,
			EndpointIDs: []uuid.UUID{slackEpID}, OperationNames: []string{"postMessage"},
		},
	})
	// Abort if versioned app selections fail serialization.
	if err != nil {
		t.Fatalf("marshal selections: %v", err)
	}

	// Register deterministic bounded row cleanup while the pool remains open (LIFO runs before pool.Close).
	var publishedAppID, publishedFamilyID uuid.UUID
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		// Remove app-scoped child rows only when publication succeeded.
		if publishedAppID != uuid.Nil {
			_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_unified_app_results WHERE app_id = $1`, publishedAppID)
			_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_app_entry_grants WHERE app_id = $1`, publishedAppID)
			_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_unified_app_bundles WHERE app_id = $1`, publishedAppID)
			_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_apps WHERE app_id = $1`, publishedAppID)
		}
		// Remove family-scoped tokens and parent family only when publication created one.
		if publishedFamilyID != uuid.Nil {
			_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_app_tokens WHERE app_family_id = $1`, publishedFamilyID)
			_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_app_families WHERE app_family_id = $1`, publishedFamilyID)
		}
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_operation_grants WHERE account_id = $1`, accountID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_service_contract_snapshots WHERE service_version_id IN ($1, $2)`, jiraVerID, slackVerID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_workspace_services WHERE service_id IN ($1, $2)`, jiraSvcID, slackSvcID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_teams WHERE id = $1`, teamID)
	})

	// -------------------------------------------------------------------------
	// Scenario 1: Narrow grant publication (zero service.consume role binding)
	// -------------------------------------------------------------------------
	var roleBindingCount int
	// Scope the RBAC check strictly to this test's team and builder actor so unrelated bindings never interfere.
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM fused_role_bindings
		WHERE (subject_type = 'team' AND subject_id = $1)
		   OR (subject_type = 'subject' AND subject_id = $2)
	`, teamID, actorSubjectID).Scan(&roleBindingCount); err != nil {
		t.Fatalf("count scoped role bindings: %v", err)
	}
	// Guarantee neither team nor builder actor possesses wildcard service.consume or other role authority.
	if roleBindingCount != 0 {
		t.Fatalf("expected 0 role bindings on team/actor, got %d", roleBindingCount)
	}

	actorJiraGrant, _, err := grantRepo.GrantOperationAccess(ctx, adminActor, store.OperationGrantInput{
		AccountID: accountID, SubjectID: &actorSubjectID, ServiceID: jiraSvcID,
		ServiceVersionID: &jiraVerID, StableOperationKey: "rest:GET:/issue",
	})
	// Abort if Jira narrow grant for actor fails.
	if err != nil {
		t.Fatalf("GrantOperationAccess(actor, jira): %v", err)
	}
	// Grant Slack solely as a narrow operation grant to preserve zero role-binding isolation.
	if _, _, err := grantRepo.GrantOperationAccess(ctx, adminActor, store.OperationGrantInput{
		AccountID: accountID, SubjectID: &actorSubjectID, ServiceID: slackSvcID,
		ServiceVersionID: &slackVerID, StableOperationKey: "rest:POST:/chat.postMessage",
	}); err != nil {
		t.Fatalf("GrantOperationAccess(actor, slack): %v", err)
	}
	teamJiraGrant, _, err := grantRepo.GrantOperationAccess(ctx, adminActor, store.OperationGrantInput{
		AccountID: accountID, TeamID: &teamID, ServiceID: jiraSvcID,
		ServiceVersionID: &jiraVerID, StableOperationKey: "rest:GET:/issue",
	})
	// Abort if Jira narrow grant for owner team fails.
	if err != nil {
		t.Fatalf("GrantOperationAccess(team, jira): %v", err)
	}
	teamSlackGrant, _, err := grantRepo.GrantOperationAccess(ctx, adminActor, store.OperationGrantInput{
		AccountID: accountID, TeamID: &teamID, ServiceID: slackSvcID,
		ServiceVersionID: &slackVerID, StableOperationKey: "rest:POST:/chat.postMessage",
	})
	// Abort if Slack narrow grant for owner team fails.
	if err != nil {
		t.Fatalf("GrantOperationAccess(team, slack): %v", err)
	}

	checkRes, err := grantChecker.CheckOperationGrants(ctx, accountID, actorSubjectID, &teamID, nil, reqs)
	// Narrow operation grants alone must satisfy plan-time check without service.consume.
	if err != nil || !checkRes.Allowed {
		t.Fatalf("CheckOperationGrants(narrow) = (%#v, %v), want Allowed=true", checkRes, err)
	}

	// Verify an ungranted operation (jira rest:PUT:/issue) fails with structured attribution.
	ungrantedReqs := append(append([]store.OperationGrantRequirement(nil), reqs...), store.OperationGrantRequirement{
		EntryID: "entry_escalate", OperationID: "op_jira_update_issue",
		ServiceID: jiraSvcID, ServiceVersionID: &jiraVerID,
		StableOperationKey: "rest:PUT:/issue", SourceSpan: "src/incident.ts:39:5",
	})
	deniedCheck, err := grantChecker.CheckOperationGrants(ctx, accountID, actorSubjectID, &teamID, nil, ungrantedReqs)
	// Ungranted operations must be denied with explicit missing attribution.
	if err != nil || deniedCheck.Allowed || len(deniedCheck.Missing) == 0 {
		t.Fatalf("expected denial for ungranted PUT /issue, got (%#v, %v)", deniedCheck, err)
	}
	errRec := httptest.NewRecorder()
	writeSDKConfigError(errRec, newOperationGrantDeniedError(deniedCheck.Missing))
	// Envelope must return 403 and preserve every required diagnostic field.
	if errRec.Code != http.StatusForbidden {
		t.Fatalf("operation_grant_denied status = %d, want 403 body=%s", errRec.Code, errRec.Body.String())
	}
	for _, want := range []string{"operation_grant_denied", "entry_escalate", "op_jira_update_issue", jiraSvcID.String(), "rest:PUT:/issue", "src/incident.ts:39:5"} {
		// Verify each attribution field survives serialization into the error envelope.
		if !strings.Contains(errRec.Body.String(), want) {
			t.Fatalf("expected error envelope to contain %q, got %s", want, errRec.Body.String())
		}
	}

	// Publish the valid v2 app atomically via ApplyAppConfigPlan with sealed approval.
	_, defaultTokenHash := newPhase1BearerToken(t, "ftok_default")
	okParams := preparePhase1ApplyParams(
		t, ctx, configRepo, accountID, actorSubjectID, teamID, bucket.ID, bucket.Name,
		selectionsRaw, manifestRaw, parsedManifest, reqs,
		"unified_app:incident-escalator", "incident-escalator", "1.0.0", "sha256:"+strings.Repeat("c", 64),
		defaultTokenHash, teamSlackGrant.CreatedRevision,
	)
	applyRes, err := configRepo.ApplyAppConfigPlan(ctx, okParams)
	// Apply must commit using solely narrow operation grants and persist approval metadata.
	if err != nil {
		t.Fatalf("ApplyAppConfigPlan(ok): %v", err)
	}
	publishedAppID = applyRes.AppID
	publishedFamilyID = applyRes.AppFamilyID

	committedBundle, err := baseStore.(store.UnifiedAppBundleStore).GetUnifiedAppBundle(ctx, publishedAppID)
	// Confirm sealed approval record and digest persisted atomically with the bundle.
	if err != nil || len(committedBundle.ApprovalRecord) == 0 || committedBundle.ApprovalDigest == "" {
		t.Fatalf("expected sealed approval on committed bundle, got bundle=%#v err=%v", committedBundle, err)
	}
	expectedManifestDigest, err := CanonicalManifestV2Digest(manifestRaw)
	// Abort if the fixture manifest fails canonical digest verification.
	if err != nil {
		t.Fatalf("CanonicalManifestV2Digest(verify): %v", err)
	}
	expectedBundleDigest := store.UnifiedAppBundleDigest([]byte(phase1TestBundleJS))
	// Re-verify canonical digest equality and artifact bindings through the production seal verifier.
	if err := store.VerifyUnifiedAppApprovalDigest(committedBundle.ApprovalRecord, committedBundle.ApprovalDigest); err != nil {
		t.Fatalf("VerifyUnifiedAppApprovalDigest: %v", err)
	}
	verifiedApproval, err := VerifyUnifiedAppApprovalRecord(committedBundle.ApprovalRecord, committedBundle.ApprovalDigest, expectedBundleDigest, expectedManifestDigest)
	// Approval metadata must bind tightly to the committed bundle, manifest, owner team, and narrow grant count.
	if err != nil || verifiedApproval.OwnerType != "team" || verifiedApproval.OwnerID != teamID.String() || len(verifiedApproval.Grants) != len(reqs) {
		t.Fatalf("VerifyUnifiedAppApprovalRecord = (%#v, %v), want valid team=%s grants=%d", verifiedApproval, err, teamID, len(reqs))
	}
	var entryGrantCount int
	// Verify every narrow operation grant persisted in fused_app_entry_grants rather than role fallback.
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_app_entry_grants WHERE app_id = $1 AND grant_source = $2`, publishedAppID, store.GrantSourceOperationGrant).Scan(&entryGrantCount); err != nil {
		t.Fatalf("count fused_app_entry_grants: %v", err)
	}
	// Every entry requirement must have an immutable narrow operation_grant audit row.
	if entryGrantCount != len(reqs) {
		t.Fatalf("expected %d narrow fused_app_entry_grants rows, got %d", len(reqs), entryGrantCount)
	}

	// -------------------------------------------------------------------------
	// Scenario 2: Concurrent revoke between plan and apply aborts atomically
	// -------------------------------------------------------------------------
	_, raceTokenHash := newPhase1BearerToken(t, "ftok_race")
	raceParams := preparePhase1ApplyParams(
		t, ctx, configRepo, accountID, actorSubjectID, teamID, bucket.ID, bucket.Name,
		selectionsRaw, manifestRaw, parsedManifest, reqs,
		"unified_app:incident-race", "incident-race", "1.0.0", "sha256:"+strings.Repeat("d", 64),
		raceTokenHash, teamSlackGrant.CreatedRevision,
	)
	// Simulate concurrent revocation of the actor's Jira grant before apply runs.
	if _, _, err := grantRepo.RevokeOperationAccess(ctx, adminActor, actorJiraGrant.GrantID); err != nil {
		t.Fatalf("RevokeOperationAccess(actor, jira): %v", err)
	}
	_, raceErr := configRepo.ApplyAppConfigPlan(ctx, raceParams)
	// verifyAndSealOperationGrantsTx checks live grant allowance before revision skew, so sequential revoke must return ErrOperationGrantDenied.
	if !errors.Is(raceErr, store.ErrOperationGrantDenied) {
		t.Fatalf("expected ErrOperationGrantDenied after actor Jira grant revoke, got %v", raceErr)
	}
	var leakedApps int
	// Confirm the aborted transaction did not leave a partial app row behind.
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_apps WHERE app_id = $1`, raceParams.Scope.AppID).Scan(&leakedApps); err != nil {
		t.Fatalf("count leaked fused_apps: %v", err)
	}
	// Rollback must leave zero leaked rows in fused_apps.
	if leakedApps != 0 {
		t.Fatalf("expected 0 leaked fused_apps rows after aborted apply, got %d", leakedApps)
	}
	racePlan, err := configRepo.GetConfigPlan(ctx, raceParams.Plan.PlanID)
	// Aborted plan must stay pending rather than transitioning to applied.
	if err != nil || racePlan.Status != store.ConfigPlanStatusPending {
		t.Fatalf("expected aborted plan pending, got %#v err=%v", racePlan, err)
	}

	// -------------------------------------------------------------------------
	// Scenario 3: Per-entry isolation & private operation blocking
	// -------------------------------------------------------------------------
	escalateToken, escalateHash := newPhase1BearerToken(t, "ftok_escalate")
	// Issue a restricted token scoped strictly to the escalate public export.
	if _, err := baseStore.CreateAppToken(ctx, store.AppTokenIssue{
		ID: uuid.New(), AppFamilyID: publishedFamilyID, TokenHash: escalateHash, Name: "escalate-only",
		BindingMode: store.AppTokenBindingDynamic,
		Policy:      store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"escalate"}},
	}); err != nil {
		t.Fatalf("CreateAppToken(escalate): %v", err)
	}
	readOnlyToken, readOnlyHash := newPhase1BearerToken(t, "ftok_readonly")
	// Issue a restricted token scoped strictly to read-only public exports.
	if _, err := baseStore.CreateAppToken(ctx, store.AppTokenIssue{
		ID: uuid.New(), AppFamilyID: publishedFamilyID, TokenHash: readOnlyHash, Name: "readonly-only",
		BindingMode: store.AppTokenBindingDynamic,
		Policy:      store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"jira.getIssue", "readOnly"}},
	}); err != nil {
		t.Fatalf("CreateAppToken(readOnly): %v", err)
	}

	// escalate-only token CAN invoke escalate (hits both Jira and Slack).
	rec := replicaA.invoke(t, publishedFamilyID, escalateToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"mode": "escalate", "issueKey": "OPS-1", "channel": "alerts"},
	})
	assertPhase1RunOutcome(t, "escalate", rec, "succeeded", "", "")
	// Confirm both Jira and Slack providers were reached exactly once by escalate.
	if jira.count(http.MethodGet, "/issue") != 1 || slack.count(http.MethodPost, "/chat.postMessage") != 1 {
		t.Fatalf("escalate provider counts: jira=%d slack=%d, want 1/1", jira.count(http.MethodGet, "/issue"), slack.count(http.MethodPost, "/chat.postMessage"))
	}

	// escalate-only token CANNOT invoke even exported jira.getIssue.
	rec = replicaA.invoke(t, publishedFamilyID, escalateToken, map[string]any{
		"operation": "jira.getIssue",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-2"},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("escalate-only calling jira.getIssue status = %d, want 403 body=%s", rec.Code, rec.Body.String())
	}

	// readOnly token CANNOT invoke escalate.
	rec = replicaA.invoke(t, publishedFamilyID, readOnlyToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"mode": "escalate", "issueKey": "OPS-3"},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("readOnly calling escalate status = %d, want 403 body=%s", rec.Code, rec.Body.String())
	}

	// Direct REST call to private slack.postMessage or private entry ID fails closed with 404.
	slackBefore := slack.count(http.MethodPost, "/chat.postMessage")
	for _, hidden := range []string{"slack.postMessage", "postMessage", "entry_slack_post"} {
		rec = replicaA.invoke(t, publishedFamilyID, escalateToken, map[string]any{
			"operation": hidden,
			"input":     map[string]any{},
		})
		// Private operations must never leak via REST fallback.
		if rec.Code != http.StatusNotFound {
			t.Fatalf("direct call to private %q status = %d, want 404 body=%s", hidden, rec.Code, rec.Body.String())
		}
	}
	// Guard against private export leakage via REST fallback to the fake Slack server.
	if slack.count(http.MethodPost, "/chat.postMessage") != slackBefore {
		t.Fatalf("private REST calls unexpectedly reached Slack")
	}

	// Attempting to invoke slack.postMessage from inside readOnly fails closed with an error status and zero Slack hits.
	rec = replicaA.invoke(t, publishedFamilyID, readOnlyToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "forgeSlack"},
	})
	// Forged host fetch must fail closed inside the worker envelope before reaching Slack.
	assertPhase1RunOutcome(t, "readOnly forgeSlack", rec, "failed", "execution_failed", "workspace operation failed")
	// Confirm zero outbound Slack requests escaped the forged fetch guard.
	if slack.count(http.MethodPost, "/chat.postMessage") != slackBefore {
		t.Fatalf("readOnly forgeSlack unexpectedly reached Slack: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Forged low-level binding check via readOnly entry's entryBindingsForID cannot invoke slack.postMessage.
	readOnlyPins, err := entryBindingsForID(parsedManifest, "entry_read_only")
	// Require pinned bindings for entry_read_only before testing forged-binding denial.
	if err != nil {
		t.Fatalf("entryBindingsForID(entry_read_only): %v", err)
	}
	slackBinding := sandbox.ExactOperationBinding{
		ServiceID: jiraSvcID, ServiceVersionID: jiraVerID, EndpointID: slackEpID, EndpointName: "postMessage",
	}
	slackExact := sandbox.ExactOperationBinding{
		ServiceID: slackSvcID, ServiceVersionID: slackVerID, EndpointID: slackEpID, EndpointName: "postMessage",
	}
	// Scope process-global sandbox bindings and SDK connection inside a closure for guaranteed defer cleanup.
	func() {
		sandboxMu.Lock()
		defer sandboxMu.Unlock()
		sandbox.InitSandbox(chi.NewRouter(), replicaA.natsClient, replicaA.appCfg, replicaA.cache, replicaA.validator, nil, nil, nil, nil, nil, "", nil)
		// Load app scope metadata into Replica A before resolving exact physical bindings.
		if err := replicaA.cache.ConnectSDK(ctx, publishedAppID.String()); err != nil {
			t.Fatalf("ConnectSDK for forged binding check: %v", err)
		}
		defer replicaA.cache.DisconnectSDK(publishedAppID.String())
		resolvedSlack, err := sandbox.ResolveExactPhysicalOperations(ctx, replicaA.cache, publishedAppID, []sandbox.ExactOperationBinding{slackExact})
		// Require exact resolution before proving invocation authorization rejects it.
		if err != nil || len(resolvedSlack) != 1 {
			t.Fatalf("ResolveExactPhysicalOperations(slack): len=%d err=%v", len(resolvedSlack), err)
		}
		unifiedID := auth.RuntimeIdentity{
			AccountID: accountID, AppFamilyID: publishedFamilyID, AppID: publishedAppID, Kind: store.AppKindUnifiedApp,
			TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"readOnly"}},
		}
		readOnlyInv := sandbox.InternalEntryInvocation{
			EntryID: "entry_read_only", PublicPath: "readOnly", AllowedOperationPins: readOnlyPins,
		}
		// Verify forged pin check fails closed both directly and through ExecuteResolvedPhysicalJSON.
		if readOnlyInv.AllowsBinding(slackBinding) || readOnlyInv.AllowsBinding(slackExact) {
			t.Fatal("readOnly entry pins unexpectedly allowed slack.postMessage")
		}
		_, forgedErr := sandbox.ExecuteResolvedPhysicalJSON(
			sandbox.WithInternalEntryInvocation(ctx, readOnlyInv),
			engine.NewDispatcher(), unifiedID, resolvedSlack[0],
			sandbox.PhysicalExecutionRequest{Params: map[string]any{}},
		)
		// Low-level physical dispatch must reject slack.postMessage under readOnly's entry invocation.
		if !errors.Is(forgedErr, sandbox.ErrPhysicalOperationNotAllowed) {
			t.Fatalf("forged slack binding error = %v, want ErrPhysicalOperationNotAllowed", forgedErr)
		}
		// Direct ExecuteResolvedPhysicalJSON without InternalEntryInvocation for a Unified App must fail closed.
		_, noInvErr := sandbox.ExecuteResolvedPhysicalJSON(
			ctx, engine.NewDispatcher(), unifiedID, resolvedSlack[0],
			sandbox.PhysicalExecutionRequest{Params: map[string]any{}},
		)
		if !errors.Is(noInvErr, sandbox.ErrPhysicalOperationNotAllowed) {
			t.Fatalf("direct ExecuteResolvedPhysicalJSON without invocation error = %v, want ErrPhysicalOperationNotAllowed", noInvErr)
		}
		// Direct EngineStreamExecuteFunc (engineExecuteCore) without InternalEntryInvocation must fail closed.
		coreErr := sandbox.EngineStreamExecuteFunc(ctx, publishedAppID.String(), readOnlyToken, "postMessage", map[string]any{}, nil, "", engine.NewBufferStream())
		if !errors.Is(coreErr, sandbox.ErrPhysicalOperationNotAllowed) {
			t.Fatalf("direct engineExecuteCore without invocation error = %v, want ErrPhysicalOperationNotAllowed", coreErr)
		}
	}()
	// Confirm none of the forged or direct physical dispatch attempts reached Slack.
	if slack.count(http.MethodPost, "/chat.postMessage") != slackBefore {
		t.Fatalf("forged/direct physical calls unexpectedly reached Slack")
	}

	// -------------------------------------------------------------------------
	// Scenario 4: Zero hot-path team-RBAC Postgres queries across both replicas
	// -------------------------------------------------------------------------
	// Warm both Replica A and Replica B token/runtime/object caches first.
	warmA := replicaA.invoke(t, publishedFamilyID, escalateToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"mode": "escalate", "issueKey": "OPS-WARM-A"},
	})
	warmB := replicaB.invoke(t, publishedFamilyID, readOnlyToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-WARM-B"},
	})
	// Both replicas must warm successfully before measuring hot-path SQL counts.
	assertPhase1RunOutcome(t, "warmA", warmA, "succeeded", "", "")
	assertPhase1RunOutcome(t, "warmB", warmB, "succeeded", "", "")

	tracer.reset()
	liveA := replicaA.invoke(t, publishedFamilyID, escalateToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"mode": "escalate", "issueKey": "OPS-HOT-A"},
	})
	liveB := replicaB.invoke(t, publishedFamilyID, readOnlyToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-HOT-B"},
	})
	// Measured warm requests must succeed so zero RBAC queries cannot be masked by early errors.
	assertPhase1RunOutcome(t, "liveA", liveA, "succeeded", "", "")
	assertPhase1RunOutcome(t, "liveB", liveB, "succeeded", "", "")
	rbCount, ogCount, egCount, stmts := tracer.snapshot()
	// Assert zero SQL queries touched any RBAC or operation-grant table during warm execution.
	if rbCount != 0 || ogCount != 0 || egCount != 0 {
		t.Fatalf("hot-path leaked RBAC queries: role_bindings=%d operation_grants=%d app_entry_grants=%d stmts=%v", rbCount, ogCount, egCount, stmts)
	}

	// -------------------------------------------------------------------------
	// Scenario 5: Grant revocation vs live traffic kill switches
	// -------------------------------------------------------------------------
	// 5a. Revoking team's fused_operation_grants blocks NEW plans, NOT the running version.
	if _, _, err := grantRepo.RevokeOperationAccess(ctx, adminActor, teamJiraGrant.GrantID); err != nil {
		t.Fatalf("RevokeOperationAccess(team, jira): %v", err)
	}
	postRevokeCheck, err := grantChecker.CheckOperationGrants(ctx, accountID, actorSubjectID, &teamID, nil, reqs)
	// New plan checks must fail once the owner team's grant is revoked.
	if err != nil || postRevokeCheck.Allowed {
		t.Fatalf("expected new CheckOperationGrants to fail after team revoke, got (%#v, %v)", postRevokeCheck, err)
	}
	stillLiveA := replicaA.invoke(t, publishedFamilyID, escalateToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"mode": "escalate", "issueKey": "OPS-AFTER-GRANT-REVOKE"},
	})
	stillLiveB := replicaB.invoke(t, publishedFamilyID, readOnlyToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-AFTER-GRANT-REVOKE-B"},
	})
	// Already-approved running version must continue serving live traffic after grant revoke.
	assertPhase1RunOutcome(t, "stillLiveA", stillLiveA, "succeeded", "", "")
	assertPhase1RunOutcome(t, "stillLiveB", stillLiveB, "succeeded", "", "")

	// 5b. Revoke escalateToken via Replica A -> BOTH Replica A (sync) and Replica B (JetStream) reject immediately.
	// Warm Replica B with escalateToken so fanout eviction is strictly proven.
	warmEscB := replicaB.invoke(t, publishedFamilyID, escalateToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"mode": "escalate", "issueKey": "OPS-PRE-TOKEN-REVOKE"},
	})
	assertPhase1RunOutcome(t, "warmEscB", warmEscB, "succeeded", "", "")
	// Abort if revoking escalate-only via Replica A fails to persist or publish.
	if _, err := replicaA.tokenRevoker.RevokeAppToken(ctx, publishedFamilyID, "escalate-only"); err != nil {
		t.Fatalf("RevokeAppToken(escalate-only): %v", err)
	}
	// Replica A must reject synchronously on the very next call.
	if revA := replicaA.invoke(t, publishedFamilyID, escalateToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"mode": "escalate", "issueKey": "OPS-REVOKED-A"},
	}); revA.Code != http.StatusUnauthorized {
		t.Fatalf("Replica A accepted revoked token: status=%d body=%s", revA.Code, revA.Body.String())
	}
	// Replica B must reject via JetStream invalidation fanout.
	if revB := waitForPhase1HTTPStatus(t, replicaB, publishedFamilyID, escalateToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"mode": "escalate", "issueKey": "OPS-REVOKED-B"},
	}, http.StatusUnauthorized); revB.Code != http.StatusUnauthorized {
		t.Fatalf("Replica B accepted revoked token after JetStream fanout: status=%d body=%s", revB.Code, revB.Body.String())
	}

	// 5c. Verify CachedTokenValidator bounded TTL fallback and local epoch invalidation when publish is skipped.
	// Use a generous warmup window so Replica B caches the identity before expiry on slower CI hosts.
	shortExpiry := time.Now().UTC().Add(1500 * time.Millisecond)
	shortToken, shortHash := newPhase1BearerToken(t, "ftok_short")
	// Persist a short-lived token to prove cache eviction is bounded even without pub/sub.
	if _, err := baseStore.CreateAppToken(ctx, store.AppTokenIssue{
		ID: uuid.New(), AppFamilyID: publishedFamilyID, TokenHash: shortHash, Name: "short-ttl",
		BindingMode: store.AppTokenBindingDynamic,
		Policy:      store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"readOnly"}, ExpiresAt: &shortExpiry},
	}); err != nil {
		t.Fatalf("CreateAppToken(short-ttl): %v", err)
	}
	// Confirm Replica B caches the short-TTL identity while it is still valid.
	warmShort := replicaB.invoke(t, publishedFamilyID, shortToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-SHORT-WARM"},
	})
	assertPhase1RunOutcome(t, "warmShort", warmShort, "succeeded", "", "")
	// Delete token row directly in Postgres without publishing any NATS invalidation.
	if _, err := pool.Exec(ctx, `DELETE FROM fused_app_tokens WHERE token_hash = $1`, shortHash); err != nil {
		t.Fatalf("direct delete short-ttl token: %v", err)
	}
	// Sleep only for the remaining TTL plus a small clock margin rather than a brittle fixed duration.
	if remaining := time.Until(shortExpiry) + 100*time.Millisecond; remaining > 0 {
		time.Sleep(remaining)
	}
	// After bounded expiry passes, Replica B must reject without relying on pub/sub.
	if expShort := replicaB.invoke(t, publishedFamilyID, shortToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-SHORT-EXPIRED"},
	}); expShort.Code != http.StatusUnauthorized {
		t.Fatalf("short-ttl token survived past TTL without publish: status=%d body=%s", expShort.Code, expShort.Body.String())
	}

	// Prove local invalidation epoch blocks stale cache reuse immediately even when publish is skipped.
	skipPubToken, skipPubHash := newPhase1BearerToken(t, "ftok_skip_pub")
	skipPubMeta, err := baseStore.CreateAppToken(ctx, store.AppTokenIssue{
		ID: uuid.New(), AppFamilyID: publishedFamilyID, TokenHash: skipPubHash, Name: "skip-pub",
		BindingMode: store.AppTokenBindingDynamic,
		Policy:      store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"readOnly"}},
	})
	// Abort if synthetic token creation fails.
	if err != nil {
		t.Fatalf("CreateAppToken(skip-pub): %v", err)
	}
	// Warm Replica A so the subsequent rejection proves local epoch invalidation evicted the cached entry.
	warmSkip := replicaA.invoke(t, publishedFamilyID, skipPubToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-SKIP-WARM"},
	})
	assertPhase1RunOutcome(t, "warmSkip", warmSkip, "succeeded", "", "")
	// Delete the token directly without NATS publication to isolate local invalidation behavior.
	if _, err := pool.Exec(ctx, `DELETE FROM fused_app_tokens WHERE token_hash = $1`, skipPubHash); err != nil {
		t.Fatalf("direct delete skip-pub token: %v", err)
	}
	replicaA.validator.InvalidateToken(skipPubMeta.ID)
	// Local epoch bump must block stale cache reuse immediately on the next request.
	if blocked := replicaA.invoke(t, publishedFamilyID, skipPubToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-SKIP-BLOCKED"},
	}); blocked.Code != http.StatusUnauthorized {
		t.Fatalf("local InvalidateToken failed to block deleted token: status=%d body=%s", blocked.Code, blocked.Body.String())
	}

	// 5d. RemoveWorkspaceService disables Jira immediately on Replica A (sync) and Replica B (NATS).
	jiraBeforeDisable := jira.count(http.MethodGet, "/issue")
	if err := replicaA.store.RemoveWorkspaceService(ctx, jiraSvcID); err != nil {
		t.Fatalf("RemoveWorkspaceService(jira): %v", err)
	}
	// Replica A must immediately mark Jira disabled and reject live invocations.
	if !replicaA.cache.IsServiceDisabled(jiraSvcID) {
		t.Fatal("expected Replica A cache to mark Jira disabled synchronously")
	}
	disabledA := replicaA.invoke(t, publishedFamilyID, readOnlyToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-DISABLED-A"},
	})
	// Execution depending on a removed workspace service must fail closed with runtime_unavailable.
	assertPhase1RunOutcome(t, "disabledA", disabledA, "failed", "runtime_unavailable", "unified app runtime is unavailable")
	// Wait via shared polling helper for peer NATS notification to mark Jira disabled on Replica B.
	if !waitForCondition(3*time.Second, func() bool { return replicaB.cache.IsServiceDisabled(jiraSvcID) }) {
		t.Fatal("expected Replica B cache to mark Jira disabled via NATS fanout")
	}
	disabledB := replicaB.invoke(t, publishedFamilyID, readOnlyToken, map[string]any{
		"operation": "readOnly",
		"input":     map[string]any{"mode": "readOnly", "issueKey": "OPS-DISABLED-B"},
	})
	// Peer replica must likewise reject execution with the exact runtime_unavailable contract.
	assertPhase1RunOutcome(t, "disabledB", disabledB, "failed", "runtime_unavailable", "unified app runtime is unavailable")
	// Zero outbound Jira HTTP calls may occur after workspace service removal.
	if got := jira.count(http.MethodGet, "/issue"); got != jiraBeforeDisable {
		t.Fatalf("Jira received %d unexpected requests after removal", got-jiraBeforeDisable)
	}
	// Also confirm direct ConnectSDK fails with store.ErrServiceDeleted once marked disabled.
	if err := replicaA.cache.ConnectSDK(ctx, publishedAppID.String()); !errors.Is(err, store.ErrServiceDeleted) {
		t.Fatalf("ConnectSDK after Jira removal = %v, want ErrServiceDeleted", err)
	}
}
