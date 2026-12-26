package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
)

type testInheritedHookHost struct {
	mu            sync.Mutex
	fetchPayloads []map[string]any
	responseBody  string
}

// Fetch records admitted host fetch requests from QuickJS and returns a canned JSON response payload.
func (h *testInheritedHookHost) Fetch(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var parsed map[string]any
	// Decode the incoming fetch request so tests can assert resolved service and operation pins.
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.fetchPayloads = append(h.fetchPayloads, parsed)
	h.mu.Unlock()
	return json.RawMessage(h.responseBody), nil
}

// DBGet satisfies sandbox.CapabilityScriptHost for stateless lifecycle hook tests.
func (h *testInheritedHookHost) DBGet(context.Context) (json.RawMessage, error) {
	return json.RawMessage(`null`), nil
}

// DBSet satisfies sandbox.CapabilityScriptHost for stateless lifecycle hook tests.
func (h *testInheritedHookHost) DBSet(context.Context, json.RawMessage) error {
	return nil
}

// newC2PublishedServiceTestStore constructs an in-memory store seeded with @public/jira v1.0.0 endpoints for C2 tests.
func newC2PublishedServiceTestStore(accountID, teamID uuid.UUID) *richProjectPlanTestStore {
	svcID, verID, bucketID := uuid.New(), uuid.New(), uuid.New()
	return &richProjectPlanTestStore{
		projectPlanTestStore: &projectPlanTestStore{
			workspaceTestStore: &workspaceTestStore{accountID: accountID, workspaceID: uuid.New()},
			team:               store.Team{ID: teamID, Slug: "platform", Status: store.TeamStatusActive},
			allowGrants:        true,
		},
		appsByVer:    map[string]*store.App{},
		serviceID:    svcID,
		serviceVerID: verID,
		serviceKey:   "@public/jira",
		bucket:       store.Bucket{ID: bucketID, Name: "prod-jira"},
		endpoints: []fusedobject.Endpoint{
			{
				ID:        uuid.New(),
				StableKey: "rest:GET:/issues/{issueKey}",
				Name:      "GetIssue",
				Method:    "GET",
				Path:      "/issues/{issueKey}",
				Parameters: fusedobject.Parameters{
					{Name: "issueKey", In: "path", Required: true, Type: "string"},
				},
			},
			{
				ID:        uuid.New(),
				StableKey: "rest:POST:/issues",
				Name:      "CreateIssue",
				Method:    "POST",
				Path:      "/issues",
			},
			{
				ID:        uuid.New(),
				StableKey: "rest:GET:/myself",
				Name:      "GetMyself",
				Method:    "GET",
				Path:      "/myself",
			},
			{
				ID:        uuid.New(),
				StableKey: "rest:POST:/webhook",
				Name:      "CreateWebhook",
				Method:    "POST",
				Path:      "/webhook",
			},
			{
				ID:        uuid.New(),
				StableKey: "rest:DELETE:/webhook/{webhookId}",
				Name:      "DeleteWebhook",
				Method:    "DELETE",
				Path:      "/webhook/{webhookId}",
			},
		},
	}
}

