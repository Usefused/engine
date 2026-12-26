package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	enginev1 "github.com/Usefused/engine/internal/engine/grpc/v1"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/paginationpolicy"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcmetadata "google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
)

const phase3RegistryBaseDSN = "postgres://registry:local-registry-db@127.0.0.1:15435/postgres?sslmode=disable"

// newPhase3UpstreamCloudServer serves the documented Local Registry handshake and heartbeat contract
// so the real Registry binary bootstraps cleanly without external Cloud credentials.
func newPhase3UpstreamCloudServer(t *testing.T, accountID, engineID uuid.UUID, licenseKey string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/engine/handshake", func(w http.ResponseWriter, r *http.Request) {
		// Enforce matching bearer license key just like Fused Cloud Registry.
		if r.Header.Get("Authorization") != "Bearer "+licenseKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"account_id":     accountID.String(),
			"engine_id":      engineID.String(),
			"workspace_name": "Phase 3 E2E Workspace",
			"owner_email":    "phase3@example.com",
			"entitlements": map[string]any{
				"entitlement_revision":          "rev-1",
				"plan":                          "enterprise",
				"heartbeat_required":            true,
				"heartbeat_interval_seconds":    60,
				"heartbeat_stale_after_seconds": 300,
				"local_registry_enabled":        true,
			},
		})
	})
	mux.HandleFunc("/api/engine/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		// Enforce matching bearer license key for heartbeat renewals.
		if r.Header.Get("Authorization") != "Bearer "+licenseKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":       "ok",
			"is_suspended": false,
			"plan_changed": false,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// startPhase3RegistryServer compiles the real backend/cmd/registry binary into t.TempDir(),
// launches it in Local Registry mode against a disposable pgvector DB on port 15435,
// waits for /health, and ensures process termination before the DB is dropped.
func startPhase3RegistryServer(t *testing.T, accountID, engineID uuid.UUID, licenseKey string) (string, string) {
	t.Helper()
	backendDir, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "backend"))
	// Fail immediately if the sibling Registry repository cannot be located.
	if err != nil {
		t.Fatalf("resolve backend directory: %v", err)
	}
	upstream := newPhase3UpstreamCloudServer(t, accountID, engineID, licenseKey)

	// Register disposable Registry DB first so LIFO cleanup stops the Registry process before DROP DATABASE.
	registryDSN := newPhase1DisposableDatabase(t, phase3RegistryBaseDSN)

	binPath := filepath.Join(t.TempDir(), "fused-registry-e2e")
	buildCtx, buildCancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer buildCancel()
	buildCmd := exec.CommandContext(buildCtx, "go", "build", "-o", binPath, "./cmd/registry")
	buildCmd.Dir = backendDir
	// Surface compiler output verbatim when Registry binary build fails.
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build registry binary failed: %v\n%s", err, string(out))
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	// Abort if an ephemeral loopback port cannot be reserved for the Registry server.
	if err != nil {
		t.Fatalf("reserve ephemeral Registry port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	artifactDir := t.TempDir()
	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, binPath)
	// Run from backend/ so runV2ArtifactGenerator resolves generator/engine/index.ts and tsx naturally.
	cmd.Dir = backendDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"DATABASE_URL=" + registryDSN,
		"PORT=" + addr,
		"FUSED_REGISTRY_MODE=local",
		"FUSED_LICENSE_KEY=" + licenseKey,
		"FUSED_LOCAL_REGISTRY_UPSTREAM_URL=" + upstream.URL,
		"FUSED_SOURCE_ARTIFACT_BACKEND=file",
		"FUSED_SOURCE_ARTIFACT_DIRECTORY=" + artifactDir,
		"FUSED_LOCAL_REGISTRY_HEARTBEAT_INTERVAL=30s",
	}
	var logBuf bytes.Buffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	// Abort immediately when the Registry binary fails to launch.
	if err := cmd.Start(); err != nil {
		procCancel()
		t.Fatalf("start Registry binary: %v", err)
	}
	t.Cleanup(func() {
		procCancel()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			// Force-kill only if graceful context cancellation did not reap the child within 10s.
			_ = cmd.Process.Kill()
			<-done
		}
	})

	baseURL := "http://" + addr
	healthClient := &http.Client{Timeout: 2 * time.Second}
	ready := waitForCondition(30*time.Second, func() bool {
		resp, reqErr := healthClient.Get(baseURL + "/health")
		// Keep polling until the HTTP listener serves 200 OK.
		if reqErr != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	// Dump Registry startup logs on timeout so configuration defects are immediately visible.
	if !ready {
		t.Fatalf("Registry binary did not become healthy at %s\nlogs:\n%s", baseURL, logBuf.String())
	}
	return baseURL, registryDSN
}

// phase3FaultInjectingProxy wraps a real RegistryProxy so one test step can simulate a deterministic
// Registry failure for a single target language while routing all other calls through verbatim.
type phase3FaultInjectingProxy struct {
	inner    *RegistryProxy
	failLang atomic.Value
}

// Forward injects a deterministic HTTP 422 failure when target_language matches failLang.
func (p *phase3FaultInjectingProxy) Forward(w http.ResponseWriter, r *http.Request, stripPrefix string) {
	target, _ := p.failLang.Load().(string)
	// Intercept only artifact generation requests targeting the simulated failing language.
	if target != "" && r.Method == http.MethodPost && r.URL.Path == "/app-sdk-artifacts/generate" && r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			var parsed struct {
				TargetLanguage string `json:"target_language"`
			}
			// Return 422 so Engine skips transient retry delays and aborts staging before promotion.
			if json.Unmarshal(body, &parsed) == nil && parsed.TargetLanguage == target {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":"simulated language build failure"}`))
				return
			}
		}
	}
	p.inner.Forward(w, r, stripPrefix)
}

// ForwardAndInspect delegates unmodified to the underlying real RegistryProxy.
func (p *phase3FaultInjectingProxy) ForwardAndInspect(w http.ResponseWriter, r *http.Request, stripPrefix string, onSuccess func(*http.Response, []byte)) {
	p.inner.ForwardAndInspect(w, r, stripPrefix, onSuccess)
}

// phase3JiraServer mocks Jira with deterministic issue data and page-aware pagination fields.
type phase3JiraServer struct {
	server   *httptest.Server
	attempts atomic.Int64
}

