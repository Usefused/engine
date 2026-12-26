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
	"github.com/Usefused/engine/internal/engine/worker"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// phase4EngineReplica wraps one independent HTTP Engine replica backed by its own
// cached store, token validator, NATS JetStream connection, and invalidation worker.
type phase4EngineReplica struct {
	name         string
	cached       store.Store
	validator    *auth.CachedTokenValidator
	cache        *sandbox.LocalObjectCache
	natsClient   *messaging.NATSClient
	tokenRevoker *apptokeninvalidation.Service
	worker       *apptokeninvalidation.Worker
	server       *EngineGRPCServer
	httpServer   *httptest.Server
	client       *http.Client
}

// newPhase4Replica constructs an independent HTTP Engine replica connected to the shared
// Postgres pool and embedded NATS JetStream server, matching control_routes.go wiring.
func newPhase4Replica(
	t *testing.T,
	name string,
	pool *pgxpool.Pool,
	configRepo store.ConfigRepository,
	natsURL string,
	masterKey []byte,
	ownerAPIKey string,
	ownerActor accesscontrol.Actor,
	ownerRev int,
	maxConcurrency int,
) *phase4EngineReplica {
	t.Helper()
	core := newE2EReplicaCore(t, name, pool, configRepo, natsURL, masterKey)
	execServer := core.server
	// Size QuickJS admission generously so 100-way concurrent race winners execute cleanly without starvation.
	if err := execServer.ConfigureUnifiedAppAdmission(config.UnifiedAppAdmissionConfig{
		MaxWorkerConcurrency: maxConcurrency,
		MaxConcurrency:       maxConcurrency,
		QueueCapacity:        128,
		QueueTimeoutSeconds:  30,
	}); err != nil {
		t.Fatalf("replica %s ConfigureUnifiedAppAdmission: %v", name, err)
	}

	root := chi.NewRouter()
	// Runtime execution and rerun routes authenticate solely via app execution bearer tokens.
	MountAppExecutionRoute(root, execServer)
	MountUnifiedAppRoutes(root, execServer)
	root.Group(func(mgmt chi.Router) {
		mgmt.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Enforce management API key authentication matching control-plane API boundaries.
				if r.Header.Get("X-API-Key") != ownerAPIKey && r.Header.Get("Authorization") != "Bearer "+ownerAPIKey {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				ctxWithAuth := ContextWithAuthorizedPlanRevision(accesscontrol.ContextWithActor(r.Context(), ownerActor), ownerRev)
				next.ServeHTTP(w, r.WithContext(ctxWithAuth))
			})
		})
		// Match cmd/engine/cmd/control_routes.go and workspace_handlers.go route wiring.
		mgmt.Post("/apps/{family_id}/requests/{request_id}/reconcile", UnifiedAppRequestReconcileHandler(core.cached))
		mgmt.Post("/workspace/app-tokens", GenerateAppTokenHandler(core.cached))
		mgmt.Post("/workspace/app-tokens/rotate", RotateAppTokenHandler(core.cached, core.tokenRevoker))
		mgmt.Delete("/workspace/app-tokens", RevokeAppTokenHandler(core.tokenRevoker))
		MountConfigRoutes(mgmt, configRepo, core.cached, nil, nil, nil, masterKey, "")
	})

	httpSrv := httptest.NewServer(root)
	t.Cleanup(httpSrv.Close)

	return &phase4EngineReplica{
		name:         name,
		cached:       core.cached,
		validator:    core.validator,
		cache:        core.cache,
		natsClient:   core.natsClient,
		tokenRevoker: core.tokenRevoker,
		worker:       core.worker,
		server:       execServer,
		httpServer:   httpSrv,
		client:       httpSrv.Client(),
	}
}

// phase4JiraServer mocks Jira GET /issue with configurable oversized responses and attempt counting.
type phase4JiraServer struct {
	server    *httptest.Server
	attempts  atomic.Int64
	oversized atomic.Bool
}

