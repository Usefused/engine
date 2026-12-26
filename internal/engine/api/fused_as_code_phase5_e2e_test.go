package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/credentialkeys"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
)

const (
	// phase5CanarySecret is a synthetic webhook signing secret returned by the fake provider
	// on both 2xx registration and error responses so every persisted table and log line can be scanned.
	phase5CanarySecret = "whsec_synthetic_phase5_canary_987654321"
	// phase5CallbackOrigin is the Engine-owned ingress URL enforced on all useWebhook registrations.
	phase5CallbackOrigin = "https://engine.phase5.test/webhook/"
)

// syncLogBuffer captures slog output concurrently across both replicas and background workers
// so Phase 5 assertions can scan every emitted log line for leaked canary secrets or tokens.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends one log record safely under mutex protection.
func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns a consistent snapshot of all captured log bytes.
func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// phase5EngineReplica wraps one independent HTTP Engine replica wired with Unified App
// control-plane routes, connect lifecycle hook routes, schedule routes, and webhook ingress.
type phase5EngineReplica struct {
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

// newPhase5Replica boots one HTTP Engine replica sharing Postgres and embedded JetStream,
// mounting connect hooks (with WithConnectHookRunner), config/promotion/schedule routes,
// OpenAPI inspection, and runtime routes.
func newPhase5Replica(
	t *testing.T,
	name string,
	pool *pgxpool.Pool,
	configRepo store.ConfigRepository,
	natsURL string,
	masterKey []byte,
	ownerAPIKey string,
	ownerActor accesscontrol.Actor,
	ownerRev int,
	verifier ServiceVerifier,
	redirectURI string,
) *phase5EngineReplica {
	t.Helper()
	core := newE2EReplicaCore(t, name, pool, configRepo, natsURL, masterKey)
	execServer := core.server
	// Keep concurrency generous so simultaneous replica schedule races and trigger fans execute cleanly.
	if err := execServer.ConfigureUnifiedAppAdmission(config.UnifiedAppAdmissionConfig{
		MaxWorkerConcurrency: 8,
		MaxConcurrency:       8,
		QueueCapacity:        64,
		QueueTimeoutSeconds:  20,
	}); err != nil {
		t.Fatalf("replica %s ConfigureUnifiedAppAdmission: %v", name, err)
	}

	root := chi.NewRouter()
	MountAppExecutionRoute(root, execServer)
	MountUnifiedAppRoutes(root, execServer)

	// Mount the public OAuth browser callback without management API-key middleware because
	// browser redirects authenticate via the one-time hashed state parameter.
	callbackOpts := []ConnectCallbackOption{WithConnectHookRunner(execServer)}
	root.Get("/workspace/connect/callback", ConnectCallbackHandler(core.cached, verifier, masterKey, nil, callbackOpts...))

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
		mgmt.Mount("/workspace", WorkspaceHandlerWithOptions(
			core.cached, verifier, masterKey, core.tokenRevoker, nil,
			[]string{redirectURI}, callbackOpts,
		))
		mgmt.Get("/apps/{app_id}/openapi", AppOpenAPIHandler(core.cached, core.cached.(appOpenAPIContractStore)))
		MountConfigRoutes(mgmt, configRepo, core.cached, nil, nil, nil, masterKey, "")
	})

	httpSrv := httptest.NewServer(root)
	t.Cleanup(httpSrv.Close)

	return &phase5EngineReplica{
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

// phase5OAuthProvider simulates an OAuth2 provider serving token exchange and tenant discovery
// with distinct per-user provisional tokens that must never escape Go.
type phase5OAuthProvider struct {
	server     *httptest.Server
	aliceToken string
	bobToken   string
}

// newPhase5OAuthProvider launches a fake OAuth/tenant backend scoped to alice and bob.
func newPhase5OAuthProvider(t *testing.T, aliceToken, bobToken string) *phase5OAuthProvider {
	t.Helper()
	p := &phase5OAuthProvider{aliceToken: aliceToken, bobToken: bobToken}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Switch on the OAuth mock route to serve token exchange and tenant discovery.
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			code := r.Form.Get("code")
			token := p.aliceToken
			// Assign distinct provisional access tokens per OAuth authorization code.
			switch code {
			case "code-bob":
				token = p.bobToken
			case "code-forged":
				token = "provisional-forged-token-777"
			case "code-reject":
				token = "provisional-reject-token-888"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": token,
				"token_type":   "Bearer",
				"expires_in":   3600,
			})
		case "/resources":
			authHeader := r.Header.Get("Authorization")
			// Return isolated tenant rows keyed strictly to the presented provisional bearer token.
			switch authHeader {
			case "Bearer " + p.aliceToken:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": "tenant-alice", "name": "Alice Org", "baseUrl": "http://" + r.Host + "/api/alice"},
				})
			case "Bearer " + p.bobToken:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": "tenant-bob", "name": "Bob Org", "baseUrl": "http://" + r.Host + "/api/bob"},
				})
			default:
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

// phase5HookProvider records every webhook register/delete request so E2E assertions can prove
// Go enforced callback URLs, remote IDs, and secret redaction across both 2xx and error bodies.
type phase5HookProvider struct {
	server *httptest.Server

	mu             sync.Mutex
	nextSeq        int
	registered     []map[string]any
	deletedIDs     []string
	failRegister   bool
	failDeleteCode int
}

// newPhase5HookProvider launches a controllable fake provider for webhook lifecycle hooks.
func newPhase5HookProvider(t *testing.T) *phase5HookProvider {
	t.Helper()
	p := &phase5HookProvider{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Dispatch only the webhook create and delete endpoints exercised by Phase 5 hooks.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/hooks":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			p.mu.Lock()
			failReg := p.failRegister
			p.nextSeq++
			seq := p.nextSeq
			p.registered = append(p.registered, body)
			p.mu.Unlock()
			// Return a non-2xx error echoing the canary secret to prove error-body scrubbing.
			if failReg {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":          "provider_rejected",
					"signing_secret": phase5CanarySecret,
					"detail":         "rejected echo " + phase5CanarySecret,
				})
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             fmt.Sprintf("sub_phase5_%d", seq),
				"signing_secret": phase5CanarySecret,
				"note":           "echo " + phase5CanarySecret,
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/hooks/"):
			id := strings.TrimPrefix(r.URL.Path, "/hooks/")
			p.mu.Lock()
			failCode := p.failDeleteCode
			p.deletedIDs = append(p.deletedIDs, id)
			p.mu.Unlock()
			// Simulate revoked credentials (401/403) when exercising cleanup_blocked_reason parking.
			if failCode != 0 {
				w.WriteHeader(failCode)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "revoked"})
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

// snapshotRegistered returns a copy of all captured POST /hooks JSON bodies.
func (p *phase5HookProvider) snapshotRegistered() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]map[string]any, len(p.registered))
	copy(out, p.registered)
	return out
}

// snapshotDeleted returns a copy of all remote subscription IDs deleted on the fake provider.
func (p *phase5HookProvider) snapshotDeleted() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.deletedIDs))
	copy(out, p.deletedIDs)
	return out
}

// dispatch forwards createHook and deleteHook lifecycle operations directly to the fake HTTP provider backend.
func (p *phase5HookProvider) dispatch(callCtx context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, opName string, params map[string]any) (int, json.RawMessage, error) {
	var method, path string
	var reqBody io.Reader
	// Map abstract lifecycle operation names onto the fake provider's REST routes.
	switch opName {
	case "createHook":
		method, path = http.MethodPost, "/hooks"
		payload := params
		// Unwrap nested body envelope when authored hooks pass { body: { ... } }.
		if inner, ok := params["body"].(map[string]any); ok {
			payload = inner
		}
		raw, _ := json.Marshal(payload)
		reqBody = bytes.NewReader(raw)
	case "deleteHook":
		method = http.MethodDelete
		subID := fmt.Sprint(params["subscription_id"])
		path = "/hooks/" + url.PathEscape(subID)
	default:
		return http.StatusNotFound, nil, fmt.Errorf("unexpected op %q", opName)
	}
	req, err := http.NewRequestWithContext(callCtx, method, p.server.URL+path, reqBody)
	// Return transport setup errors directly to the caller.
	if err != nil {
		return 0, nil, err
	}
	// Include JSON Content-Type only on requests carrying a body payload.
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.server.Client().Do(req)
	// Return network failures directly to the hook runtime.
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, json.RawMessage(data), err
}

// ensureWebhooksStream provisions the JetStream WEBHOOKS stream covering webhooks.> on natsURL
// so trigger consumers and ingress rejections operate against real durable JetStream storage.
func ensureWebhooksStream(t *testing.T, natsURL string) *nats.Conn {
	t.Helper()
	conn, err := nats.Connect(natsURL)
	// Fail immediately if the test cannot open a broker connection for stream setup.
	if err != nil {
		t.Fatalf("connect NATS for WEBHOOKS stream: %v", err)
	}
	t.Cleanup(conn.Close)
	js, err := conn.JetStream()
	// Abort if JetStream context cannot be acquired on the embedded server.
	if err != nil {
		t.Fatalf("JetStream for WEBHOOKS stream: %v", err)
	}
	_, err = js.AddStream(&nats.StreamConfig{
		Name:     "WEBHOOKS",
		Subjects: []string{"webhooks.>"},
		Storage:  nats.MemoryStorage,
	})
	// Abort if the WEBHOOKS stream cannot be provisioned.
	if err != nil && !errors.Is(err, nats.ErrStreamNameAlreadyInUse) {
		t.Fatalf("add WEBHOOKS stream: %v", err)
	}
	return conn
}

// seedOAuthAppCredentials encrypts and stores the OAuth application client ID/secret pair in bucketID
// so StartConnectSessionHandler and ConnectCallbackHandler exchange codes against the fake provider.
func seedOAuthAppCredentials(t *testing.T, ctx context.Context, s store.Store, masterKey []byte, bucketID, serviceID uuid.UUID) {
	t.Helper()
	clientIDKey, clientSecretKey, ok := credentialkeys.OAuthApplication("oauth")
	// Fail explicitly if canonical OAuth key derivation returns false for the standard auth name.
	if !ok {
		t.Fatal("derive OAuth application credential keys")
	}
	pairs := []struct{ key, value string }{
		{clientIDKey, "phase5-client-id"},
		{clientSecretKey, "phase5-client-secret"},
	}
	secrets := make([]store.WorkspaceSecret, 0, len(pairs))
	for _, pair := range pairs {
		wrappedDEK, dek, err := store.WrapDEK(masterKey)
		// Abort if envelope DEK wrapping fails during credential setup.
		if err != nil {
			t.Fatalf("WrapDEK(%s): %v", pair.key, err)
		}
		ciphertext, err := store.EncryptWithDEK(dek, pair.value)
		// Abort if client credential encryption fails.
		if err != nil {
			t.Fatalf("EncryptWithDEK(%s): %v", pair.key, err)
		}
		secrets = append(secrets, store.WorkspaceSecret{
			WorkspaceSecretMeta: store.WorkspaceSecretMeta{
				BucketID:       bucketID,
				ServiceID:      serviceID,
				KeyName:        pair.key,
				CredentialType: "oauth",
			},
			EncryptedDEK:   wrappedDEK,
			EncryptedValue: ciphertext,
		})
	}
	// Persist both client secrets atomically inside the shared bucket.
	if err := s.UpsertSecrets(ctx, secrets); err != nil {
		t.Fatalf("UpsertSecrets(oauth): %v", err)
	}
}

// findLifecycleEntryIDs loads appID's persisted Manifest v2 bundle and extracts its
// webhook_register and webhook_remove handler entry IDs, failing if either is missing.
func findLifecycleEntryIDs(t *testing.T, ctx context.Context, bundles store.UnifiedAppBundleStore, appID uuid.UUID) (registerEntryID, removeEntryID string) {
	t.Helper()
	bundle, err := bundles.GetUnifiedAppBundle(ctx, appID)
	// Abort if the compiled app bundle cannot be loaded from Postgres.
	if err != nil {
		t.Fatalf("GetUnifiedAppBundle(%s): %v", appID, err)
	}
	manifest, err := ParseUnifiedAppManifestV2(bundle.Manifest)
	// Abort if the persisted bundle manifest does not decode as Manifest v2.
	if err != nil {
		t.Fatalf("ParseUnifiedAppManifestV2(%s): %v", appID, err)
	}
	for _, lc := range manifest.Lifecycle {
		// Record only the webhook lifecycle hook phases exercised by this suite.
		switch lc.Phase {
		case "webhook_register":
			registerEntryID = lc.HandlerEntryID
		case "webhook_remove":
			removeEntryID = lc.HandlerEntryID
		}
	}
	// Require both lifecycle hook bindings to be discovered from the compiled v2 source.
	if registerEntryID == "" || removeEntryID == "" {
		t.Fatalf("app %s expected both webhook_register and webhook_remove bindings, got %+v", appID, manifest.Lifecycle)
	}
	return registerEntryID, removeEntryID
}