// TestPublishServiceProjectEnvelopeAndInheritance verifies POST /services/plan, POST /services/publish
// with a multi-file service(...) source envelope, receipt conflict checks, full cross-repo inheritance
// via useService("@acme/jira@1"), QuickJS execution of inherited hooks, and local consumer overrides.
func TestPublishServiceProjectEnvelopeAndInheritance(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	accountID, teamID := uuid.New(), uuid.New()
	ws := newC2PublishedServiceTestStore(accountID, teamID)

	router := newControlTestRouter(accountID)
	router.Post("/services/plan", PlanServiceHandler(ws))
	router.Post("/services/publish", PublishServiceHandler(ws))
	router.Get("/services/published", ListPublishedServicesHandler(ws))

	serviceFiles := []ProjectSourceFile{
		{
			Path: "fused/services/acme_jira.ts",
			Content: `import { cache, retry, service, timeout, useConnect, useService, useWebhook } from "@fused/services";
import { formatAccountResource } from "./jira_defaults";

export default service("@acme/jira", { team: "platform", version: "1.0.0" }, () => {
  const jira = useService("@public/jira", {
    headers: {
      "X-Org": "acme",
      "X-Cloud-Id": "${resource.cloudId}",
    },
    auth: { bearer: true },
    policies: [
      retry(4),
      timeout("12s"),
      cache("30s", { scope: "user", clearedBy: ["CreateIssue"] }),
    ],
  });

  jira.getIssue.use(
    timeout("4500ms"),
    retry(2),
    cache("15s", { scope: "global", clearedBy: ["CreateIssue"] }),
  );

  useConnect(jira, async (ctx: { endUserRef: string }) => {
    const me = await jira.getMyself({});
    return {
      resources: [formatAccountResource(String(me.accountId), ctx.endUserRef)],
    };
  });

  useWebhook(jira, {
    async register() {
      const created = await jira.createWebhook({});
      return { externalId: String(created.id) };
    },
    async remove(ctx: { externalId: string }) {
      await jira.deleteWebhook({ webhookId: ctx.externalId });
    },
  });
});`,
		},
		{
			Path: "fused/services/jira_defaults.ts",
			Content: `export function formatAccountResource(accountId: string, endUserRef: string) {
  return { externalId: accountId, displayName: endUserRef };
}`,
		},
	}
	svcHash := ComputeCanonicalProjectSourceHash(serviceFiles)
	svcEnv := &ProjectSourceEnvelope{
		Version:    ProjectEnvelopeVersion,
		EntryPath:  "fused/services/acme_jira.ts",
		Files:      serviceFiles,
		SourceHash: svcHash,
	}

	// 1. POST /services/plan compiles policies, operation overrides, and lifecycle hooks into a deterministic receipt.
	planBody, _ := json.Marshal(map[string]any{
		"source_hash": svcHash,
		"project":     svcEnv,
	})
	planReq := httptest.NewRequest(http.MethodPost, "/services/plan", bytes.NewReader(planBody))
	planReq.Header.Set("X-API-Key", "fsk_test")
	planRec := httptest.NewRecorder()
	router.ServeHTTP(planRec, planReq)
	// Abort if /services/plan fails to compile the multi-file service(...) envelope.
	if planRec.Code != http.StatusOK {
		t.Fatalf("POST /services/plan status=%d body=%s", planRec.Code, planRec.Body.String())
	}

	var planResp struct {
		PlanID                 string                           `json:"plan_id"`
		Digest                 string                           `json:"digest"`
		Noop                   bool                             `json:"noop"`
		OwnerTeam              string                           `json:"owner_team"`
		ServiceRef             string                           `json:"service_ref"`
		Version                string                           `json:"version"`
		ParentServiceID        string                           `json:"parent_service_id"`
		ParentServiceVersionID string                           `json:"parent_service_version_id"`
		DefaultHeaders         map[string]string                `json:"default_headers"`
		DynamicHeaders         map[string]string                `json:"dynamic_headers"`
		AuthPolicy             map[string]any                   `json:"auth_policy"`
		TimeoutMs              int                              `json:"timeout_ms"`
		CachePolicy            map[string]any                   `json:"cache_policy"`
		OperationPolicies      map[string]map[string]any        `json:"operation_policies"`
		Hooks                  []store.PublishedServiceHookDecl `json:"hooks"`
	}
	// Fail immediately if the HTTP plan preview response cannot decode into typed fields.
	if err := json.Unmarshal(planRec.Body.Bytes(), &planResp); err != nil {
		t.Fatalf("decode /services/plan response: %v", err)
	}
	// Verify compiled service metadata, non-noop flag, and team slug in the plan preview.
	if planResp.Noop || planResp.ServiceRef != "@acme/jira" || planResp.Version != "1.0.0" || planResp.OwnerTeam != "platform" {
		t.Fatalf("unexpected service plan identity: %+v", planResp)
	}
	// Confirm parent lineage binds to the seeded @public/jira service and version UUIDs.
	if planResp.ParentServiceID != ws.serviceID.String() || planResp.ParentServiceVersionID != ws.serviceVerID.String() {
		t.Fatalf("unexpected parent IDs: got (%s, %s), want (%s, %s)",
			planResp.ParentServiceID, planResp.ParentServiceVersionID, ws.serviceID, ws.serviceVerID)
	}
	// Confirm static and templated headers split into default_headers and dynamic_headers respectively.
	if planResp.DefaultHeaders["X-Org"] != "acme" || planResp.DynamicHeaders["X-Cloud-Id"] != "${resource.cloudId}" {
		t.Fatalf("unexpected headers: default=%v dynamic=%v", planResp.DefaultHeaders, planResp.DynamicHeaders)
	}
	// Confirm service-level auth, timeout, and cache defaults compiled into the preview.
	if len(planResp.AuthPolicy) == 0 || planResp.TimeoutMs != 12000 || len(planResp.CachePolicy) == 0 {
		t.Fatalf("missing compiled auth/timeout/cache in plan preview: %+v", planResp)
	}
	// Confirm per-operation .use(...) policies, all 3 lifecycle hook phases, and canonical sha256 plan_id are present.
	if planResp.OperationPolicies["GetIssue"] == nil || len(planResp.Hooks) != 3 || !strings.HasPrefix(planResp.PlanID, "sha256:") {
		t.Fatalf("missing operation policies, hooks, or plan_id in preview: %+v", planResp)
	}

	// 2. POST /services/publish rejects stale plan receipts with 409 Conflict.
	badPubBody, _ := json.Marshal(map[string]any{
		"plan_digest": "sha256:" + strings.Repeat("0", 64),
		"source_hash": svcHash,
		"project":     svcEnv,
	})
	badPubReq := httptest.NewRequest(http.MethodPost, "/services/publish", bytes.NewReader(badPubBody))
	badPubReq.Header.Set("X-API-Key", "fsk_test")
	badPubRec := httptest.NewRecorder()
	router.ServeHTTP(badPubRec, badPubReq)
	// Require fail-closed 409 rejection when plan_digest does not match the compiled output.
	if badPubRec.Code != http.StatusConflict {
		t.Fatalf("stale receipt publish status=%d, want 409 body=%s", badPubRec.Code, badPubRec.Body.String())
	}

	// 3. POST /services/publish with matching plan_id persists the immutable PublishedService row.
	pubBody, _ := json.Marshal(map[string]any{
		"plan_id":     planResp.PlanID,
		"source_hash": svcHash,
		"project":     svcEnv,
	})
	pubReq := httptest.NewRequest(http.MethodPost, "/services/publish", bytes.NewReader(pubBody))
	pubReq.Header.Set("X-API-Key", "fsk_test")
	pubRec := httptest.NewRecorder()
	router.ServeHTTP(pubRec, pubReq)
	// Confirm valid receipt publishing succeeds.
	if pubRec.Code != http.StatusOK {
		t.Fatalf("POST /services/publish status=%d body=%s", pubRec.Code, pubRec.Body.String())
	}

	// Re-planning identical source returns noop=true; mutating source at v1.0.0 returns 409 Conflict.
	replanReq := httptest.NewRequest(http.MethodPost, "/services/plan", bytes.NewReader(planBody))
	replanReq.Header.Set("X-API-Key", "fsk_test")
	replanRec := httptest.NewRecorder()
	router.ServeHTTP(replanRec, replanReq)
	// Re-running plan on an unchanged published version must succeed as a no-op.
	if replanRec.Code != http.StatusOK || !strings.Contains(replanRec.Body.String(), `"noop":true`) {
		t.Fatalf("idempotent replan status=%d body=%s", replanRec.Code, replanRec.Body.String())
	}

	mutatedFiles := []ProjectSourceFile{
		{
			Path:    serviceFiles[0].Path,
			Content: strings.Replace(serviceFiles[0].Content, `timeout("4500ms")`, `timeout("9000ms")`, 1),
		},
		serviceFiles[1],
	}
	mutatedHash := ComputeCanonicalProjectSourceHash(mutatedFiles)
	mutatedPlanBody, _ := json.Marshal(map[string]any{
		"source_hash": mutatedHash,
		"project": &ProjectSourceEnvelope{
			Version:    ProjectEnvelopeVersion,
			EntryPath:  "fused/services/acme_jira.ts",
			Files:      mutatedFiles,
			SourceHash: mutatedHash,
		},
	})
	mutatedPlanReq := httptest.NewRequest(http.MethodPost, "/services/plan", bytes.NewReader(mutatedPlanBody))
	mutatedPlanReq.Header.Set("X-API-Key", "fsk_test")
	mutatedPlanRec := httptest.NewRecorder()
	router.ServeHTTP(mutatedPlanRec, mutatedPlanReq)
	// Immutable (service_ref, version) conflicts must fail early during /services/plan.
	if mutatedPlanRec.Code != http.StatusConflict {
		t.Fatalf("mutated same-version plan status=%d, want 409 body=%s", mutatedPlanRec.Code, mutatedPlanRec.Body.String())
	}

	// planApp submits a consuming Unified App envelope to /unified-app-config/plan and returns its Manifest v2 and resolved payload.
	planApp := func(appFiles []ProjectSourceFile) (UnifiedAppManifestV2, appResolvedPayload) {
		t.Helper()
		appHash := ComputeCanonicalProjectSourceHash(appFiles)
		configs := &mockConfigStore{}
		appRouter := newControlTestRouter(accountID)
		appRouter.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configs, ws, nil))

		body, _ := json.Marshal(map[string]any{
			"source_hash": appHash,
			"owner_team":  "platform",
			"bucket":      "prod-jira",
			"project": &ProjectSourceEnvelope{
				Version:    ProjectEnvelopeVersion,
				EntryPath:  "fused/apps/consumer.ts",
				Files:      appFiles,
				SourceHash: appHash,
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(body))
		req.Header.Set("X-API-Key", "fsk_test")
		rec := httptest.NewRecorder()
		appRouter.ServeHTTP(rec, req)
		// Abort if the consuming app fails to plan against @acme/jira@1.
		if rec.Code != http.StatusOK {
			t.Fatalf("consumer app plan status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Manifest UnifiedAppManifestV2 `json:"manifest"`
		}
		// Fail immediately if the HTTP plan response JSON is malformed.
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode consumer plan response: %v", err)
		}
		var payload appResolvedPayload
		// Fail immediately if the persisted ConfigPlan resolved payload cannot decode.
		if err := json.Unmarshal(configs.createdPlan.ResolvedPayload, &payload); err != nil {
			t.Fatalf("decode consumer persisted payload: %v", err)
		}
		return out.Manifest, payload
	}

	consumerManifest, consumerPayload := planApp([]ProjectSourceFile{{
		Path: "fused/apps/consumer.ts",
		Content: `import { app } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("c2-consumer", { version: "1.0.0", team: "platform" }, () => {
  const jira = useService("@acme/jira@1");
  return { issues: { get: jira.getIssue } };
});`,
	}})

	// Require a single resolved service binding for @acme/jira@1 on the consumer manifest.
	if len(consumerManifest.Services) != 1 {
		t.Fatalf("expected 1 resolved service binding, got %+v", consumerManifest.Services)
	}
	svcBinding := consumerManifest.Services[0]
	// Verify defaultHeaders and dynamicHeaders inherited from @acme/jira@1.
	if svcBinding.DefaultHeaders["X-Org"] != "acme" || svcBinding.DynamicHeaders["X-Cloud-Id"] != "${resource.cloudId}" {
		t.Fatalf("inherited headers mismatch: default=%v dynamic=%v", svcBinding.DefaultHeaders, svcBinding.DynamicHeaders)
	}
	// Verify authPolicy and compiledPolicy (timeout/retry/cache) inherited onto the service binding.
	if len(svcBinding.AuthPolicy) == 0 || svcBinding.CompiledPolicy["timeoutMs"] != float64(12000) || svcBinding.CompiledPolicy["cache"] == nil {
		t.Fatalf("inherited service auth/compiledPolicy mismatch: auth=%v pol=%v", svcBinding.AuthPolicy, svcBinding.CompiledPolicy)
	}
	var getIssuePin *ManifestV2OperationPin
	for i := range consumerManifest.Operations {
		// Locate the pinned GetIssue operation entry to inspect its inherited per-operation policy.
		if consumerManifest.Operations[i].Operation == "GetIssue" {
			getIssuePin = &consumerManifest.Operations[i]
			break
		}
	}
	// Verify per-operation .use(...) policy on GetIssue inherited onto the pinned operation.
	if getIssuePin == nil || getIssuePin.Policy["timeoutMs"] != float64(4500) || getIssuePin.Policy["cache"] == nil {
		t.Fatalf("expected inherited GetIssue operation policy, got %+v", getIssuePin)
	}
	// Verify all 3 lifecycle hooks (connect, webhook_register, webhook_remove) inherited onto the consumer manifest.
	if len(consumerManifest.Lifecycle) != 3 {
		t.Fatalf("expected 3 inherited lifecycle bindings, got %+v", consumerManifest.Lifecycle)
	}
	var connectEntryID string
	for _, lc := range consumerManifest.Lifecycle {
		// Capture the inherited connect lifecycle handler entry ID for direct QuickJS execution.
		if lc.Phase == "connect" {
			connectEntryID = lc.HandlerEntryID
		}
	}
	// Require a non-empty inherited connect handler entry ID.
	if connectEntryID == "" {
		t.Fatalf("missing inherited connect lifecycle binding: %+v", consumerManifest.Lifecycle)
	}

	// Execute the inherited connect lifecycle hook entry directly in the QuickJS WASM worker!
	workers := sandbox.NewCapabilityWorkerManager()
	t.Cleanup(workers.Close)
	controls, err := sandbox.NewCapabilityDeterminism()
	// Abort if deterministic sandbox clock/PRNG controls cannot initialize.
	if err != nil {
		t.Fatalf("NewCapabilityDeterminism: %v", err)
	}
	host := &testInheritedHookHost{responseBody: `{"accountId":"acct_77"}`}
	hookOut, err := workers.Run(
		context.Background(),
		uuid.NewString(),
		uuid.NewString(),
		[]byte(consumerPayload.ExecutionBundle.BundleJS),
		connectEntryID,
		json.RawMessage(`{"endUserRef":"user_42","scopes":["read:jira"],"issuer":"","subject":""}`),
		host,
		controls,
		false,
		nil,
	)
	// Confirm the spliced published hook executes inside QuickJS without runtime errors.
	if err != nil {
		t.Fatalf("execute inherited connect hook in QuickJS: %v", err)
	}
	// Verify the multi-file helper formatted the discovered resource record returned from QuickJS.
	if !strings.Contains(string(hookOut), `"externalId":"acct_77"`) || !strings.Contains(string(hookOut), `"displayName":"user_42"`) {
		t.Fatalf("unexpected inherited connect hook output: %s", hookOut)
	}
	// Verify parentLineage mapped inner @public/jira.getMyself onto the consuming app's @acme/jira service key.
	if len(host.fetchPayloads) != 1 || host.fetchPayloads[0]["service"] != "@acme/jira" || host.fetchPayloads[0]["operation"] != "GetMyself" {
		t.Fatalf("unexpected host fetch dispatch from inherited hook: %+v", host.fetchPayloads)
	}

	// 5. Local consumer overrides supersede published defaults per field/hook phase while retaining non-overridden defaults.
	overrideManifest, overridePayload := planApp([]ProjectSourceFile{{
		Path: "fused/apps/consumer.ts",
		Content: `import { app } from "@fused/unified-app";
import { timeout, useConnect, useService } from "@fused/services";

export default app("c2-override", { version: "1.0.0", team: "platform" }, () => {
  const jira = useService("@acme/jira@1", {
    headers: { "X-Org": "local-override" },
    policies: [timeout("5s")],
  });
  jira.getIssue.use(timeout("2s"));
  useConnect(jira, async () => {
    return { resources: [{ externalId: "local_override_id", displayName: "Local" }] };
  });
  return { issues: { get: jira.getIssue } };
});`,
	}})

	ovSvc := overrideManifest.Services[0]
	// Local static header overrides published X-Org while published dynamicHeaders remain inherited.
	if ovSvc.DefaultHeaders["X-Org"] != "local-override" || ovSvc.DynamicHeaders["X-Cloud-Id"] != "${resource.cloudId}" {
		t.Fatalf("override headers mismatch: default=%v dynamic=%v", ovSvc.DefaultHeaders, ovSvc.DynamicHeaders)
	}
	// Local timeout (5000ms) overrides published 12000ms while published retryConfig and cache remain inherited.
	if ovSvc.CompiledPolicy["timeoutMs"] != float64(5000) || ovSvc.CompiledPolicy["retryConfig"] == nil || ovSvc.CompiledPolicy["cache"] == nil {
		t.Fatalf("override service compiledPolicy mismatch: %+v", ovSvc.CompiledPolicy)
	}
	var ovGetIssue *ManifestV2OperationPin
	for i := range overrideManifest.Operations {
		// Locate GetIssue on the override manifest to check merged per-operation policy layers.
		if overrideManifest.Operations[i].Operation == "GetIssue" {
			ovGetIssue = &overrideManifest.Operations[i]
			break
		}
	}
	// Local GetIssue timeout (2000ms) overrides published 4500ms while published GetIssue cache (15000ms) remains intact.
	if ovGetIssue == nil || ovGetIssue.Policy["timeoutMs"] != float64(2000) || ovGetIssue.Policy["cache"] == nil {
		t.Fatalf("override GetIssue policy mismatch: %+v", ovGetIssue)
	}
	// All 3 lifecycle phases remain present: local connect + inherited webhook_register & webhook_remove.
	if len(overrideManifest.Lifecycle) != 3 {
		t.Fatalf("expected 3 lifecycle bindings (1 local + 2 inherited), got %+v", overrideManifest.Lifecycle)
	}
	var ovConnectEntryID string
	for _, lc := range overrideManifest.Lifecycle {
		// Capture the overridden connect lifecycle handler entry ID for QuickJS verification.
		if lc.Phase == "connect" {
			ovConnectEntryID = lc.HandlerEntryID
		}
	}
	ovHost := &testInheritedHookHost{responseBody: `{}`}
	ovOut, err := workers.Run(
		context.Background(),
		uuid.NewString(),
		uuid.NewString(),
		[]byte(overridePayload.ExecutionBundle.BundleJS),
		ovConnectEntryID,
		json.RawMessage(`{"endUserRef":"user_42","scopes":[],"issuer":"","subject":""}`),
		ovHost,
		controls,
		false,
		nil,
	)
	// Confirm the local useConnect handler superseded the published connect hook without calling GetMyself.
	if err != nil || !strings.Contains(string(ovOut), `"local_override_id"`) || len(ovHost.fetchPayloads) != 0 {
		t.Fatalf("expected local override connect hook to run, out=%s err=%v calls=%+v", ovOut, err, ovHost.fetchPayloads)
	}
}