// newPhase3JiraServer starts a fake Jira HTTP server counting every getIssue attempt.
func newPhase3JiraServer(t *testing.T) *phase3JiraServer {
	t.Helper()
	rec := &phase3JiraServer{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Record every getIssue hit and return page-aware payload matching pagination policy.
		if r.Method == http.MethodGet && r.URL.Path == "/issue" {
			rec.attempts.Add(1)
			issueKey := r.URL.Query().Get("issueKey")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key":     issueKey,
				"summary": "Checkout latency spike",
				"items":   []map[string]any{{"id": issueKey, "summary": "Checkout latency spike"}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

// buildPhase3ProjectEnvelope constructs a canonical sorted v2 project envelope with computed source_hash.
func buildPhase3ProjectEnvelope(entryPath string, files map[string]string) *ProjectSourceEnvelope {
	paths := sortedMapKeys(files)
	list := make([]ProjectSourceFile, 0, len(paths))
	for _, p := range paths {
		list = append(list, ProjectSourceFile{Path: p, Content: files[p]})
	}
	return &ProjectSourceEnvelope{
		Version:    ProjectEnvelopeVersion,
		EntryPath:  entryPath,
		Files:      list,
		SourceHash: ComputeCanonicalProjectSourceHash(list),
	}
}

// buildPhase3SupportAppSource renders the Support App v2 module exporting native jira.getIssue
// and authored function escalate (calling private slack.postMessage) with SDK + MCP delivery.
func buildPhase3SupportAppSource(version, description string) string {
	return fmt.Sprintf(`import * as z from "zod/mini";
import { app, useFunction, useBucket, useSdk, useMcp } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("support", { version: %q, team: "incident-ops", bucket: "support-bucket" }, () => {
  useBucket("support-bucket");
  useSdk({ languages: ["typescript", "python", "go"] });
  useMcp(%q);
  const jira = useService("jira");
  useService("slack");
  const escalate = useFunction({
    // Opt out of automatic step recovery because jira.getIssue carries cursor pagination metadata
    // to exercise --max-pages, which plan-time checkStepRecoveryEligibility rejects when enabled.
    stepRecovery: false,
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
  return {
    jira: { getIssue: jira.getIssue },
    escalate,
  };
});
`, version, description)
}

// planAndApplyPhase3App submits a v2 project envelope at entryPath bound to the default
// "support-bucket" to /unified-app-config/plan and /apply, returning the decoded apply payload.
func planAndApplyPhase3App(t *testing.T, client *http.Client, engineURL, apiKey, entryPath, source string) (int, map[string]any, []byte) {
	t.Helper()
	return planAndApplyPhase3AppWithBucket(t, client, engineURL, apiKey, "support-bucket", entryPath, source)
}

// planAndApplyPhase3AppWithBucket submits a v2 project envelope at entryPath bound to bucketName
// to /unified-app-config/plan and /apply, returning the decoded apply payload along with HTTP status.
func planAndApplyPhase3AppWithBucket(t *testing.T, client *http.Client, engineURL, apiKey, bucketName, entryPath, source string) (int, map[string]any, []byte) {
	t.Helper()
	env := buildPhase3ProjectEnvelope(entryPath, map[string]string{
		entryPath: source,
	})
	// Omit config_key so the planner derives canonical version-qualified keys (unified_app:support:<version>).
	planStatus, planBody := doTestJSON(t, client, http.MethodPost, engineURL+"/unified-app-config/plan", apiKey, "", map[string]any{
		"owner_team": "incident-ops",
		"bucket":     bucketName,
		"project":    env,
	})
	// Abort immediately if the 3-pass compiler plan call fails.
	if planStatus != http.StatusOK {
		t.Fatalf("POST /unified-app-config/plan status=%d body=%s", planStatus, string(planBody))
	}
	var planResp map[string]any
	// Fail immediately if the planner returned malformed JSON.
	if err := json.Unmarshal(planBody, &planResp); err != nil {
		t.Fatalf("decode plan response: %v (%s)", err, string(planBody))
	}
	planID, _ := planResp["plan_id"].(string)
	sourceHash, _ := planResp["source_hash"].(string)
	// Ensure plan returned both durable identifiers before attempting apply.
	if planID == "" || sourceHash == "" {
		t.Fatalf("plan missing plan_id or source_hash: %s", string(planBody))
	}
	applyStatus, applyBody := doTestJSON(t, client, http.MethodPost, engineURL+"/unified-app-config/apply", apiKey, "", map[string]any{
		"plan_id":     planID,
		"source_hash": sourceHash,
	})
	var applyResp map[string]any
	_ = json.Unmarshal(applyBody, &applyResp)
	return applyStatus, applyResp, applyBody
}

// extractPhase3Zip unpacks a downloaded SDK zip archive into destDir, rejecting path traversal entries.
func extractPhase3Zip(t *testing.T, zipBytes []byte, destDir string) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	// Abort immediately if Registry produced corrupt archive bytes.
	if err != nil {
		t.Fatalf("open SDK zip archive: %v", err)
	}
	files := make(map[string]string, len(zr.File))
	for _, f := range zr.File {
		clean := filepath.Clean(f.Name)
		// Refuse zip-slip paths before writing any extracted file to disk.
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			t.Fatalf("unsafe zip entry path %q", f.Name)
		}
		target := filepath.Join(destDir, clean)
		// Create directory entries without trying to open them as regular files.
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatalf("mkdir zip dir %s: %v", target, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatalf("mkdir parent %s: %v", target, err)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", f.Name, err)
		}
		content, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", f.Name, err)
		}
		if err := os.WriteFile(target, content, 0o644); err != nil {
			t.Fatalf("write zip entry %s: %v", target, err)
		}
		files[filepath.ToSlash(clean)] = string(content)
	}
	return files
}

// assertPhase3NoPrivateLeak asserts none of the forbidden private Slack identifiers appear in content.
func assertPhase3NoPrivateLeak(t *testing.T, label, content string) {
	t.Helper()
	lower := strings.ToLower(content)
	for _, forbidden := range []string{"slack.postmessage", "postmessage", "chat.postmessage", `"slack"`} {
		// Fail loudly whenever a private dependency leaks into public docs, metadata, or schemas.
		if strings.Contains(lower, forbidden) {
			t.Fatalf("%s leaked private identifier %q:\n%s", label, forbidden, content)
		}
	}
}

// readPhase3AppSDKArtifacts queries fused_app_sdk_artifacts rows for appID keyed by target_language.
func readPhase3AppSDKArtifacts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, appID uuid.UUID) map[string]struct {
	status   string
	checksum string
	size     int64
} {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT target_language, status, COALESCE(checksum_sha256, ''), COALESCE(size_bytes, 0)
		FROM fused_app_sdk_artifacts
		WHERE app_id = $1
	`, appID)
	if err != nil {
		t.Fatalf("query fused_app_sdk_artifacts: %v", err)
	}
	defer rows.Close()
	out := make(map[string]struct {
		status   string
		checksum string
		size     int64
	})
	for rows.Next() {
		var lang, status, checksum string
		var size int64
		if err := rows.Scan(&lang, &status, &checksum, &size); err != nil {
			t.Fatalf("scan fused_app_sdk_artifacts: %v", err)
		}
		out[lang] = struct {
			status   string
			checksum string
			size     int64
		}{status: status, checksum: checksum, size: size}
	}
	return out
}

// sendPhase3MCPPost sends one JSON-RPC request over Streamable HTTP MCP and returns status, session header, and body.
func sendPhase3MCPPost(t *testing.T, client *http.Client, endpoint, bearer, sessionID, protocolVersion string, payload map[string]any) (int, string, []byte) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal MCP request: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new MCP request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+bearer)
	// Attach session and protocol headers only on post-initialize messages.
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST MCP %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read MCP response: %v", err)
	}
	return resp.StatusCode, resp.Header.Get("Mcp-Session-Id"), data
}

// decodePhase3MCPEnvelope extracts JSON-RPC payload from either application/json or SSE data: framing.
func decodePhase3MCPEnvelope(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(string(raw))
	// Unwrap SSE data lines emitted by Streamable HTTP tool responses.
	if strings.HasPrefix(trimmed, "event:") || strings.HasPrefix(trimmed, "data:") {
		for _, line := range strings.Split(trimmed, "\n") {
			if strings.HasPrefix(line, "data:") {
				trimmed = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				break
			}
		}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		t.Fatalf("decode MCP JSON-RPC response: %v\nraw:\n%s", err, string(raw))
	}
	return out
}

// verifyPhase3ConcurrentRegistryBuilds issues TS, Python, and Go build requests in parallel
// directly against the live Registry binary to prove concurrent per-language builds do not clobber.
func verifyPhase3ConcurrentRegistryBuilds(t *testing.T, ctx context.Context, registryURL, licenseKey string, familyID uuid.UUID) {
	t.Helper()
	probeAppID := uuid.New()
	digest := "sha256:" + strings.Repeat("a", 64)
	langs := []string{"typescript", "python", "go"}
	type buildOutcome struct {
		lang     string
		checksum string
		size     int
		err      error
	}
	results := make([]buildOutcome, len(langs))
	var wg sync.WaitGroup
	httpClient := &http.Client{Timeout: 60 * time.Second}
	for i, lang := range langs {
		wg.Add(1)
		go func(idx int, targetLang string) {
			defer wg.Done()
			reqPayload := models.AppSDKArtifactGenerationRequest{
				Name:                 "concurrent-probe",
				Description:          "Concurrent artifact probe",
				Version:              "1.0.0",
				AppFamilyID:          familyID,
				AppID:                probeAppID,
				PublicContractDigest: digest,
				GeneratorVersion:     models.AppSDKArtifactGeneratorVersion,
				TargetLanguage:       targetLang,
				DefaultEngineURL:     "http://127.0.0.1:8080",
				IdempotencyKey:       fmt.Sprintf("concurrent-%s-%s", probeAppID, targetLang),
				Operations: []models.AppSDKArtifactOperation{{
					ExportPath:   "jira.getIssue",
					Summary:      "Get Jira issue",
					Description:  "Get Jira issue",
					InputSchema:  json.RawMessage(`{"type":"object","properties":{"issueKey":{"type":"string"}},"required":["issueKey"]}`),
					OutputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"},"summary":{"type":"string"}}}`),
				}},
			}
			body, err := json.Marshal(reqPayload)
			if err != nil {
				results[idx] = buildOutcome{lang: targetLang, err: err}
				return
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, registryURL+"/app-sdk-artifacts/generate", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-API-Key", licenseKey)
			resp, err := httpClient.Do(req)
			if err != nil {
				results[idx] = buildOutcome{lang: targetLang, err: err}
				return
			}
			respBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			// Registry may return either 202 (async queued) or 200 (cache/sync hit) when accepting a build job.
			if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
				results[idx] = buildOutcome{lang: targetLang, err: fmt.Errorf("generate %s status=%d body=%s", targetLang, resp.StatusCode, string(respBytes))}
				return
			}
			var genRes models.AppSDKArtifactGenerationResult
			if err := json.Unmarshal(respBytes, &genRes); err != nil {
				results[idx] = buildOutcome{lang: targetLang, err: err}
				return
			}
			// Await completion over the shared Registry SSE job stream.
			proxy := NewRegistryProxy(registryURL, licenseKey)
			if err := waitForSDKGenerationEvent(ctx, proxy, licenseKey, genRes.JobID); err != nil {
				results[idx] = buildOutcome{lang: targetLang, err: fmt.Errorf("wait stream %s: %w", targetLang, err)}
				return
			}
			dlReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/app-sdk-artifacts/%s/%s/download", registryURL, probeAppID, targetLang), nil)
			dlReq.Header.Set("X-API-Key", licenseKey)
			dlResp, err := httpClient.Do(dlReq)
			if err != nil {
				results[idx] = buildOutcome{lang: targetLang, err: err}
				return
			}
			zipData, _ := io.ReadAll(dlResp.Body)
			_ = dlResp.Body.Close()
			if dlResp.StatusCode != http.StatusOK {
				results[idx] = buildOutcome{lang: targetLang, err: fmt.Errorf("download %s status=%d body=%s", targetLang, dlResp.StatusCode, string(zipData))}
				return
			}
			sum := sha256.Sum256(zipData)
			results[idx] = buildOutcome{lang: targetLang, checksum: hex.EncodeToString(sum[:]), size: len(zipData)}
		}(i, lang)
	}
	wg.Wait()
	seenChecksums := make(map[string]string, len(results))
	for _, res := range results {
		// Fail loudly if any concurrent build failed or returned an empty archive.
		if res.err != nil {
			t.Fatalf("concurrent Registry build (%s) failed: %v", res.lang, res.err)
		}
		if res.size <= 0 {
			t.Fatalf("concurrent Registry build (%s) returned empty zip", res.lang)
		}
		// Distinct language archives must never overwrite or share the same content digest.
		if prev, dup := seenChecksums[res.checksum]; dup {
			t.Fatalf("concurrent Registry builds (%s and %s) collided on checksum %s", prev, res.lang, res.checksum)
		}
		seenChecksums[res.checksum] = res.lang
	}
}

