package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// phase2JiraRecorder tracks every Jira HTTP attempt and header while simulating a transient 503
// whenever failNextGet is armed (defaulting to true for the initial attempt) so Go retry policies
// can be verified end-to-end across both initial and follow-up calls.
type phase2JiraRecorder struct {
	server           *httptest.Server
	failNextGet      atomic.Bool
	mu               sync.Mutex
	getAttempts      int
	atlassianHeaders []string
}

// newPhase2JiraRecorder starts a local Jira mock with failNextGet initially armed so the first
// GET /issue returns 503 and subsequent attempts return 200 (unless re-armed via failNextGet.Store(true))
// while recording every X-Atlassian-Token header.
func newPhase2JiraRecorder(t *testing.T) *phase2JiraRecorder {
	t.Helper()
	rec := &phase2JiraRecorder{}
	rec.failNextGet.Store(true)
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Record every attempt and injected header for the getIssue retry path.
		if r.Method == http.MethodGet && r.URL.Path == "/issue" {
			rec.mu.Lock()
			rec.getAttempts++
			rec.atlassianHeaders = append(rec.atlassianHeaders, r.Header.Get("X-Atlassian-Token"))
			rec.mu.Unlock()
			// Simulate a single transient upstream 503 whenever armed so Go dispatcher retries without JS involvement.
			if rec.failNextGet.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"temporary outage"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key":     r.URL.Query().Get("issueKey"),
				"summary": "Database outage in eu-west",
			})
			return
		}
		// Serve searchIssues deterministically for AST-discovered secondary operation coverage.
		if r.Method == http.MethodGet && r.URL.Path == "/search" {
			_ = json.NewEncoder(w).Encode(map[string]any{"issues": []any{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

// snapshot returns the recorded getIssue attempt count and X-Atlassian-Token headers safely.
func (j *phase2JiraRecorder) snapshot() (int, []string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	headers := append([]string(nil), j.atlassianHeaders...)
	return j.getAttempts, headers
}

// buildPhase2CLIBinary compiles the real fused-cli binary from the sibling cli sub-repo into t.TempDir().
func buildPhase2CLIBinary(t *testing.T) string {
	t.Helper()
	cliDir, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "cli"))
	// Fail immediately if the sibling CLI repository cannot be located from this package dir.
	if err != nil {
		t.Fatalf("resolve cli directory: %v", err)
	}
	binPath := filepath.Join(t.TempDir(), "fused-cli")
	buildCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(buildCtx, "go", "build", "-o", binPath, ".")
	cmd.Dir = cliDir
	out, err := cmd.CombinedOutput()
	// Surface compiler stderr/stdout verbatim so CLI build regressions are actionable.
	if err != nil {
		t.Fatalf("go build fused-cli failed: %v\n%s", err, string(out))
	}
	return binPath
}

// runPhase2CLI executes the compiled fused-cli binary inside workDir pointed at engineURL
// with isolated HOME and deterministic non-interactive environment variables.
func runPhase2CLI(t *testing.T, cliPath, workDir, homeDir, engineURL, apiKey string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cliPath, args...)
	cmd.Dir = workDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + homeDir,
		"FUSED_ENGINE_URL=" + engineURL,
		"FUSED_API_KEY=" + apiKey,
		"FUSED_NO_TELEMETRY=1",
		"CI=true",
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// writePhase2ProjectFile writes content to relPath inside projectDir, creating parent directories.
func writePhase2ProjectFile(t *testing.T, projectDir, relPath, content string) string {
	t.Helper()
	full := filepath.Join(projectDir, filepath.FromSlash(relPath))
	// Ensure parent directories exist before materializing authored TypeScript modules.
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	// Fail immediately if a synthetic project file cannot be written.
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

// buildPhase2RetryPolicy returns a valid v3 retry policy retrying GET requests on HTTP 503
// up to maxAttempts with zero backoff delay so E2E retry assertions execute deterministically.
func buildPhase2RetryPolicy(maxAttempts int) *retrypolicy.Config {
	return &retrypolicy.Config{
		Version: retrypolicy.Version,
		Rules: []retrypolicy.Rule{{
			Predicates: retrypolicy.Predicates{
				Methods:           []string{http.MethodGet},
				OperationKinds:    []retrypolicy.OperationKind{retrypolicy.OperationRead, retrypolicy.OperationQuery},
				Statuses:          []retrypolicy.StatusRange{{Min: http.StatusServiceUnavailable, Max: http.StatusServiceUnavailable}},
				BodyReplayability: retrypolicy.BodyAny,
				IdempotencyKey:    retrypolicy.IdempotencyKeyPredicate{Requirement: retrypolicy.IdempotencyKeyAny},
			},
			Action: retrypolicy.Action{
				MaxAttempts:  maxAttempts,
				MaxElapsedMs: 5_000,
				Backoff: retrypolicy.Backoff{
					Strategy:    retrypolicy.BackoffFixed,
					BaseDelayMs: 0,
					MaxDelayMs:  1,
					JitterMs:    0,
				},
				RetryAfterHeaders: []retrypolicy.RetryAfterHeader{},
			},
		}},
	}
}

// readPhase2ApplyResponse decodes the single-element JSON array returned by `fused-cli app apply --json`
// or the single JSON object returned by `POST /unified-app-config/apply`.
func readPhase2ApplyResponse(t *testing.T, rawApplyJSON string) (familyID, appID, execToken string) {
	t.Helper()
	type applyResp struct {
		AppFamilyID    string `json:"app_family_id"`
		AppID          string `json:"app_id"`
		ExecutionToken string `json:"execution_token"`
	}
	trimmed := strings.TrimSpace(rawApplyJSON)
	var item applyResp
	// Handle both CLI JSON array output and raw Engine JSON object responses cleanly.
	if strings.HasPrefix(trimmed, "[") {
		var list []applyResp
		// Require a single-element array from CLI JSON mode so batch drift fails explicitly.
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil || len(list) != 1 {
			t.Fatalf("decode apply JSON array: err=%v len=%d raw=%s", err, len(list), trimmed)
		}
		item = list[0]
	} else {
		// Direct Engine HTTP responses return a single JSON object.
		if err := json.Unmarshal([]byte(trimmed), &item); err != nil {
			t.Fatalf("decode apply JSON object: err=%v raw=%s", err, trimmed)
		}
	}
	// Require non-empty app identifiers so downstream promotion and invocation assertions stay grounded.
	if item.AppFamilyID == "" || item.AppID == "" {
		t.Fatalf("apply response missing app IDs: %s", trimmed)
	}
	return item.AppFamilyID, item.AppID, item.ExecutionToken
}

// parsePhase2PlanJSONArray decodes the single-element array printed by `fused-cli plan --json`.
func parsePhase2PlanJSONArray(t *testing.T, raw string) map[string]any {
	t.Helper()
	var items []map[string]any
	// Fail immediately if CLI --json output deviates from the plan array contract.
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &items); err != nil || len(items) != 1 {
		t.Fatalf("decode plan --json array: err=%v len=%d raw=%s", err, len(items), raw)
	}
	return items[0]
}

// TestFusedAsCodePhase2E2E runs the full Stage 2 Support App workflow through a real compiled
// fused-cli binary, real HTTP Engine server, fresh disposable Postgres DB, real vendored 3-pass
// TypeScript compiler, real QuickJS WASM sandbox, and fake Jira/Slack/Directory HTTP servers.
func TestFusedAsCodePhase2E2E(t *testing.T) {
	baseDSN := os.Getenv("DATABASE_URL")
	// Fail loudly when DATABASE_URL is absent so DB-backed E2E tests never pass silently via skip.
	if baseDSN == "" {
		t.Fatal("DATABASE_URL is required for TestFusedAsCodePhase2E2E")
	}
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	t.Cleanup(cancel)

	// Confirm the real QuickJS confined capability worker is available before starting server setup.
	if !sandbox.IsCapabilityWorkerAvailable(ctx) {
		t.Fatal("confined capability worker unavailable for Phase 2 E2E test")
	}

	dsn := newPhase1DisposableDatabase(t, baseDSN)
	pool, err := db.InitEnginePostgres(ctx, dsn)
	// Abort immediately if Engine schema initialization fails on the fresh disposable DB.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	masterKey := bytes.Repeat([]byte{7}, 32)
	accountID := uuid.New()
	ownerAPIKey := "fsk_p2e2e_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))

	// Bootstrap an isolated workspace, owner subject/credential, owning team, role bindings,
	// and two distinct buckets so employee-directory and support remain bucket-isolated.
	ws := bootstrapE2EWorkspace(t, ctx, pool, baseStore, accountID,
		"Phase 2 E2E Workspace", "p2-e2e-owner", "Phase 2 E2E Owner",
		"trace-p2e2e-", ownerAPIKey, "directory-bucket", "support-bucket")
	owner := ws.owner
	teamID := ws.teamID
	mutActor := ws.mutActor
	ownerSnapshot := ws.ownerSnapshot
	ownerActor := ws.ownerActor
	dirBucket := ws.buckets["directory-bucket"]
	supportBucket := ws.buckets["support-bucket"]

	// Start fake Jira (503 on attempt 1, 200 on attempt 2), Slack, and Directory HTTP servers.
	jira := newPhase2JiraRecorder(t)
	slack := newTestSlackRecorder(t)
	var directoryHits atomic.Int64
	directoryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directoryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"team":   r.URL.Query().Get("team"),
			"onCall": "@oncall-eu-west",
		})
	}))
	t.Cleanup(directoryServer.Close)

	// Seed activated Jira, Slack, and Directory workspace services with real contract snapshots.
	jiraGetEpID, jiraSearchEpID := uuid.New(), uuid.New()
	jiraSvcID, jiraVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "jira", "Jira", jira.server.URL, owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: jiraGetEpID, Name: "getIssue", Method: http.MethodGet, Path: "/issue", NormalizedPath: "/issue", StableKey: "rest:GET:/issue",
			Parameters:           fusedobject.Parameters{{Name: "issueKey", In: "query", Required: false, Type: "string"}},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
		{
			ID: jiraSearchEpID, Name: "searchIssues", Method: http.MethodGet, Path: "/search", NormalizedPath: "/search", StableKey: "rest:GET:/search",
			Parameters:           fusedobject.Parameters{{Name: "jql", In: "query", Required: false, Type: "string"}},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})
	slackPostEpID := uuid.New()
	slackReqRaw := json.RawMessage(`{"type":"object","properties":{"channel":{"type":"string"},"text":{"type":"string"}}}`)
	slackReqHash, err := canonicaljson.HexSchemaSHA256(slackReqRaw)
	// Abort if synthetic Slack request schema cannot be hashed canonically.
	if err != nil {
		t.Fatalf("HexSchemaSHA256(slack): %v", err)
	}
	slackSvcID, slackVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "slack", "Slack", slack.server.URL, owner.SubjectID, []fusedobject.Endpoint{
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
	dirLookupEpID := uuid.New()
	dirSvcID, dirVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "dir-api", "Directory API", directoryServer.URL, owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: dirLookupEpID, Name: "lookup", Method: http.MethodGet, Path: "/oncall", NormalizedPath: "/oncall", StableKey: "rest:GET:/oncall",
			Parameters:           fusedobject.Parameters{{Name: "team", In: "query", Required: false, Type: "string"}},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})

	// Configure workspace execution policy override on Jira so the Go dispatcher injects
	// X-Atlassian-Token: no-check and retries HTTP 503 with max_attempts: 4 and timeout_ms: 20000.
	policyStore, ok := baseStore.(store.WorkspaceExecutionPolicyStore)
	// Require execution policy override persistence so header injection and retries stay in Go.
	if !ok {
		t.Fatal("postgres store does not implement store.WorkspaceExecutionPolicyStore")
	}
	jiraTimeoutMs := 20000
	jiraRetry := buildPhase2RetryPolicy(4)
	if _, err := policyStore.UpsertWorkspaceExecutionPolicyOverride(ctx, store.WorkspaceExecutionPolicyOverride{
		ServiceID:        jiraSvcID,
		ServiceVersionID: &jiraVerID,
		RetryConfig:      jiraRetry,
		TimeoutMs:        &jiraTimeoutMs,
		DefaultHeaders:   models.DefaultHeaders{"X-Atlassian-Token": "no-check"},
	}); err != nil {
		t.Fatalf("UpsertWorkspaceExecutionPolicyOverride(jira): %v", err)
	}

	// Grant narrow operation access to both owner subject and incident-ops team so Pass 2 grant checks succeed.
	grantRepo := baseStore.(store.OperationGrantRepository)
	for _, g := range []struct {
		svcID uuid.UUID
		verID uuid.UUID
		key   string
	}{
		{jiraSvcID, jiraVerID, "rest:GET:/issue"},
		{jiraSvcID, jiraVerID, "rest:GET:/search"},
		{slackSvcID, slackVerID, "rest:POST:/chat.postMessage"},
		{dirSvcID, dirVerID, "rest:GET:/oncall"},
	} {
		// Grant to the acting user subject.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, mutActor, store.OperationGrantInput{
			AccountID: accountID, SubjectID: &owner.SubjectID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(actor, %s): %v", g.key, err)
		}
		// Grant to the owning incident-ops team.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, mutActor, store.OperationGrantInput{
			AccountID: accountID, TeamID: &teamID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(team, %s): %v", g.key, err)
		}
	}

	// Stand up the real HTTP Engine server mounting management, GraphQL sync, and runtime execution routes.
	validator := auth.NewTokenValidator(baseStore)
	localCache := sandbox.NewLocalObjectCache(baseStore)
	sandbox.InitSandbox(chi.NewRouter(), nil, &config.Config{}, localCache, validator, nil, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, "", nil)
	// Wire durable idempotency storage so default step recovery can checkpoint outbound calls.
	sandbox.SetIdempotencyStore(baseStore)
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })
	execServer := NewEngineGRPCServer(baseStore, nil, masterKey, configRepo, nil, validator, nil)
	// Allow concurrent parent + cross-app child workers inside QuickJS admission.
	if err := execServer.ConfigureUnifiedAppAdmission(config.UnifiedAppAdmissionConfig{
		MaxWorkerConcurrency: 4,
		MaxConcurrency:       4,
		QueueCapacity:        16,
		QueueTimeoutSeconds:  5,
	}); err != nil {
		t.Fatalf("ConfigureUnifiedAppAdmission: %v", err)
	}
	t.Cleanup(execServer.capabilityWorkerManager().Close)

	graphqlSchema, err := newMCPGraphQLSchema(configRepo, baseStore, nil, nil, masterKey, nil, nil)
	// Abort if the Engine GraphQL schema or authorization bijection check fails.
	if err != nil {
		t.Fatalf("newMCPGraphQLSchema: %v", err)
	}
	graphqlHandler := mcpGraphQLHandler(graphqlSchema, graphQLAuthorizationResources{store: baseStore, configStore: configRepo})

	rootRouter := chi.NewRouter()
	// Runtime execution authenticates strictly via app execution bearer tokens (no management key).
	MountAppExecutionRoute(rootRouter, execServer)
	rootRouter.Group(func(mgmt chi.Router) {
		mgmt.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Enforce real API-key matching on management endpoints during the E2E run.
				if r.Header.Get("X-API-Key") != ownerAPIKey && r.Header.Get("Authorization") != "Bearer "+ownerAPIKey {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				ctxWithAuth := ContextWithAuthorizedPlanRevision(accesscontrol.ContextWithActor(r.Context(), ownerActor), int(ownerSnapshot.Revision))
				next.ServeHTTP(w, r.WithContext(ctxWithAuth))
			})
		})
		MountConfigRoutes(mgmt, configRepo, baseStore, nil, nil, nil, masterKey, "")
		mgmt.Handle("/engine/graphql", graphqlHandler)
	})
	engineHTTP := httptest.NewServer(rootRouter)
	t.Cleanup(engineHTTP.Close)
	httpClient := engineHTTP.Client()

	// Publish immutable @acme/jira and @acme/slack service extensions via POST /services/publish.
	for _, pubBody := range []map[string]any{
		{
			"service_ref":               "@acme/jira",
			"version":                   "1.0.0",
			"owner_team":                "incident-ops",
			"parent_service_id":         jiraSvcID.String(),
			"parent_service_version_id": jiraVerID.String(),
			"default_headers":           map[string]string{"X-Atlassian-Token": "no-check"},
			"retry_config":              jiraRetry,
			"timeout_ms":                jiraTimeoutMs,
			"source_hash":               "sha256:" + strings.Repeat("1", 64),
		},
		{
			"service_ref":               "@acme/slack",
			"version":                   "1.0.0",
			"owner_team":                "incident-ops",
			"parent_service_id":         slackSvcID.String(),
			"parent_service_version_id": slackVerID.String(),
			"source_hash":               "sha256:" + strings.Repeat("2", 64),
		},
	} {
		status, respBody := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/services/publish", ownerAPIKey, "", pubBody)
		// Abort if publishing either shared service extension fails.
		if status != http.StatusOK {
			t.Fatalf("POST /services/publish (%s) status=%d body=%s", pubBody["service_ref"], status, string(respBody))
		}
	}

	// Build the real fused-cli binary into t.TempDir() so zero stray binaries remain on disk.
	cliPath := buildPhase2CLIBinary(t)
	projectDir := t.TempDir()
	homeDir := t.TempDir()

	// Step 1: Run `fused-cli init support --code` inside projectDir.
	// Abort immediately if project scaffolding fails before authoring service and app modules.
	if out, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey, "init", "support", "--code"); err != nil {
		t.Fatalf("fused-cli init support --code failed: %v\n%s", err, out)
	}

	// Step 2: Author fused/services/{jira,slack}.ts using service(...) declarations backed by Engine.
	writePhase2ProjectFile(t, projectDir, "fused/services/jira.ts", `import { service, useService, retry, timeout } from "@fused/services";

export default service("@acme/jira", { version: "1.0.0", team: "incident-ops" }, () => {
  useService("jira", { policies: [retry(3), timeout(20000)] });
});
`)
	writePhase2ProjectFile(t, projectDir, "fused/services/slack.ts", `import { service, useService } from "@fused/services";

export default service("@acme/slack", { version: "1.0.0", team: "incident-ops" }, () => {
  useService("slack");
});
`)

	// Step 3: Author, plan, apply, and promote employee-directory@1.0.0 first using its own bucket.
	writePhase2ProjectFile(t, projectDir, "fused/apps/directory.ts", `import * as z from "zod/mini";
import { app, useFunction, useBucket } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("employee-directory", { version: "1.0.0", team: "incident-ops", bucket: "directory-bucket" }, () => {
  useService("dir-api");
  useBucket("directory-bucket");
  const lookupOnCall = useFunction({
    input: z.object({ team: z.string() }),
    output: z.object({ onCall: z.string() }),
    async execute({ input }) {
      const res = await fused.fetch({ service: "dir-api", operation: "lookup", input: { team: input.team } }) as { onCall?: string };
      return { onCall: String(res.onCall ?? "unknown") };
    },
  });
  return { lookupOnCall };
});
`)

	dirPlanReceipt := filepath.Join(projectDir, "directory.plan.json")
	if out, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"app", "plan", "-f", "fused/apps/directory.ts", "--receipt-out", dirPlanReceipt, "--json"); err != nil {
		t.Fatalf("plan directory failed: %v\n%s", err, out)
	}
	dirApplyOut, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"app", "apply", "-f", "fused/apps/directory.ts", "--receipt", dirPlanReceipt, "--json")
	// Abort if directory app apply fails.
	if err != nil {
		t.Fatalf("apply directory failed: %v\n%s", err, dirApplyOut)
	}
	_, dirAppID, _ := readPhase2ApplyResponse(t, dirApplyOut)
	// Promote employee-directory@1.0.0 so support.ts can bind to its promoted public export contract.
	promoStatus, promoBody := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/apps/"+dirAppID+"/promote", ownerAPIKey, "", map[string]any{
		"expected_active_app_id": "",
	})
	// Abort if promoting employee-directory fails.
	if promoStatus != http.StatusOK {
		t.Fatalf("promote directory status=%d body=%s", promoStatus, string(promoBody))
	}

	// Author support helper and support.ts (including an unexecuted conditional branch calling searchIssues).
	helperContent := `export function formatEscalation(key: string, summary: string, onCall: string): string {
  return "ESCALATE " + key + ": " + summary + " -> " + onCall;
}
`
	writePhase2ProjectFile(t, projectDir, "fused/apps/helper.ts", helperContent)
	supportClean := `import * as z from "zod/mini";
import { app, useFunction, useApp, useBucket } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";
import { formatEscalation } from "./helper";

export default app("support", { version: "1.0.0", team: "incident-ops", bucket: "support-bucket" }, () => {
  useService("@acme/jira");
  useService("@acme/slack");
  const directory = useApp("employee-directory");
  useBucket("support-bucket");

  const getIssue = useFunction({
    input: z.object({ issueKey: z.string() }),
    output: z.object({ key: z.string(), summary: z.string() }),
    async execute({ input }) {
      const res = await fused.fetch({ service: "@acme/jira", operation: "getIssue", input: { issueKey: input.issueKey } }) as { key?: string; summary?: string };
      return { key: String(res.key ?? ""), summary: String(res.summary ?? "") };
    },
  });

  const searchIssues = useFunction({
    input: z.object({ jql: z.string() }),
    output: z.object({ count: z.number() }),
    async execute({ input }) {
      const res = await fused.fetch({ service: "@acme/jira", operation: "searchIssues", input: { jql: input.jql } }) as { issues?: unknown[] };
      return { count: Array.isArray(res.issues) ? res.issues.length : 0 };
    },
  });

  const escalate = useFunction({
    input: z.object({ issueKey: z.string(), team: z.string(), includeSearch: z.optional(z.boolean()) }),
    output: z.object({ onCall: z.string(), message: z.string(), slackOk: z.boolean() }),
    async execute({ input }) {
      const issue = await fused.fetch({ service: "@acme/jira", operation: "getIssue", input: { issueKey: input.issueKey } }) as { key?: string; summary?: string };
      // Unexecuted conditional branch verified by static AST analysis during plan.
      if (input.includeSearch === true) {
        await fused.fetch({ service: "@acme/jira", operation: "searchIssues", input: { jql: "key=" + input.issueKey } });
      }
      const dirRes = await fused.callApp("directory", { team: input.team }) as { status?: string; output?: { onCall?: string } };
      if (dirRes.status !== "succeeded" || !dirRes.output?.onCall) {
        throw new Error("directory lookupOnCall failed");
      }
      const message = formatEscalation(String(issue.key ?? input.issueKey), String(issue.summary ?? ""), dirRes.output.onCall);
      const posted = await fused.fetch({ service: "@acme/slack", operation: "postMessage", input: { channel: "incidents", text: message } }) as { ok?: boolean };
      return { onCall: dirRes.output.onCall, message, slackOk: Boolean(posted.ok) };
    },
  });

  return { jira: { getIssue, searchIssues }, escalate };
});
`
	writePhase2ProjectFile(t, projectDir, "fused/apps/support.ts", supportClean)

	// Step 4: Run `fused-cli sync`, verify generated files + contracts.lock.json, `--check`, and idempotency.
	syncOut1, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey, "sync")
	// Abort if initial contract sync against live Engine GraphQL fails.
	if err != nil {
		t.Fatalf("fused-cli sync (1) failed: %v\n%s", err, syncOut1)
	}
	lockPath := filepath.Join(projectDir, "fused", "contracts.lock.json")
	lockBytes1, err := os.ReadFile(lockPath)
	// Require contracts.lock.json to materialize with synced service and app pins.
	if err != nil || !strings.Contains(string(lockBytes1), "@acme/jira") || !strings.Contains(string(lockBytes1), "employee-directory") {
		t.Fatalf("unexpected contracts.lock.json after sync: err=%v body=%s", err, string(lockBytes1))
	}
	// Confirm sync generated the local manifest snapshot consumed by IDE and compiler tooling.
	if _, statErr := os.Stat(filepath.Join(projectDir, "fused", "generated", "manifest.json")); statErr != nil {
		t.Fatalf("expected fused/generated/manifest.json after sync: %v", statErr)
	}
	// Verify `--check` passes against the freshly synced lockfile without modifying workspace state.
	if out, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey, "sync", "--check"); err != nil {
		t.Fatalf("fused-cli sync --check failed: %v\n%s", err, out)
	}
	syncOut2, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey, "sync")
	// Second sync must succeed idempotently without changing lockfile contents.
	if err != nil {
		t.Fatalf("fused-cli sync (2) failed: %v\n%s", err, syncOut2)
	}
	lockBytes2, err := os.ReadFile(lockPath)
	if err != nil || string(lockBytes2) != string(lockBytes1) {
		t.Fatalf("second sync was not idempotent:\nfirst=%s\nsecond=%s", string(lockBytes1), string(lockBytes2))
	}

	// Step 5a: Plan support.ts and verify AST caught the unexecuted branch's searchIssues operation + review diff.
	supportReceipt := filepath.Join(projectDir, "support.plan.json")
	planJSONOut, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"plan", "-f", "fused/apps/support.ts", "--receipt-out", supportReceipt, "--json")
	// Abort if planning clean support.ts fails.
	if err != nil {
		t.Fatalf("fused-cli plan support.ts failed: %v\n%s", err, planJSONOut)
	}
	planObj := parsePhase2PlanJSONArray(t, planJSONOut)
	// Confirm the review diff includes public_operations and policy provenance.
	if diffMap, ok := planObj["diff"].(map[string]any); !ok || diffMap["public_operations"] == nil || diffMap["policy"] == nil {
		t.Fatalf("expected structured review diff in plan output, got %s", planJSONOut)
	}
	// Inspect Engine's stored plan manifest directly because fresh families list pins in diff.version_pins.
	planID := fmt.Sprint(planObj["plan_id"])
	storedPlan, err := configRepo.GetConfigPlan(ctx, uuid.MustParse(planID))
	// Abort if the persisted plan cannot be loaded to inspect Manifest v2 entries.
	if err != nil {
		t.Fatalf("GetConfigPlan(%s): %v", planID, err)
	}
	var storedPayload appResolvedPayload
	// Require a decoded execution bundle before inspecting Manifest v2 static operation pins.
	if err := json.Unmarshal(storedPlan.ResolvedPayload, &storedPayload); err != nil || storedPayload.ExecutionBundle == nil {
		t.Fatalf("decode stored plan payload: err=%v", err)
	}
	storedManifest, err := ParseUnifiedAppManifestV2(storedPayload.ExecutionBundle.Manifest)
	// Fail explicitly if the persisted bundle manifest violates the Manifest v2 contract.
	if err != nil {
		t.Fatalf("ParseUnifiedAppManifestV2: %v", err)
	}
	opByID := make(map[string]string, len(storedManifest.Operations))
	for _, op := range storedManifest.Operations {
		opByID[op.ID] = op.Operation
	}
	escalateEntryID := storedManifest.Exports["escalate"]
	var escalateOps []string
	for _, entry := range storedManifest.Entries {
		// Collect direct operations strictly for the exported escalate entry to verify branch discovery.
		if entry.ID == escalateEntryID {
			for _, opID := range entry.DirectOperationIds {
				escalateOps = append(escalateOps, opByID[opID])
			}
		}
	}
	joinedEscalateOps := strings.Join(escalateOps, ",")
	// Unexecuted conditional branch calling searchIssues must appear in escalate's static AST pin set.
	if !strings.Contains(joinedEscalateOps, "searchIssues") {
		t.Fatalf("AST did not catch unexecuted searchIssues branch in escalate: got ops=%v", escalateOps)
	}

	// Step 5b: Dynamic provider choice without uses: [...] must be rejected at plan time.
	dynPath := writePhase2ProjectFile(t, projectDir, "fused/apps/dynamic-bad.ts", `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("dynamic-bad", { version: "1.0.0", team: "incident-ops", bucket: "support-bucket" }, () => {
  useService("@acme/jira");
  const bad = useFunction({
    input: z.object({ provider: z.string() }),
    output: z.object({ ok: z.boolean() }),
    async execute({ input }) {
      await fused.fetch({ service: input.provider, operation: "getIssue", input: {} });
      return { ok: true };
    },
  });
  return { bad };
});
`)
	if dynOut, dynErr := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"plan", "-f", dynPath); dynErr == nil || !strings.Contains(dynOut, "unresolved_dynamic_operation") {
		t.Fatalf("expected dynamic provider choice rejection, got err=%v out=%s", dynErr, dynOut)
	}

	// Step 5c: Editing local helper.ts after plan must invalidate support.plan.json on apply.
	writePhase2ProjectFile(t, projectDir, "fused/apps/helper.ts", helperContent+"// tampered\n")
	if staleOut, staleErr := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"apply", "-f", "fused/apps/support.ts", "--receipt", supportReceipt); staleErr == nil || !strings.Contains(staleOut, "changed since plan was created") {
		t.Fatalf("expected receipt invalidation after helper edit, got err=%v out=%s", staleErr, staleOut)
	}

	// Restore clean helper.ts, re-plan, apply, and promote support@1.0.0.
	writePhase2ProjectFile(t, projectDir, "fused/apps/helper.ts", helperContent)
	// Abort if re-planning the restored clean support project fails to produce a fresh receipt.
	if out, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"plan", "-f", "fused/apps/support.ts", "--receipt-out", supportReceipt, "--json"); err != nil {
		t.Fatalf("re-plan clean support.ts failed: %v\n%s", err, out)
	}
	supportApplyOut, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"app", "apply", "-f", "fused/apps/support.ts", "--receipt", supportReceipt, "--json")
	// Abort if applying the clean support app fails.
	if err != nil {
		t.Fatalf("apply clean support.ts failed: %v\n%s", err, supportApplyOut)
	}
	supportFamilyID, supportAppID, supportToken := readPhase2ApplyResponse(t, supportApplyOut)
	// Ensure an execution token is available even when invoked via CLI apply.
	if supportToken == "" {
		t.Fatalf("expected one-time execution token from support apply, got: %s", supportApplyOut)
	}
	// Promote support@1.0.0 explicitly before invoking live REST executions.
	promoStatus, promoBody = doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/apps/"+supportAppID+"/promote", ownerAPIKey, "", map[string]any{
		"expected_active_app_id": "",
	})
	if promoStatus != http.StatusOK {
		t.Fatalf("promote support status=%d body=%s", promoStatus, string(promoBody))
	}

	// Verify directory and support apps remain bound to distinct buckets in Postgres.
	dirAppRow, err := baseStore.GetAppRuntime(ctx, uuid.MustParse(dirAppID))
	supportAppRow, err2 := baseStore.GetAppRuntime(ctx, uuid.MustParse(supportAppID))
	if err != nil || err2 != nil || dirAppRow.BucketID != dirBucket.ID || supportAppRow.BucketID != supportBucket.ID || dirAppRow.BucketID == supportAppRow.BucketID {
		t.Fatalf("bucket isolation mismatch: dir=%v (err=%v) support=%v (err=%v)", dirAppRow, err, supportAppRow, err2)
	}

	// Step 6a: Invoke escalate end-to-end via real HTTP /v1/apps/{family}/executions.
	execStatus, execBody := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/v1/apps/"+supportFamilyID+"/executions", "", supportToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"issueKey": "SUP-42", "team": "eu-west"},
	})
	// Execution must succeed over HTTP 200 with structured succeeded envelope.
	if execStatus != http.StatusOK {
		t.Fatalf("invoke escalate status=%d body=%s", execStatus, string(execBody))
	}
	var env struct {
		Status string `json:"status"`
		Output struct {
			OnCall  string `json:"onCall"`
			Message string `json:"message"`
			SlackOk bool   `json:"slackOk"`
		} `json:"output"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(execBody, &env); err != nil || env.Status != "succeeded" || !env.Output.SlackOk {
		t.Fatalf("escalate execution failed: err=%v env=%+v raw=%s", err, env, string(execBody))
	}
	// Confirm Jira received X-Atlassian-Token: no-check on BOTH attempts and Go retried after 503.
	jiraAttempts, jiraHeaders := jira.snapshot()
	if jiraAttempts < 2 {
		t.Fatalf("expected Jira retry after 503 (attempts >= 2), got %d", jiraAttempts)
	}
	for i, h := range jiraHeaders {
		if h != "no-check" {
			t.Fatalf("Jira attempt %d X-Atlassian-Token = %q, want %q", i+1, h, "no-check")
		}
	}
	// Confirm cross-app directory.lookupOnCall executed and returned the on-call target.
	if env.Output.OnCall != "@oncall-eu-west" || directoryHits.Load() != 1 {
		t.Fatalf("expected cross-app onCall=@oncall-eu-west with 1 hit, got onCall=%q hits=%d", env.Output.OnCall, directoryHits.Load())
	}
	// Confirm fake Slack received the escalation message.
	slackMsgs := slack.snapshot()
	if len(slackMsgs) != 1 || !strings.Contains(fmt.Sprint(slackMsgs[0]["text"]), "@oncall-eu-west") {
		t.Fatalf("expected 1 Slack escalation message mentioning @oncall-eu-west, got %#v", slackMsgs)
	}

	// Step 6b: Direct external HTTP call to private slack.postMessage must be denied (403/404).
	privStatus, privBody := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/v1/apps/"+supportFamilyID+"/executions", "", supportToken, map[string]any{
		"operation": "slack.postMessage",
		"input":     map[string]any{"channel": "incidents", "text": "direct attack"},
	})
	if privStatus != http.StatusForbidden && privStatus != http.StatusNotFound {
		t.Fatalf("direct call to private slack.postMessage status=%d want 403/404 body=%s", privStatus, string(privBody))
	}
	// Confirm the denied private operation never leaked through to the fake Slack backend.
	if len(slack.snapshot()) != 1 {
		t.Fatalf("private call unexpectedly reached Slack: %#v", slack.snapshot())
	}

	// Step 6c: Re-running plan + apply on the unchanged release must be a no-op returning the same app ID.
	noopReceipt := filepath.Join(projectDir, "support.noop.json")
	if out, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"plan", "-f", "fused/apps/support.ts", "--receipt-out", noopReceipt, "--json"); err != nil {
		t.Fatalf("no-op re-plan failed: %v\n%s", err, out)
	}
	noopApplyOut, err := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"app", "apply", "-f", "fused/apps/support.ts", "--receipt", noopReceipt, "--json")
	if err != nil {
		t.Fatalf("no-op re-apply failed: %v\n%s", err, noopApplyOut)
	}
	noopFamilyID, noopAppID, _ := readPhase2ApplyResponse(t, noopApplyOut)
	if noopFamilyID != supportFamilyID || noopAppID != supportAppID {
		t.Fatalf("unchanged re-apply was not a no-op: got (%s, %s), want (%s, %s)", noopFamilyID, noopAppID, supportFamilyID, supportAppID)
	}

	// Step 6d: Editing source code under the same published version (1.0.0) must be rejected.
	writePhase2ProjectFile(t, projectDir, "fused/apps/support.ts", supportClean+"\n// mutated under 1.0.0\n")
	if immutOut, immutErr := runPhase2CLI(t, cliPath, projectDir, homeDir, engineHTTP.URL, ownerAPIKey,
		"plan", "-f", "fused/apps/support.ts"); immutErr == nil || !strings.Contains(immutOut, "already exists with different source") {
		t.Fatalf("expected same-version immutability rejection, got err=%v out=%s", immutErr, immutOut)
	}

	// Subtest: Prove the full plans/plan-fused-as-code.md:65-118 callable authoring contract
	// end-to-end on real Postgres + QuickJS WASM with ZERO manual UpsertWorkspaceExecutionPolicyOverride seeding.
	t.Run("CallableAuthoringContract", func(t *testing.T) {
		runPhase2CallableAuthoringSubtest(t, baseDSN)
	})
}

// runPhase2CallableAuthoringSubtest verifies the full plans/plan-fused-as-code.md:65-118 callable
// authoring contract on an isolated Postgres database with ZERO workspace execution policy overrides:
//  1. POST /services/plan + /services/publish compiles & publishes @acme/jira@1.0.0 declaring
//     static headers ({ "X-Atlassian-Token": "no-check" }) and jira.getIssue.use(retry(2)).
//  2. employee-directory@1.0.0 is planned, applied, and promoted; support@2.0.0 binds
//     useService("@acme/jira@1") + useApp("employee-directory@1"), calls await jira.getIssue(...)
//     and await directory.lookupOnCall(...), and exports { jira: { getIssue: jira.getIssue }, escalate }.
//  3. Direct zero-JS native jira.getIssue and authored escalate both inject X-Atlassian-Token: no-check
//     natively in Go, retry once on transient HTTP 503 via inherited retry(2), and support seamlessly
//     follows employee-directory 1.0.0 -> 1.1.0 promotion without re-applying support.
func runPhase2CallableAuthoringSubtest(t *testing.T, baseDSN string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	t.Cleanup(cancel)

	dsn := newPhase1DisposableDatabase(t, baseDSN)
	pool, err := db.InitEnginePostgres(ctx, dsn)
	// Abort immediately if Engine schema initialization fails on the fresh disposable DB.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	masterKey := bytes.Repeat([]byte{9}, 32)
	accountID := uuid.New()
	ownerAPIKey := "fsk_p2call_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))

	ws := bootstrapE2EWorkspace(t, ctx, pool, baseStore, accountID,
		"Phase 2 Callable E2E Workspace", "p2-call-owner", "Phase 2 Callable Owner",
		"trace-p2call-", ownerAPIKey, "directory-bucket", "support-bucket")
	owner := ws.owner
	teamID := ws.teamID
	mutActor := ws.mutActor
	ownerSnapshot := ws.ownerSnapshot
	ownerActor := ws.ownerActor

	jira := newPhase2JiraRecorder(t)
	slack := newTestSlackRecorder(t)
	var directoryHits atomic.Int64
	directoryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directoryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"team":   r.URL.Query().Get("team"),
			"onCall": "@oncall-eu-west",
		})
	}))
	t.Cleanup(directoryServer.Close)

	// Seed activated Jira, Slack, and Directory services with ZERO workspace execution policy overrides.
	jsonResponses := fusedobject.Responses{
		"200": {
			Description:     "OK",
			Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}},
		},
	}
	jiraGetEpID := uuid.New()
	jiraSvcID, jiraVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "jira", "Jira", jira.server.URL, owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: jiraGetEpID, Name: "getIssue", Method: http.MethodGet, Path: "/issue", NormalizedPath: "/issue", StableKey: "rest:GET:/issue",
			Parameters:           fusedobject.Parameters{{Name: "issueKey", In: "query", Required: false, Type: "string"}},
			Responses:            jsonResponses,
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})
	slackPostEpID := uuid.New()
	slackReqRaw := json.RawMessage(`{"type":"object","properties":{"channel":{"type":"string"},"text":{"type":"string"}}}`)
	slackReqHash, err := canonicaljson.HexSchemaSHA256(slackReqRaw)
	// Abort if synthetic Slack request schema cannot be hashed canonically.
	if err != nil {
		t.Fatalf("HexSchemaSHA256(slack): %v", err)
	}
	slackSvcID, slackVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "slack", "Slack", slack.server.URL, owner.SubjectID, []fusedobject.Endpoint{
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
			Responses:            jsonResponses,
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})
	dirLookupEpID := uuid.New()
	dirSvcID, dirVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "dir-api", "Directory API", directoryServer.URL, owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: dirLookupEpID, Name: "lookup", Method: http.MethodGet, Path: "/oncall", NormalizedPath: "/oncall", StableKey: "rest:GET:/oncall",
			Parameters:           fusedobject.Parameters{{Name: "team", In: "query", Required: false, Type: "string"}},
			Responses:            jsonResponses,
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})

	// Confirm ZERO workspace execution policy override rows exist on Jira before planning or execution.
	if override := sandbox.LookupWorkspaceExecutionPolicyOverride(ctx, baseStore, jiraSvcID, jiraVerID.String()); override != nil {
		t.Fatalf("expected ZERO workspace execution policy overrides on Jira, got %+v", override)
	}

	// Grant narrow operation access to both owner subject and incident-ops team.
	grantRepo := baseStore.(store.OperationGrantRepository)
	for _, g := range []struct {
		svcID uuid.UUID
		verID uuid.UUID
		key   string
	}{
		{jiraSvcID, jiraVerID, "rest:GET:/issue"},
		{slackSvcID, slackVerID, "rest:POST:/chat.postMessage"},
		{dirSvcID, dirVerID, "rest:GET:/oncall"},
	} {
		// Grant narrow operation authority to the acting user subject.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, mutActor, store.OperationGrantInput{
			AccountID: accountID, SubjectID: &owner.SubjectID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(actor, %s): %v", g.key, err)
		}
		// Grant narrow operation authority to the owning incident-ops team.
		if _, _, err := grantRepo.GrantOperationAccess(ctx, mutActor, store.OperationGrantInput{
			AccountID: accountID, TeamID: &teamID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(team, %s): %v", g.key, err)
		}
	}

	// Stand up real HTTP Engine server backed by the fresh disposable Postgres DB.
	validator := auth.NewTokenValidator(baseStore)
	localCache := sandbox.NewLocalObjectCache(baseStore)
	sandbox.InitSandbox(chi.NewRouter(), nil, &config.Config{}, localCache, validator, nil, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, "", nil)
	sandbox.SetIdempotencyStore(baseStore)
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })

	execServer := NewEngineGRPCServer(baseStore, nil, masterKey, configRepo, nil, validator, nil)
	// Allow concurrent parent + attached child QuickJS workers during cross-app escalation.
	if err := execServer.ConfigureUnifiedAppAdmission(config.UnifiedAppAdmissionConfig{
		MaxWorkerConcurrency: 4,
		MaxConcurrency:       4,
		QueueCapacity:        16,
		QueueTimeoutSeconds:  5,
	}); err != nil {
		t.Fatalf("ConfigureUnifiedAppAdmission: %v", err)
	}
	t.Cleanup(execServer.capabilityWorkerManager().Close)

	rootRouter := chi.NewRouter()
	MountAppExecutionRoute(rootRouter, execServer)
	rootRouter.Group(func(mgmt chi.Router) {
		mgmt.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Enforce management API key authentication on control-plane routes.
				if r.Header.Get("X-API-Key") != ownerAPIKey && r.Header.Get("Authorization") != "Bearer "+ownerAPIKey {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				ctxWithAuth := ContextWithAuthorizedPlanRevision(accesscontrol.ContextWithActor(r.Context(), ownerActor), int(ownerSnapshot.Revision))
				next.ServeHTTP(w, r.WithContext(ctxWithAuth))
			})
		})
		MountConfigRoutes(mgmt, configRepo, baseStore, nil, nil, nil, masterKey, "")
	})
	engineHTTP := httptest.NewServer(rootRouter)
	t.Cleanup(engineHTTP.Close)
	httpClient := engineHTTP.Client()

	// 1. Plan & publish @acme/jira@1.0.0 via POST /services/plan + POST /services/publish
	// declaring static headers ({ "X-Atlassian-Token": "no-check" }) and jira.getIssue.use(retry(2)).
	jiraServiceSource := `import { retry, service, useService } from "@fused/services";

export function useJira() {
  const jira = useService("jira", {
    headers: { "X-Atlassian-Token": "no-check" },
  });
  jira.getIssue.use(retry(2));
  return jira;
}

export default service("@acme/jira", { team: "incident-ops", version: "1.0.0" }, () => useJira());
`
	jiraServiceEnv := buildPhase3ProjectEnvelope("fused/services/jira.ts", map[string]string{
		"fused/services/jira.ts": jiraServiceSource,
	})
	svcPlanStatus, svcPlanBody := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/services/plan", ownerAPIKey, "", map[string]any{
		"source_hash": jiraServiceEnv.SourceHash,
		"project":     jiraServiceEnv,
	})
	// Abort if POST /services/plan fails to compile @acme/jira@1.0.0.
	if svcPlanStatus != http.StatusOK {
		t.Fatalf("POST /services/plan status=%d body=%s", svcPlanStatus, string(svcPlanBody))
	}
	var svcPlanResp struct {
		PlanID            string                    `json:"plan_id"`
		DefaultHeaders    map[string]string         `json:"default_headers"`
		OperationPolicies map[string]map[string]any `json:"operation_policies"`
	}
	// Require compiled default_headers and getIssue retry(2) operation policy in the service plan preview.
	if err := json.Unmarshal(svcPlanBody, &svcPlanResp); err != nil || svcPlanResp.PlanID == "" || svcPlanResp.DefaultHeaders["X-Atlassian-Token"] != "no-check" || svcPlanResp.OperationPolicies["getIssue"] == nil {
		t.Fatalf("unexpected /services/plan response: err=%v body=%s", err, string(svcPlanBody))
	}
	svcPubStatus, svcPubBody := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/services/publish", ownerAPIKey, "", map[string]any{
		"plan_id":     svcPlanResp.PlanID,
		"source_hash": jiraServiceEnv.SourceHash,
		"project":     jiraServiceEnv,
	})
	// Abort if POST /services/publish fails to persist @acme/jira@1.0.0.
	if svcPubStatus != http.StatusOK {
		t.Fatalf("POST /services/publish status=%d body=%s", svcPubStatus, string(svcPubBody))
	}

	// 2. Plan, apply, & promote employee-directory@1.0.0 (returning v1 handle "@oncall-eu-west-v1").
	dirV100Source := `import * as z from "zod/mini";
import { app, useBucket, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("employee-directory", { version: "1.0.0", team: "incident-ops", bucket: "directory-bucket" }, () => {
  const dir = useService("dir-api");
  useBucket("directory-bucket");
  const lookupOnCall = useFunction({
    input: z.object({ team: z.string() }),
    output: z.object({ handle: z.string() }),
    async execute({ team }) {
      const res = await dir.lookup({ team }) as { onCall?: string };
      return { handle: String(res.onCall ?? "@unknown") + "-v1" };
    },
  });
  return { lookupOnCall };
});
`
	dirApplyStatus, _, dirApplyRaw := planAndApplyPhase3AppWithBucket(t, httpClient, engineHTTP.URL, ownerAPIKey, "directory-bucket", "fused/apps/directory.ts", dirV100Source)
	// Abort if applying employee-directory@1.0.0 fails.
	if dirApplyStatus != http.StatusOK {
		t.Fatalf("apply employee-directory@1.0.0 status=%d body=%s", dirApplyStatus, string(dirApplyRaw))
	}
	_, dirApp100ID, _ := readPhase2ApplyResponse(t, string(dirApplyRaw))
	promoteE2EApp(t, httpClient, engineHTTP.URL, ownerAPIKey, dirApp100ID, "")

	// 3. Plan, apply, & promote support@2.0.0 consuming useService("@acme/jira@1"), useApp("employee-directory@1"),
	// callable await jira.getIssue(...), callable await directory.lookupOnCall(...), and native jira.getIssue export.
	supportV200Source := `import * as z from "zod/mini";
import { app, useApp, useBucket, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("support", { version: "2.0.0", team: "incident-ops", bucket: "support-bucket" }, () => {
  const jira = useService("@acme/jira@1");
  const slack = useService("slack");
  const directory = useApp("employee-directory@1");
  useBucket("support-bucket");

  const escalate = useFunction({
    input: z.object({ key: z.string() }),
    output: z.object({ handle: z.string(), message: z.string(), slackOk: z.boolean() }),
    async execute({ key }) {
      const issue = await jira.getIssue({ issueKey: key }) as { key?: string; summary?: string };
      const owner = await directory.lookupOnCall({ team: "support" }) as { handle?: string };
      const handle = String(owner.handle ?? "");
      const message = String(issue.key ?? key) + " (" + handle + "): " + String(issue.summary ?? "");
      const sent = await slack.postMessage({ channel: "#incidents", text: message }) as { ok?: boolean };
      return { handle, message, slackOk: Boolean(sent.ok) };
    },
  });

  return { jira: { getIssue: jira.getIssue }, escalate };
});
`
	supApplyStatus, _, supApplyRaw := planAndApplyPhase3AppWithBucket(t, httpClient, engineHTTP.URL, ownerAPIKey, "support-bucket", "fused/apps/support.ts", supportV200Source)
	// Abort if applying support@2.0.0 fails.
	if supApplyStatus != http.StatusOK {
		t.Fatalf("apply support@2.0.0 status=%d body=%s", supApplyStatus, string(supApplyRaw))
	}
	supportFamilyID, supportAppID, supportToken := readPhase2ApplyResponse(t, string(supApplyRaw))
	// Require an issued runtime bearer token to execute support@2.0.0 over HTTP.
	if supportToken == "" {
		t.Fatalf("expected execution_token from support@2.0.0 apply, got %s", string(supApplyRaw))
	}
	promoteE2EApp(t, httpClient, engineHTTP.URL, ownerAPIKey, supportAppID, "")

	// 4. Execute zero-JS native jira.getIssue FIRST with a transient 503 armed on attempt 1:
	// proves 0 JS/WASM workers spawned, native Go header injection ("X-Atlassian-Token": "no-check"),
	// and native Go retry via inherited jira.getIssue.use(retry(2)) with ZERO workspace overrides.
	jira.failNextGet.Store(true)
	nativeStatus, nativeBody := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/v1/apps/"+supportFamilyID+"/executions", "", supportToken, map[string]any{
		"operation": "jira.getIssue",
		"input":     map[string]any{"issueKey": "SUP-200"},
	})
	// Native jira.getIssue must succeed over HTTP 200 after Go retries the transient 503 once.
	if nativeStatus != http.StatusOK {
		t.Fatalf("native jira.getIssue status=%d body=%s", nativeStatus, string(nativeBody))
	}
	// Native operation dispatch must execute entirely in Go without spawning any QuickJS WASM worker.
	if workers := execServer.capabilityWorkerManager().WorkerCount(); workers != 0 {
		t.Fatalf("expected 0 JS/WASM workers after native jira.getIssue, got %d", workers)
	}
	var nativeEnv struct {
		Status string `json:"status"`
		Output struct {
			Key     string `json:"key"`
			Summary string `json:"summary"`
		} `json:"output"`
	}
	// Verify native output decoded cleanly with the expected Jira issue payload.
	if err := json.Unmarshal(nativeBody, &nativeEnv); err != nil || nativeEnv.Status != "succeeded" || nativeEnv.Output.Key != "SUP-200" || nativeEnv.Output.Summary != "Database outage in eu-west" {
		t.Fatalf("unexpected native jira.getIssue envelope: err=%v env=%+v raw=%s", err, nativeEnv, string(nativeBody))
	}
	attempts, headers := jira.snapshot()
	// Native jira.getIssue must have made exactly 2 HTTP attempts (1 transient 503 + 1 native Go retry).
	if attempts != 2 {
		t.Fatalf("native jira.getIssue attempts = %d, want 2 (1 transient 503 + 1 retry)", attempts)
	}
	for i, h := range headers {
		// Every native attempt must carry the static header inherited from @acme/jira@1.
		if h != "no-check" {
			t.Fatalf("native Jira attempt %d X-Atlassian-Token = %q, want %q", i+1, h, "no-check")
		}
	}

	// 5. Execute escalate against employee-directory@1.0.0 with another transient 503 armed on Jira:
	// proves callable await jira.getIssue(...) inherits static header + retry(2) and callable
	// await directory.lookupOnCall(...) returns the employee-directory 1.0.0 handle.
	jira.failNextGet.Store(true)
	esc1Status, esc1Body := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/v1/apps/"+supportFamilyID+"/executions", "", supportToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"key": "SUP-201"},
	})
	// First escalate run against employee-directory@1.0.0 must succeed over HTTP 200.
	if esc1Status != http.StatusOK {
		t.Fatalf("escalate (directory 1.0.0) status=%d body=%s", esc1Status, string(esc1Body))
	}
	var escEnv struct {
		Status string `json:"status"`
		Output struct {
			Handle  string `json:"handle"`
			Message string `json:"message"`
			SlackOk bool   `json:"slackOk"`
		} `json:"output"`
	}
	// Confirm escalate returned employee-directory@1.0.0's handle and dispatched the Slack notification.
	if err := json.Unmarshal(esc1Body, &escEnv); err != nil || escEnv.Status != "succeeded" || !escEnv.Output.SlackOk || escEnv.Output.Handle != "@oncall-eu-west-v1" {
		t.Fatalf("unexpected escalate (1.0.0) envelope: err=%v env=%+v raw=%s", err, escEnv, string(esc1Body))
	}
	attempts, headers = jira.snapshot()
	// Callable await jira.getIssue inside escalate must also retry once on 503 (2 native + 2 escalate = 4).
	if attempts != 4 {
		t.Fatalf("Jira attempts after escalate (1.0.0) = %d, want 4", attempts)
	}
	for i, h := range headers {
		// Every attempt must still carry X-Atlassian-Token: no-check with ZERO workspace overrides.
		if h != "no-check" {
			t.Fatalf("Jira attempt %d X-Atlassian-Token = %q, want %q", i+1, h, "no-check")
		}
	}

	// 6. Plan, apply, & promote compatible employee-directory@1.1.0 (optional region input, new handle)
	// WITHOUT touching or re-applying support@2.0.0!
	dirV110Source := `import * as z from "zod/mini";
import { app, useBucket, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("employee-directory", { version: "1.1.0", team: "incident-ops", bucket: "directory-bucket" }, () => {
  const dir = useService("dir-api");
  useBucket("directory-bucket");
  const lookupOnCall = useFunction({
    input: z.object({ team: z.string(), region: z.optional(z.string()) }),
    output: z.object({ handle: z.string() }),
    async execute({ team }) {
      const res = await dir.lookup({ team }) as { onCall?: string };
      return { handle: String(res.onCall ?? "@unknown") + "-v1.1" };
    },
  });
  return { lookupOnCall };
});
`
	dir110ApplyStatus, _, dir110ApplyRaw := planAndApplyPhase3AppWithBucket(t, httpClient, engineHTTP.URL, ownerAPIKey, "directory-bucket", "fused/apps/directory.ts", dirV110Source)
	// Abort if applying compatible employee-directory@1.1.0 fails.
	if dir110ApplyStatus != http.StatusOK {
		t.Fatalf("apply employee-directory@1.1.0 status=%d body=%s", dir110ApplyStatus, string(dir110ApplyRaw))
	}
	_, dirApp110ID, _ := readPhase2ApplyResponse(t, string(dir110ApplyRaw))
	promoteE2EApp(t, httpClient, engineHTTP.URL, ownerAPIKey, dirApp110ID, dirApp100ID)

	// 7. Re-invoke escalate on unchanged support@2.0.0 and confirm it seamlessly routes to employee-directory@1.1.0!
	esc2Status, esc2Body := doTestJSON(t, httpClient, http.MethodPost, engineHTTP.URL+"/v1/apps/"+supportFamilyID+"/executions", "", supportToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"key": "SUP-202"},
	})
	// Second escalate run must succeed against promoted employee-directory@1.1.0 without re-applying support.
	if esc2Status != http.StatusOK {
		t.Fatalf("escalate (directory 1.1.0) status=%d body=%s", esc2Status, string(esc2Body))
	}
	var esc2Env struct {
		Status string `json:"status"`
		Output struct {
			Handle  string `json:"handle"`
			Message string `json:"message"`
			SlackOk bool   `json:"slackOk"`
		} `json:"output"`
	}
	// Confirm support@2.0.0 seamlessly returned employee-directory@1.1.0's updated handle.
	if err := json.Unmarshal(esc2Body, &esc2Env); err != nil || esc2Env.Status != "succeeded" || !esc2Env.Output.SlackOk || esc2Env.Output.Handle != "@oncall-eu-west-v1.1" {
		t.Fatalf("expected support@2.0.0 to follow employee-directory@1.1.0 promotion, got err=%v env=%+v raw=%s", err, esc2Env, string(esc2Body))
	}
	// Confirm Jira received 5 total attempts (2 native + 2 first escalate + 1 second escalate) all with X-Atlassian-Token: no-check.
	attempts, headers = jira.snapshot()
	if attempts != 5 {
		t.Fatalf("final Jira attempt count = %d, want 5", attempts)
	}
	for i, h := range headers {
		// Every single Jira call across native and JS-callable executions must carry the inherited static header.
		if h != "no-check" {
			t.Fatalf("final Jira attempt %d X-Atlassian-Token = %q, want %q", i+1, h, "no-check")
		}
	}
	// Confirm ZERO workspace execution policy overrides were ever persisted on Jira in Postgres.
	if override := sandbox.LookupWorkspaceExecutionPolicyOverride(ctx, baseStore, jiraSvcID, jiraVerID.String()); override != nil {
		t.Fatalf("unexpected workspace execution policy override on Jira after subtest: %+v", override)
	}
	// Confirm both escalate calls routed through directoryServer (once for 1.0.0, once for 1.1.0).
	if directoryHits.Load() != 2 {
		t.Fatalf("expected 2 directory backend hits across 1.0.0 and 1.1.0 escalations, got %d", directoryHits.Load())
	}
}