// TestPublishServiceDirectJSONBackwardCompatibility verifies direct JSON POST /services/publish continues
// to accept legacy and extended policy fields while rejecting ambiguous mixed project+inline payloads.
func TestPublishServiceDirectJSONBackwardCompatibility(t *testing.T) {
	accountID, teamID := uuid.New(), uuid.New()
	ws := newC2PublishedServiceTestStore(accountID, teamID)

	router := newControlTestRouter(accountID)
	router.Post("/services/publish", PublishServiceHandler(ws))

	directBody, _ := json.Marshal(map[string]any{
		"service_ref":               "@acme/direct-jira",
		"version":                   "1.0.0",
		"owner_team":                "platform",
		"parent_service_id":         ws.serviceID.String(),
		"parent_service_version_id": ws.serviceVerID.String(),
		"default_headers":           map[string]string{"X-Static": "v1"},
		"dynamic_headers":           map[string]string{"X-Dyn": "${resource.cloudId}"},
		"auth_policy":               map[string]any{"authConfigs": []any{map[string]any{"name": "bearer", "type": "http", "scheme": "bearer"}}},
		"timeout_ms":                8000,
		"cache_policy":              map[string]any{"ttlMs": 10000, "scope": "global"},
		"operation_policies":        map[string]any{"GetIssue": map[string]any{"timeoutMs": 3000}},
		"source_hash":               "sha256:" + strings.Repeat("c", 64),
	})
	req := httptest.NewRequest(http.MethodPost, "/services/publish", bytes.NewReader(directBody))
	req.Header.Set("X-API-Key", "fsk_test")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	// Confirm direct JSON publishing with both legacy and extended fields succeeds.
	if rec.Code != http.StatusOK {
		t.Fatalf("direct JSON publish status=%d body=%s", rec.Code, rec.Body.String())
	}

	var published store.PublishedService
	// Fail immediately if the HTTP publish response cannot decode into store.PublishedService.
	if err := json.Unmarshal(rec.Body.Bytes(), &published); err != nil {
		t.Fatalf("decode published service: %v", err)
	}
	// Verify all additive JSONB fields round-tripped through direct JSON publishing.
	if published.DynamicHeaders["X-Dyn"] != "${resource.cloudId}" || len(published.AuthPolicy) == 0 ||
		len(published.CachePolicy) == 0 || published.OperationPolicies["GetIssue"] == nil {
		t.Fatalf("direct JSON publish lost additive fields: %+v", published)
	}

	// Mixing a project envelope with inline policy fields must fail closed with 400 Bad Request.
	mixedFiles := []ProjectSourceFile{{Path: "fused/services/s.ts", Content: "export default {};"}}
	mixedHash := ComputeCanonicalProjectSourceHash(mixedFiles)
	mixedBody, _ := json.Marshal(map[string]any{
		"default_headers": map[string]string{"X-Conflict": "1"},
		"project": &ProjectSourceEnvelope{
			Version:    ProjectEnvelopeVersion,
			EntryPath:  "fused/services/s.ts",
			Files:      mixedFiles,
			SourceHash: mixedHash,
		},
	})
	mixedReq := httptest.NewRequest(http.MethodPost, "/services/publish", bytes.NewReader(mixedBody))
	mixedReq.Header.Set("X-API-Key", "fsk_test")
	mixedRec := httptest.NewRecorder()
	router.ServeHTTP(mixedRec, mixedReq)
	// Reject ambiguous dual-mode payloads cleanly.
	if mixedRec.Code != http.StatusBadRequest {
		t.Fatalf("mixed project+inline publish status=%d, want 400 body=%s", mixedRec.Code, mixedRec.Body.String())
	}
}