// TestFusedAsCodePhase3E2E verifies the complete Phase 3 full-stack surface against a real
// Registry HTTP binary (Local Registry mode), real Engine HTTP + gRPC servers, disposable Engine
// and Registry Postgres DBs, vendored 3-pass compiler, QuickJS WASM, embedded Node MCP runtime,
// and all three generated thin HTTP SDK clients (TypeScript, Python, Go).
func TestFusedAsCodePhase3E2E(t *testing.T) {
	baseDSN := os.Getenv("DATABASE_URL")
	// Fail loudly when DATABASE_URL is absent so DB-backed E2E tests never skip silently.
	if baseDSN == "" {
		t.Fatal("DATABASE_URL is required for TestFusedAsCodePhase3E2E")
	}
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	t.Cleanup(cancel)

	// Confirm the real QuickJS confined capability worker is available before standing up servers.
	if !sandbox.IsCapabilityWorkerAvailable(ctx) {
		t.Fatal("confined capability worker unavailable for Phase 3 E2E test")
	}

	accountID := uuid.New()
	engineID := uuid.New()
	licenseKey := "flk_p3e2e_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))
	ownerAPIKey := "fsk_p3e2e_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))

	// Start the real Registry HTTP binary against a disposable pgvector DB on port 15435.
	registryURL, _ := startPhase3RegistryServer(t, accountID, engineID, licenseKey)

	// Stand up a fresh disposable Engine DB using the shared Phase 1 helper.
	engineDSN := newPhase1DisposableDatabase(t, baseDSN)
	pool, err := db.InitEnginePostgres(ctx, engineDSN)
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	masterKey := bytes.Repeat([]byte{9}, 32)

	// Bootstrap workspace, owner principal, owning team, role bindings, and bucket.
	ws := bootstrapE2EWorkspace(t, ctx, pool, baseStore, accountID,
		"Phase 3 E2E Workspace", "p3-e2e-owner", "Phase 3 E2E Owner",
		"trace-p3e2e-", ownerAPIKey, "support-bucket")
	owner := ws.owner
	teamID := ws.teamID
	mutActor := ws.mutActor
	ownerSnapshot := ws.ownerSnapshot
	ownerActor := ws.ownerActor

	// Start fake Jira (with cursor pagination metadata) and Slack HTTP servers.
	jira := newPhase3JiraServer(t)
	slack := newTestSlackRecorder(t)

	jiraGetEpID := uuid.New()
	jiraPagination := &fusedobject.PaginationConfig{
		Version:      paginationpolicy.Version,
		Request:      []paginationpolicy.RequestStep{{State: "cursor", Target: paginationpolicy.RequestTarget{Location: paginationpolicy.RequestQuery, Name: "cursor"}, ValueType: paginationpolicy.ValueString, Apply: paginationpolicy.ApplyAll}},
		Response:     paginationpolicy.ResponsePlan{Items: paginationpolicy.ItemsSource{Path: "$.items"}, Values: []paginationpolicy.ResponseValue{{Name: "next", Source: paginationpolicy.ValueSource{Location: paginationpolicy.SourceBody, Path: "$.next", ValueType: paginationpolicy.ValueString}}}},
		Continuation: []paginationpolicy.ContinuationStep{{Kind: paginationpolicy.ContinuationToken, State: "cursor", ResponseValue: "next"}},
		Termination:  paginationpolicy.Termination{StopOnEmptyItems: true, StopOnMissingValues: []string{"next"}, RepeatedValue: paginationpolicy.RepeatedStop},
	}
	jiraSvcID, jiraVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "jira", "Jira", jira.server.URL, owner.SubjectID, []fusedobject.Endpoint{
		{
			ID: jiraGetEpID, Name: "getIssue", Method: http.MethodGet, Path: "/issue", NormalizedPath: "/issue", StableKey: "rest:GET:/issue",
			Parameters: fusedobject.Parameters{
				{Name: "issueKey", In: "query", Required: false, Type: "string"},
				{Name: "cursor", In: "query", Required: false, Type: "string"},
			},
			Pagination:           jiraPagination,
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})
	slackPostEpID := uuid.New()
	slackReqRaw := json.RawMessage(`{"type":"object","properties":{"channel":{"type":"string"},"text":{"type":"string"}}}`)
	slackReqHash, err := canonicaljson.HexSchemaSHA256(slackReqRaw)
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
					Schema:        &fusedobject.SchemaContract{Dialect: "draft2020-12", Raw: slackReqRaw, ContentHash: slackReqHash},
				}},
			},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		},
	})

	// Attach a generation contract pin ONLY on exported native Jira (leaving private Slack unpinned)
	// to match Stage 3.2's contract-pin requirement for exported native operations.
	jiraGenPin := "sha256:" + strings.Repeat("c", 64)
	if _, err := pool.Exec(ctx, `
		UPDATE fused_service_contract_snapshots
		SET generation_contract_hash = $1
		WHERE service_id = $2 AND service_version_id = $3
	`, jiraGenPin, jiraSvcID, jiraVerID); err != nil {
		t.Fatalf("seed Jira generation contract pin: %v", err)
	}

	grantRepo := baseStore.(store.OperationGrantRepository)
	for _, g := range []struct {
		svcID uuid.UUID
		verID uuid.UUID
		key   string
	}{
		{jiraSvcID, jiraVerID, "rest:GET:/issue"},
		{slackSvcID, slackVerID, "rest:POST:/chat.postMessage"},
	} {
		if _, _, err := grantRepo.GrantOperationAccess(ctx, mutActor, store.OperationGrantInput{
			AccountID: accountID, SubjectID: &owner.SubjectID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(owner, %s): %v", g.key, err)
		}
		if _, _, err := grantRepo.GrantOperationAccess(ctx, mutActor, store.OperationGrantInput{
			AccountID: accountID, TeamID: &teamID, ServiceID: g.svcID, ServiceVersionID: &g.verID, StableOperationKey: g.key,
		}); err != nil {
			t.Fatalf("GrantOperationAccess(team, %s): %v", g.key, err)
		}
	}

	// Reserve Engine HTTP listener first so generated SDKs and embedded MCP child know the exact live URL/port.
	engineLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve Engine HTTP port: %v", err)
	}
	enginePort := strconv.Itoa(engineLn.Addr().(*net.TCPAddr).Port)
	engineURL := "http://" + engineLn.Addr().String()

	realProxy := NewRegistryProxy(registryURL, licenseKey, engineURL)
	proxy := &phase3FaultInjectingProxy{inner: realProxy}
	validator := auth.NewTokenValidator(baseStore)
	localCache := sandbox.NewLocalObjectCache(baseStore)
	rootRouter := chi.NewRouter()
	// Wire real embedded Node MCP runtime pointed back at this Engine HTTP listener.
	sandboxCfg := &config.Config{
		Sandbox: config.SandboxConfig{
			ToolCallTimeoutSeconds: 30,
			SessionMaxAgeSeconds:   300,
			RateLimit: config.SandboxRateLimitConfig{
				SSEConnectionsPerMinute: 60,
				SSEBurst:                20,
				MessagesPerMinute:       120,
				MessagesBurst:           40,
			},
		},
	}
	sandbox.InitSandbox(rootRouter, nil, sandboxCfg, localCache, validator, baseStore, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, enginePort, nil)
	execServer := NewEngineGRPCServer(baseStore, nil, masterKey, configRepo, nil, validator, nil)
	if err := execServer.ConfigureUnifiedAppAdmission(config.UnifiedAppAdmissionConfig{
		MaxWorkerConcurrency: 4,
		MaxConcurrency:       4,
		QueueCapacity:        16,
		QueueTimeoutSeconds:  5,
	}); err != nil {
		t.Fatalf("ConfigureUnifiedAppAdmission: %v", err)
	}
	sandbox.SetMCPCapabilityAdapter(execServer)
	t.Cleanup(func() {
		sandbox.SetMCPCapabilityAdapter(nil)
		execServer.capabilityWorkerManager().Close()
	})

	graphqlSchema, err := newMCPGraphQLSchema(configRepo, baseStore, nil, nil, masterKey, nil, nil)
	if err != nil {
		t.Fatalf("newMCPGraphQLSchema: %v", err)
	}
	graphqlHandler := mcpGraphQLHandler(graphqlSchema, graphQLAuthorizationResources{store: baseStore, configStore: configRepo})

	MountAppExecutionRoute(rootRouter, execServer)
	rootRouter.Group(func(mgmt chi.Router) {
		mgmt.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-API-Key") != ownerAPIKey && r.Header.Get("Authorization") != "Bearer "+ownerAPIKey {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				ctxWithAuth := ContextWithAuthorizedPlanRevision(accesscontrol.ContextWithActor(r.Context(), ownerActor), int(ownerSnapshot.Revision))
				next.ServeHTTP(w, r.WithContext(ctxWithAuth))
			})
		})
		MountConfigRoutes(mgmt, configRepo, baseStore, nil, proxy, nil, masterKey, engineURL)
		mgmt.Handle("/engine/graphql", graphqlHandler)
	})

	httpServer := &http.Server{Handler: rootRouter}
	go func() { _ = httpServer.Serve(engineLn) }()
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = httpServer.Shutdown(shutdownCtx)
	})

	// Start a real gRPC server exposing sandbox.NewEngineGRPCServer() to verify raw gRPC denial end-to-end.
	grpcLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve gRPC port: %v", err)
	}
	grpcServer := grpc.NewServer()
	enginev1.RegisterEngineServiceServer(grpcServer, sandbox.NewEngineGRPCServer())
	go func() { _ = grpcServer.Serve(grpcLn) }()
	t.Cleanup(grpcServer.Stop)

	httpClient := &http.Client{Timeout: 60 * time.Second}

	// --- Step 1: Author, plan, apply, and promote Support App v1.0.0 (TS + Python + Go + MCP) ---
	v1Source := buildPhase3SupportAppSource("1.0.0", "Support operations and escalations v1.")
	applyStatus, applyResp, applyBody := planAndApplyPhase3App(t, httpClient, engineURL, ownerAPIKey, "fused/apps/support.ts", v1Source)
	if applyStatus != http.StatusOK {
		t.Fatalf("v1.0.0 apply status=%d body=%s", applyStatus, string(applyBody))
	}
	familyIDStr, _ := applyResp["app_family_id"].(string)
	app1IDStr, _ := applyResp["app_id"].(string)
	execToken, _ := applyResp["execution_token"].(string)
	if familyIDStr == "" || app1IDStr == "" || execToken == "" {
		t.Fatalf("v1.0.0 apply missing identifiers/token: %s", string(applyBody))
	}
	familyID := uuid.MustParse(familyIDStr)
	app1ID := uuid.MustParse(app1IDStr)

	promoStatus, promoBody := doTestJSON(t, httpClient, http.MethodPost, engineURL+"/apps/"+app1ID.String()+"/promote", ownerAPIKey, "", map[string]any{
		"expected_active_app_id": "",
	})
	if promoStatus != http.StatusOK {
		t.Fatalf("promote v1.0.0 status=%d body=%s", promoStatus, string(promoBody))
	}

	// --- Step 2: Verify all 3 language artifact rows are ready + distinct, test concurrent Registry builds,
	// and prove a failed language build aborts before promotion leaving v1.0.0 serving live traffic ---
	artifacts := readPhase3AppSDKArtifacts(t, ctx, pool, app1ID)
	if len(artifacts) != 3 {
		t.Fatalf("expected 3 fused_app_sdk_artifacts rows for v1, got %d: %#v", len(artifacts), artifacts)
	}
	checksums := make(map[string]string, 3)
	for _, lang := range []string{"typescript", "python", "go"} {
		row, ok := artifacts[lang]
		if !ok || row.status != "ready" || len(row.checksum) != 64 || row.size <= 0 {
			t.Fatalf("artifact %s not ready with valid checksum/size: %#v", lang, row)
		}
		if prev, dup := checksums[row.checksum]; dup {
			t.Fatalf("artifacts %s and %s share identical checksum %s", prev, lang, row.checksum)
		}
		checksums[row.checksum] = lang
	}
	verifyPhase3ConcurrentRegistryBuilds(t, ctx, registryURL, licenseKey, familyID)

	// Simulate Registry failure for Python on v1.5.0; apply must fail and keep v1.0.0 active.
	proxy.failLang.Store("python")
	v15Source := buildPhase3SupportAppSource("1.5.0", "Broken language build should abort before promotion.")
	failStatus, _, failBody := planAndApplyPhase3App(t, httpClient, engineURL, ownerAPIKey, "fused/apps/support.ts", v15Source)
	proxy.failLang.Store("")
	if failStatus < 400 {
		t.Fatalf("expected v1.5.0 apply to fail on simulated Python error, got %d body=%s", failStatus, string(failBody))
	}
	var activeAfterFail uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT unified_active_app_id FROM fused_app_families WHERE app_family_id = $1`, familyID).Scan(&activeAfterFail); err != nil {
		t.Fatalf("query active app after failed build: %v", err)
	}
	if activeAfterFail != app1ID {
		t.Fatalf("failed build changed active app to %s, want %s", activeAfterFail, app1ID)
	}

	// --- Step 3: Verify ZERO JS/WASM workers on native jira.getIssue execution ---
	// Omit selector.environment because the seeded single-server Jira fixture defines no named environments.
	nativeStatus, nativeBody := doTestJSON(t, httpClient, http.MethodPost, engineURL+"/v1/apps/"+familyID.String()+"/executions", "", execToken, map[string]any{
		"operation":  "jira.getIssue",
		"input":      map[string]any{"issueKey": "SUP-1"},
		"pagination": map[string]any{"max_pages": 1},
	})
	if nativeStatus != http.StatusOK {
		t.Fatalf("direct REST native jira.getIssue status=%d body=%s", nativeStatus, string(nativeBody))
	}
	if workers := execServer.capabilityWorkerManager().WorkerCount(); workers != 0 {
		t.Fatalf("expected 0 JS/WASM workers after native jira.getIssue, got %d", workers)
	}
	var nativeRuns int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_unified_app_results WHERE app_id = $1 AND public_operation = 'jira.getIssue'`, app1ID).Scan(&nativeRuns); err != nil {
		t.Fatalf("count native execution rows: %v", err)
	}
	if nativeRuns != 0 {
		t.Fatalf("expected 0 fused_unified_app_results rows for native op, got %d", nativeRuns)
	}
	var restNativeEnv map[string]any
	if err := json.Unmarshal(nativeBody, &restNativeEnv); err != nil {
		t.Fatalf("decode native REST envelope: %v", err)
	}
	restNativeOut, _ := restNativeEnv["output"].(map[string]any)
	if restNativeOut["key"] != "SUP-1" || restNativeOut["summary"] != "Checkout latency spike" {
		t.Fatalf("unexpected native REST output: %s", string(nativeBody))
	}

	// --- Step 4: Download all 3 generated SDK zips, audit docs, and run TS + Python + Go + REST + MCP ---
	backendDir, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "backend"))
	if err != nil {
		t.Fatalf("resolve backend directory: %v", err)
	}
	tsxBin := filepath.Join(backendDir, "generator", "node_modules", ".bin", "tsx")
	sdkRuntimeSrc, err := filepath.Abs(filepath.Join("..", "..", "..", "runtime", "sdk", "src"))
	if err != nil {
		t.Fatalf("resolve runtime/sdk/src: %v", err)
	}

	sdkDirs := make(map[string]string, 3)
	for _, lang := range []string{"typescript", "python", "go"} {
		dlStatus, zipBytes := doTestJSON(t, httpClient, http.MethodGet, fmt.Sprintf("%s/sdks/%s/download?language=%s", engineURL, app1ID, lang), ownerAPIKey, "", nil)
		if dlStatus != http.StatusOK {
			t.Fatalf("download %s SDK status=%d body=%s", lang, dlStatus, string(zipBytes))
		}
		dest := t.TempDir()
		extracted := extractPhase3Zip(t, zipBytes, dest)
		for _, docFile := range []string{"README.md", "SKILL.md", "sdk-reference.json"} {
			content, ok := extracted[docFile]
			if !ok || strings.TrimSpace(content) == "" {
				t.Fatalf("%s SDK archive missing %s", lang, docFile)
			}
			assertPhase3NoPrivateLeak(t, lang+" SDK "+docFile, content)
		}
		sdkDirs[lang] = dest
	}

	// 4a. Execute generated TypeScript SDK client using engine-release/runtime/sdk/src/{types,validation,http}.ts.
	tsRuntimeDir := filepath.Join(sdkDirs["typescript"], "node_modules", "@fused", "runtime")
	if err := os.MkdirAll(tsRuntimeDir, 0o755); err != nil {
		t.Fatalf("mkdir ts @fused/runtime: %v", err)
	}
	for _, fileName := range []string{"types.ts", "validation.ts", "http.ts"} {
		data, err := os.ReadFile(filepath.Join(sdkRuntimeSrc, fileName))
		if err != nil {
			t.Fatalf("read runtime/sdk/src/%s: %v", fileName, err)
		}
		if err := os.WriteFile(filepath.Join(tsRuntimeDir, fileName), data, 0o644); err != nil {
			t.Fatalf("write ts runtime %s: %v", fileName, err)
		}
	}
	if err := os.WriteFile(filepath.Join(tsRuntimeDir, "package.json"), []byte(`{"name":"@fused/runtime","version":"0.1.0","type":"module","exports":{"./http":"./http.ts"}}`), 0o644); err != nil {
		t.Fatalf("write ts runtime package.json: %v", err)
	}
	tsDriver := filepath.Join(sdkDirs["typescript"], "run_e2e.ts")
	tsDriverCode := fmt.Sprintf(`
import { FusedSDK } from "./src/index.ts";
const sdk = new FusedSDK({ engineUrl: %q, token: %q });
const issue = await sdk.jira.getIssue({ issueKey: "SUP-2" });
const esc = await sdk.escalate({ issueKey: "SUP-2", channel: "#incidents" });
console.log(JSON.stringify({ issue, esc }));
`, engineURL, execToken)
	if err := os.WriteFile(tsDriver, []byte(tsDriverCode), 0o644); err != nil {
		t.Fatalf("write ts driver: %v", err)
	}
	tsCmd := exec.CommandContext(ctx, tsxBin, tsDriver)
	tsCmd.Dir = sdkDirs["typescript"]
	tsOut, err := tsCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("generated TS SDK execution failed: %v\n%s", err, string(tsOut))
	}
	var tsResult struct {
		Issue map[string]any `json:"issue"`
		Esc   map[string]any `json:"esc"`
	}
	if err := json.Unmarshal(tsOut, &tsResult); err != nil {
		t.Fatalf("decode TS SDK output: %v\n%s", err, string(tsOut))
	}
	if tsResult.Issue["key"] != "SUP-2" || tsResult.Esc["key"] != "SUP-2" || tsResult.Esc["slackTs"] != "1700000000.0123" {
		t.Fatalf("unexpected TS SDK result: %s", string(tsOut))
	}

	// 4b. Execute generated Python SDK client with python3 (src/fused/<pkg> layout).
	pyFusedDir := filepath.Join(sdkDirs["python"], "src", "fused")
	pyEntries, err := os.ReadDir(pyFusedDir)
	if err != nil {
		t.Fatalf("read python sdk src/fused dir: %v", err)
	}
	pyPkg := ""
	for _, entry := range pyEntries {
		// Locate the single emitted namespace package under src/fused/.
		if entry.IsDir() {
			if _, initErr := os.Stat(filepath.Join(pyFusedDir, entry.Name(), "__init__.py")); initErr == nil {
				pyPkg = "fused." + entry.Name()
				break
			}
		}
	}
	if pyPkg == "" {
		t.Fatalf("generated Python SDK package directory not found in %s", pyFusedDir)
	}
	// Assert the single canonical Python sync companion name emitted by v2_app_emitter (getIssue_sync).
	pyScript := fmt.Sprintf(`
import json
from %s import FusedSDK
sdk = FusedSDK({"engine_url": %q, "token": %q})
issue = sdk.jira.getIssue_sync({"issueKey": "SUP-3"})
esc = sdk.escalate_sync({"issueKey": "SUP-3", "channel": "#incidents"})
print(json.dumps({"issue": issue, "esc": esc}))
`, pyPkg, engineURL, execToken)
	pyEnv := append(os.Environ(), "PYTHONPATH="+filepath.Join(sdkDirs["python"], "src"))
	pyCmd := exec.CommandContext(ctx, "python3", "-c", pyScript)
	pyCmd.Dir = sdkDirs["python"]
	pyCmd.Env = pyEnv
	pyOut, err := pyCmd.CombinedOutput()
	// Fail strictly if the canonical emitted Python client method names cannot execute.
	if err != nil {
		t.Fatalf("generated Python SDK execution failed: %v\n%s", err, string(pyOut))
	}
	var pyResult struct {
		Issue map[string]any `json:"issue"`
		Esc   map[string]any `json:"esc"`
	}
	if err := json.Unmarshal(pyOut, &pyResult); err != nil {
		t.Fatalf("decode Python SDK output: %v\n%s", err, string(pyOut))
	}
	if pyResult.Issue["key"] != "SUP-3" || pyResult.Esc["key"] != "SUP-3" || pyResult.Esc["slackTs"] != "1700000000.0123" {
		t.Fatalf("unexpected Python SDK result: %s", string(pyOut))
	}

	// 4c. Execute generated Go SDK client via `go test -mod=readonly`.
	goTestCode := fmt.Sprintf(`package fusedsdk
import (
	"context"
	"encoding/json"
	"testing"
)
// TestGeneratedClientLive exercises both the typed native export and authored function export against live Engine.
func TestGeneratedClientLive(t *testing.T) {
	client, err := New(Config{EngineURL: %q, Token: %q})
	// Abort if generated client initialization rejects the test configuration.
	if err != nil {
		t.Fatalf("New: %%v", err)
	}
	issue, err := client.Jira.GetIssue(context.Background(), JiraNamespaceGetIssueInput{IssueKey: Some("SUP-4")})
	// Abort if the typed native jira.getIssue export invocation fails.
	if err != nil {
		t.Fatalf("GetIssue: %%v", err)
	}
	var issueMap map[string]any
	// Decode the unprojected provider object map to verify live mock Jira fields.
	if err := json.Unmarshal(mustMarshal(t, issue), &issueMap); err != nil {
		t.Fatalf("unmarshal issue: %%v", err)
	}
	// Verify the query parameter bound through Engine to the mock Jira upstream.
	if issueMap["key"] != "SUP-4" || issueMap["summary"] != "Checkout latency spike" {
		t.Fatalf("unexpected issue: %%+v", issueMap)
	}
	esc, err := client.Escalate(context.Background(), FusedSDKEscalateInput{IssueKey: "SUP-4", Channel: "#incidents"})
	// Abort if the authored escalate function export fails.
	if err != nil {
		t.Fatalf("Escalate: %%v", err)
	}
	// Verify both Jira lookup and Slack postMessage effects returned through the typed output struct.
	if esc.Key != "SUP-4" || esc.SlackTs != "1700000000.0123" {
		t.Fatalf("unexpected escalate result: %%+v", esc)
	}
}
// mustMarshal encodes a generated SDK response to JSON so assertions can inspect map fields.
func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	// Fail immediately if JSON re-encoding of the SDK response fails.
	if err != nil {
		t.Fatalf("marshal: %%v", err)
	}
	return b
}
`, engineURL, execToken)
	if err := os.WriteFile(filepath.Join(sdkDirs["go"], "generated_e2e_test.go"), []byte(goTestCode), 0o644); err != nil {
		t.Fatalf("write go sdk test: %v", err)
	}
	goCmd := exec.CommandContext(ctx, "go", "test", "-mod=readonly", "-v", ".")
	goCmd.Dir = sdkDirs["go"]
	goOut, err := goCmd.CombinedOutput()
	if err != nil {
		opsBytes, _ := os.ReadFile(filepath.Join(sdkDirs["go"], "operations.go"))
		t.Fatalf("generated Go SDK test failed: %v\n%s\n--- operations.go ---\n%s", err, string(goOut), string(opsBytes))
	}

	// 4d. Direct REST execution of authored function escalate.
	restEscStatus, restEscBody := doTestJSON(t, httpClient, http.MethodPost, engineURL+"/v1/apps/"+familyID.String()+"/executions", "", execToken, map[string]any{
		"operation": "escalate",
		"input":     map[string]any{"issueKey": "SUP-5", "channel": "#incidents"},
	})
	if restEscStatus != http.StatusOK {
		t.Fatalf("REST escalate status=%d body=%s", restEscStatus, string(restEscBody))
	}
	var restEscEnv map[string]any
	if err := json.Unmarshal(restEscBody, &restEscEnv); err != nil {
		t.Fatalf("decode REST escalate envelope: %v", err)
	}
	restEscOut, _ := restEscEnv["output"].(map[string]any)
	if restEscOut["key"] != "SUP-5" || restEscOut["slackTs"] != "1700000000.0123" {
		t.Fatalf("unexpected REST escalate output: %s", string(restEscBody))
	}

	// 4e. Initialize a real MCP Streamable HTTP session and run search_docs + one mixed script.
	mcpEndpoint := engineURL + "/mcp/" + familyID.String()
	initStatus, mcpSessionID, initBody := sendPhase3MCPPost(t, httpClient, mcpEndpoint, execToken, "", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "phase3-e2e", "version": "1.0.0"},
		},
	})
	if initStatus != http.StatusOK || mcpSessionID == "" {
		t.Fatalf("MCP initialize status=%d session=%q body=%s", initStatus, mcpSessionID, string(initBody))
	}
	initEnv := decodePhase3MCPEnvelope(t, initBody)
	initResult, _ := initEnv["result"].(map[string]any)
	protocolVersion, _ := initResult["protocolVersion"].(string)

	searchStatus, _, searchBody := sendPhase3MCPPost(t, httpClient, mcpEndpoint, execToken, mcpSessionID, protocolVersion, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "search_docs", "arguments": map[string]any{}},
	})
	if searchStatus != http.StatusOK {
		t.Fatalf("MCP search_docs status=%d body=%s", searchStatus, string(searchBody))
	}
	assertPhase3NoPrivateLeak(t, "MCP search_docs", string(searchBody))

	mixedStatus, _, mixedBody := sendPhase3MCPPost(t, httpClient, mcpEndpoint, execToken, mcpSessionID, protocolVersion, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "execute",
			"arguments": map[string]any{
				"script": `const issue = await call("jira.getIssue", { issueKey: "SUP-6" }); const esc = await call("escalate", { issueKey: "SUP-6", channel: "#incidents" }); return { issue, esc };`,
			},
		},
	})
	if mixedStatus != http.StatusOK || !strings.Contains(string(mixedBody), "SUP-6") || !strings.Contains(string(mixedBody), "1700000000.0123") {
		t.Fatalf("MCP mixed execute status=%d body=%s", mixedStatus, string(mixedBody))
	}

	// --- Step 5: Leak & security audit checks ---
	// 5a. OpenAPI HTTP endpoint and buildUnifiedAppOpenAPIDocument omit private Slack.
	openapiStatus, openapiBody := doTestJSON(t, httpClient, http.MethodGet, engineURL+"/apps/"+app1ID.String()+"/openapi", ownerAPIKey, "", nil)
	if openapiStatus != http.StatusOK {
		t.Fatalf("GET /apps/%s/openapi status=%d body=%s", app1ID, openapiStatus, string(openapiBody))
	}
	assertPhase3NoPrivateLeak(t, "OpenAPI HTTP", string(openapiBody))
	appRec, err := baseStore.GetApp(ctx, app1ID)
	if err != nil {
		t.Fatalf("GetApp(v1): %v", err)
	}
	familyRec, err := baseStore.GetAppFamily(ctx, familyID)
	if err != nil {
		t.Fatalf("GetAppFamily: %v", err)
	}
	openapiDirect, err := buildUnifiedAppOpenAPIDocument(ctx, baseStore.(appOpenAPIContractStore), baseStore.(store.UnifiedAppBundleStore), appRec, familyRec, "")
	if err != nil {
		t.Fatalf("buildUnifiedAppOpenAPIDocument: %v", err)
	}
	assertPhase3NoPrivateLeak(t, "buildUnifiedAppOpenAPIDocument", string(openapiDirect))

	// 5b. GraphQL mcpAppOperations omits private Slack.
	gqlStatus, gqlBody := doTestJSON(t, httpClient, http.MethodPost, engineURL+"/engine/graphql", ownerAPIKey, "", map[string]any{
		"query": fmt.Sprintf(`query { mcpAppOperations(app_id: %q) { mcp_id version_id name version total operations { operation_id kind } } }`, app1ID.String()),
	})
	if gqlStatus != http.StatusOK || strings.Contains(string(gqlBody), `"errors"`) {
		t.Fatalf("GraphQL mcpAppOperations status=%d body=%s", gqlStatus, string(gqlBody))
	}
	assertPhase3NoPrivateLeak(t, "GraphQL mcpAppOperations", string(gqlBody))

	// 5c. Readiness endpoint omits private Slack (both listing and direct probe).
	readyStatus, readyBody := doTestJSON(t, httpClient, http.MethodGet, engineURL+"/apps/"+app1ID.String()+"/try-readiness?operation=jira.getIssue", ownerAPIKey, "", nil)
	if readyStatus != http.StatusOK {
		t.Fatalf("GET /apps/%s/try-readiness status=%d body=%s", app1ID, readyStatus, string(readyBody))
	}
	assertPhase3NoPrivateLeak(t, "try-readiness", string(readyBody))
	deniedReadyStatus, _ := doTestJSON(t, httpClient, http.MethodGet, engineURL+"/apps/"+app1ID.String()+"/try-readiness?operation=slack.postMessage", ownerAPIKey, "", nil)
	if deniedReadyStatus < 400 {
		t.Fatalf("expected try-readiness to reject private slack.postMessage, got %d", deniedReadyStatus)
	}

	// Record Slack hit count strictly from the 5 legitimate escalate calls (TS, Python, Go, REST, MCP) before denial checks.
	slackBeforeDenials := slack.count()
	if slackBeforeDenials != 5 {
		t.Fatalf("expected exactly 5 legitimate Slack messages (TS+Python+Go+REST+MCP), got %d", slackBeforeDenials)
	}

	// 5d. Direct REST call to slack.postMessage is denied.
	denyRESTStatus, _ := doTestJSON(t, httpClient, http.MethodPost, engineURL+"/v1/apps/"+familyID.String()+"/executions", "", execToken, map[string]any{
		"operation": "slack.postMessage",
		"input":     map[string]any{"channel": "#sec", "text": "forged"},
	})
	if denyRESTStatus < 400 {
		t.Fatalf("expected direct REST slack.postMessage denial, got %d", denyRESTStatus)
	}

	// 5e. Direct MCP script call to slack.postMessage is denied.
	_, _, denyMCPBody := sendPhase3MCPPost(t, httpClient, mcpEndpoint, execToken, mcpSessionID, protocolVersion, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "execute",
			"arguments": map[string]any{"script": `return await call("slack.postMessage", { channel: "#sec", text: "forged" });`},
		},
	})
	denyMCPEnv := decodePhase3MCPEnvelope(t, denyMCPBody)
	denyMCPRes, _ := denyMCPEnv["result"].(map[string]any)
	if denyMCPRes["isError"] != true {
		t.Fatalf("expected MCP slack.postMessage to fail with isError=true, got %s", string(denyMCPBody))
	}

	// 5f. Raw gRPC Connect and Execute are denied for Unified Apps.
	conn, err := grpc.NewClient(grpcLn.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()
	grpcClient := enginev1.NewEngineServiceClient(conn)
	grpcCtx := grpcmetadata.NewOutgoingContext(ctx, grpcmetadata.Pairs("x-app-id", app1ID.String(), "x-api-key", execToken))
	if _, err := grpcClient.Connect(grpcCtx, &enginev1.ConnectRequest{}); grpcstatus.Code(err) != grpccodes.PermissionDenied {
		t.Fatalf("raw gRPC Connect expected PermissionDenied, got %v (%v)", grpcstatus.Code(err), err)
	}
	execStream, err := grpcClient.Execute(grpcCtx, &enginev1.ExecuteRequest{AppId: app1ID.String(), Token: execToken, EndpointName: "slack.postMessage"})
	var execResp *enginev1.ExecuteResponse
	if err == nil {
		execResp, err = execStream.Recv()
	}
	// Streaming Execute surfaces denials either via gRPC status code or ExecuteResponse.Error frame.
	if err == nil && (execResp == nil || strings.TrimSpace(execResp.GetError()) == "") {
		t.Fatalf("raw gRPC Execute expected denial, got empty error response: %+v", execResp)
	}
	// Accept only authorization/not-found gRPC denial codes when Execute returns an RPC error directly.
	if err != nil {
		if code := grpcstatus.Code(err); code != grpccodes.PermissionDenied && code != grpccodes.Unauthenticated && code != grpccodes.NotFound {
			t.Fatalf("raw gRPC Execute expected denial status, got %v (%v)", code, err)
		}
	}

	// 5g. Forged SDK HTTP request carrying private operation name is denied.
	forgedStatus, _ := doTestJSON(t, httpClient, http.MethodPost, engineURL+"/v1/apps/"+familyID.String()+"/executions", "", execToken, map[string]any{
		"operation": "slack.postMessage",
		"input":     map[string]any{"channel": "#sec", "text": "forged-sdk"},
	})
	if forgedStatus < 400 {
		t.Fatalf("expected forged SDK request denial, got %d", forgedStatus)
	}
	if slack.count() != slackBeforeDenials {
		t.Fatalf("denial probes triggered unintended Slack attempts: before=%d after=%d", slackBeforeDenials, slack.count())
	}

	// --- Step 6: Promote Support App v2.0.0 and confirm existing v1 MCP session returns 401 ---
	v2Source := buildPhase3SupportAppSource("2.0.0", "Support operations and escalations v2.")
	v2Status, v2Resp, v2Body := planAndApplyPhase3App(t, httpClient, engineURL, ownerAPIKey, "fused/apps/support.ts", v2Source)
	if v2Status != http.StatusOK {
		t.Fatalf("v2.0.0 apply status=%d body=%s", v2Status, string(v2Body))
	}
	app2IDStr, _ := v2Resp["app_id"].(string)
	promo2Status, promo2Body := doTestJSON(t, httpClient, http.MethodPost, engineURL+"/apps/"+app2IDStr+"/promote", ownerAPIKey, "", map[string]any{
		"expected_active_app_id": app1ID.String(),
	})
	if promo2Status != http.StatusOK {
		t.Fatalf("promote v2.0.0 status=%d body=%s", promo2Status, string(promo2Body))
	}
	// Existing v1 MCP session's next call must return 401 until the client reconnects.
	retiredStatus, _, retiredBody := sendPhase3MCPPost(t, httpClient, mcpEndpoint, execToken, mcpSessionID, protocolVersion, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params":  map[string]any{"name": "search_docs", "arguments": map[string]any{}},
	})
	if retiredStatus != http.StatusUnauthorized {
		t.Fatalf("expected retired v1 MCP session to return 401 after promotion, got %d body=%s", retiredStatus, string(retiredBody))
	}
}
