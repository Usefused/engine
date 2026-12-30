package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

const testBillingOpsSource = `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("billing-ops", { version: "1.0.0" }, () => {
  const getInvoice = useFunction({
    description: "Fetch an invoice summary.",
    input: z.object({ invoiceId: z.string() }),
    output: z.object({ invoiceId: z.string(), status: z.string() }),
    idempotency: "off",
    async execute({ invoiceId }, { fused }) {
      const inv = await fused.call("billing:getInvoice", { invoiceId });
      return { invoiceId: inv.id, status: inv.status };
    },
  });

  return { getInvoice };
});`

// TestValidateCapabilityAppSourceMode requires bounded inline TypeScript source unconditionally.
func TestValidateCapabilityAppSourceMode(t *testing.T) {
	// Valid inline TypeScript source within 256 KiB is accepted.
	if err := validateCapabilityAppSourceMode(capabilityAppConfigDoc{Source: testBillingOpsSource}); err != nil {
		t.Fatalf("inline source rejected: %v", err)
	}
	// Empty or whitespace-only source must be rejected fail-closed.
	for _, blank := range []string{"", "   \n\t "} {
		if err := validateCapabilityAppSourceMode(capabilityAppConfigDoc{Source: blank}); err == nil {
			t.Fatalf("blank source %q was accepted", blank)
		}
	}
	// Oversized TypeScript source above 256 KiB must be rejected before invoking the compiler.
	if err := validateCapabilityAppSourceMode(capabilityAppConfigDoc{Source: strings.Repeat("a", maxUnifiedAppSourceBytes+1)}); err == nil {
		t.Fatal("oversized source was accepted")
	}
}

// TestUnifiedAppBundleInspectionDistinguishesWorkerFailure preserves retryable deployment errors vs invalid authored bundles.
func TestUnifiedAppBundleInspectionDistinguishesWorkerFailure(t *testing.T) {
	worker := unifiedAppBundleInspectionError(sandbox.ErrCapabilityWorkerUnavailable).(workspaceConfigHTTPError)
	overloaded := unifiedAppBundleInspectionError(sandbox.ErrCapabilityWorkerOverloaded).(workspaceConfigHTTPError)
	invalid := unifiedAppBundleInspectionError(errors.New("invalid declaration")).(workspaceConfigHTTPError)
	// Isolation or overload failures remain 503 while invalid declarations remain 400.
	if worker.status != http.StatusServiceUnavailable || overloaded.status != http.StatusServiceUnavailable || invalid.status != http.StatusBadRequest {
		t.Fatalf("worker=%d overloaded=%d invalid=%d", worker.status, overloaded.status, invalid.status)
	}
}

// TestRunExecutionCompilerProducesCapabilityArtifact compiles real v1 app() + useFunction() TypeScript and inspects it in QuickJS WASM.
func TestRunExecutionCompilerProducesCapabilityArtifact(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	artifact, err := runExecutionCompiler(context.Background(), testBillingOpsSource)
	// Compiler must emit a digest-pinned bundle and QuickJS-inspected v1 capability_app manifest.
	if err != nil || artifact == nil || artifact.Digest != store.UnifiedAppBundleDigest([]byte(artifact.BundleJS)) {
		t.Fatalf("artifact/error = %#v/%v", artifact, err)
	}
	parsed, err := executionappvm.ParseCapabilityAppManifest(artifact.Manifest)
	// Parsed manifest must declare kind="capability_app", app identity, and the getInvoice entry.
	if err != nil || parsed.App.Name != "billing-ops" || parsed.App.Version != "1.0.0" {
		t.Fatalf("parsed manifest/error = %#v/%v", parsed, err)
	}
	if _, ok := parsed.Entries["getInvoice"]; !ok {
		t.Fatalf("expected getInvoice entry in manifest, got %#v", parsed.Entries)
	}
	// Bundle must stay within the durable 2 MiB size bound.
	if len(artifact.BundleJS) == 0 || len(artifact.BundleJS) > 2<<20 {
		t.Fatalf("unexpected bundle length = %d", len(artifact.BundleJS))
	}
}