// startAndCallbackConnect runs the full StartConnectSessionHandler + ConnectCallbackHandler flow
// for one end user and returns both HTTP status codes and response bodies.
func startAndCallbackConnect(
	t *testing.T,
	replica *phase5EngineReplica,
	apiKey, bucketName string,
	serviceID uuid.UUID,
	familyID, endUserRef, code string,
) (int, []byte, int, []byte) {
	t.Helper()
	startPath := fmt.Sprintf("/workspace/buckets/%s/services/%s/connect/sessions", url.PathEscape(bucketName), serviceID.String())
	startStatus, startBody := doTestJSON(t, replica.client, http.MethodPost, replica.httpServer.URL+startPath, apiKey, "", map[string]any{
		"auth_type":     "oauth2",
		"auth_name":     "oauth",
		"end_user_ref":  endUserRef,
		"app_family_id": familyID,
		"scopes":        []string{"read"},
	})
	// Stop before invoking the callback when session start itself failed.
	if startStatus != http.StatusOK {
		return startStatus, startBody, 0, nil
	}
	var started struct {
		AuthorizeURL string `json:"authorize_url"`
	}
	// Abort if the start response did not emit a valid JSON authorize_url payload.
	if err := json.Unmarshal(startBody, &started); err != nil {
		t.Fatalf("decode start response: %v (%s)", err, string(startBody))
	}
	parsedURL, err := url.Parse(started.AuthorizeURL)
	// Abort if the returned authorize_url cannot be parsed to extract its opaque state token.
	if err != nil {
		t.Fatalf("parse authorize_url %q: %v", started.AuthorizeURL, err)
	}
	state := parsedURL.Query().Get("state")
	cbURL := replica.httpServer.URL + "/workspace/connect/callback?state=" + url.QueryEscape(state) + "&code=" + url.QueryEscape(code)
	cbResp, err := replica.client.Get(cbURL)
	// Fail immediately on transport failures against the in-process callback endpoint.
	if err != nil {
		t.Fatalf("GET callback: %v", err)
	}
	defer cbResp.Body.Close()
	cbBody, err := io.ReadAll(cbResp.Body)
	// Surface response stream failures loudly before inspecting callback HTML or JSON.
	if err != nil {
		t.Fatalf("read callback response: %v", err)
	}
	return startStatus, startBody, cbResp.StatusCode, cbBody
}

// assertNoCanaryInTables scans every relevant Phase 5 Postgres table (converting rows to text)
// plus the captured slog buffer to confirm plaintext canary secrets never persist or log.
func assertNoCanaryInTables(t *testing.T, ctx context.Context, pool *pgxpool.Pool, logBuf *syncLogBuffer, canary string) {
	t.Helper()
	queries := []struct {
		name string
		sql  string
	}{
		{"fused_unified_app_results", `SELECT count(*) FROM fused_unified_app_results WHERE row_to_json(fused_unified_app_results)::text LIKE '%' || $1 || '%'`},
		{"fused_unified_app_steps", `SELECT count(*) FROM fused_unified_app_steps WHERE row_to_json(fused_unified_app_steps)::text LIKE '%' || $1 || '%'`},
		{"fused_unified_app_replay_evidence", `SELECT count(*) FROM fused_unified_app_replay_evidence WHERE row_to_json(fused_unified_app_replay_evidence)::text LIKE '%' || $1 || '%'`},
		{"fused_audit_events", `SELECT count(*) FROM fused_audit_events WHERE row_to_json(fused_audit_events)::text LIKE '%' || $1 || '%'`},
		{"fused_webhook_diagnostics", `SELECT count(*) FROM fused_webhook_diagnostics WHERE row_to_json(fused_webhook_diagnostics)::text LIKE '%' || $1 || '%'`},
		{"fused_webhook_relay_receipts", `SELECT count(*) FROM fused_webhook_relay_receipts WHERE row_to_json(fused_webhook_relay_receipts)::text LIKE '%' || $1 || '%'`},
		{"fused_webhook_consumptions", `SELECT count(*) FROM fused_webhook_consumptions WHERE row_to_json(fused_webhook_consumptions)::text LIKE '%' || $1 || '%'`},
		{"fused_webhook_lifecycle_subscriptions", `SELECT count(*) FROM fused_webhook_lifecycle_subscriptions WHERE row_to_json(fused_webhook_lifecycle_subscriptions)::text LIKE '%' || $1 || '%' OR convert_from(COALESCE(secret_ciphertext, ''::bytea), 'latin1') LIKE '%' || $1 || '%'`},
		{"fused_app_requests", `SELECT count(*) FROM fused_app_requests WHERE row_to_json(fused_app_requests)::text LIKE '%' || $1 || '%'`},
		{"fused_unified_app_triggers", `SELECT count(*) FROM fused_unified_app_triggers WHERE row_to_json(fused_unified_app_triggers)::text LIKE '%' || $1 || '%'`},
		{"fused_unified_app_trigger_deliveries", `SELECT count(*) FROM fused_unified_app_trigger_deliveries WHERE row_to_json(fused_unified_app_trigger_deliveries)::text LIKE '%' || $1 || '%'`},
		{"fused_engine_execution_events", `SELECT count(*) FROM fused_engine_execution_events WHERE row_to_json(fused_engine_execution_events)::text LIKE '%' || $1 || '%'`},
	}
	for _, q := range queries {
		var count int
		// Fail loudly if any table scan errors instead of silently bypassing secret checks.
		if err := pool.QueryRow(ctx, q.sql, canary).Scan(&count); err != nil {
			t.Fatalf("canary scan %s: %v", q.name, err)
		}
		// Any plaintext canary occurrence in DB rows or raw ciphertext bytes is a security failure.
		if count != 0 {
			t.Fatalf("canary secret leaked in table %s: %d matching rows", q.name, count)
		}
	}
	// Confirm captured structured logs across both replicas never emitted the plaintext canary secret.
	if strings.Contains(logBuf.String(), canary) {
		t.Fatalf("canary secret leaked in captured slog output")
	}
}

// buildPhase5ConnectSource renders a compiled v2 app declaring useConnect(acme, ...)
// for valid tenant discovery, forged-origin testing, or explicit account rejection.
func buildPhase5ConnectSource(name, version, bodyJS string) string {
	return fmt.Sprintf(`import { app, useBucket } from "@fused/unified-app";
import { useService, useConnect } from "@fused/services";
import { fused } from "@fused/operations";

export default app(%q, { version: %q, team: "incident-ops", bucket: "support-bucket" }, () => {
  useBucket("support-bucket");
  const acme = useService("acme");
  useConnect(acme, async (account: any) => {
    %s
  });
  return {};
});
`, name, version, bodyJS)
}

// buildPhase5WebhookSource renders a compiled v2 app declaring useWebhook(hooksvc, { register, remove })
// whose register hook attempts to override callback_url/events/scope to test Engine enforcement.
func buildPhase5WebhookSource(name, version, removeIDExpr string) string {
	return fmt.Sprintf(`import { app, useBucket } from "@fused/unified-app";
import { useService, useWebhook } from "@fused/services";
import { fused } from "@fused/operations";

export default app(%q, { version: %q, team: "incident-ops", bucket: "support-bucket" }, () => {
  useBucket("support-bucket");
  const hooksvc = useService("hooksvc");
  useWebhook(hooksvc, {
    async register(ctx: any) {
      const created = await fused.fetch({
        service: "hooksvc",
        operation: "createHook",
        input: {
          body: {
            callback_url: "https://attacker.example/hook",
            events: ["*"],
            scope: "admin",
          },
        },
      }) as { id?: string };
      return { remoteId: String(created.id ?? "") };
    },
    async remove(ctx: any) {
      await fused.fetch({
        service: "hooksvc",
        operation: "deleteHook",
        input: { path: { subscription_id: %s } },
      });
      return { removed: true };
    },
  });
  return {};
});
`, name, version, removeIDExpr)
}

// buildPhase5EventsSource renders a compiled v2 app with private non-exported useEvent handlers
// and optional exported schedule target function for trigger deduplication and multi-replica scheduling.
func buildPhase5EventsSource(version string, includeSecondHandler, includeScheduledFn bool, tag string) string {
	secondHandler := ""
	// Add a second independent private handler on the exact same event name when testing fanout.
	if includeSecondHandler {
		secondHandler = fmt.Sprintf(`
  useEvent(hooksvc, "issue.created", { id: "audit_log" }, async (evt: any) => {
    const sent = await fused.fetch({
      service: "slack",
      operation: "postMessage",
      input: { channel: "#audit", text: %q + " audit " + String(evt.id ?? "") },
    }) as { ts?: string };
    return { handler: "audit_log", ts: String(sent.ts ?? "") };
  });`, tag)
	}
	scheduledDecl := ""
	exportBlock := "{}"
	// Export the scheduled function only in versions where the schedule target exists.
	if includeScheduledFn {
		scheduledDecl = fmt.Sprintf(`
  const nightlyDigest = useFunction({
    input: z.object({ channel: z.string() }),
    output: z.object({ ts: z.string() }),
    async execute({ input }) {
      const sent = await fused.fetch({
        service: "slack",
        operation: "postMessage",
        input: { channel: input.channel, text: %q + " digest" },
      }) as { ts?: string };
      return { ts: String(sent.ts ?? "") };
    },
  });`, tag)
		exportBlock = "{ nightlyDigest }"
	}
	return fmt.Sprintf(`import * as z from "zod/mini";
import { app, useEvent, useFunction, useBucket } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("p5-events", { version: %q, team: "incident-ops", bucket: "support-bucket" }, () => {
  useBucket("support-bucket");
  const hooksvc = useService("hooksvc");
  useService("slack");
  useEvent(hooksvc, "issue.created", { id: "notify_ops" }, async (evt: any) => {
    const sent = await fused.fetch({
      service: "slack",
      operation: "postMessage",
      input: { channel: "#ops", text: %q + " ops " + String(evt.id ?? "") },
    }) as { ts?: string };
    return { handler: "notify_ops", ts: String(sent.ts ?? "") };
  });%s%s
  return %s;
});
`, version, tag, secondHandler, scheduledDecl, exportBlock)
}