// newPhase4JiraServer starts a fake Jira server counting every GET /issue request.
func newPhase4JiraServer(t *testing.T) *phase4JiraServer {
	t.Helper()
	rec := &phase4JiraServer{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Serve only the pinned /issue route so unexpected provider traffic fails loudly.
		if r.Method == http.MethodGet && r.URL.Path == "/issue" {
			rec.attempts.Add(1)
			// Emit a >16 MiB valid JSON payload when exercising the oversized replay guard.
			if rec.oversized.Load() {
				padding := strings.Repeat("x", store.MaxAppRequestResponseBytes+1024)
				_, _ = w.Write([]byte(`{"key":"BIG","summary":"` + padding + `"}`))
				return
			}
			issueKey := r.URL.Query().Get("issueKey")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key":     issueKey,
				"summary": "Phase 4 outage",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

// phase4SlackServer mocks Slack POST /chat.postMessage with programmable failure,
// gating (for waiter cancellation), and fail-after-accept (for unresolved fences) modes.
type phase4SlackServer struct {
	server *httptest.Server

	mu         sync.Mutex
	messages   []map[string]any
	statusCode int
	// Optional gate signaling the winner entered Slack and waiting for release.
	gateStarted chan struct{}
	gateRelease chan struct{}
	gateOnce    sync.Once
}

// newPhase4SlackServer starts a controllable fake Slack backend counting every POST attempt.
func newPhase4SlackServer(t *testing.T) *phase4SlackServer {
	t.Helper()
	rec := &phase4SlackServer{statusCode: http.StatusOK}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Record every postMessage hit regardless of simulated response status.
		if r.Method == http.MethodPost && r.URL.Path == "/chat.postMessage" {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			rec.mu.Lock()
			rec.messages = append(rec.messages, payload)
			code := rec.statusCode
			started := rec.gateStarted
			release := rec.gateRelease
			rec.mu.Unlock()

			// Optionally pause the winner inside Slack so duplicate waiters can cancel mid-flight.
			if started != nil && release != nil {
				rec.gateOnce.Do(func() { close(started) })
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			// Simulate provider acceptance followed by an ambiguous 503/504 upstream failure.
			if code != http.StatusOK {
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"ok":false,"error":"upstream_ambiguous"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": fmt.Sprintf("1700000000.%04d", rec.count())})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

// reset clears recorded Slack messages and restores default 200 OK non-gated behavior.
func (s *phase4SlackServer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = nil
	s.statusCode = http.StatusOK
	s.gateStarted = nil
	s.gateRelease = nil
	s.gateOnce = sync.Once{}
}

// setStatus configures the HTTP status returned after recording each incoming Slack post.
func (s *phase4SlackServer) setStatus(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusCode = code
}

// armGate installs a one-shot pause gate so tests can cancel duplicate waiters while the winner runs.
func (s *phase4SlackServer) armGate() (started <-chan struct{}, release chan<- struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := make(chan struct{})
	rel := make(chan struct{})
	s.gateStarted = st
	s.gateRelease = rel
	s.gateOnce = sync.Once{}
	return st, rel
}

// count returns the total number of Slack POST /chat.postMessage requests received.
func (s *phase4SlackServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.messages)
}

// snapshot returns a copy of all recorded Slack payloads for assertion inspection.
func (s *phase4SlackServer) snapshot() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, len(s.messages))
	copy(out, s.messages)
	return out
}

// doPhase4Exec invokes POST /v1/apps/{family_id}/executions with custom headers and caller context.
func doPhase4Exec(
	ctx context.Context,
	client *http.Client,
	engineURL string,
	familyID string,
	bearer string,
	headers map[string]string,
	body any,
) (int, http.Header, []byte, error) {
	raw, err := json.Marshal(body)
	// Return serialization failures explicitly to caller assertions.
	if err != nil {
		return 0, nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, engineURL+"/v1/apps/"+familyID+"/executions", bytes.NewReader(raw))
	// Return request construction errors directly.
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Attach execution bearer auth when provided.
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	// Surface transport or cancellation errors directly for waiter-cancellation assertions.
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, readErr := buf.ReadFrom(resp.Body)
	return resp.StatusCode, resp.Header.Clone(), buf.Bytes(), readErr
}

// planAndApplyPhase4App delegates plan/apply to planAndApplyPhase3App, enforces HTTP 200,
// and returns the typed identifiers required by Phase 4 execution assertions.
func planAndApplyPhase4App(t *testing.T, replica *phase4EngineReplica, apiKey, entryPath, source string) (familyID, appID, execToken string) {
	t.Helper()
	applyStatus, applyResp, applyBody := planAndApplyPhase3App(t, replica.client, replica.httpServer.URL, apiKey, entryPath, source)
	// Abort immediately if applying the planned version fails.
	if applyStatus != http.StatusOK {
		t.Fatalf("apply %s status=%d body=%s", entryPath, applyStatus, string(applyBody))
	}
	familyID, _ = applyResp["app_family_id"].(string)
	appID, _ = applyResp["app_id"].(string)
	execToken, _ = applyResp["execution_token"].(string)
	// Require both durable identifiers so subsequent promotion and routing calls cannot proceed with blanks.
	if familyID == "" || appID == "" {
		t.Fatalf("apply %s response missing app_family_id or app_id: %s", entryPath, string(applyBody))
	}
	return familyID, appID, execToken
}

// promotePhase4App promotes appID to serve active traffic using optimistic concurrency on expectedActiveAppID.
func promotePhase4App(t *testing.T, replica *phase4EngineReplica, apiKey, appID, expectedActiveAppID string) {
	t.Helper()
	status, body := doTestJSON(t, replica.client, http.MethodPost, replica.httpServer.URL+"/apps/"+appID+"/promote", apiKey, "", map[string]any{
		"expected_active_app_id": expectedActiveAppID,
	})
	// Abort immediately if version promotion fails.
	if status != http.StatusOK {
		t.Fatalf("promote %s status=%d body=%s", appID, status, string(body))
	}
}

// phase4ErrorCode extracts error.code from a standard Engine REST error JSON envelope.
func phase4ErrorCode(body []byte) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	return env.Error.Code
}

// phase4ExecEnvelope captures fields asserted across concurrent races, replays, and promotions.
type phase4ExecEnvelope struct {
	Operation   string          `json:"operation"`
	ExecutionID string          `json:"executionId"`
	AppFamilyID string          `json:"appFamilyId"`
	Version     string          `json:"version"`
	Status      string          `json:"status"`
	Output      json.RawMessage `json:"output"`
	ReadHandle  string          `json:"readHandle"`
	Error       *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// decodePhase4Envelope parses an execution response JSON envelope and fails on malformed bodies.
func decodePhase4Envelope(t *testing.T, body []byte) phase4ExecEnvelope {
	t.Helper()
	var env phase4ExecEnvelope
	// Fail immediately on malformed JSON so downstream field checks never inspect zero-value envelopes.
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode execution envelope: %v (%s)", err, string(body))
	}
	return env
}

// phase4TrafficTarget captures active-version lookup methods needed so test store wrappers
// pass bearer admission checks and exercise the app-request fence directly.
type phase4TrafficTarget interface {
	UnifiedAppTrafficTarget(context.Context, uuid.UUID) (uuid.UUID, error)
	IsUnifiedAppTrafficTarget(context.Context, uuid.UUID) (bool, error)
}

// phase4TrafficTargetForwarder embeds store.Store and forwards traffic-target lookups so
// missing- and broken-AppRequestStore wrappers share one forwarding implementation.
type phase4TrafficTargetForwarder struct {
	store.Store
	target phase4TrafficTarget
}

// UnifiedAppTrafficTarget delegates traffic resolution so requests reach app-request fencing.
func (f *phase4TrafficTargetForwarder) UnifiedAppTrafficTarget(ctx context.Context, familyID uuid.UUID) (uuid.UUID, error) {
	return f.target.UnifiedAppTrafficTarget(ctx, familyID)
}

// IsUnifiedAppTrafficTarget delegates active-version admission checks so requests reach app-request fencing.
func (f *phase4TrafficTargetForwarder) IsUnifiedAppTrafficTarget(ctx context.Context, appID uuid.UUID) (bool, error) {
	return f.target.IsUnifiedAppTrafficTarget(ctx, appID)
}

// phase4MissingAppRequestStore hides AppRequestStore behind a plain store.Store interface
// (while forwarding traffic-target lookups so auth reaches the fence) to prove 503 fail-closed.
type phase4MissingAppRequestStore struct {
	phase4TrafficTargetForwarder
}

// phase4BrokenAppRequestStore implements store.AppRequestStore but fails every lookup
// to verify runtime storage outages fail closed without dispatching provider traffic.
type phase4BrokenAppRequestStore struct {
	phase4TrafficTargetForwarder
	delegate store.AppRequestStore
}

// ReserveAppRequest rejects reservation during the simulated outage.
func (b *phase4BrokenAppRequestStore) ReserveAppRequest(context.Context, store.AppRequest, *store.ExecutionResult) (*store.AppRequest, bool, error) {
	return nil, false, errors.New("simulated app_request outage")
}

// MarkAppRequestRunning rejects state transitions during the simulated outage.
func (b *phase4BrokenAppRequestStore) MarkAppRequestRunning(context.Context, uuid.UUID) error {
	return errors.New("simulated app_request outage")
}

// CompleteAppRequest rejects completion writes during the simulated outage.
func (b *phase4BrokenAppRequestStore) CompleteAppRequest(context.Context, uuid.UUID, string, int, json.RawMessage, string, string, time.Duration) error {
	return errors.New("simulated app_request outage")
}

// MarkAppRequestUnresolved rejects unresolved fence writes during the simulated outage.
func (b *phase4BrokenAppRequestStore) MarkAppRequestUnresolved(context.Context, uuid.UUID, string, string) error {
	return errors.New("simulated app_request outage")
}

// GetAppRequestByIdentity always fails so request admission fails closed with 503.
func (b *phase4BrokenAppRequestStore) GetAppRequestByIdentity(context.Context, store.AppRequestIdentity) (*store.AppRequest, error) {
	return nil, errors.New("simulated app_request lookup outage")
}

// GetAppRequestByID delegates to simulate only identity lookup outages where needed.
func (b *phase4BrokenAppRequestStore) GetAppRequestByID(ctx context.Context, a, f, r uuid.UUID) (*store.AppRequest, error) {
	return b.delegate.GetAppRequestByID(ctx, a, f, r)
}

// ReconcileAppRequest delegates untouched to the underlying store.
func (b *phase4BrokenAppRequestStore) ReconcileAppRequest(ctx context.Context, p store.AppRequestReconcileParams) (*store.AppRequest, error) {
	return b.delegate.ReconcileAppRequest(ctx, p)
}

// IssueExecutionReadHandle delegates untouched to the underlying store.
func (b *phase4BrokenAppRequestStore) IssueExecutionReadHandle(ctx context.Context, a, f, e, p uuid.UUID, h string, ttl time.Duration) error {
	return b.delegate.IssueExecutionReadHandle(ctx, a, f, e, p, h, ttl)
}

// LookupExecutionReadHandle delegates untouched to the underlying store.
func (b *phase4BrokenAppRequestStore) LookupExecutionReadHandle(ctx context.Context, a, f, e, p uuid.UUID, h string) (*store.ExecutionReadHandle, error) {
	return b.delegate.LookupExecutionReadHandle(ctx, a, f, e, p, h)
}

// DeleteExpiredAppRequests delegates untouched to the underlying store.
func (b *phase4BrokenAppRequestStore) DeleteExpiredAppRequests(ctx context.Context, before time.Time, limit int) (int64, error) {
	return b.delegate.DeleteExpiredAppRequests(ctx, before, limit)
}

// DeleteExpiredExecutionReadHandles delegates untouched to the underlying store.
func (b *phase4BrokenAppRequestStore) DeleteExpiredExecutionReadHandles(ctx context.Context, before time.Time, limit int) (int64, error) {
	return b.delegate.DeleteExpiredExecutionReadHandles(ctx, before, limit)
}

// buildPhase4SupportV1Source renders the primary v1 Support App exercising default "on",
// "required", "off", native jira.getIssue, and step-recoverable escalate (Jira -> Slack).
func buildPhase4SupportV1Source() string {
	return `import * as z from "zod/mini";
import { app, useFunction, useBucket } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("p4-support", { version: "1.0.0", team: "incident-ops", bucket: "support-bucket", idempotency: "on" }, () => {
  useBucket("support-bucket");
  const jira = useService("jira");
  useService("slack");

  const escalate = useFunction({
    input: z.object({ issueKey: z.string(), channel: z.string() }),
    output: z.object({ key: z.string(), summary: z.string(), slackTs: z.string() }),
    async execute({ input }) {
      const issue = await fused.fetch({ service: "jira", operation: "getIssue", input: { issueKey: input.issueKey } }) as { key?: string; summary?: string };
      const key = String(issue.key ?? input.issueKey);
      const summary = String(issue.summary ?? "");
      const sent = await fused.fetch({ service: "slack", operation: "postMessage", input: { channel: input.channel, text: "ESCALATE " + key + ": " + summary } }) as { ts?: string };
      return { key, summary, slackTs: String(sent.ts ?? "") };
    },
  });

  const escalateRequired = useFunction({
    idempotency: "required",
    input: z.object({ issueKey: z.string(), channel: z.string() }),
    output: z.object({ slackTs: z.string() }),
    async execute({ input }) {
      const sent = await fused.fetch({ service: "slack", operation: "postMessage", input: { channel: input.channel, text: "REQ " + input.issueKey } }) as { ts?: string };
      return { slackTs: String(sent.ts ?? "") };
    },
  });

  const pingOff = useFunction({
    idempotency: "off",
    input: z.object({ issueKey: z.string(), channel: z.string() }),
    output: z.object({ slackTs: z.string() }),
    async execute({ input }) {
      const sent = await fused.fetch({ service: "slack", operation: "postMessage", input: { channel: input.channel, text: "OFF " + input.issueKey } }) as { ts?: string };
      return { slackTs: String(sent.ts ?? "") };
    },
  });

  return {
    jira: { getIssue: jira.getIssue },
    escalate,
    escalateRequired,
    pingOff,
  };
});
`
}

// buildPhase4SupportV2CompatSource renders a schema-compatible v2 Support App that removes
// pingOff so both compatible-promotion replay and removed-operation denial can be verified.
func buildPhase4SupportV2CompatSource() string {
	return `import * as z from "zod/mini";
import { app, useFunction, useBucket } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("p4-support", { version: "2.0.0", team: "incident-ops", bucket: "support-bucket", idempotency: "on" }, () => {
  useBucket("support-bucket");
  const jira = useService("jira");
  useService("slack");

  const escalate = useFunction({
    input: z.object({ issueKey: z.string(), channel: z.string() }),
    output: z.object({ key: z.string(), summary: z.string(), slackTs: z.string() }),
    async execute({ input }) {
      const issue = await fused.fetch({ service: "jira", operation: "getIssue", input: { issueKey: input.issueKey } }) as { key?: string; summary?: string };
      const key = String(issue.key ?? input.issueKey);
      const summary = String(issue.summary ?? "");
      const sent = await fused.fetch({ service: "slack", operation: "postMessage", input: { channel: input.channel, text: "V2 ESCALATE " + key + ": " + summary } }) as { ts?: string };
      return { key, summary, slackTs: String(sent.ts ?? "") };
    },
  });

  const escalateRequired = useFunction({
    idempotency: "required",
    input: z.object({ issueKey: z.string(), channel: z.string() }),
    output: z.object({ slackTs: z.string() }),
    async execute({ input }) {
      const sent = await fused.fetch({ service: "slack", operation: "postMessage", input: { channel: input.channel, text: "V2 REQ " + input.issueKey } }) as { ts?: string };
      return { slackTs: String(sent.ts ?? "") };
    },
  });

  return {
    jira: { getIssue: jira.getIssue },
    escalate,
    escalateRequired,
  };
});
`
}

// buildPhase4SupportV3IncompatSource changes escalate's input/output schema to prove
// retries across incompatible schema promotions return 409 idempotency_conflict without dispatch.
func buildPhase4SupportV3IncompatSource() string {
	return `import * as z from "zod/mini";
import { app, useFunction, useBucket } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("p4-support", { version: "3.0.0", team: "incident-ops", bucket: "support-bucket", idempotency: "on" }, () => {
  useBucket("support-bucket");
  useService("slack");

  const escalate = useFunction({
    input: z.object({ issueKey: z.string(), channel: z.string(), severity: z.string() }),
    output: z.object({ slackTs: z.string(), severity: z.string() }),
    async execute({ input }) {
      const sent = await fused.fetch({ service: "slack", operation: "postMessage", input: { channel: input.channel, text: "V3 " + input.severity + " " + input.issueKey } }) as { ts?: string };
      return { slackTs: String(sent.ts ?? ""), severity: input.severity };
    },
  });

  return { escalate };
});
`
}

// buildPhase4AppOffOverrideSource verifies app-level idempotency: "off" is overridden by
// a function-level idempotency: "required" declaration.
func buildPhase4AppOffOverrideSource() string {
	return `import * as z from "zod/mini";
import { app, useFunction, useBucket } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("p4-off-override", { version: "1.0.0", team: "incident-ops", bucket: "support-bucket", idempotency: "off" }, () => {
  useBucket("support-bucket");
  useService("slack");

  const mustHaveKey = useFunction({
    idempotency: "required",
    input: z.object({ channel: z.string(), text: z.string() }),
    output: z.object({ slackTs: z.string() }),
    async execute({ input }) {
      const sent = await fused.fetch({ service: "slack", operation: "postMessage", input: { channel: input.channel, text: input.text } }) as { ts?: string };
      return { slackTs: String(sent.ts ?? "") };
    },
  });

  return { mustHaveKey };
});
`
}

// TestFusedAsCodePhase4E2E verifies every Phase 4 exit test across two real HTTP Engine replicas,
// one fresh disposable Postgres database, embedded NATS JetStream token invalidation, the real
// QuickJS WASM runtime, and programmable fake Jira + Slack HTTP backends.
func TestFusedAsCodePhase4E2E(t *testing.T) {
	baseDSN := os.Getenv("DATABASE_URL")
	// Fail loudly when DATABASE_URL is missing so DB-backed E2E coverage never silently skips.
	if baseDSN == "" {
		t.Fatal("DATABASE_URL is required for TestFusedAsCodePhase4E2E")
	}
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	t.Cleanup(cancel)

	// Confirm the real QuickJS confined capability worker is available before booting replicas.
	if !sandbox.IsCapabilityWorkerAvailable(ctx) {
		t.Fatal("confined capability worker unavailable for Phase 4 E2E test")
	}

	dsn := newPhase1DisposableDatabase(t, baseDSN)
	pool, err := db.InitEnginePostgres(ctx, dsn)
	// Abort immediately if schema bootstrap fails on the isolated disposable database.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	masterKey := bytes.Repeat([]byte{9}, 32)
	accountID := uuid.New()
	ownerAPIKey := "fsk_p4e2e_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))

	ws := bootstrapE2EWorkspace(t, ctx, pool, baseStore, accountID,
		"Phase 4 E2E Workspace", "p4-e2e-owner", "Phase 4 E2E Owner",
		"trace-p4e2e-", ownerAPIKey, "support-bucket", "alt-bucket")

	// Start fake Jira and Slack backends counting every physical provider attempt.
	jira := newPhase4JiraServer(t)
	slack := newPhase4SlackServer(t)

	// Seed Jira and Slack workspace services with pinned contract snapshots.
	jiraGetEpID := uuid.New()
	jiraSvcID, jiraVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "jira", "Jira", jira.server.URL, ws.owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: jiraGetEpID, Name: "getIssue", Method: http.MethodGet, Path: "/issue", NormalizedPath: "/issue", StableKey: "rest:GET:/issue",
			Parameters:           fusedobject.Parameters{{Name: "issueKey", In: "query", Required: false, Type: "string"}},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})
	slackPostEpID := uuid.New()
	slackReqRaw := json.RawMessage(`{"type":"object","properties":{"channel":{"type":"string"},"text":{"type":"string"}}}`)
	slackReqHash, err := canonicaljson.HexSchemaSHA256(slackReqRaw)
	// Abort if the synthetic Slack request schema cannot be canonically hashed.
	if err != nil {
		t.Fatalf("HexSchemaSHA256(slack): %v", err)
	}
	slackSvcID, slackVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "slack", "Slack", slack.server.URL, ws.owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: slackPostEpID, Name: "postMessage", Method: http.MethodPost, Path: "/chat.postMessage", NormalizedPath: "/chat.postMessage", StableKey: "rest:POST:/chat.postMessage",
			RequestContent: &fusedobject.RequestContent{
				Required: true,
				Representations: []fusedobject.RequestRepresentation{{
					MediaType:     "application/json",
					Serialization: fusedobject.RequestSerializationJSON,
					Schema: &fusedobject.SchemaContract{
						Dialect:     "draft2020-12",
						Raw:         slackReqRaw,
						ContentHash: slackReqHash,
					},
				}},
			},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})

	// Grant operation access to both owner subject and incident-ops team for Pass 2 planning.
	grantRepo := baseStore.(store.OperationGrantRepository)
	for _, g := range []struct {
		svcID uuid.UUID
		verID uuid.UUID
		key   string
	}{
		{jiraSvcID, jiraVerID, "rest:GET:/issue"},
		{slackSvcID, slackVerID, "rest:POST:/chat.postMessage"},
	} {
		// Abort setup if actor-level operation grants cannot be seeded for Pass 2 planning.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, ws.mutActor, store.OperationGrantInput{
			AccountID: accountID, SubjectID: &ws.owner.SubjectID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(actor, %s): %v", g.key, err)
		}
		// Abort setup if team-level operation grants cannot be seeded for Pass 2 planning.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, ws.mutActor, store.OperationGrantInput{
			AccountID: accountID, TeamID: &ws.teamID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(team, %s): %v", g.key, err)
		}
	}

	// Start embedded NATS JetStream and initialize shared sandbox globals before booting replicas.
	natsURL := newPhase1EmbeddedJetStream(t)
	sharedLocalCache := sandbox.NewLocalObjectCache(baseStore)
	sandbox.InitSandbox(chi.NewRouter(), nil, &config.Config{}, sharedLocalCache, auth.NewTokenValidator(baseStore), nil, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, "", nil)
	// Wire durable idempotency store so step recovery persists outbound checkpoints safely.
	sandbox.SetIdempotencyStore(baseStore)
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })

	// Boot TWO independent Engine HTTP replicas sharing only Postgres and embedded JetStream.
	replicaA := newPhase4Replica(t, "A", pool, configRepo, natsURL, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), 16)
	replicaB := newPhase4Replica(t, "B", pool, configRepo, natsURL, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), 16)

	// Plan, apply, and promote p4-support@1.0.0 on Replica A.
	supportFamilyID, supportV1AppID, supportToken := planAndApplyPhase4App(t, replicaA, ownerAPIKey, "fused/apps/support.ts", buildPhase4SupportV1Source())
	promotePhase4App(t, replicaA, ownerAPIKey, supportV1AppID, "")
	supportFamilyUUID := uuid.MustParse(supportFamilyID)
	supportV1UUID := uuid.MustParse(supportV1AppID)

	// Warm Replica B's token validator cache early so cross-replica revocation is genuinely tested.
	if _, err := replicaB.validator.Validate(ctx, supportV1UUID, supportToken); err != nil {
		t.Fatalf("warm replica B token validator: %v", err)
	}

	// Issue a named manual token ("agent-a") so rotation and unrelated-token isolation can be tested.
	tokAStatus, tokABody := doTestJSON(t, replicaA.client, http.MethodPost, replicaA.httpServer.URL+"/workspace/app-tokens?app_family_id="+supportFamilyID, ownerAPIKey, "", map[string]any{
		"name":  "agent-a",
		"allow": []string{"*"},
	})
	// Abort setup if the named agent-a execution token cannot be issued.
	if tokAStatus != http.StatusOK {
		t.Fatalf("issue token agent-a status=%d body=%s", tokAStatus, string(tokABody))
	}
	var tokAResp struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	// Require both token ID and secret so principal lookup and rotation tests use real credentials.
	if err := json.Unmarshal(tokABody, &tokAResp); err != nil || tokAResp.ID == "" || tokAResp.Token == "" {
		t.Fatalf("decode token agent-a: err=%v body=%s", err, string(tokABody))
	}
	// Read the durable principal_id directly from fused_app_tokens since generate omits it on the wire.
	var tokAPrincipalID string
	if err := pool.QueryRow(ctx, `SELECT principal_id::text FROM fused_app_tokens WHERE id = $1`, uuid.MustParse(tokAResp.ID)).Scan(&tokAPrincipalID); err != nil || tokAPrincipalID == "" {
		t.Fatalf("lookup principal_id for agent-a: err=%v id=%s", err, tokAResp.ID)
	}

	// -------------------------------------------------------------------------
	// 1. 100-way concurrent race across BOTH Engine replicas (50 A, 50 B)
	// -------------------------------------------------------------------------
	t.Run("concurrent_100_way_across_two_replicas", func(t *testing.T) {
		slack.reset()
		jira.attempts.Store(0)
		const total = 100
		start := make(chan struct{})
		type raceResult struct {
			idx    int
			status int
			env    phase4ExecEnvelope
			body   []byte
			err    error
		}
		results := make([]raceResult, total)
		var wg sync.WaitGroup
		wg.Add(total)
		for i := 0; i < total; i++ {
			target := replicaA
			// Split traffic evenly across Replica A and Replica B to prove cross-process Postgres fencing.
			if i%2 == 1 {
				target = replicaB
			}
			go func(idx int, rep *phase4EngineReplica) {
				defer wg.Done()
				<-start
				st, _, body, reqErr := doPhase4Exec(
					ctx,
					rep.client,
					rep.httpServer.URL,
					supportFamilyID,
					tokAResp.Token,
					map[string]string{
						"Idempotency-Key": "p4-race-100-key",
						"Prefer":          "wait=30",
					},
					map[string]any{
						"operation": "escalate",
						"input":     map[string]any{"issueKey": "SUP-100", "channel": "incidents"},
					},
				)
				var env phase4ExecEnvelope
				_ = json.Unmarshal(body, &env)
				results[idx] = raceResult{idx: idx, status: st, env: env, body: body, err: reqErr}
			}(i, target)
		}
		close(start)
		wg.Wait()

		var execID string
		var firstOutput string
		for _, res := range results {
			// Require a real executionId so empty strings can never satisfy cross-caller equality.
			if res.err != nil || res.status != http.StatusOK || res.env.Status != "succeeded" || res.env.ExecutionID == "" {
				t.Fatalf("race caller %d failed: err=%v status=%d body=%s", res.idx, res.err, res.status, string(res.body))
			}
			// Pin the first caller's executionId/output and prove every peer across both replicas matches exactly.
			if execID == "" {
				execID = res.env.ExecutionID
				firstOutput = string(res.env.Output)
			} else if res.env.ExecutionID != execID || string(res.env.Output) != firstOutput {
				t.Fatalf("race caller %d diverged: got (%s, %s), want (%s, %s)", res.idx, res.env.ExecutionID, string(res.env.Output), execID, firstOutput)
			}
		}
		// Exactly 1 Slack post must be recorded despite 100 simultaneous requests across 2 replicas.
		if got := slack.count(); got != 1 {
			t.Fatalf("expected strictly 1 Slack post during 100-way race, got %d", got)
		}
		// Strictly 1 logical execution row must exist in fused_unified_app_results for this key.
		var rowCount int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM fused_unified_app_results
			WHERE app_family_id = $1 AND public_operation = 'escalate' AND input->>'issueKey' = 'SUP-100'
		`, supportFamilyUUID).Scan(&rowCount); err != nil || rowCount != 1 {
			t.Fatalf("expected strictly 1 logical execution row for SUP-100, got %d (err=%v)", rowCount, err)
		}
	})

	// -------------------------------------------------------------------------
	// 2. Idempotency modes ("on", "off", "required") at app & function granularity
	// -------------------------------------------------------------------------
	t.Run("idempotency_modes_on_off_required", func(t *testing.T) {
		slack.reset()
		// App-level "on" keyless: two calls for the same issue must both post to Slack.
		for i := 0; i < 2; i++ {
			st, _, body, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, nil, map[string]any{
				"operation": "escalate",
				"input":     map[string]any{"issueKey": "SUP-KEYLESS", "channel": "incidents"},
			})
			if err != nil || st != http.StatusOK || decodePhase4Envelope(t, body).Status != "succeeded" {
				t.Fatalf("keyless on call %d failed: err=%v status=%d body=%s", i, err, st, string(body))
			}
		}
		if got := slack.count(); got != 2 {
			t.Fatalf("expected 2 Slack posts for keyless 'on' calls (no business-key over-suppression), got %d", got)
		}

		// Function-level "required" keyless: must fail with 400 idempotency_key_required and 0 new Slack posts.
		st, _, body, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, nil, map[string]any{
			"operation": "escalateRequired",
			"input":     map[string]any{"issueKey": "SUP-REQ", "channel": "incidents"},
		})
		if err != nil || st != http.StatusBadRequest || phase4ErrorCode(body) != "idempotency_key_required" {
			t.Fatalf("expected 400 idempotency_key_required, got err=%v status=%d body=%s", err, st, string(body))
		}
		if got := slack.count(); got != 2 {
			t.Fatalf("required keyless call unexpectedly hit Slack: got %d want 2", got)
		}

		// Function-level "off" with identical Idempotency-Key: bypasses dedup and posts twice.
		for i := 0; i < 2; i++ {
			st, _, body, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
				"Idempotency-Key": "p4-off-same-key",
			}, map[string]any{
				"operation": "pingOff",
				"input":     map[string]any{"issueKey": "SUP-OFF", "channel": "incidents"},
			})
			if err != nil || st != http.StatusOK || decodePhase4Envelope(t, body).Status != "succeeded" {
				t.Fatalf("off mode call %d failed: err=%v status=%d body=%s", i, err, st, string(body))
			}
		}
		if got := slack.count(); got != 4 {
			t.Fatalf("expected 2 extra Slack posts for 'off' mode, got total %d want 4", got)
		}

		// App-level "off" with function-level "required": function override must win.
		offFamID, offAppID, offToken := planAndApplyPhase4App(t, replicaA, ownerAPIKey, "fused/apps/off-override.ts", buildPhase4AppOffOverrideSource())
		promotePhase4App(t, replicaA, ownerAPIKey, offAppID, "")
		st, _, body, err = doPhase4Exec(ctx, replicaB.client, replicaB.httpServer.URL, offFamID, offToken, nil, map[string]any{
			"operation": "mustHaveKey",
			"input":     map[string]any{"channel": "incidents", "text": "override"},
		})
		if err != nil || st != http.StatusBadRequest || phase4ErrorCode(body) != "idempotency_key_required" {
			t.Fatalf("expected function 'required' to override app 'off', got err=%v status=%d body=%s", err, st, string(body))
		}
		if got := slack.count(); got != 4 {
			t.Fatalf("app-off/fn-required keyless call unexpectedly hit Slack: got %d want 4", got)
		}
	})

	// -------------------------------------------------------------------------
	// 3. Failure before client response (replay stored terminal outcome) &
	//    Changed input / changed bucket / rotation / unrelated token / revocation
	// -------------------------------------------------------------------------
	t.Run("auth_scope_rotation_revocation_and_conflict", func(t *testing.T) {
		slack.reset()
		// Execute once on Replica A with agent-a and verify client retry replays stored outcome with 0 extra posts.
		st1, _, body1, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, tokAResp.Token, map[string]string{
			"Idempotency-Key": "p4-principal-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-AUTH", "channel": "incidents"},
		})
		if err != nil || st1 != http.StatusOK {
			t.Fatalf("initial call failed: err=%v status=%d body=%s", err, st1, string(body1))
		}
		env1 := decodePhase4Envelope(t, body1)
		// Ensure executionId decoded properly before comparing replays and distinct principals.
		if env1.ExecutionID == "" {
			t.Fatalf("initial call missing executionId: %s", string(body1))
		}
		if slack.count() != 1 {
			t.Fatalf("expected 1 Slack post on initial call, got %d", slack.count())
		}

		// Simulate lost response before client received it: retry on Replica B replays committed result.
		stRetry, hdrRetry, bodyRetry, err := doPhase4Exec(ctx, replicaB.client, replicaB.httpServer.URL, supportFamilyID, tokAResp.Token, map[string]string{
			"Idempotency-Key": "p4-principal-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-AUTH", "channel": "incidents"},
		})
		if err != nil || stRetry != http.StatusOK || hdrRetry.Get("Idempotency-Replayed") != "true" || decodePhase4Envelope(t, bodyRetry).ExecutionID != env1.ExecutionID {
			t.Fatalf("expected replayed result on replica B, got err=%v status=%d hdr=%v body=%s", err, stRetry, hdrRetry, string(bodyRetry))
		}
		if slack.count() != 1 {
			t.Fatalf("replay unexpectedly hit Slack: count=%d", slack.count())
		}

		// Changed input with same key must return 409 idempotency_conflict without leaking prior input.
		stConf, _, bodyConf, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, tokAResp.Token, map[string]string{
			"Idempotency-Key": "p4-principal-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-DIFFERENT", "channel": "incidents"},
		})
		if err != nil || stConf != http.StatusConflict || phase4ErrorCode(bodyConf) != "idempotency_conflict" || strings.Contains(string(bodyConf), "SUP-AUTH") {
			t.Fatalf("expected 409 idempotency_conflict without input leak, got err=%v status=%d body=%s", err, stConf, string(bodyConf))
		}

		// Changed bucket with same key must be blocked (403/409) without fresh dispatch.
		altBucketID := ws.buckets["alt-bucket"].ID.String()
		stBucket, _, bodyBucket, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, tokAResp.Token, map[string]string{
			"Idempotency-Key": "p4-principal-key",
		}, map[string]any{
			"operation": "escalate",
			"bucket_id": altBucketID,
			"input":     map[string]any{"issueKey": "SUP-AUTH", "channel": "incidents"},
		})
		if err != nil || (stBucket != http.StatusForbidden && stBucket != http.StatusConflict) {
			t.Fatalf("expected 403/409 on changed bucket, got err=%v status=%d body=%s", err, stBucket, string(bodyBucket))
		}
		if slack.count() != 1 {
			t.Fatalf("changed bucket dispatched to Slack: count=%d", slack.count())
		}

		// Explicit token rotation preserves principal_id and allows replaying the original outcome.
		rotStatus, rotBody := doTestJSON(t, replicaA.client, http.MethodPost, replicaA.httpServer.URL+"/workspace/app-tokens/rotate?app_family_id="+supportFamilyID, ownerAPIKey, "", map[string]any{
			"name": "agent-a",
		})
		if rotStatus != http.StatusOK {
			t.Fatalf("rotate token status=%d body=%s", rotStatus, string(rotBody))
		}
		var rotResp struct {
			PrincipalID string `json:"principal_id"`
			Token       string `json:"token"`
		}
		if err := json.Unmarshal(rotBody, &rotResp); err != nil || rotResp.PrincipalID != tokAPrincipalID || rotResp.Token == "" {
			t.Fatalf("expected preserved principal_id %s after rotation, got err=%v body=%s", tokAPrincipalID, err, string(rotBody))
		}
		stRot, hdrRot, bodyRot, err := doPhase4Exec(ctx, replicaB.client, replicaB.httpServer.URL, supportFamilyID, rotResp.Token, map[string]string{
			"Idempotency-Key": "p4-principal-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-AUTH", "channel": "incidents"},
		})
		if err != nil || stRot != http.StatusOK || hdrRot.Get("Idempotency-Replayed") != "true" || decodePhase4Envelope(t, bodyRot).ExecutionID != env1.ExecutionID {
			t.Fatalf("rotated token did not replay original outcome: err=%v status=%d hdr=%v body=%s", err, stRot, hdrRot, string(bodyRot))
		}
		if slack.count() != 1 {
			t.Fatalf("rotated token replay hit Slack: count=%d", slack.count())
		}

		// Create an unrelated new token with the EXACT SAME name ("agent-a") after issuing a separate principal.
		// First revoke/rotate name away? Issuing under a fresh name is disallowed only if active; delete then re-create.
		delStatus, delBody := doTestJSON(t, replicaA.client, http.MethodDelete, replicaA.httpServer.URL+"/workspace/app-tokens?app_family_id="+supportFamilyID+"&name=agent-a", ownerAPIKey, "", nil)
		if delStatus != http.StatusNoContent {
			t.Fatalf("revoke rotated agent-a status=%d body=%s", delStatus, string(delBody))
		}
		// Revoked token invalidated on Replica A must be denied on Replica B via embedded NATS JetStream.
		waitRevoked := waitForCondition(5*time.Second, func() bool {
			st, _, _, reqErr := doPhase4Exec(ctx, replicaB.client, replicaB.httpServer.URL, supportFamilyID, rotResp.Token, map[string]string{
				"Idempotency-Key": "p4-principal-key",
			}, map[string]any{
				"operation": "escalate",
				"input":     map[string]any{"issueKey": "SUP-AUTH", "channel": "incidents"},
			})
			return reqErr == nil && (st == http.StatusUnauthorized || st == http.StatusForbidden)
		})
		if !waitRevoked {
			t.Fatal("revoked token was not denied across replica B via NATS JetStream invalidation")
		}
		if slack.count() != 1 {
			t.Fatalf("revoked token dispatched to Slack: count=%d", slack.count())
		}

		// Minting a brand-new unrelated token with the identical name "agent-a" assigns a NEW principal_id.
		tokBStatus, tokBBody := doTestJSON(t, replicaA.client, http.MethodPost, replicaA.httpServer.URL+"/workspace/app-tokens?app_family_id="+supportFamilyID, ownerAPIKey, "", map[string]any{
			"name":  "agent-a",
			"allow": []string{"*"},
		})
		if tokBStatus != http.StatusOK {
			t.Fatalf("re-issue unrelated agent-a status=%d body=%s", tokBStatus, string(tokBBody))
		}
		var tokBResp struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(tokBBody, &tokBResp); err != nil || tokBResp.ID == "" || tokBResp.Token == "" {
			t.Fatalf("decode unrelated agent-a: err=%v body=%s", err, string(tokBBody))
		}
		var tokBPrincipalID string
		if err := pool.QueryRow(ctx, `SELECT principal_id::text FROM fused_app_tokens WHERE id = $1`, uuid.MustParse(tokBResp.ID)).Scan(&tokBPrincipalID); err != nil || tokBPrincipalID == "" || tokBPrincipalID == tokAPrincipalID {
			t.Fatalf("expected distinct principal_id for unrelated token with same name, got err=%v old=%s new=%s", err, tokAPrincipalID, tokBPrincipalID)
		}
		// Reusing the same idempotency key under the new principal must execute independently (NOT replay).
		stUnrel, hdrUnrel, bodyUnrel, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, tokBResp.Token, map[string]string{
			"Idempotency-Key": "p4-principal-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-AUTH", "channel": "incidents"},
		})
		if err != nil || stUnrel != http.StatusOK || hdrUnrel.Get("Idempotency-Replayed") == "true" || decodePhase4Envelope(t, bodyUnrel).ExecutionID == env1.ExecutionID {
			t.Fatalf("unrelated principal unexpectedly replayed first principal: err=%v status=%d hdr=%v body=%s", err, stUnrel, hdrUnrel, string(bodyUnrel))
		}
		if slack.count() != 2 {
			t.Fatalf("expected unrelated principal to dispatch once to Slack (total 2), got %d", slack.count())
		}

		// Narrowed token lacking "escalate" must be denied 403/404 with 0 dispatch.
		narrowStatus, narrowBody := doTestJSON(t, replicaA.client, http.MethodPost, replicaA.httpServer.URL+"/workspace/app-tokens?app_family_id="+supportFamilyID, ownerAPIKey, "", map[string]any{
			"name":  "narrow-only-required",
			"allow": []string{"escalateRequired"},
		})
		if narrowStatus != http.StatusOK {
			t.Fatalf("issue narrow token status=%d body=%s", narrowStatus, string(narrowBody))
		}
		var narrowResp struct {
			Token string `json:"token"`
		}
		// Fail loudly if the narrowed token payload fails to decode before sending the auth probe.
		if err := json.Unmarshal(narrowBody, &narrowResp); err != nil || narrowResp.Token == "" {
			t.Fatalf("decode narrow token: err=%v body=%s", err, string(narrowBody))
		}
		stNar, _, bodyNar, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, narrowResp.Token, map[string]string{
			"Idempotency-Key": "p4-narrow-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-NARROW", "channel": "incidents"},
		})
		if err != nil || (stNar != http.StatusForbidden && stNar != http.StatusNotFound) {
			t.Fatalf("narrowed token expected 403/404, got err=%v status=%d body=%s", err, stNar, string(bodyNar))
		}
		if slack.count() != 2 {
			t.Fatalf("narrowed token unexpectedly dispatched to Slack: count=%d", slack.count())
		}
	})

	// -------------------------------------------------------------------------
	// 4. Promotion (compatible v2 replay + removed op + incompatible v3 schema)
	// -------------------------------------------------------------------------
	t.Run("promotion_compatible_removed_and_incompatible_schema", func(t *testing.T) {
		slack.reset()
		// Execute escalate and pingOff on v1 before promoting v2.
		stEsc, _, bodyEsc, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-v1-compat-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-V1", "channel": "incidents"},
		})
		if err != nil || stEsc != http.StatusOK {
			t.Fatalf("v1 escalate failed: err=%v status=%d body=%s", err, stEsc, string(bodyEsc))
		}
		v1Env := decodePhase4Envelope(t, bodyEsc)
		if v1Env.Version != "1.0.0" || slack.count() != 1 {
			t.Fatalf("unexpected v1 escalate outcome: env=%+v slack=%d", v1Env, slack.count())
		}

		// Promote schema-compatible v2 (drops pingOff, keeps escalate with identical schema).
		_, supportV2AppID, _ := planAndApplyPhase4App(t, replicaA, ownerAPIKey, "fused/apps/support.ts", buildPhase4SupportV2CompatSource())
		promotePhase4App(t, replicaA, ownerAPIKey, supportV2AppID, supportV1AppID)

		// Retry with v1 key must return original v1 outcome with 0 new Slack posts.
		stReplay, hdrReplay, bodyReplay, err := doPhase4Exec(ctx, replicaB.client, replicaB.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-v1-compat-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-V1", "channel": "incidents"},
		})
		if err != nil || stReplay != http.StatusOK || hdrReplay.Get("Idempotency-Replayed") != "true" {
			t.Fatalf("expected v1 replay after compatible v2 promotion: err=%v status=%d hdr=%v body=%s", err, stReplay, hdrReplay, string(bodyReplay))
		}
		replayedEnv := decodePhase4Envelope(t, bodyReplay)
		if replayedEnv.Version != "1.0.0" || replayedEnv.ExecutionID != v1Env.ExecutionID || slack.count() != 1 {
			t.Fatalf("compatible replay mismatch: got=%+v wantExec=%s slack=%d", replayedEnv, v1Env.ExecutionID, slack.count())
		}

		// New key on v2 executes v2.
		stNew, _, bodyNew, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-v2-new-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-V2", "channel": "incidents"},
		})
		if err != nil || stNew != http.StatusOK || decodePhase4Envelope(t, bodyNew).Version != "2.0.0" || slack.count() != 2 {
			t.Fatalf("expected new key to run v2: err=%v status=%d body=%s slack=%d", err, stNew, string(bodyNew), slack.count())
		}

		// Removed operation (pingOff dropped in v2) must be denied 403/404 with 0 dispatch.
		stRem, _, bodyRem, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-removed-op-key",
		}, map[string]any{
			"operation": "pingOff",
			"input":     map[string]any{"issueKey": "SUP-RM", "channel": "incidents"},
		})
		if err != nil || (stRem != http.StatusForbidden && stRem != http.StatusNotFound) || slack.count() != 2 {
			t.Fatalf("removed op expected 403/404 without Slack call: err=%v status=%d body=%s slack=%d", err, stRem, string(bodyRem), slack.count())
		}

		// Promote schema-incompatible v3 (adds required severity field to escalate).
		_, supportV3AppID, _ := planAndApplyPhase4App(t, replicaA, ownerAPIKey, "fused/apps/support.ts", buildPhase4SupportV3IncompatSource())
		promotePhase4App(t, replicaA, ownerAPIKey, supportV3AppID, supportV2AppID)

		// Retrying v1 key against incompatible v3 schema must return 409 idempotency_conflict without executing v3.
		stIncomp, _, bodyIncomp, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-v1-compat-key",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": "SUP-V1", "channel": "incidents"},
		})
		if err != nil || stIncomp != http.StatusConflict || phase4ErrorCode(bodyIncomp) != "idempotency_conflict" || slack.count() != 2 {
			t.Fatalf("incompatible schema retry expected 409 idempotency_conflict with 0 Slack calls: err=%v status=%d body=%s slack=%d", err, stIncomp, string(bodyIncomp), slack.count())
		}

		// Roll traffic back to v1 for subsequent recovery/edge tests.
		promotePhase4App(t, replicaA, ownerAPIKey, supportV1AppID, supportV3AppID)
	})

	// -------------------------------------------------------------------------
	// 5. Simulated failure before dispatch, unresolved write fence across restart/cleanup,
	//    DeactivateAppVersion refusal, and audited operator reconciliation
	// -------------------------------------------------------------------------
	t.Run("unresolved_write_fence_restart_cleanup_and_reconcile", func(t *testing.T) {
		slack.reset()
		// Failure before dispatch: invalid input fails Zod validation with 0 Slack posts.
		stBad, _, bodyBad, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-pre-dispatch-bad",
		}, map[string]any{
			"operation": "escalate",
			"input":     map[string]any{"issueKey": 12345},
		})
		badEnv := decodePhase4Envelope(t, bodyBad)
		if err != nil || stBad != http.StatusOK || badEnv.Status != "failed" || badEnv.Error == nil || badEnv.Error.Code != "input_validation_failed" || slack.count() != 0 {
			t.Fatalf("pre-dispatch validation failure unexpected: err=%v status=%d env=%+v body=%s slack=%d", err, stBad, badEnv, string(bodyBad), slack.count())
		}

		// Failure after provider acceptance: Slack records post then returns HTTP 503.
		slack.setStatus(http.StatusServiceUnavailable)
		stUnres, _, bodyUnres, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-unresolved-key",
		}, map[string]any{
			"operation": "escalateRequired",
			"input":     map[string]any{"issueKey": "SUP-UNRES", "channel": "incidents"},
		})
		// Require either a 5xx upstream failure or a 200 envelope explicitly reporting failed/indeterminate status.
		if err != nil || (stUnres != http.StatusOK && stUnres < 500) {
			t.Fatalf("expected failure/indeterminate from Slack 503, got err=%v status=%d body=%s", err, stUnres, string(bodyUnres))
		}
		// Reject false-success 200 envelopes when Slack returned HTTP 503 after accepting the post.
		if stUnres == http.StatusOK {
			unresEnv := decodePhase4Envelope(t, bodyUnres)
			if unresEnv.Status != "failed" && unresEnv.Status != "indeterminate" {
				t.Fatalf("expected failed or indeterminate status on HTTP 200 from Slack 503, got %q body=%s", unresEnv.Status, string(bodyUnres))
			}
		}
		// Confirm the provider actually received the write before returning 503, making the fence necessary.
		if slack.count() != 1 {
			t.Fatalf("expected Slack to have received 1 post before returning 503, got %d", slack.count())
		}

		// Confirm durable unresolved fence exists with expires_at IS NULL and links a durable result row.
		var reqID uuid.UUID
		var reqExecID *uuid.UUID
		var reqStatus string
		var expiresAt *time.Time
		if err := pool.QueryRow(ctx, `
			SELECT id, execution_id, status, expires_at FROM fused_app_requests
			WHERE app_family_id = $1 AND public_operation = 'escalateRequired' AND original_app_id = $2
			ORDER BY created_at DESC LIMIT 1
		`, supportFamilyUUID, supportV1UUID).Scan(&reqID, &reqExecID, &reqStatus, &expiresAt); err != nil {
			t.Fatalf("query unresolved fused_app_requests row: %v", err)
		}
		// Unresolved writes must stay pinned indefinitely with a linked execution result for reconciliation.
		if reqStatus != "unresolved" || expiresAt != nil || reqExecID == nil {
			t.Fatalf("expected unresolved fence with NULL expires_at and linked execution_id, got status=%q expires_at=%v exec_id=%v", reqStatus, expiresAt, reqExecID)
		}

		// Restore Slack to 200 OK; retries MUST still be blocked with 409 idempotency_unresolved.
		slack.setStatus(http.StatusOK)

		// Simulated replica restart: spin up a brand-new replica C against the same DB.
		replicaC := newPhase4Replica(t, "C", pool, configRepo, natsURL, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), 4)
		stBlk1, _, bodyBlk1, err := doPhase4Exec(ctx, replicaC.client, replicaC.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-unresolved-key",
		}, map[string]any{
			"operation": "escalateRequired",
			"input":     map[string]any{"issueKey": "SUP-UNRES", "channel": "incidents"},
		})
		// Ensure the restarted replica honors the durable fence and never dispatches a second Slack post.
		if err != nil || stBlk1 != http.StatusConflict || phase4ErrorCode(bodyBlk1) != "idempotency_unresolved" || slack.count() != 1 {
			t.Fatalf("expected 409 idempotency_unresolved after restart, got err=%v status=%d body=%s slack=%d", err, stBlk1, string(bodyBlk1), slack.count())
		}

		// Backdate completed_at and expires_at together to satisfy the >=24h retention CHECK constraint
		// so cleanup sweeps actively target these rows while the unresolved fence must protect its linked result.
		if _, err := pool.Exec(ctx, `
			UPDATE fused_unified_app_results
			SET completed_at = NOW() - INTERVAL '32 days', expires_at = NOW() - INTERVAL '30 days'
			WHERE app_id = $1 AND expires_at IS NOT NULL;
		`, supportV1UUID); err != nil {
			t.Fatalf("backdate result expires_at: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE fused_unified_app_recovery SET lease_until = NOW() - INTERVAL '1 day' WHERE app_id = $1;
		`, supportV1UUID); err != nil {
			t.Fatalf("backdate recovery lease_until: %v", err)
		}
		reqStore := baseStore.(store.AppRequestStore)
		// Abort if the expired app-request sweep itself errors before checking survival invariants.
		if _, err := reqStore.DeleteExpiredAppRequests(ctx, time.Now().Add(48*time.Hour), 100); err != nil {
			t.Fatalf("DeleteExpiredAppRequests: %v", err)
		}
		execResultStore := baseStore.(store.ExecutionResultStore)
		// Abort if the expired execution-result sweep itself errors before checking survival invariants.
		if _, err := execResultStore.DeleteExpiredExecutionResults(ctx, time.Now().Add(48*time.Hour), 100); err != nil {
			t.Fatalf("DeleteExpiredExecutionResults: %v", err)
		}
		// Also run the real background cleanup worker pass once immediately on startup.
		cleanupWorker := worker.StartUnifiedAppCleanupWorker(ctx, baseStore.(interface {
			RecoverStaleExecutionResults(context.Context, time.Time, int) (int64, error)
			DeleteExpiredReplayEvidence(context.Context, time.Time, int) (int64, error)
			DeleteExpiredExecutionResults(context.Context, time.Time, int) (int64, error)
		}))
		time.Sleep(150 * time.Millisecond)
		cleanupWorker.Stop(ctx)

		// Verify cleanup sweeps preserved both the unresolved fence and its linked execution result.
		var survivedReqCount int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM fused_app_requests
			WHERE id = $1 AND status = 'unresolved' AND expires_at IS NULL
		`, reqID).Scan(&survivedReqCount); err != nil || survivedReqCount != 1 {
			t.Fatalf("expected unresolved fused_app_requests row %s to survive cleanup, got count=%d err=%v", reqID, survivedReqCount, err)
		}
		var survivedResultCount int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM fused_unified_app_results
			WHERE id = $1
		`, *reqExecID).Scan(&survivedResultCount); err != nil || survivedResultCount != 1 {
			t.Fatalf("expected linked fused_unified_app_results row %s to survive cleanup, got count=%d err=%v", *reqExecID, survivedResultCount, err)
		}

		// DeactivateAppVersion must refuse to delete the version while the unresolved fence exists.
		if err := baseStore.DeactivateAppVersion(ctx, supportV1UUID, ws.owner.SubjectID); !errors.Is(err, store.ErrAppVersionActiveWork) {
			t.Fatalf("expected DeactivateAppVersion to refuse with ErrAppVersionActiveWork, got %v", err)
		}

		// Confirm non-permitted actor is denied 403 on reconcile endpoint.
		deniedSnap, err := appPermissionTestSnapshot(1)
		// Abort if the unpermitted authorization snapshot fixture cannot be built.
		if err != nil {
			t.Fatalf("build denied snapshot: %v", err)
		}
		deniedActor := accesscontrol.Actor{
			AccountID: accountID, WorkspaceID: ws.workspaceID, SubjectID: uuid.New(),
			Kind: accesscontrol.SubjectUser, Authorization: deniedSnap,
		}
		deniedRouter := chi.NewRouter()
		deniedRouter.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(accesscontrol.ContextWithActor(r.Context(), deniedActor)))
			})
		})
		deniedRouter.Post("/apps/{family_id}/requests/{request_id}/reconcile", UnifiedAppRequestReconcileHandler(replicaC.cached))
		deniedRec := httptest.NewRecorder()
		deniedReq := httptest.NewRequest(http.MethodPost, "/apps/"+supportFamilyID+"/requests/"+reqID.String()+"/reconcile", strings.NewReader(`{"note":"unauthorized attempt"}`))
		deniedRouter.ServeHTTP(deniedRec, deniedReq)
		// Require strict 403 so callers lacking reconcile permission cannot clear unresolved write fences.
		if deniedRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for unpermitted reconcile actor, got %d body=%s", deniedRec.Code, deniedRec.Body.String())
		}

		// Permitted operator reconciles the unresolved fence and creates a durable fused_audit_events row.
		recStatus, recBody := doTestJSON(t, replicaC.client, http.MethodPost,
			replicaC.httpServer.URL+"/apps/"+supportFamilyID+"/requests/"+reqID.String()+"/reconcile",
			ownerAPIKey, "", map[string]any{"note": "Confirmed provider accepted post"})
		// Abort if the permitted operator cannot clear the unresolved fence.
		if recStatus != http.StatusOK {
			t.Fatalf("reconcile status=%d body=%s", recStatus, string(recBody))
		}
		var reconciled store.AppRequest
		// Require both reconciled status and a non-nil audit linkage in the response envelope.
		if err := json.Unmarshal(recBody, &reconciled); err != nil || reconciled.Status != "reconciled" || reconciled.ReconciliationAuditID == nil {
			t.Fatalf("unexpected reconciled response: err=%v rec=%+v body=%s", err, reconciled, string(recBody))
		}
		var auditCount int
		// Confirm reconciliation committed a durable, succeeded audit event referencing the returned ID.
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM fused_audit_events
			WHERE id = $1 AND action = 'app.request.reconcile' AND outcome = 'succeeded'
		`, *reconciled.ReconciliationAuditID).Scan(&auditCount); err != nil || auditCount != 1 {
			t.Fatalf("expected 1 fused_audit_events row for reconcile, got %d (err=%v)", auditCount, err)
		}
	})

	// -------------------------------------------------------------------------
	// 6. Step recovery after step 1 (Jira) commit before step 2 (Slack) +
	//    divergent step order on replay (step_replay_diverged)
	// -------------------------------------------------------------------------
	t.Run("step_recovery_replay_and_divergence", func(t *testing.T) {
		slack.reset()
		jira.attempts.Store(0)
		stepStore := baseStore.(store.UnifiedAppStepStore)
		jiraBinding := sandbox.ExactOperationBinding{
			ServiceID:        jiraSvcID,
			ServiceVersionID: jiraVerID,
			EndpointID:       jiraGetEpID,
			EndpointName:     "getIssue",
			StableKey:        "rest:GET:/issue",
		}
		slackBinding := sandbox.ExactOperationBinding{
			ServiceID:        slackSvcID,
			ServiceVersionID: slackVerID,
			EndpointID:       slackPostEpID,
			EndpointName:     "postMessage",
			StableKey:        "rest:POST:/chat.postMessage",
		}
		identity, err := replicaA.validator.Validate(ctx, supportV1UUID, supportToken)
		// Abort if the support execution token fails validation before running checkpointed steps.
		if err != nil {
			t.Fatalf("validate supportToken for step recovery: %v", err)
		}
		runID := uuid.New()
		execID := uuid.New()
		// Attach a verified Go-only entry invocation covering both Jira and Slack pins.
		stepCtx := withInternalEntryInvocation(ctx, newInternalEntryInvocation("escalate", "escalate", identity.TokenID.String(), map[string]sandbox.ExactOperationBinding{
			executionOperationKey("jira", "getIssue"):     jiraBinding,
			executionOperationKey("slack", "postMessage"): slackBinding,
		}))
		// Acquire app runtime so live step execution can resolve exact physical endpoints.
		if err := replicaA.server.restRuntime.ConnectAppRuntime(stepCtx, supportV1UUID); err != nil {
			t.Fatalf("ConnectAppRuntime for step recovery: %v", err)
		}
		defer replicaA.server.restRuntime.DisconnectAppRuntime(supportV1UUID)

		host := &executionCapabilityHost{
			apps:            replicaA.server,
			runtime:         replicaA.server.runtime,
			identity:        identity,
			executionID:     execID,
			entryID:         "escalate",
			publicOperation: "escalate",
			snapshotRunID:   runID,
			stepStore:       stepStore,
			masterKey:       masterKey,
		}
		jiraArgs := map[string]any{"issueKey": "SUP-STEP"}
		slackArgs := map[string]any{"channel": "incidents", "text": "STEP RECOVERED SUP-STEP"}

		// Attempt 1: commit step 1 (Jira) to fused_unified_app_steps, then simulate interruption before step 2.
		res1, err := host.executeCheckpointedWorkspaceOperation(stepCtx, 1, jiraBinding, capabilityHostFetchRequest{
			Service: "jira", Operation: "getIssue", Input: jiraArgs,
		}, sandbox.PhysicalExecutionSelectors{}, nil, "", "")
		// Confirm step 1 executed live exactly once and returned the expected Jira fixture payload.
		if err != nil || !strings.Contains(string(res1), "SUP-STEP") || jira.attempts.Load() != 1 {
			t.Fatalf("step 1 commit failed: err=%v body=%s jira=%d", err, string(res1), jira.attempts.Load())
		}

		// Attempt 2 (same runID): step 1 replays from Postgres with 0 repeat Jira calls; step 2 executes live once.
		res1Replay, err := host.executeCheckpointedWorkspaceOperation(stepCtx, 1, jiraBinding, capabilityHostFetchRequest{
			Service: "jira", Operation: "getIssue", Input: jiraArgs,
		}, sandbox.PhysicalExecutionSelectors{}, nil, "", "")
		// Compare canonicalized JSON because Postgres JSONB normalizes whitespace and key order.
		canon1, canonErr1 := canonicaljson.Canonicalize(res1)
		canonReplay, canonErr2 := canonicaljson.Canonicalize(res1Replay)
		if err != nil || canonErr1 != nil || canonErr2 != nil || !bytes.Equal(canonReplay, canon1) || jira.attempts.Load() != 1 {
			t.Fatalf("step 1 replay mismatch or extra Jira calls: err=%v c1=%v c2=%v got=%s want=%s jira=%d", err, canonErr1, canonErr2, string(res1Replay), string(res1), jira.attempts.Load())
		}
		res2, err := host.executeCheckpointedWorkspaceOperation(stepCtx, 2, slackBinding, capabilityHostFetchRequest{
			Service: "slack", Operation: "postMessage", Input: slackArgs,
		}, sandbox.PhysicalExecutionSelectors{}, nil, "", "")
		// Confirm step 2 executes live once after step 1 replayed from checkpoint.
		if err != nil || !strings.Contains(string(res2), `"ok":true`) || slack.count() != 1 {
			t.Fatalf("step 2 live call failed: err=%v body=%s slack=%d", err, string(res2), slack.count())
		}
		// Total provider calls across the interrupted + recovered run must be strictly Jira=1, Slack=1.
		if jira.attempts.Load() != 1 || slack.count() != 1 {
			t.Fatalf("expected Jira=1, Slack=1 after step recovery, got Jira=%d Slack=%d", jira.attempts.Load(), slack.count())
		}

		// Divergent step order/args on replay must fail explicitly with step_replay_diverged and 0 live calls.
		_, divErr := host.executeCheckpointedWorkspaceOperation(stepCtx, 1, jiraBinding, capabilityHostFetchRequest{
			Service: "jira", Operation: "getIssue", Input: map[string]any{"issueKey": "SUP-DIVERGED"},
		}, sandbox.PhysicalExecutionSelectors{}, nil, "", "")
		// Reject silent re-execution or mismatched checkpoint reuse when replay arguments diverge.
		if divErr == nil || !strings.Contains(divErr.Error(), "step_replay_diverged") {
			t.Fatalf("expected step_replay_diverged, got %v", divErr)
		}
		// Confirm the divergent replay probe never dispatched a live Jira call.
		if jira.attempts.Load() != 1 {
			t.Fatalf("divergent step replay unexpectedly called Jira: attempts=%d", jira.attempts.Load())
		}
	})

	// -------------------------------------------------------------------------
	// 7. Edge & resilience: broken/missing storage, cancelled waiter,
	//    oversized >16 MiB response, simultaneous reruns
	// -------------------------------------------------------------------------
	t.Run("edge_resilience_cases", func(t *testing.T) {
		slack.reset()
		jira.attempts.Store(0)

		// 7a. Missing AppRequestStore fails closed (503) with 0 provider calls.
		trafficTarget := replicaA.cached.(phase4TrafficTarget)
		missingSrv := NewEngineGRPCServer(&phase4MissingAppRequestStore{
			phase4TrafficTargetForwarder: phase4TrafficTargetForwarder{Store: replicaA.cached, target: trafficTarget},
		}, nil, masterKey, configRepo, replicaA.natsClient, replicaA.validator, nil)
		t.Cleanup(missingSrv.capabilityWorkerManager().Close)
		missingRouter := chi.NewRouter()
		MountAppExecutionRoute(missingRouter, missingSrv)
		missingHTTP := httptest.NewServer(missingRouter)
		t.Cleanup(missingHTTP.Close)
		stMiss, _, _, err := doPhase4Exec(ctx, missingHTTP.Client(), missingHTTP.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-missing-store",
		}, map[string]any{
			"operation": "escalateRequired",
			"input":     map[string]any{"issueKey": "SUP-MISS", "channel": "incidents"},
		})
		// Fail closed without dispatching outbound traffic when durable app-request storage is absent.
		if err != nil || stMiss != http.StatusServiceUnavailable || slack.count() != 0 {
			t.Fatalf("missing AppRequestStore expected 503 with 0 Slack calls: err=%v status=%d slack=%d", err, stMiss, slack.count())
		}

		// 7b. Broken AppRequestStore lookup fails closed (503) with 0 provider calls.
		brokenSrv := NewEngineGRPCServer(&phase4BrokenAppRequestStore{
			phase4TrafficTargetForwarder: phase4TrafficTargetForwarder{Store: replicaA.cached, target: trafficTarget},
			delegate:                     replicaA.cached.(store.AppRequestStore),
		}, nil, masterKey, configRepo, replicaA.natsClient, replicaA.validator, nil)
		t.Cleanup(brokenSrv.capabilityWorkerManager().Close)
		brokenRouter := chi.NewRouter()
		MountAppExecutionRoute(brokenRouter, brokenSrv)
		brokenHTTP := httptest.NewServer(brokenRouter)
		t.Cleanup(brokenHTTP.Close)
		stBrk, _, _, err := doPhase4Exec(ctx, brokenHTTP.Client(), brokenHTTP.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-broken-store",
		}, map[string]any{
			"operation": "escalateRequired",
			"input":     map[string]any{"issueKey": "SUP-BRK", "channel": "incidents"},
		})
		// Fail closed without dispatching outbound traffic when app-request fence lookups error.
		if err != nil || stBrk != http.StatusServiceUnavailable || slack.count() != 0 {
			t.Fatalf("broken AppRequestStore expected 503 with 0 Slack calls: err=%v status=%d slack=%d", err, stBrk, slack.count())
		}

		// 7c. Cancelled duplicate waiter leaves winner unaffected with strictly 1 Slack post.
		started, release := slack.armGate()
		winnerDone := make(chan struct {
			status int
			body   []byte
			err    error
		}, 1)
		go func() {
			st, _, body, reqErr := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
				"Idempotency-Key": "p4-cancel-waiter-key",
			}, map[string]any{
				"operation": "escalateRequired",
				"input":     map[string]any{"issueKey": "SUP-WAIT", "channel": "incidents"},
			})
			winnerDone <- struct {
				status int
				body   []byte
				err    error
			}{st, body, reqErr}
		}()
		// Bound wait for the winner to reach Slack so a broken gate fails promptly instead of hanging the suite.
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for winner to enter gated Slack server")
		}
		// Start duplicate waiter on Replica B with a short cancellable context and cancel mid-wait.
		waitCtx, waitCancel := context.WithCancel(ctx)
		waitDone := make(chan error, 1)
		go func() {
			_, _, _, reqErr := doPhase4Exec(waitCtx, replicaB.client, replicaB.httpServer.URL, supportFamilyID, supportToken, map[string]string{
				"Idempotency-Key": "p4-cancel-waiter-key",
				"Prefer":          "wait=30",
			}, map[string]any{
				"operation": "escalateRequired",
				"input":     map[string]any{"issueKey": "SUP-WAIT", "channel": "incidents"},
			})
			waitDone <- reqErr
		}()
		time.Sleep(150 * time.Millisecond)
		waitCancel()
		waitErr := <-waitDone
		// Confirm the duplicate waiter returned specifically due to caller cancellation before releasing the winner.
		if !errors.Is(waitErr, context.Canceled) {
			t.Fatalf("expected duplicate waiter to return context.Canceled, got %v (ctxErr=%v)", waitErr, waitCtx.Err())
		}
		close(release)
		win := <-winnerDone
		// Confirm the winning execution finished cleanly despite the peer waiter abandoning its request.
		if win.err != nil || win.status != http.StatusOK || decodePhase4Envelope(t, win.body).Status != "succeeded" {
			t.Fatalf("winner failed after duplicate waiter cancelled: err=%v status=%d body=%s", win.err, win.status, string(win.body))
		}
		// Confirm waiter cancellation never triggered a duplicate Slack post.
		if slack.count() != 1 {
			t.Fatalf("expected strictly 1 Slack post for gated winner, got %d", slack.count())
		}

		// 7d. Oversized >16 MiB response on native entry fails closed (502 response_too_large)
		// without storing a >16 MiB response_body in fused_app_requests.
		jira.oversized.Store(true)
		stBig, _, bodyBig, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-oversized-native",
		}, map[string]any{
			"operation": "jira.getIssue",
			"input":     map[string]any{"issueKey": "BIG"},
		})
		jira.oversized.Store(false)
		// Require explicit 502 response_too_large so oversized native payloads never silently truncate.
		if err != nil || stBig != http.StatusBadGateway || phase4ErrorCode(bodyBig) != "response_too_large" {
			t.Fatalf("expected 502 response_too_large on oversized native response, got err=%v status=%d body=%s", err, stBig, string(bodyBig))
		}
		var storedSize *int
		// Abort if the request row cannot be inspected for persisted payload size.
		if err := pool.QueryRow(ctx, `
			SELECT octet_length(response_body::text) FROM fused_app_requests
			WHERE app_family_id = $1 AND public_operation = 'jira.getIssue'
			ORDER BY created_at DESC LIMIT 1
		`, supportFamilyUUID).Scan(&storedSize); err != nil {
			t.Fatalf("query oversized request row: %v", err)
		}
		// Guard against oversized JSONB blobs slipping into durable idempotency storage.
		if storedSize != nil && *storedSize > store.MaxAppRequestResponseBytes {
			t.Fatalf("fused_app_requests persisted oversized response_body: %d bytes", *storedSize)
		}

		// 7e. Two simultaneous reruns with the same rerun Idempotency-Key produce strictly 1 rerun execution.
		// Seed a rerunnable failed source execution (Slack 503) because completed succeeded runs reject recovery reruns.
		slack.reset()
		slack.setStatus(http.StatusServiceUnavailable)
		stSrc, _, bodySrc, err := doPhase4Exec(ctx, replicaA.client, replicaA.httpServer.URL, supportFamilyID, supportToken, map[string]string{
			"Idempotency-Key": "p4-rerun-src-key",
		}, map[string]any{
			"operation": "escalateRequired",
			"input":     map[string]any{"issueKey": "SUP-RERUN", "channel": "incidents"},
		})
		slack.reset()
		// Require the seeded source execution to return HTTP 200 with a failure envelope for rerun eligibility.
		if err != nil || stSrc != http.StatusOK {
			t.Fatalf("seed rerun source execution failed: err=%v status=%d body=%s", err, stSrc, string(bodySrc))
		}
		srcEnv := decodePhase4Envelope(t, bodySrc)
		// Require both executionId and readHandle because the rerun endpoint authenticates via read handle.
		if srcEnv.ExecutionID == "" || srcEnv.ReadHandle == "" {
			t.Fatalf("rerun source missing execution_id or read_handle: %+v", srcEnv)
		}
		// Backdate lease_until only if the source attempt stayed active so manual rerun admits immediately.
		if _, err := pool.Exec(ctx, `
			UPDATE fused_unified_app_recovery SET lease_until = NOW() - INTERVAL '1 second' WHERE execution_id = $1
		`, uuid.MustParse(srcEnv.ExecutionID)); err != nil {
			t.Fatalf("expire source recovery lease: %v", err)
		}
		var rerunWG sync.WaitGroup
		rerunStart := make(chan struct{})
		rerunIDs := make([]string, 2)
		rerunStatuses := make([]int, 2)
		rerunBodies := make([][]byte, 2)
		rerunErrs := make([]error, 2)
		for i := 0; i < 2; i++ {
			rep := replicaA
			// Send one rerun to each replica to exercise cross-process Postgres row-lock serialization.
			if i == 1 {
				rep = replicaB
			}
			rerunWG.Add(1)
			go func(idx int, r *phase4EngineReplica) {
				defer rerunWG.Done()
				<-rerunStart
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost,
					r.httpServer.URL+"/v1/apps/"+supportFamilyID+"/executions/"+srcEnv.ExecutionID+"/rerun", nil)
				// Record request construction failures explicitly instead of panicking on a nil request.
				if reqErr != nil {
					rerunErrs[idx] = reqErr
					return
				}
				req.Header.Set("Authorization", "Bearer "+supportToken)
				req.Header.Set("Idempotency-Key", "p4-same-rerun-key")
				req.Header.Set("X-Execution-Read-Handle", srcEnv.ReadHandle)
				resp, doErr := r.client.Do(req)
				// Preserve transport errors so the main goroutine fails loudly rather than silently miscounting.
				if doErr != nil {
					rerunErrs[idx] = doErr
					return
				}
				defer resp.Body.Close()
				buf := new(bytes.Buffer)
				_, _ = buf.ReadFrom(resp.Body)
				rerunStatuses[idx] = resp.StatusCode
				rerunBodies[idx] = buf.Bytes()
				var env phase4ExecEnvelope
				// Capture executionId only from valid JSON envelopes; 409 error bodies omit it.
				if json.Unmarshal(buf.Bytes(), &env) == nil {
					rerunIDs[idx] = env.ExecutionID
				}
			}(i, rep)
		}
		close(rerunStart)
		rerunWG.Wait()
		// Simultaneous reruns serialize under row locking: at least one wins with HTTP 200,
		// the peer either replays the same executionId (200) or is fenced with 409 recovery_conflict,
		// and strictly 1 rerun row exists in fused_unified_app_results.
		var winnerID string
		var okCount int
		for i := 0; i < 2; i++ {
			// Surface any transport error recorded inside a rerun worker goroutine.
			if rerunErrs[i] != nil {
				t.Fatalf("rerun caller %d transport error: %v", i, rerunErrs[i])
			}
			// Accept either a winning/replayed 200 matching one executionId or a 409 recovery_conflict fence.
			if rerunStatuses[i] == http.StatusOK {
				okCount++
				// Reject 200 responses lacking a durable executionId so empty IDs cannot appear identical.
				if rerunIDs[i] == "" {
					t.Fatalf("rerun caller %d returned 200 without executionId: %s", i, string(rerunBodies[i]))
				}
				// Ensure every 200 caller converged on the exact same rerun execution ID.
				if winnerID == "" {
					winnerID = rerunIDs[i]
				} else if rerunIDs[i] != winnerID {
					t.Fatalf("simultaneous reruns created distinct execution IDs: %v", rerunIDs)
				}
			} else if rerunStatuses[i] != http.StatusConflict || phase4ErrorCode(rerunBodies[i]) != "recovery_conflict" {
				t.Fatalf("unexpected simultaneous rerun outcome for caller %d: status=%d body=%s", i, rerunStatuses[i], string(rerunBodies[i]))
			}
		}
		// Require at least one winner so two concurrent rejections cannot pass vacuously.
		if okCount == 0 {
			t.Fatalf("expected at least one simultaneous rerun winner (200), got statuses=%v bodies=(%s, %s)", rerunStatuses, string(rerunBodies[0]), string(rerunBodies[1]))
		}
		var rerunCount int
		// Confirm the database recorded strictly 1 rerun row for this source execution and idempotency key.
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM fused_unified_app_results
			WHERE app_family_id = $1 AND mode = 'rerun' AND source_execution_id = $2
		`, supportFamilyUUID, uuid.MustParse(srcEnv.ExecutionID)).Scan(&rerunCount); err != nil || rerunCount != 1 {
			t.Fatalf("expected strictly 1 rerun execution row, got %d (err=%v)", rerunCount, err)
		}
	})
}