// TestUnifiedAppConfigHTTPPlanAndApplyRoundTrip exercises real inline compilation through POST /unified-app-config/{plan,apply}.
func TestUnifiedAppConfigHTTPPlanAndApplyRoundTrip(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	workspace := &workspaceTestStore{accountID: uuid.New(), workspaceID: uuid.New()}
	configStore := &mockConfigStore{}
	ownerActor := controlTestOwnerActor(workspace.accountID)
	planHandler := UnifiedAppConfigPlanHandler(configStore, workspace)
	applyHandler := UnifiedAppConfigApplyHandler(configStore, workspace)

	planReqBody, _ := json.Marshal(map[string]any{
		"config": map[string]any{
			"apiVersion":  "fused/v1",
			"kind":        "unified_app",
			"name":        "billing-ops",
			"version":     "1.0.0",
			"description": "Billing operations capability app",
			"source":      testBillingOpsSource,
		},
	})
	planReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(planReqBody))
	planReq = planReq.WithContext(accesscontrol.ContextWithActor(planReq.Context(), ownerActor))
	planReq.Header.Set("Content-Type", "application/json")
	planResp := httptest.NewRecorder()
	planHandler.ServeHTTP(planResp, planReq)
	// Plan must compile source, inspect entries, and persist a reviewable pending plan.
	if planResp.Code != http.StatusOK || configStore.createdPlan == nil {
		t.Fatalf("plan status/body = %d/%s", planResp.Code, planResp.Body.String())
	}
	var planOut capabilityAppPlanResponse
	// Response JSON must decode cleanly into the canonical plan envelope.
	if err := json.Unmarshal(planResp.Body.Bytes(), &planOut); err != nil {
		t.Fatalf("decode plan response: %v", err)
	}
	// Plan response must report the verified digest and QuickJS-inspected entry list.
	if planOut.BundleDigest == "" || len(planOut.Entries) != 1 || planOut.Entries[0] != "getInvoice" {
		t.Fatalf("unexpected plan output: %#v", planOut)
	}

	applyReqBody, _ := json.Marshal(map[string]any{
		"plan_id":       planOut.PlanID,
		"plan_revision": planOut.PlanRevision,
		"source_hash":   planOut.SourceHash,
	})
	applyReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyReqBody))
	applyCtx := accesscontrol.ContextWithActor(applyReq.Context(), ownerActor)
	// Bind the exact middleware-authorized revision onto the apply request context.
	applyReq = applyReq.WithContext(ContextWithAuthorizedPlanRevision(applyCtx, planOut.PlanRevision))
	applyReq.Header.Set("Content-Type", "application/json")
	applyResp := httptest.NewRecorder()
	applyHandler.ServeHTTP(applyResp, applyReq)
	// Apply must persist the compiled artifact onto a concrete Capability App version.
	if applyResp.Code != http.StatusOK || configStore.artifactApply == nil || configStore.artifactApply.ExecutionBundle == nil {
		t.Fatalf("apply status/body/artifact = %d/%s/%#v", applyResp.Code, applyResp.Body.String(), configStore.artifactApply)
	}
	// Apply must reserve and thread a non-nil apply lease ID onto ApplyAppConfigPlanParams.
	if configStore.artifactApply.Plan.ApplyLeaseID == uuid.Nil {
		t.Fatal("apply did not populate ApplyLeaseID from ReserveConfigPlanApply")
	}
	// Apply must bind the compiled bundle to the concrete app version and reviewed source hash.
	if configStore.artifactApply.ExecutionBundle.AppID == uuid.Nil || configStore.artifactApply.ExecutionBundle.SourceHash != planOut.SourceHash {
		t.Fatalf("apply did not bind compiled artifact cleanly: %#v", configStore.artifactApply.ExecutionBundle)
	}
}

// TestUnifiedAppConfigPlanRejectsLegacyFields ensures retired SDK/bucket/service/webhook/bundle_digest fields and missing source fail closed.
func TestUnifiedAppConfigPlanRejectsLegacyFields(t *testing.T) {
	workspace := &workspaceTestStore{accountID: uuid.New(), workspaceID: uuid.New()}
	configStore := &mockConfigStore{}
	router := newControlTestRouter(workspace.accountID)
	router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configStore, workspace))

	validDigest := store.UnifiedAppBundleDigest([]byte("x"))
	legacyPayloads := []map[string]any{
		{"apiVersion": "fused/v1", "kind": "sdk", "name": "billing-ops", "version": "1.0.0", "source": testBillingOpsSource},
		{"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0", "bucket": "default", "source": testBillingOpsSource},
		{"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0", "services": map[string]any{}, "source": testBillingOpsSource},
		{"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0", "webhook_attachment": map[string]any{}, "source": testBillingOpsSource},
		{"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0", "bundle_digest": validDigest},
		{"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0", "source": testBillingOpsSource, "bundle_digest": validDigest},
		{"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0"},
	}
	for idx, cfg := range legacyPayloads {
		raw, _ := json.Marshal(map[string]any{"config": cfg})
		req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		// Every legacy draft field, caller-supplied bundle_digest, or omitted source must fail closed with 400 Bad Request before compilation.
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("case %d: expected 400 for rejected payload, got %d: %s", idx, resp.Code, strings.TrimSpace(resp.Body.String()))
		}
	}
}