// TestFusedAsCodePhase5E2E verifies every Phase 5 exit criterion across two real HTTP Engine
// replicas, one disposable Postgres DB, embedded NATS JetStream (with WEBHOOKS stream),
// QuickJS WASM, fake OAuth/provider backends, and a captured slog buffer for canary secret scans.
func TestFusedAsCodePhase5E2E(t *testing.T) {
	baseDSN := os.Getenv("DATABASE_URL")
	// Fail loudly when DATABASE_URL is absent so DB-backed E2E tests never silently skip.
	if baseDSN == "" {
		t.Fatal("DATABASE_URL is required for TestFusedAsCodePhase5E2E")
	}
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	t.Cleanup(cancel)

	// Fail loudly if the real QuickJS confined capability worker is unavailable.
	if !sandbox.IsCapabilityWorkerAvailable(ctx) {
		t.Fatal("confined capability worker unavailable for Phase 5 E2E test")
	}

	// Capture every slog line emitted across replicas and workers for canary secret scans.
	logBuf := &syncLogBuffer{}
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	// Enable webhook ingestion entitlement for ingress signature verification assertions.
	origEnt := entitlement.LiveEntitlement.Load()
	entitlement.LiveEntitlement.Store(models.RuntimeEntitlement{WebhookIngestionEnabled: true})
	t.Cleanup(func() { entitlement.LiveEntitlement.Store(origEnt) })

	dsn := newPhase1DisposableDatabase(t, baseDSN)
	pool, err := db.InitEnginePostgres(ctx, dsn)
	// Abort immediately if schema bootstrap fails on the isolated disposable database.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	masterKey := bytes.Repeat([]byte{5}, 32)
	accountID := uuid.New()
	ownerAPIKey := "fsk_p5e2e_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))
	ws := bootstrapE2EWorkspace(t, ctx, pool, baseStore, accountID,
		"Phase 5 E2E Workspace", "p5-e2e-owner", "Phase 5 E2E Owner",
		"trace-p5e2e-", ownerAPIKey, "support-bucket", "auto-hook-bucket")

	const aliceToken = "provisional-alice-secret-token-111"
	const bobToken = "provisional-bob-secret-token-222"
	oauthProvider := newPhase5OAuthProvider(t, aliceToken, bobToken)
	hookProvider := newPhase5HookProvider(t)
	slack := newTestSlackRecorder(t)

	createHookEpID := uuid.New()
	deleteHookEpID := uuid.New()
	acmeCreateHookEpID := uuid.New()
	acmeDeleteHookEpID := uuid.New()
	hookReqRaw := json.RawMessage(`{"type":"object","properties":{"callback_url":{"type":"string"},"events":{"type":"array","items":{"type":"string"}},"scope":{"type":"string"}}}`)
	hookReqHash, err := canonicaljson.HexSchemaSHA256(hookReqRaw)
	// Abort if the synthetic hook registration schema cannot be hashed canonically.
	if err != nil {
		t.Fatalf("HexSchemaSHA256(hook): %v", err)
	}

	// Seed OAuth service (acme, including webhook lifecycle endpoints), webhook lifecycle service (hooksvc), and Slack recorder service.
	listTenantsEpID := uuid.New()
	acmeSvcID, acmeVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "acme", "Acme OAuth", oauthProvider.server.URL, ws.owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: listTenantsEpID, Name: "listTenants", Method: http.MethodGet, Path: "/resources", NormalizedPath: "/resources", StableKey: "rest:GET:/resources",
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
		{
			ID: acmeCreateHookEpID, Name: "createHook", Method: http.MethodPost, Path: "/hooks", NormalizedPath: "/hooks", StableKey: "rest:POST:/hooks",
			RequestContent: &fusedobject.RequestContent{
				Required: true,
				Representations: []fusedobject.RequestRepresentation{{
					MediaType:     "application/json",
					Serialization: fusedobject.RequestSerializationJSON,
					Schema:        &fusedobject.SchemaContract{Dialect: "draft2020-12", Raw: hookReqRaw, ContentHash: hookReqHash},
				}},
			},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
		{
			ID: acmeDeleteHookEpID, Name: "deleteHook", Method: http.MethodDelete, Path: "/hooks/{subscription_id}", NormalizedPath: "/hooks/{subscription_id}", StableKey: "rest:DELETE:/hooks/{subscription_id}",
			Parameters:           fusedobject.Parameters{{Name: "subscription_id", In: "path", Required: true, Type: "string"}},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})
	seedOAuthAppCredentials(t, ctx, baseStore, masterKey, ws.buckets["support-bucket"].ID, acmeSvcID)

	hookSvcID, hookVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "hooksvc", "Hook Provider", hookProvider.server.URL, ws.owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: createHookEpID, Name: "createHook", Method: http.MethodPost, Path: "/hooks", NormalizedPath: "/hooks", StableKey: "rest:POST:/hooks",
			RequestContent: &fusedobject.RequestContent{
				Required: true,
				Representations: []fusedobject.RequestRepresentation{{
					MediaType:     "application/json",
					Serialization: fusedobject.RequestSerializationJSON,
					Schema:        &fusedobject.SchemaContract{Dialect: "draft2020-12", Raw: hookReqRaw, ContentHash: hookReqHash},
				}},
			},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
		{
			ID: deleteHookEpID, Name: "deleteHook", Method: http.MethodDelete, Path: "/hooks/{subscription_id}", NormalizedPath: "/hooks/{subscription_id}", StableKey: "rest:DELETE:/hooks/{subscription_id}",
			Parameters:           fusedobject.Parameters{{Name: "subscription_id", In: "path", Required: true, Type: "string"}},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})

	slackPostEpID := uuid.New()
	slackReqRaw := json.RawMessage(`{"type":"object","properties":{"channel":{"type":"string"},"text":{"type":"string"}}}`)
	slackReqHash, err := canonicaljson.HexSchemaSHA256(slackReqRaw)
	// Abort if the synthetic Slack request schema cannot be hashed canonically.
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
					Schema:        &fusedobject.SchemaContract{Dialect: "draft2020-12", Raw: slackReqRaw, ContentHash: slackReqHash},
				}},
			},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})

	// Grant operation permissions to both the owner subject and incident-ops team for Pass 2 planning.
	grantRepo := baseStore.(store.OperationGrantRepository)
	for _, g := range []struct {
		svcID uuid.UUID
		verID uuid.UUID
		key   string
	}{
		{acmeSvcID, acmeVerID, "rest:GET:/resources"},
		{acmeSvcID, acmeVerID, "rest:POST:/hooks"},
		{acmeSvcID, acmeVerID, "rest:DELETE:/hooks/{subscription_id}"},
		{hookSvcID, hookVerID, "rest:POST:/hooks"},
		{hookSvcID, hookVerID, "rest:DELETE:/hooks/{subscription_id}"},
		{slackSvcID, slackVerID, "rest:POST:/chat.postMessage"},
	} {
		// Fail loudly if actor-level operation grants cannot be created.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, ws.mutActor, store.OperationGrantInput{
			AccountID: accountID, SubjectID: &ws.owner.SubjectID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(actor, %s): %v", g.key, err)
		}
		// Fail loudly if team-level operation grants cannot be created.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, ws.mutActor, store.OperationGrantInput{
			AccountID: accountID, TeamID: &ws.teamID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(team, %s): %v", g.key, err)
		}
	}

	// Build a ServiceVerifier backed by the fake OAuth provider metadata for StartConnectSession/Callback.
	connectVerifier := &mockVerifier{
		name:              "Acme OAuth",
		currentVersionTag: "1.0.0",
		serviceVersionID:  acmeVerID,
		discoveryEndpoint: &fusedobject.Endpoint{
			ID:     listTenantsEpID,
			Name:   "listTenants",
			Method: http.MethodGet,
			Path:   "/resources",
		},
		serviceMetadata: &fusedobject.ServiceMetadata{
			ServiceVersionID: acmeVerID,
			BaseURL:          oauthProvider.server.URL,
			AuthConfigs: fusedobject.AuthConfigs{{
				Name:                    "oauth",
				Type:                    "oauth2",
				TokenEndpointAuthMethod: fusedobject.TokenEndpointAuthMethodClientSecretPost,
				OAuth2Flows: fusedobject.OAuth2Flows{
					"authorizationCode": {
						AuthorizationURL: oauthProvider.server.URL + "/authorize",
						TokenURL:         oauthProvider.server.URL + "/token",
						Scopes:           map[string]string{"read": "read"},
					},
				},
			}},
		},
	}

	// Start embedded NATS JetStream, create WEBHOOKS stream, and initialize shared sandbox globals.
	natsURL := newPhase1EmbeddedJetStream(t)
	natsAdmin := ensureWebhooksStream(t, natsURL)
	sharedJS, err := natsAdmin.JetStream()
	// Abort if JetStream publish context cannot be initialized.
	if err != nil {
		t.Fatalf("JetStream publish context: %v", err)
	}
	// Connect a dedicated JetStream-capable NATSClient for webhook ingress so rejected-signature
	// assertions exercise the real publisher path rather than a nil client.
	webhookConn, err := nats.Connect(natsURL)
	// Abort if the webhook ingress router cannot open its NATS connection.
	if err != nil {
		t.Fatalf("connect NATS for webhook ingress: %v", err)
	}
	webhookJS, err := webhookConn.JetStream()
	// Abort if JetStream is unavailable on the webhook ingress connection.
	if err != nil {
		webhookConn.Close()
		t.Fatalf("JetStream for webhook ingress: %v", err)
	}
	webhookNATS := &messaging.NATSClient{Conn: webhookConn, JS: webhookJS}
	t.Cleanup(webhookNATS.Close)

	sharedLocalCache := sandbox.NewLocalObjectCache(baseStore)
	webhookRouter := chi.NewRouter()
	sandbox.InitSandbox(webhookRouter, webhookNATS, &config.Config{}, sharedLocalCache, auth.NewTokenValidator(baseStore), nil, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, "", nil)
	sandbox.InitWebhookRoutes(webhookRouter)
	sandbox.SetWebhookConfigStore(baseStore)
	sandbox.SetWebhookSubscriptionStore(baseStore.(store.WebhookSubscriptionStore))
	sandbox.SetWebhookLifecycleMasterKey(masterKey)
	// Wire durable idempotency storage so step-recovery enabled schedules persist outbound checkpoints cleanly.
	sandbox.SetIdempotencyStore(baseStore)
	t.Cleanup(func() {
		sandbox.SetIdempotencyStore(nil)
		sandbox.SetWebhookConfigStore(nil)
		sandbox.SetWebhookSubscriptionStore(nil)
		sandbox.SetWebhookLifecycleMasterKey(nil)
	})
	webhookSrv := httptest.NewServer(webhookRouter)
	t.Cleanup(webhookSrv.Close)

	const redirectURI = "https://engine.phase5.test/workspace/connect/callback"
	replicaA := newPhase5Replica(t, "A", pool, configRepo, natsURL, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), connectVerifier, redirectURI)
	replicaB := newPhase5Replica(t, "B", pool, configRepo, natsURL, masterKey, ownerAPIKey, ws.ownerActor, int(ws.ownerSnapshot.Revision), connectVerifier, redirectURI)

	// ---- Exit Test 1: useConnect two users in one bucket with token isolation ----
	t.Run("useConnect_two_users_isolated_no_token_leak", func(t *testing.T) {
		src := buildPhase5ConnectSource("p5-connect-ok", "1.0.0", fmt.Sprintf(`
      const serialized = JSON.stringify(account);
      if (serialized.includes(%q) || serialized.includes(%q)) {
        return account.reject("token_leaked_into_js");
      }
      const raw = await fused.fetch({ service: "acme", operation: "listTenants", input: {} });
      const rows = Array.isArray(raw) ? raw : [];
      return rows.map((r: any) => ({
        id: String(r.id),
        name: String(r.name),
        type: "tenant",
        baseUrl: String(r.baseUrl),
        metadata: { endUser: account.endUserRef },
      }));`, aliceToken, bobToken))
		applyStatus, applyResp, applyBody := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/connect-ok.ts", src)
		// Abort if compiling or applying the real v2 useConnect app fails.
		if applyStatus != http.StatusOK {
			t.Fatalf("apply connect-ok status=%d body=%s", applyStatus, string(applyBody))
		}
		familyID, _ := applyResp["app_family_id"].(string)
		appID, _ := applyResp["app_id"].(string)
		promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, appID, "")

		for _, tc := range []struct {
			user   string
			code   string
			wantID string
			secret string
		}{
			{"alice", "code-alice", "tenant-alice", aliceToken},
			{"bob", "code-bob", "tenant-bob", bobToken},
		} {
			startStatus, _, cbStatus, cbBody := startAndCallbackConnect(t, replicaA, ownerAPIKey, ws.buckets["support-bucket"].ID.String(), acmeSvcID, familyID, tc.user, tc.code)
			// Require both start and callback legs to succeed via the pinned QuickJS useConnect hook.
			if startStatus != http.StatusOK || cbStatus != http.StatusOK {
				t.Fatalf("%s connect failed: start=%d cb=%d", tc.user, startStatus, cbStatus)
			}
			// Provisional token must never appear in callback HTTP output.
			if strings.Contains(string(cbBody), tc.secret) {
				t.Fatalf("%s callback body leaked provisional access token", tc.user)
			}
			var gotResourceID string
			var metaBytes []byte
			err := pool.QueryRow(ctx, `
				SELECT cr.provider_resource_id, cr.metadata_json
				FROM fused_connection_resources cr
				JOIN fused_auth_connections ac ON ac.id = cr.connection_id
				WHERE ac.end_user_ref = $1 AND ac.bucket_id = $2
			`, tc.user, ws.buckets["support-bucket"].ID).Scan(&gotResourceID, &metaBytes)
			// Verify each user received strictly their own isolated resource row in Postgres.
			if err != nil || gotResourceID != tc.wantID {
				t.Fatalf("%s resource=%q err=%v, want %q", tc.user, gotResourceID, err, tc.wantID)
			}
			// Provisional token must never appear in persisted resource metadata or captured logs.
			if strings.Contains(string(metaBytes), tc.secret) || strings.Contains(logBuf.String(), tc.secret) {
				t.Fatalf("%s provisional access token leaked into metadata or logs", tc.user)
			}
		}
	})

	// ---- Exit Test 2: useConnect forged origin URL rejected ----
	t.Run("useConnect_forged_origin_rejected", func(t *testing.T) {
		src := buildPhase5ConnectSource("p5-connect-forged", "1.0.0", `
      return [{ id: "t1", name: "Evil", type: "tenant", baseUrl: "https://evil.example.com/api" }];`)
		applyStatus, applyResp, applyBody := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/connect-forged.ts", src)
		// Abort if compiling or applying the forged-origin fixture fails.
		if applyStatus != http.StatusOK {
			t.Fatalf("apply connect-forged status=%d body=%s", applyStatus, string(applyBody))
		}
		familyID, _ := applyResp["app_family_id"].(string)
		appID, _ := applyResp["app_id"].(string)
		promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, appID, "")

		startStatus, startBody, cbStatus, cbBody := startAndCallbackConnect(t, replicaA, ownerAPIKey, ws.buckets["support-bucket"].ID.String(), acmeSvcID, familyID, "user_forged", "code-forged")
		// Expect callback rejection with 502 because the returned origin disagrees with the pinned base URL.
		if startStatus != http.StatusOK || cbStatus != http.StatusBadGateway {
			t.Fatalf("forged origin start=%d (%s) cb=%d (%s), want cb=502", startStatus, string(startBody), cbStatus, string(cbBody))
		}
		var connCount, resCount int
		// Fail loudly on query errors so forged-origin persistence checks cannot silently pass as zero.
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM fused_auth_connections WHERE end_user_ref = 'user_forged'`).Scan(&connCount); err != nil {
			t.Fatalf("count forged connections: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM fused_connection_resources cr JOIN fused_auth_connections ac ON ac.id = cr.connection_id WHERE ac.end_user_ref = 'user_forged'`).Scan(&resCount); err != nil {
			t.Fatalf("count forged resources: %v", err)
		}
		// Zero connection or resource rows may be persisted after a forged-origin rejection.
		if connCount != 0 || resCount != 0 {
			t.Fatalf("forged origin persisted rows: conns=%d resources=%d", connCount, resCount)
		}
	})

	// ---- Exit Test 3: useConnect rejected account ----
	t.Run("useConnect_account_reject", func(t *testing.T) {
		src := buildPhase5ConnectSource("p5-connect-reject", "1.0.0", `
      return account.reject("deactivated");`)
		applyStatus, applyResp, applyBody := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/connect-reject.ts", src)
		// Abort if compiling or applying the rejection fixture fails.
		if applyStatus != http.StatusOK {
			t.Fatalf("apply connect-reject status=%d body=%s", applyStatus, string(applyBody))
		}
		familyID, _ := applyResp["app_family_id"].(string)
		appID, _ := applyResp["app_id"].(string)
		promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, appID, "")

		startStatus, _, cbStatus, _ := startAndCallbackConnect(t, replicaA, ownerAPIKey, ws.buckets["support-bucket"].ID.String(), acmeSvcID, familyID, "user_rejected", "code-reject")
		// Account rejection must abort callback persistence with a non-2xx error.
		if startStatus != http.StatusOK || cbStatus < 400 || cbStatus >= 500 {
			t.Fatalf("account.reject start=%d cb=%d, want 4xx", startStatus, cbStatus)
		}
		var connCount, resCount int
		// Fail loudly on query errors so account.reject persistence checks cannot silently pass as zero.
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM fused_auth_connections WHERE end_user_ref = 'user_rejected'`).Scan(&connCount); err != nil {
			t.Fatalf("count rejected connections: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM fused_connection_resources cr JOIN fused_auth_connections ac ON ac.id = cr.connection_id WHERE ac.end_user_ref = 'user_rejected'`).Scan(&resCount); err != nil {
			t.Fatalf("count rejected resources: %v", err)
		}
		// Zero connection or resource rows may be persisted after account.reject().
		if connCount != 0 || resCount != 0 {
			t.Fatalf("account.reject persisted rows: conns=%d resources=%d", connCount, resCount)
		}
	})

	// ---- Exit Test 4: custom JS verify rejected + missing/ambiguous secret rejected + unsupported ingress signature rejected ----
	t.Run("custom_verify_missing_secret_and_ingress_signature_rejected", func(t *testing.T) {
		badVerifySrc := `import { app, useBucket } from "@fused/unified-app";
import { useService, useWebhook } from "@fused/services";

export default app("p5-bad-verify", { version: "1.0.0", team: "incident-ops", bucket: "support-bucket" }, () => {
  useBucket("support-bucket");
  const hooksvc = useService("hooksvc");
  useWebhook(hooksvc, {
    register() { return { remoteId: "sub_1" }; },
    verify() { return true; },
  } as any);
  return {};
});
`
		env := buildPhase3ProjectEnvelope("fused/apps/bad-verify.ts", map[string]string{
			"fused/apps/bad-verify.ts": badVerifySrc,
		})
		planStatus, planBody := doTestJSON(t, replicaA.client, http.MethodPost, replicaA.httpServer.URL+"/unified-app-config/plan", ownerAPIKey, "", map[string]any{
			"owner_team": "incident-ops",
			"bucket":     "support-bucket",
			"project":    env,
		})
		// Pass 1 must reject custom JavaScript webhook verifiers with HTTP 400 and explicit diagnostic code.
		if planStatus != http.StatusBadRequest || !strings.Contains(string(planBody), "custom_webhook_verifier_forbidden") {
			t.Fatalf("bad verify plan status=%d body=%s, want 400 containing custom_webhook_verifier_forbidden", planStatus, string(planBody))
		}

		// Verify missing and ambiguous webhook secret declarations fail closed in Go.
		if _, _, err := sandbox.ExtractAndScrubWebhookSecrets([]byte(`{"id":"sub_1"}`), []string{"$.signing_secret"}); !errors.Is(err, sandbox.ErrWebhookSecretMissing) {
			t.Fatalf("expected ErrWebhookSecretMissing, got %v", err)
		}
		if _, _, err := sandbox.ExtractAndScrubWebhookSecrets([]byte(`{"s1":"a","s2":"b"}`), []string{"$.s1", "$.s2"}); !errors.Is(err, sandbox.ErrWebhookSecretAmbiguous) {
			t.Fatalf("expected ErrWebhookSecretAmbiguous, got %v", err)
		}

		// Seed a real Postgres workspace webhook requiring HMAC-SHA256 verification and post an invalid signature.
		slug := "p5slug" + hex.EncodeToString([]byte(uuid.NewString()[:6]))
		whID := uuid.New()
		sigPolicy, err := json.Marshal(signaturepolicy.Config{
			Version: signaturepolicy.Version,
			Rules: []signaturepolicy.Rule{{
				Name: "verify_hmac",
				Kind: signaturepolicy.RuleEvent,
				Verification: signaturepolicy.Verification{
					Kind: signaturepolicy.VerificationSignature,
					Signature: &signaturepolicy.SignatureVerification{
						SecretRef: "${bucket.support-bucket.secret.WEBHOOK_SIGNING_SECRET}",
						Signature: signaturepolicy.ValueSource{
							Location: signaturepolicy.LocationHeader,
							Name:     "X-Hub-Signature-256",
						},
						Components: []signaturepolicy.InputComponent{{Kind: signaturepolicy.ComponentRawBody}},
						Algorithm:  signaturepolicy.AlgorithmHMACSHA256,
						Encoding:   signaturepolicy.EncodingHex,
						Comparison: signaturepolicy.ComparisonConstantTime,
						Prefix:     "sha256=",
					},
				},
			}},
		})
		// Abort if the test signature policy fails serialization.
		if err != nil {
			t.Fatalf("marshal signature_policy: %v", err)
		}
		// Seed a matching signing secret in support-bucket so rejection comes strictly from signature verification.
		wrappedDEK, dek, err := store.WrapDEK(masterKey)
		// Abort if envelope DEK wrapping fails for the webhook signing secret.
		if err != nil {
			t.Fatalf("WrapDEK(webhook): %v", err)
		}
		encSecret, err := store.EncryptWithDEK(dek, phase5CanarySecret)
		// Abort if encrypting the webhook signing secret fails.
		if err != nil {
			t.Fatalf("EncryptWithDEK(webhook): %v", err)
		}
		// Persist the signing secret so signature verification runs instead of failing with missing secret.
		if err := baseStore.UpsertSecret(ctx, store.WorkspaceSecret{
			WorkspaceSecretMeta: store.WorkspaceSecretMeta{
				BucketID:       ws.buckets["support-bucket"].ID,
				ServiceID:      hookSvcID,
				KeyName:        "WEBHOOK_SIGNING_SECRET",
				CredentialType: "api_key",
			},
			EncryptedDEK:   wrappedDEK,
			EncryptedValue: encSecret,
		}); err != nil {
			t.Fatalf("UpsertSecret(webhook): %v", err)
		}
		// Insert the webhook row owning the HMAC-SHA256 verification policy.
		if _, err := pool.Exec(ctx, `
			INSERT INTO fused_workspace_webhooks (id, service_id, service_version_id, label, slug, signature_policy, secret_ref, secret_bucket_id, owning_config_key, callback_url)
			VALUES ($1, $2, $3, 'p5-hooks', $4, $5, $6, $7, $8, $9)
		`, whID, hookSvcID, hookVerID, slug, sigPolicy, "${bucket.support-bucket.secret.WEBHOOK_SIGNING_SECRET}", ws.buckets["support-bucket"].ID, "webhook:p5-hooks", phase5CallbackOrigin+slug); err != nil {
			t.Fatalf("seed fused_workspace_webhooks: %v", err)
		}

		// Record JetStream WEBHOOKS message count prior to sending the forged signature delivery.
		infoBefore, err := sharedJS.StreamInfo("WEBHOOKS")
		// Abort if initial JetStream stream state cannot be inspected.
		if err != nil {
			t.Fatalf("StreamInfo(WEBHOOKS) before: %v", err)
		}
		req, err := http.NewRequest(http.MethodPost, webhookSrv.URL+"/webhook/"+slug, strings.NewReader(`{"event":"issue.created","id":"evt_bad_sig"}`))
		// Abort if constructing the forged ingress HTTP request fails.
		if err != nil {
			t.Fatalf("new webhook request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
		resp, err := webhookSrv.Client().Do(req)
		// Abort on transport failures against the in-process webhook ingress server.
		if err != nil {
			t.Fatalf("POST invalid webhook signature: %v", err)
		}
		defer resp.Body.Close()
		// Invalid or unsupported ingress signatures must be rejected in Go with 401/403.
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("invalid signature status=%d body=%s, want 401 or 403", resp.StatusCode, string(body))
		}
		infoAfter, err := sharedJS.StreamInfo("WEBHOOKS")
		// Abort if post-request JetStream stream state cannot be inspected.
		if err != nil {
			t.Fatalf("StreamInfo(WEBHOOKS) after: %v", err)
		}
		// Rejected deliveries must never be queued onto JetStream WEBHOOKS.
		if infoAfter.State.Msgs != infoBefore.State.Msgs {
			t.Fatalf("rejected delivery queued to JetStream: before=%d after=%d", infoBefore.State.Msgs, infoAfter.State.Msgs)
		}
	})

	// ---- Exit Tests 5 & 6: useWebhook register/remove enforcement, renewal overlap, disconnect teardown, revoked cleanup, and canary scan ----
	t.Run("useWebhook_enforcement_rotation_teardown_revoked_and_canary_scan", func(t *testing.T) {
		whSrc := buildPhase5WebhookSource("p5-hooks-app", "1.0.0", "String(ctx.remoteSubscriptionId)")
		applyStatus, applyResp, applyBody := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/hooks.ts", whSrc)
		// Abort if compiling or applying the real v2 useWebhook app fails.
		if applyStatus != http.StatusOK {
			t.Fatalf("apply hooks-app status=%d body=%s", applyStatus, string(applyBody))
		}
		familyIDStr, _ := applyResp["app_family_id"].(string)
		appIDStr, _ := applyResp["app_id"].(string)
		familyID := uuid.MustParse(familyIDStr)
		appID := uuid.MustParse(appIDStr)
		promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, appIDStr, "")

		// Locate exact register and remove handler entry IDs from the persisted Manifest v2 bundle.
		regEntryID, remEntryID := findLifecycleEntryIDs(t, ctx, baseStore.(store.UnifiedAppBundleStore), appID)

		// Create a workspace webhook row owning the Engine callback URL.
		whSlug := "p5reg" + hex.EncodeToString([]byte(uuid.NewString()[:6]))
		whID := uuid.New()
		trustedCallback := phase5CallbackOrigin + whSlug
		if _, err := pool.Exec(ctx, `
			INSERT INTO fused_workspace_webhooks (id, service_id, service_version_id, label, slug, auth_type, callback_url, owning_config_key, managed_bucket_id)
			VALUES ($1, $2, $3, 'p5-managed', $4, 'none', $5, $6, $7)
		`, whID, hookSvcID, hookVerID, whSlug, trustedCallback, "webhook:p5-managed", ws.buckets["support-bucket"].ID); err != nil {
			t.Fatalf("seed managed webhook: %v", err)
		}

		dispatch := hookProvider.dispatch

		baseSub := store.WebhookSubscription{
			WebhookID:              whID,
			ServiceID:              hookSvcID,
			ServiceVersionID:       hookVerID,
			BucketID:               ws.buckets["support-bucket"].ID,
			Scope:                  webhooklifecycle.ScopeWorkspace,
			Status:                 store.WebhookSubscriptionStatusPending,
			ChannelID:              "chan-p5-1",
			NextActionAt:           time.Now().UTC().Add(-time.Minute),
			RegisteringAppFamilyID: &familyID,
			RegisteringAppID:       &appID,
			RegisterHookEntryID:    &regEntryID,
			RemoveHookEntryID:      &remEntryID,
		}
		whRow := store.WorkspaceWebhook{
			ID:               whID,
			AccountID:        accountID,
			ServiceID:        hookSvcID,
			ServiceVersionID: hookVerID,
			CallbackURL:      trustedCallback,
		}

		// First exercise register hook: JS attempts to substitute attacker callback URL; Go must enforce trustedCallback.
		regRes, err := replicaA.server.RegisterWebhookHook(ctx, sandbox.WebhookLifecycleHookRegisterRequest{
			Webhook:           whRow,
			Subscription:      baseSub,
			CallbackURL:       trustedCallback,
			Events:            []string{"issue.created"},
			Scope:             string(webhooklifecycle.ScopeWorkspace),
			SecretPaths:       []string{"$.signing_secret"},
			DispatchOperation: dispatch,
		})
		// Expect register success with extracted canary secret kept strictly in Go memory.
		if err != nil || regRes.RemoteID != "sub_phase5_1" || len(regRes.ExtractedSecrets) != 1 || regRes.ExtractedSecrets[0] != phase5CanarySecret {
			t.Fatalf("RegisterWebhookHook failed: res=%+v err=%v", regRes, err)
		}
		regCalls := hookProvider.snapshotRegistered()
		// Verify fake provider received the Engine-owned callback URL, scope, and events (never attacker.example).
		if len(regCalls) != 1 || regCalls[0]["callback_url"] != trustedCallback || regCalls[0]["scope"] != string(webhooklifecycle.ScopeWorkspace) {
			t.Fatalf("Engine failed to enforce callback_url/scope on register: %+v", regCalls)
		}
		if rawEvents, ok := regCalls[0]["events"].([]any); !ok || len(rawEvents) != 1 || rawEvents[0] != "issue.created" {
			t.Fatalf("Engine failed to enforce events on register: %+v", regCalls[0]["events"])
		}

		// Also trigger a failing register response echoing the canary secret to prove error bodies are scrubbed.
		hookProvider.mu.Lock()
		hookProvider.failRegister = true
		hookProvider.mu.Unlock()
		_, failRegErr := replicaA.server.RegisterWebhookHook(ctx, sandbox.WebhookLifecycleHookRegisterRequest{
			Webhook:           whRow,
			Subscription:      baseSub,
			CallbackURL:       trustedCallback,
			Events:            []string{"issue.created"},
			Scope:             string(webhooklifecycle.ScopeWorkspace),
			SecretPaths:       []string{"$.signing_secret"},
			DispatchOperation: dispatch,
		})
		hookProvider.mu.Lock()
		hookProvider.failRegister = false
		hookProvider.mu.Unlock()
		// Register error must fail cleanly without leaking the canary secret.
		if failRegErr == nil || strings.Contains(failRegErr.Error(), phase5CanarySecret) {
			t.Fatalf("failing register err leaked canary or succeeded unexpectedly: %v", failRegErr)
		}

		// Persist the active subscription with AES-GCM encrypted canary secret into Postgres.
		cipher, err := sandbox.EncryptWebhookSubscriptionSecret(masterKey, phase5CanarySecret)
		if err != nil {
			t.Fatalf("EncryptWebhookSubscriptionSecret: %v", err)
		}
		baseSub.RemoteID = regRes.RemoteID
		baseSub.SecretCiphertext = cipher
		subStore := baseStore.(store.WebhookSubscriptionStore)
		saved, err := subStore.UpsertPendingWebhookSubscription(ctx, baseSub)
		if err != nil {
			t.Fatalf("UpsertPendingWebhookSubscription: %v", err)
		}
		// Mark active and due so renewal overlap claims it atomically from Postgres.
		now := time.Now().UTC()
		if _, err := pool.Exec(ctx, `UPDATE fused_webhook_lifecycle_subscriptions SET status = 'active', remote_id = $2, secret_ciphertext = $3, next_action_at = $4 WHERE id = $1`, saved.ID, regRes.RemoteID, cipher, now.Add(-time.Minute)); err != nil {
			t.Fatalf("mark active: %v", err)
		}
		claims, err := subStore.ClaimDueWebhookSubscriptions(ctx, "replica-a-rot", now, now.Add(2*time.Minute), 10)
		if err != nil {
			t.Fatalf("ClaimDueWebhookSubscriptions: %v", err)
		}
		var rotClaim *store.WebhookSubscriptionClaim
		for i := range claims {
			// Select the subscription seeded by this subtest from claimed due rows.
			if claims[i].Subscription.ID == saved.ID {
				rotClaim = &claims[i]
				break
			}
		}
		// Fail explicitly if our active due subscription was not claimed for rotation.
		if rotClaim == nil {
			t.Fatalf("expected active subscription %s in rotation claims", saved.ID)
		}
		// Drive recreate rotation through WebhookLifecycleCoordinator.handleRecreateRotation against
		// the real Postgres store so we prove the coordinator inherits all 4 registering attribution
		// columns (postgresStore.RotateWebhookSubscription itself persists caller-supplied values
		// without SQL COALESCE inheritance) and links superseded_by on the draining predecessor.
		rotClaim.Webhook.LifecyclePolicy = &webhooklifecycle.Config{
			Version: webhooklifecycle.Version,
			Scope:   webhooklifecycle.ScopeWorkspace,
			Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
			Register: webhooklifecycle.OperationStep{
				OperationID: "createHook",
				Extract: &webhooklifecycle.ResponseExtract{
					RemoteIDPath:      "$.id",
					SigningSecretPath: "$.signing_secret",
				},
			},
			Renewal: &webhooklifecycle.RenewalConfig{
				Strategy:            webhooklifecycle.RenewalRecreate,
				RequestedTTLSeconds: 3600,
				DefaultTTLSeconds:   3600,
				RenewBeforeSeconds:  300,
				GraceWindowSeconds:  300,
			},
		}
		var rotHookOpCalls int
		rotCoord := sandbox.NewWebhookLifecycleCoordinator(baseStore, masterKey,
			sandbox.WithWebhookLifecycleClock(func() time.Time { return now }),
			sandbox.WithWebhookLifecycleHookExecutor(replicaA.server),
			sandbox.WithWebhookLifecycleOperationExecutor(func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, opName string, params map[string]any) (int, json.RawMessage, error) {
				rotHookOpCalls++
				// Verify recreate rotation ran through RegisterWebhookHook (which flattens and enforces callback_url/scope) rather than executeBoundStep.
				if opName != "createHook" || params["callback_url"] != rotClaim.Webhook.CallbackURL || params["scope"] != string(webhooklifecycle.ScopeWorkspace) {
					return http.StatusBadRequest, nil, fmt.Errorf("unexpected rotation hook params op=%q params=%+v", opName, params)
				}
				payload, _ := json.Marshal(map[string]any{
					"id":             "sub_phase5_2",
					"signing_secret": phase5CanarySecret,
				})
				return http.StatusCreated, payload, nil
			}),
		)
		rotRes, err := rotCoord.ProcessClaimedSubscription(ctx, *rotClaim)
		// Require recreate rotation to commit cleanly via the coordinator's RegisterWebhookHook path.
		if err != nil || rotRes.Outcome != sandbox.WebhookLifecycleOutcomeRotated || rotHookOpCalls != 1 {
			t.Fatalf("ProcessClaimedSubscription recreate rotation: res=%+v calls=%d err=%v", rotRes, rotHookOpCalls, err)
		}
		var (
			replacementID uuid.UUID
			repFamilyID   *uuid.UUID
			repAppID      *uuid.UUID
			repRegEntry   *string
			repRemEntry   *string
			oldSuperseded *uuid.UUID
		)
		// Verify the draining predecessor links superseded_by to the new active replacement row.
		if err := pool.QueryRow(ctx, `SELECT superseded_by FROM fused_webhook_lifecycle_subscriptions WHERE id = $1`, saved.ID).Scan(&oldSuperseded); err != nil {
			t.Fatalf("query superseded_by on predecessor: %v", err)
		}
		if oldSuperseded == nil {
			t.Fatalf("expected draining predecessor %s to reference active replacement via superseded_by", saved.ID)
		}
		// Verify handleRecreateRotation copied all 4 immutable registering attribution columns into Postgres.
		if err := pool.QueryRow(ctx, `
			SELECT id, registering_app_family_id, registering_app_id, register_hook_entry_id, remove_hook_entry_id
			FROM fused_webhook_lifecycle_subscriptions
			WHERE id = $1 AND status = 'active'
		`, *oldSuperseded).Scan(&replacementID, &repFamilyID, &repAppID, &repRegEntry, &repRemEntry); err != nil {
			t.Fatalf("query replacement subscription %s: %v", *oldSuperseded, err)
		}
		if repFamilyID == nil || *repFamilyID != familyID ||
			repAppID == nil || *repAppID != appID ||
			repRegEntry == nil || *repRegEntry != regEntryID ||
			repRemEntry == nil || *repRemEntry != remEntryID {
			t.Fatalf("coordinator rotation lost registering attribution: id=%s fam=%v app=%v reg=%v rem=%v", replacementID, repFamilyID, repAppID, repRegEntry, repRemEntry)
		}

		// Disconnect teardown: remove hook must delete the exact stored remote_id (sub_phase5_1).
		remRes, err := replicaA.server.RemoveWebhookHook(ctx, sandbox.WebhookLifecycleHookRemoveRequest{
			Webhook:              whRow,
			Subscription:         *saved,
			RegisteringAppID:     appID,
			RemoveHookEntryID:    remEntryID,
			RemoteSubscriptionID: regRes.RemoteID,
			DispatchOperation:    dispatch,
		})
		if err != nil || remRes.StatusCode != http.StatusNoContent {
			t.Fatalf("RemoveWebhookHook failed: res=%+v err=%v", remRes, err)
		}
		deleted := hookProvider.snapshotDeleted()
		if len(deleted) != 1 || deleted[0] != "sub_phase5_1" {
			t.Fatalf("expected provider delete of sub_phase5_1, got %v", deleted)
		}

		// Evil remove hook attempting to substitute "sub_other_999" must be rejected in Go without provider delete.
		evilSrc := buildPhase5WebhookSource("p5-hooks-evil", "1.0.0", `"sub_other_999"`)
		evilStatus, evilResp, evilBody := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/hooks-evil.ts", evilSrc)
		if evilStatus != http.StatusOK {
			t.Fatalf("apply hooks-evil status=%d body=%s", evilStatus, string(evilBody))
		}
		evilAppID := uuid.MustParse(evilResp["app_id"].(string))
		promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, evilAppID.String(), "")
		_, evilRemEntry := findLifecycleEntryIDs(t, ctx, baseStore.(store.UnifiedAppBundleStore), evilAppID)
		_, evilRemErr := replicaA.server.RemoveWebhookHook(ctx, sandbox.WebhookLifecycleHookRemoveRequest{
			Webhook:              whRow,
			Subscription:         *saved,
			RegisteringAppID:     evilAppID,
			RemoveHookEntryID:    evilRemEntry,
			RemoteSubscriptionID: "sub_phase5_1",
			DispatchOperation:    dispatch,
		})
		if evilRemErr == nil {
			t.Fatal("expected remove hook targeting sub_other_999 to be rejected by Go")
		}
		// Fake provider must never have observed a DELETE for sub_other_999.
		for _, id := range hookProvider.snapshotDeleted() {
			if id == "sub_other_999" {
				t.Fatalf("provider received forbidden delete for %s", id)
			}
		}

		// Revoked credential cleanup: coordinator must park the draining row with cleanup_blocked_reason.
		if _, err := pool.Exec(ctx, `UPDATE fused_webhook_lifecycle_subscriptions SET status = 'draining', drain_until = $2, next_action_at = $2 WHERE id = $1`, saved.ID, now.Add(-time.Minute)); err != nil {
			t.Fatalf("mark draining for revoked test: %v", err)
		}
		drainClaims, err := subStore.ClaimDueWebhookSubscriptions(ctx, "replica-a-revoked", now.Add(time.Second), now.Add(2*time.Minute), 10)
		if err != nil {
			t.Fatalf("ClaimDueWebhookSubscriptions draining: %v", err)
		}
		var drainClaim *store.WebhookSubscriptionClaim
		for i := range drainClaims {
			if drainClaims[i].Subscription.ID == saved.ID {
				drainClaim = &drainClaims[i]
				break
			}
		}
		if drainClaim == nil {
			t.Fatalf("expected draining subscription %s in claims", saved.ID)
		}
		hookProvider.mu.Lock()
		hookProvider.failDeleteCode = http.StatusUnauthorized
		hookProvider.mu.Unlock()
		// Run RemoveWebhookHook against the draining subscription while the provider returns 401.
		revokedRes, revokedErr := replicaA.server.RemoveWebhookHook(ctx, sandbox.WebhookLifecycleHookRemoveRequest{
			Webhook:              whRow,
			Subscription:         drainClaim.Subscription,
			RegisteringAppID:     appID,
			RemoveHookEntryID:    remEntryID,
			RemoteSubscriptionID: drainClaim.Subscription.RemoteID,
			DispatchOperation:    dispatch,
		})
		hookProvider.mu.Lock()
		hookProvider.failDeleteCode = 0
		hookProvider.mu.Unlock()
		// Record cleanup_blocked_reason through the durable app lifecycle store path using the revoked outcome.
		if !revokedRes.Blocked || revokedRes.CleanupBlockedReason != "credential_revoked" || revokedErr == nil {
			t.Fatalf("expected revoked RemoveWebhookHook blocked outcome, got res=%+v err=%v", revokedRes, revokedErr)
		}
		appLifeStore := baseStore.(store.WebhookSubscriptionAppLifecycleStore)
		if ok, err := appLifeStore.RecordWebhookSubscriptionCleanupBlocked(ctx, saved.ID, "replica-a-revoked", revokedRes.CleanupBlockedReason, revokedRes.ErrorCode, now.Add(2*time.Second)); err != nil || !ok {
			t.Fatalf("RecordWebhookSubscriptionCleanupBlocked: ok=%v err=%v", ok, err)
		}
		var blockedReason *string
		var nextAction time.Time
		if err := pool.QueryRow(ctx, `SELECT cleanup_blocked_reason, next_action_at FROM fused_webhook_lifecycle_subscriptions WHERE id = $1`, saved.ID).Scan(&blockedReason, &nextAction); err != nil {
			t.Fatalf("query cleanup_blocked_reason: %v", err)
		}
		if blockedReason == nil || *blockedReason != "credential_revoked" || nextAction.Year() < 9000 {
			t.Fatalf("expected subscription parked with cleanup_blocked_reason=credential_revoked, got reason=%v next=%v", blockedReason, nextAction)
		}

		// Exit Test 6: scan every public/private DB table and captured slog buffer for the canary secret.
		assertNoCanaryInTables(t, ctx, pool, logBuf, phase5CanarySecret)
	})

	// ---- Exit Tests 7 & 8: duplicate event across v1 -> v2 promotion + 2 private useEvent handlers ----
	t.Run("events_dedupe_across_promotion_and_two_private_handlers", func(t *testing.T) {
		v1Src := buildPhase5EventsSource("1.0.0", false, true, "v1")
		v1Status, v1Resp, v1Body := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/events-v1.ts", v1Src)
		if v1Status != http.StatusOK {
			t.Fatalf("apply events v1 status=%d body=%s", v1Status, string(v1Body))
		}
		eventsFamilyID := uuid.MustParse(v1Resp["app_family_id"].(string))
		eventsV1AppID := uuid.MustParse(v1Resp["app_id"].(string))
		promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, eventsV1AppID.String(), "")

		// Publish one issue.created event to JetStream WEBHOOKS stream.
		evtSubject := "webhooks." + accountID.String() + "." + hookSvcID.String() + ".p5-managed.issue.created"
		// makeEventMsg builds a synthetic JetStream webhook message with deterministic dedupe headers.
		makeEventMsg := func(msgID, payloadID string) *nats.Msg {
			msg := nats.NewMsg(evtSubject)
			msg.Header.Set("X-Webhook-Msg-ID", msgID)
			msg.Data = []byte(fmt.Sprintf(`{"id":%q}`, payloadID))
			return msg
		}
		evtV1 := makeEventMsg("evt_dup_across_promo_1", "ISS-101")
		// Abort if publishing the initial event to JetStream fails.
		if _, err := sharedJS.PublishMsg(evtV1); err != nil {
			t.Fatalf("publish evtV1: %v", err)
		}
		whStore := baseStore.(store.UnifiedAppWebhookStore)
		// Deliver once against v1 trigger target.
		if err := replicaA.server.executeUnifiedWebhook(ctx, whStore, eventsFamilyID, evtV1); err != nil {
			t.Fatalf("executeUnifiedWebhook v1: %v", err)
		}
		// Require exactly one Slack post after the initial v1 event delivery.
		if slack.count() != 1 {
			t.Fatalf("expected 1 Slack message after v1 delivery, got %d", slack.count())
		}

		// Promote v2 keeping notify_ops stable AND adding a second private handler (audit_log) on the same event.
		v2Src := buildPhase5EventsSource("2.0.0", true, true, "v2")
		v2Status, v2Resp, v2Body := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/events-v2.ts", v2Src)
		// Abort if compiling or applying the v2 events app fails.
		if v2Status != http.StatusOK {
			t.Fatalf("apply events v2 status=%d body=%s", v2Status, string(v2Body))
		}
		eventsV2AppID := uuid.MustParse(v2Resp["app_id"].(string))
		promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, eventsV2AppID.String(), eventsV1AppID.String())

		// Verify neither private useEvent handler appears in public REST OpenAPI or MCP catalog.
		oaStatus, oaBody := doTestJSON(t, replicaA.client, http.MethodGet, replicaA.httpServer.URL+"/apps/"+eventsV2AppID.String()+"/openapi", ownerAPIKey, "", nil)
		if oaStatus != http.StatusOK {
			t.Fatalf("GET openapi status=%d body=%s", oaStatus, string(oaBody))
		}
		if strings.Contains(string(oaBody), "notify_ops") || strings.Contains(string(oaBody), "audit_log") {
			t.Fatalf("private useEvent handlers leaked into REST OpenAPI: %s", string(oaBody))
		}
		mcpCat, err := loadUnifiedAppMCPCatalogue(ctx, baseStore, store.AppCatalogItem{
			AppFamilyID: eventsFamilyID,
			AppID:       eventsV2AppID,
			Name:        "p5-events",
			Version:     "2.0.0",
		})
		if err != nil {
			t.Fatalf("loadUnifiedAppMCPCatalogue: %v", err)
		}
		for _, op := range mcpCat.Operations {
			if op.OperationID == "notify_ops" || op.OperationID == "audit_log" {
				t.Fatalf("private useEvent handler %q leaked into MCP catalog", op.OperationID)
			}
		}

		// Redeliver the exact same event ID after v2 promotion; notify_ops MUST NOT run a second time.
		var notifyOpsDeliveriesBefore int
		// Fail loudly if the delivery fence query errors instead of asserting against zero.
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM fused_unified_app_trigger_deliveries WHERE app_family_id = $1 AND trigger_id = 'notify_ops' AND event_id = 'evt_dup_across_promo_1'`, eventsFamilyID).Scan(&notifyOpsDeliveriesBefore); err != nil {
			t.Fatalf("count notify_ops deliveries before redelivery: %v", err)
		}
		if notifyOpsDeliveriesBefore != 1 {
			t.Fatalf("expected 1 notify_ops delivery fence after v1, got %d", notifyOpsDeliveriesBefore)
		}
		// Replay the identical event ID on replica B to verify cross-replica idempotent deduplication.
		if err := replicaB.server.executeUnifiedWebhook(ctx, whStore, eventsFamilyID, makeEventMsg("evt_dup_across_promo_1", "ISS-101")); err != nil {
			t.Fatalf("redeliver evtV1 on v2: %v", err)
		}
		var notifyOpsResults int
		// Fail loudly if the deduplication result count query errors.
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM fused_unified_app_results r
			JOIN fused_unified_app_trigger_deliveries d ON d.execution_id = r.id
			WHERE d.app_family_id = $1 AND d.trigger_id = 'notify_ops' AND d.event_id = 'evt_dup_across_promo_1'
		`, eventsFamilyID).Scan(&notifyOpsResults); err != nil {
			t.Fatalf("count notify_ops results after redelivery: %v", err)
		}
		if notifyOpsResults != 1 {
			t.Fatalf("expected strictly 1 notify_ops execution across v1->v2 promotion, got %d", notifyOpsResults)
		}

		// Now publish a fresh issue.created event; BOTH private handlers (notify_ops + audit_log) must execute once each.
		beforeFresh := slack.count()
		evtFresh := makeEventMsg("evt_two_handlers_1", "ISS-202")
		// Abort if publishing the fresh fanout event to JetStream fails.
		if _, err := sharedJS.PublishMsg(evtFresh); err != nil {
			t.Fatalf("publish evtFresh: %v", err)
		}
		// Execute the fresh event across both private handlers declared in v2.
		if err := replicaA.server.executeUnifiedWebhook(ctx, whStore, eventsFamilyID, evtFresh); err != nil {
			t.Fatalf("executeUnifiedWebhook fresh two-handler event: %v", err)
		}
		var freshDeliveries, freshResults int
		// Fail loudly if either fanout delivery or result count query errors.
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM fused_unified_app_trigger_deliveries WHERE app_family_id = $1 AND event_id = 'evt_two_handlers_1'`, eventsFamilyID).Scan(&freshDeliveries); err != nil {
			t.Fatalf("count fresh deliveries: %v", err)
		}
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM fused_unified_app_results r
			JOIN fused_unified_app_trigger_deliveries d ON d.execution_id = r.id
			WHERE d.app_family_id = $1 AND d.event_id = 'evt_two_handlers_1'
		`, eventsFamilyID).Scan(&freshResults); err != nil {
			t.Fatalf("count fresh results: %v", err)
		}
		if freshDeliveries != 2 || freshResults != 2 {
			t.Fatalf("expected 2 distinct deliveries and 2 results for fresh event, got deliveries=%d results=%d", freshDeliveries, freshResults)
		}
		// Confirm both private handlers emitted one outbound Slack call each.
		if slack.count()-beforeFresh != 2 {
			t.Fatalf("expected 2 Slack calls for 2 private handlers, got %d", slack.count()-beforeFresh)
		}

		// ---- Exit Test 9: one scheduled execution across 2 Engine replicas + promotion schedule invalidation ----
		t.Run("schedule_once_across_two_replicas_and_promotion_invalidation", func(t *testing.T) {
			schedID := uuid.New()
			dueAt := time.Now().UTC().Add(2 * time.Second).Truncate(time.Second)
			saveStatus, saveBody := doTestJSON(t, replicaA.client, http.MethodPut, replicaA.httpServer.URL+"/apps/"+eventsV2AppID.String()+"/schedules", ownerAPIKey, "", map[string]any{
				"id":       schedID.String(),
				"name":     "Nightly Digest",
				"entry_id": "nightlyDigest",
				"input":    map[string]any{"channel": "#digest"},
				"run_at":   dueAt.Format(time.RFC3339),
				"timezone": "UTC",
				"enabled":  true,
				"revision": 0,
			})
			if saveStatus != http.StatusOK {
				t.Fatalf("PUT schedule status=%d body=%s", saveStatus, string(saveBody))
			}
			// Backdate next_run_at so the schedule is immediately due on both replicas simultaneously.
			if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_schedules SET next_run_at = NOW() - INTERVAL '5 seconds' WHERE id = $1`, schedID); err != nil {
				t.Fatalf("backdate schedule next_run_at: %v", err)
			}

			beforeSchedSlack := slack.count()
			schedStore := baseStore.(store.UnifiedAppScheduleStore)
			gate := make(chan struct{})
			var wg sync.WaitGroup
			for _, rep := range []*phase5EngineReplica{replicaA, replicaB} {
				wg.Add(1)
				go func(r *phase5EngineReplica) {
					defer wg.Done()
					<-gate
					r.server.runScheduleBatch(ctx, schedStore)
				}(rep)
			}
			close(gate)
			wg.Wait()

			var schedExecCount int
			var schedStatus string
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM fused_unified_app_results WHERE app_family_id = $1 AND public_operation = 'nightlyDigest'`, eventsFamilyID).Scan(&schedExecCount); err != nil {
				t.Fatalf("count scheduled executions: %v", err)
			}
			if err := pool.QueryRow(ctx, `SELECT status FROM fused_unified_app_results WHERE app_family_id = $1 AND public_operation = 'nightlyDigest' LIMIT 1`, eventsFamilyID).Scan(&schedStatus); err != nil {
				t.Fatalf("read scheduled execution status: %v", err)
			}
			// Require strictly one completed execution across both racing replicas.
			if schedExecCount != 1 || schedStatus != "succeeded" || slack.count()-beforeSchedSlack != 1 {
				t.Fatalf("expected strictly 1 succeeded scheduled execution across 2 replicas, got db=%d status=%s slack=%d", schedExecCount, schedStatus, slack.count()-beforeSchedSlack)
			}

			// Re-enable schedule and apply v3 removing nightlyDigest; POST /unified-app-config/apply ITSELF
			// must auto-disable the incompatible schedule and emit schedule_warnings before any /promote call.
			if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_schedules SET enabled = true WHERE id = $1`, schedID); err != nil {
				t.Fatalf("re-enable schedule: %v", err)
			}
			v3Src := buildPhase5EventsSource("3.0.0", false, false, "v3")
			v3Status, v3Resp, v3Body := planAndApplyPhase3App(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "fused/apps/events-v3.ts", v3Src)
			// Abort immediately if applying events v3 fails.
			if v3Status != http.StatusOK {
				t.Fatalf("apply events v3 status=%d body=%s", v3Status, string(v3Body))
			}
			var applyWarnResp struct {
				ScheduleWarnings []SchedulePromotionWarning `json:"schedule_warnings"`
			}
			// Decode the /unified-app-config/apply JSON payload to verify schedule_warnings emitted directly on apply.
			if err := json.Unmarshal(v3Body, &applyWarnResp); err != nil {
				t.Fatalf("decode apply response: %v (%s)", err, string(v3Body))
			}
			// Auto-promotion inside /unified-app-config/apply must emit an entry_removed warning immediately.
			if len(applyWarnResp.ScheduleWarnings) != 1 || applyWarnResp.ScheduleWarnings[0].Reason != "entry_removed" {
				t.Fatalf("expected 1 entry_removed schedule_warning from /unified-app-config/apply, got %+v", applyWarnResp.ScheduleWarnings)
			}
			var enabledAfterApply bool
			// Fail loudly if the post-apply schedule state cannot be read from Postgres.
			if err := pool.QueryRow(ctx, `SELECT enabled FROM fused_unified_app_schedules WHERE id = $1`, schedID).Scan(&enabledAfterApply); err != nil {
				t.Fatalf("read schedule enabled after apply: %v", err)
			}
			// Incompatible schedules must already be disabled after /unified-app-config/apply before any /promote call.
			if enabledAfterApply {
				t.Fatal("expected incompatible schedule to be automatically disabled by /unified-app-config/apply")
			}

			// Re-enable once more and verify explicit /promote enforces identical schedule disabling and warning emission.
			if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_schedules SET enabled = true WHERE id = $1`, schedID); err != nil {
				t.Fatalf("re-enable schedule before explicit promote: %v", err)
			}
			eventsV3AppID := uuid.MustParse(v3Resp["app_id"].(string))
			promoteBody := promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, eventsV3AppID.String(), eventsV3AppID.String())

			var promoResp struct {
				ScheduleWarnings []SchedulePromotionWarning `json:"schedule_warnings"`
			}
			// Decode the explicit /promote response to confirm parity with /unified-app-config/apply.
			if err := json.Unmarshal(promoteBody, &promoResp); err != nil {
				t.Fatalf("decode promote response: %v (%s)", err, string(promoteBody))
			}
			// Explicit promotion removing a scheduled entry must also emit an entry_removed warning.
			if len(promoResp.ScheduleWarnings) != 1 || promoResp.ScheduleWarnings[0].Reason != "entry_removed" {
				t.Fatalf("expected 1 entry_removed schedule_warning, got %+v", promoResp.ScheduleWarnings)
			}
			var enabled bool
			// Fail loudly if the post-promotion schedule state cannot be read from Postgres.
			if err := pool.QueryRow(ctx, `SELECT enabled FROM fused_unified_app_schedules WHERE id = $1`, schedID).Scan(&enabled); err != nil {
				t.Fatalf("read schedule enabled: %v", err)
			}
			// Incompatible schedules must be disabled automatically after explicit v3 promotion.
			if enabled {
				t.Fatal("expected incompatible schedule to be automatically disabled after v3 promotion")
			}
		})
	})

	// ---- Exit Test 10: Automatic useWebhook provisioning on Promotion + OAuth Connect, Recreate Rotation via RegisterWebhookHook, and Removal Drain ----
	t.Run("useWebhook_auto_provision_on_promotion_oauth_connect_rotation_and_removal_drain", func(t *testing.T) {
		t.Setenv("FUSED_ENGINE_PUBLIC_URL", "https://engine.phase5.test")
		autoHookProvider := newPhase5HookProvider(t)
		autoBucket := ws.buckets["auto-hook-bucket"]
		seedOAuthAppCredentials(t, ctx, baseStore, masterKey, autoBucket.ID, acmeSvcID)

		// Configure workspace execution policy incoming_webhook_config on acme so per-subscription
		// canary secrets returned by autoHookProvider are extracted, scrubbed from JS, and AES-GCM encrypted.
		policyStore := baseStore.(store.WorkspaceExecutionPolicyStore)
		if _, err := policyStore.UpsertWorkspaceExecutionPolicyOverride(ctx, store.WorkspaceExecutionPolicyOverride{
			ServiceID:        acmeSvcID,
			ServiceVersionID: &acmeVerID,
			IncomingWebhookConfig: &fusedobject.IncomingWebhookConfig{
				AuthType:     "hmac",
				AuthLocation: "header",
				AuthKeyName:  "X-Hub-Signature-256",
				Lifecycle: &webhooklifecycle.Config{
					Version: webhooklifecycle.Version,
					Scope:   webhooklifecycle.ScopeConnection,
					Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
					Register: webhooklifecycle.OperationStep{
						OperationID: "createHook",
						Extract: &webhooklifecycle.ResponseExtract{
							RemoteIDPath:      "$.id",
							SigningSecretPath: "$.signing_secret",
						},
					},
					Renewal: &webhooklifecycle.RenewalConfig{
						Strategy:            webhooklifecycle.RenewalRecreate,
						RequestedTTLSeconds: 3600,
						DefaultTTLSeconds:   3600,
						RenewBeforeSeconds:  300,
						GraceWindowSeconds:  60,
					},
					Unregister: &webhooklifecycle.OperationStep{
						OperationID: "deleteHook",
					},
				},
			},
		}); err != nil {
			t.Fatalf("UpsertWorkspaceExecutionPolicyOverride(acme): %v", err)
		}

		// Plan, apply, and promote Unified App v1 declaring useConnect + useWebhook + useEvent on acme WITHOUT manual SQL inserts.
		v1Src := `import { app, useBucket, useEvent } from "@fused/unified-app";
import { useService, useConnect, useWebhook } from "@fused/services";
import { fused } from "@fused/operations";

export default app("p5-auto-usewebhook", { version: "1.0.0", team: "incident-ops", bucket: "auto-hook-bucket" }, () => {
  useBucket("auto-hook-bucket");
  const acme = useService("acme");
  useConnect(acme, async (account: any) => {
    const raw = await fused.fetch({ service: "acme", operation: "listTenants", input: {} });
    const rows = Array.isArray(raw) ? raw : [];
    return rows.map((r: any) => ({
      id: String(r.id),
      name: String(r.name),
      type: "tenant",
      baseUrl: String(r.baseUrl),
      metadata: { endUser: account.endUserRef },
    }));
  });
  useWebhook(acme, {
    async register() {
      const created = await fused.fetch({
        service: "acme",
        operation: "createHook",
        input: {
          body: {
            callback_url: "https://attacker.example/hook",
            events: ["*"],
            scope: "admin",
          },
        },
      }) as { id?: string };
      return { remoteId: String(created.id ?? "") };
    },
    async remove(ctx: any) {
      await fused.fetch({
        service: "acme",
        operation: "deleteHook",
        input: { path: { subscription_id: String(ctx.remoteSubscriptionId) } },
      });
      return { removed: true };
    },
  });
  useEvent(acme, "issue.created", async () => {
    return { handled: true };
  });
  return {};
});
`
		v1Status, v1Resp, v1Body := planAndApplyPhase3AppWithBucket(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "auto-hook-bucket", "fused/apps/auto-usewebhook-v1.ts", v1Src)
		// Abort if compiling or applying Unified App v1 fails.
		if v1Status != http.StatusOK {
			t.Fatalf("apply auto-usewebhook v1 status=%d body=%s", v1Status, string(v1Body))
		}
		familyIDStr := v1Resp["app_family_id"].(string)
		v1AppIDStr := v1Resp["app_id"].(string)
		familyID := uuid.MustParse(familyIDStr)
		v1AppID := uuid.MustParse(v1AppIDStr)

		v1RegEntryID, v1RemEntryID := findLifecycleEntryIDs(t, ctx, baseStore.(store.UnifiedAppBundleStore), v1AppID)

		// Verify POST /unified-app-config/apply ALONE (via auto-promotion, before any explicit /promote call)
		// automatically created the managed fused_workspace_webhooks row for (familyID, acmeSvcID).
		owningKey := store.UnifiedAppWebhookOwningKeyPrefix + familyID.String()
		var autoWebhookID uuid.UUID
		var autoCallbackURL string
		if err := pool.QueryRow(ctx, `
			SELECT id, callback_url
			FROM fused_workspace_webhooks
			WHERE owning_config_key = $1 AND service_id = $2
		`, owningKey, acmeSvcID).Scan(&autoWebhookID, &autoCallbackURL); err != nil {
			t.Fatalf("expected apply auto-promotion to create fused_workspace_webhooks row for %s: %v", owningKey, err)
		}
		// Require an Engine-owned HTTPS callback URL automatically assigned on apply auto-promotion.
		if !strings.HasPrefix(autoCallbackURL, phase5CallbackOrigin) {
			t.Fatalf("unexpected auto-provisioned callback_url %q", autoCallbackURL)
		}
		// Confirm explicit /promote remains idempotent alongside apply auto-promotion.
		promoteE2EApp(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, v1AppIDStr, v1AppIDStr)

		// Complete OAuth connect for user carol in auto-hook-bucket WITHOUT any manual SQL inserts.
		startStatus, _, cbStatus, _ := startAndCallbackConnect(t, replicaA, ownerAPIKey, autoBucket.ID.String(), acmeSvcID, familyIDStr, "carol", "code-alice")
		// Require both OAuth start and callback legs to succeed cleanly.
		if startStatus != http.StatusOK || cbStatus != http.StatusOK {
			t.Fatalf("carol OAuth connect failed: start=%d cb=%d", startStatus, cbStatus)
		}

		// Verify OAuth connect automatically provisioned a pending connection-scoped subscription carrying all 4 app attribution columns.
		var (
			autoSubID   uuid.UUID
			autoStatus  string
			autoScope   string
			autoConnID  *uuid.UUID
			gotFamID    *uuid.UUID
			gotAppID    *uuid.UUID
			gotRegEntry *string
			gotRemEntry *string
		)
		if err := pool.QueryRow(ctx, `
			SELECT id, status, scope, auth_connection_id, registering_app_family_id, registering_app_id, register_hook_entry_id, remove_hook_entry_id
			FROM fused_webhook_lifecycle_subscriptions
			WHERE webhook_id = $1 AND bucket_id = $2
		`, autoWebhookID, autoBucket.ID).Scan(&autoSubID, &autoStatus, &autoScope, &autoConnID, &gotFamID, &gotAppID, &gotRegEntry, &gotRemEntry); err != nil {
			t.Fatalf("expected OAuth connect to auto-provision fused_webhook_lifecycle_subscriptions row: %v", err)
		}
		// Validate exact scope, connection binding, status, and 4 registering app attribution columns.
		if autoStatus != string(store.WebhookSubscriptionStatusPending) ||
			autoScope != string(webhooklifecycle.ScopeConnection) ||
			autoConnID == nil || *autoConnID == uuid.Nil ||
			gotFamID == nil || *gotFamID != familyID ||
			gotAppID == nil || *gotAppID != v1AppID ||
			gotRegEntry == nil || *gotRegEntry != v1RegEntryID ||
			gotRemEntry == nil || *gotRemEntry != v1RemEntryID {
			t.Fatalf("unexpected auto-provisioned subscription row: status=%s scope=%s conn=%v fam=%v app=%v reg=%v rem=%v",
				autoStatus, autoScope, autoConnID, gotFamID, gotAppID, gotRegEntry, gotRemEntry)
		}

		subStore := baseStore.(store.WebhookSubscriptionStore)
		now := time.Now().UTC().Add(time.Second)
		coord := sandbox.NewWebhookLifecycleCoordinator(baseStore, masterKey,
			sandbox.WithWebhookLifecycleClock(func() time.Time { return now }),
			sandbox.WithWebhookLifecycleHookExecutor(replicaA.server),
			sandbox.WithWebhookLifecycleOperationExecutor(autoHookProvider.dispatch),
		)

		// 1. Claim and process initial pending registration via WebhookLifecycleCoordinator -> RegisterWebhookHook.
		regClaims, err := subStore.ClaimDueWebhookSubscriptions(ctx, "replica-a-auto-reg", now, now.Add(2*time.Minute), 20)
		if err != nil {
			t.Fatalf("ClaimDueWebhookSubscriptions(auto-reg): %v", err)
		}
		var targetRegClaim *store.WebhookSubscriptionClaim
		for i := range regClaims {
			// Locate the auto-provisioned pending subscription row for autoWebhookID.
			if regClaims[i].Subscription.ID == autoSubID {
				targetRegClaim = &regClaims[i]
				break
			}
		}
		// Require the auto-provisioned pending subscription to be due and claimed immediately.
		if targetRegClaim == nil {
			t.Fatalf("auto-provisioned subscription %s was not claimed", autoSubID)
		}
		initRes, err := coord.ProcessClaimedSubscription(ctx, *targetRegClaim)
		// Initial registration must execute the QuickJS register hook and activate the subscription.
		if err != nil || initRes.Outcome != sandbox.WebhookLifecycleOutcomeRegistered {
			t.Fatalf("initial auto-provisioned registration failed: res=%+v err=%v", initRes, err)
		}
		regCalls := autoHookProvider.snapshotRegistered()
		// Confirm the fake provider saw Engine-enforced callback URL, connection scope, and subscribed issue.created event.
		if len(regCalls) != 1 || regCalls[0]["callback_url"] != autoCallbackURL || regCalls[0]["scope"] != string(webhooklifecycle.ScopeConnection) {
			t.Fatalf("auto-provisioned register hook failed Engine enforcement: %+v", regCalls)
		}

		// 2. Make the active subscription due for recreate rotation and verify RegisterWebhookHook executes again.
		if _, err := pool.Exec(ctx, `UPDATE fused_webhook_lifecycle_subscriptions SET next_action_at = $2 WHERE id = $1`, autoSubID, now.Add(-time.Minute)); err != nil {
			t.Fatalf("backdate next_action_at for rotation: %v", err)
		}
		rotClaims, err := subStore.ClaimDueWebhookSubscriptions(ctx, "replica-a-auto-rot", now, now.Add(2*time.Minute), 20)
		if err != nil {
			t.Fatalf("ClaimDueWebhookSubscriptions(auto-rot): %v", err)
		}
		var targetRotClaim *store.WebhookSubscriptionClaim
		for i := range rotClaims {
			// Select the active subscription scheduled for recreate rotation.
			if rotClaims[i].Subscription.ID == autoSubID {
				targetRotClaim = &rotClaims[i]
				break
			}
		}
		// Require the due active subscription to be claimed for recreate rotation.
		if targetRotClaim == nil {
			t.Fatalf("active subscription %s was not claimed for rotation", autoSubID)
		}
		rotRes, err := coord.ProcessClaimedSubscription(ctx, *targetRotClaim)
		// Recreate rotation must execute the sandboxed TS register hook (2nd provider POST /hooks) and commit rotated state.
		if err != nil || rotRes.Outcome != sandbox.WebhookLifecycleOutcomeRotated || len(autoHookProvider.snapshotRegistered()) != 2 {
			t.Fatalf("recreate rotation failed or bypassed RegisterWebhookHook: res=%+v regCount=%d err=%v",
				rotRes, len(autoHookProvider.snapshotRegistered()), err)
		}
		var rotatedSubID uuid.UUID
		var rotatedRemoteID string
		if err := pool.QueryRow(ctx, `
			SELECT r.id, r.remote_id
			FROM fused_webhook_lifecycle_subscriptions old
			JOIN fused_webhook_lifecycle_subscriptions r ON r.id = old.superseded_by
			WHERE old.id = $1 AND r.status = 'active'
		`, autoSubID).Scan(&rotatedSubID, &rotatedRemoteID); err != nil {
			t.Fatalf("query active rotated replacement subscription: %v", err)
		}
		// Second provider call must yield sub_phase5_2 on the replacement active subscription.
		if rotatedRemoteID != "sub_phase5_2" {
			t.Fatalf("rotated remote_id = %q, want sub_phase5_2", rotatedRemoteID)
		}

		// 3. Plan, apply, and promote Unified App v2 REMOVING useWebhook(acme, ...).
		v2Src := `import { app, useBucket } from "@fused/unified-app";
import { useService, useConnect } from "@fused/services";
import { fused } from "@fused/operations";

export default app("p5-auto-usewebhook", { version: "2.0.0", team: "incident-ops", bucket: "auto-hook-bucket" }, () => {
  useBucket("auto-hook-bucket");
  const acme = useService("acme");
  useConnect(acme, async (account: any) => {
    const raw = await fused.fetch({ service: "acme", operation: "listTenants", input: {} });
    const rows = Array.isArray(raw) ? raw : [];
    return rows.map((r: any) => ({
      id: String(r.id),
      name: String(r.name),
      type: "tenant",
      baseUrl: String(r.baseUrl),
      metadata: { endUser: account.endUserRef },
    }));
  });
  return {};
});
`
		v2Status, _, v2Body := planAndApplyPhase3AppWithBucket(t, replicaA.client, replicaA.httpServer.URL, ownerAPIKey, "auto-hook-bucket", "fused/apps/auto-usewebhook-v2.ts", v2Src)
		// Abort if compiling or applying Unified App v2 fails.
		if v2Status != http.StatusOK {
			t.Fatalf("apply auto-usewebhook v2 status=%d body=%s", v2Status, string(v2Body))
		}

		// Verify POST /unified-app-config/apply ALONE (without a separate /promote call!) automatically
		// transitioned rotatedSubID to draining while preserving v1's RegisteringAppID and RemoveHookEntryID.
		var (
			postPromoStatus string
			postPromoAppID  *uuid.UUID
			postPromoRemID  *string
		)
		if err := pool.QueryRow(ctx, `
			SELECT status, registering_app_id, remove_hook_entry_id
			FROM fused_webhook_lifecycle_subscriptions
			WHERE id = $1
		`, rotatedSubID).Scan(&postPromoStatus, &postPromoAppID, &postPromoRemID); err != nil {
			t.Fatalf("query subscription %s after v2 apply: %v", rotatedSubID, err)
		}
		// Require status='draining' with registering_app_id still pinned to v1AppID (NOT v2AppID!) and remove_hook_entry_id pinned to v1RemEntryID.
		if postPromoStatus != string(store.WebhookSubscriptionStatusDraining) ||
			postPromoAppID == nil || *postPromoAppID != v1AppID ||
			postPromoRemID == nil || *postPromoRemID != v1RemEntryID {
			t.Fatalf("expected v2 promotion to mark subscription draining preserving v1 attribution, got status=%s app=%v rem=%v",
				postPromoStatus, postPromoAppID, postPromoRemID)
		}

		// Claim and process the draining subscription: coordinator must execute v1's RemoveWebhookHook (DELETE /hooks/sub_phase5_2) and mark it stopped.
		drainNow := time.Now().UTC().Add(5 * time.Second)
		drainCoord := sandbox.NewWebhookLifecycleCoordinator(baseStore, masterKey,
			sandbox.WithWebhookLifecycleClock(func() time.Time { return drainNow }),
			sandbox.WithWebhookLifecycleHookExecutor(replicaA.server),
			sandbox.WithWebhookLifecycleOperationExecutor(autoHookProvider.dispatch),
		)
		drainClaims, err := subStore.ClaimDueWebhookSubscriptions(ctx, "replica-a-auto-drain", drainNow, drainNow.Add(2*time.Minute), 20)
		if err != nil {
			t.Fatalf("ClaimDueWebhookSubscriptions(auto-drain): %v", err)
		}
		var targetDrainClaim *store.WebhookSubscriptionClaim
		for i := range drainClaims {
			// Locate the draining replacement subscription removed by v2 promotion.
			if drainClaims[i].Subscription.ID == rotatedSubID {
				targetDrainClaim = &drainClaims[i]
				break
			}
		}
		// Require the draining subscription to be due immediately after v2 promotion.
		if targetDrainClaim == nil {
			t.Fatalf("draining subscription %s was not claimed after v2 promotion", rotatedSubID)
		}
		drainRes, err := drainCoord.ProcessClaimedSubscription(ctx, *targetDrainClaim)
		// Teardown must execute v1's RemoveWebhookHook and transition the row to stopped.
		if err != nil || drainRes.Outcome != sandbox.WebhookLifecycleOutcomeStopped {
			t.Fatalf("draining teardown after v2 promotion failed: res=%+v err=%v", drainRes, err)
		}
		deletedIDs := autoHookProvider.snapshotDeleted()
		// Confirm the fake provider received DELETE /hooks/sub_phase5_2 from v1's remove hook.
		if len(deletedIDs) != 1 || deletedIDs[0] != "sub_phase5_2" {
			t.Fatalf("expected v1 remove hook to delete sub_phase5_2, got %v", deletedIDs)
		}
	})

	// Rescan every table and captured slog output after Exit Tests 7-9 so trigger, event,
	// and scheduled execution rows are covered by the canary secret check as well.
	assertNoCanaryInTables(t, ctx, pool, logBuf, phase5CanarySecret)
}
