package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// TestUnifiedAppCalledServicesRealPostgresAndWorkerE2E compiles real Manifest v2 TypeScript
// (`export default app(...)`) with 3 services (stripe, adyen, internal_ledger), verifies public
// OpenAPI respects Manifest v2 public-export isolation while declaring calledServices, executes
// the real QuickJS WASM worker over HTTP, and verifies calledServices on POST /executions,
// GET /executions/{id}, and POST /executions/{id}/replay.
func TestUnifiedAppCalledServicesRealPostgresAndWorkerE2E(t *testing.T) {
	fixture := openMCPAppOperationPostgresFixture(t)

	var stripeHits, adyenHits, ledgerHits atomic.Int32
	providers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Route each synthetic provider endpoint independently so per-run hit counts prove exact dispatch.
		switch r.URL.Path {
		case "/stripe/payouts":
			stripeHits.Add(1)
			_, _ = w.Write([]byte(`{"id":"po_stripe_1"}`))
		case "/adyen/transfers":
			adyenHits.Add(1)
			_, _ = w.Write([]byte(`{"id":"tr_adyen_1"}`))
		case "/ledger/entries":
			ledgerHits.Add(1)
			_, _ = w.Write([]byte(`{"entryId":"led_1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unknown route"}`))
		}
	}))
	defer providers.Close()

	stripeSvcID, stripeVerID, stripeEpID := fixture.serviceID, fixture.serviceVersionID, fixture.listEndpointID
	adyenSvcID, adyenVerID, adyenEpID := uuid.New(), uuid.New(), uuid.New()
	ledgerSvcID, ledgerVerID, ledgerEpID := uuid.New(), uuid.New(), uuid.New()

	// Seed 3 distinct service snapshots (stripe, adyen, internal_ledger) in real PostgreSQL.
	for _, spec := range []struct {
		svcID, verID, epID uuid.UUID
		name, op, path     string
	}{
		{stripeSvcID, stripeVerID, stripeEpID, "Stripe", "createPayout", "/stripe/payouts"},
		{adyenSvcID, adyenVerID, adyenEpID, "Adyen", "submitTransfer", "/adyen/transfers"},
		{ledgerSvcID, ledgerVerID, ledgerEpID, "Internal Ledger API", "postEntry", "/ledger/entries"},
	} {
		snap := store.ServiceContractSnapshot{
			ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
			ServiceID:                 spec.svcID,
			ServiceVersionID:          spec.verID,
			Version:                   "1.0.0",
			ServiceMetadata: fusedobject.ServiceMetadata{
				ID:               spec.svcID,
				ServiceVersionID: spec.verID,
				Name:             spec.name,
				BaseURL:          providers.URL,
			},
			Endpoints: []fusedobject.Endpoint{
				{
					ID:                   spec.epID,
					Name:                 spec.op,
					Method:               "POST",
					Path:                 spec.path,
					NormalizedPath:       spec.path,
					SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
				},
			},
		}
		_, err := fixture.snapshotStore.UpsertServiceContractSnapshot(fixture.ctx, snap)
		recoveryAPIMust(t, err)
	}
	t.Cleanup(func() {
		_, _ = fixture.pool.Exec(context.Background(), `DELETE FROM fused_service_contract_snapshots WHERE service_id = ANY($1)`, []uuid.UUID{adyenSvcID, ledgerSvcID})
	})

	source := `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("called-services-live", { version: "1.0.0" }, () => {
  const stripe = useService("stripe");
  const adyen = useService("adyen");
  const ledger = useService("internal_ledger");

  const route = useFunction({
    input: z.object({ provider: z.enum(["stripe", "adyen"]) }),
    output: z.object({ railId: z.string(), ledgerId: z.string() }),
    async execute({ input }) {
      const rail = input.provider === "stripe"
        ? z.object({ id: z.string() }).parse(await stripe.createPayout({}))
        : z.object({ id: z.string() }).parse(await adyen.submitTransfer({}));
      const entry = z.object({ entryId: z.string() }).parse(await ledger.postEntry({}));
      return { railId: rail.id, ledgerId: entry.entryId };
    },
  });

  return { payouts: { route } };
});`

	services := []resolvedServiceContract{
		{
			LocalID: "svc_stripe", ServiceKey: "stripe",
			ServiceID: stripeSvcID.String(), ServiceVersionID: stripeVerID.String(),
			ContractDigest: "sha256:stripe",
			Operations: []resolvedOperationContract{{
				ID: "op_stripe_create", Operation: "createPayout", StableKey: "rest:POST:/stripe/payouts",
				EndpointID: stripeEpID.String(), Protocol: "rest", ContractDigest: "sha256:stripe-op",
			}},
		},
		{
			LocalID: "svc_adyen", ServiceKey: "adyen",
			ServiceID: adyenSvcID.String(), ServiceVersionID: adyenVerID.String(),
			ContractDigest: "sha256:adyen",
			Operations: []resolvedOperationContract{{
				ID: "op_adyen_submit", Operation: "submitTransfer", StableKey: "rest:POST:/adyen/transfers",
				EndpointID: adyenEpID.String(), Protocol: "rest", ContractDigest: "sha256:adyen-op",
			}},
		},
		{
			LocalID: "svc_ledger", ServiceKey: "internal_ledger",
			ServiceID: ledgerSvcID.String(), ServiceVersionID: ledgerVerID.String(),
			ContractDigest: "sha256:ledger",
			Operations: []resolvedOperationContract{{
				ID: "op_ledger_post", Operation: "postEntry", StableKey: "rest:POST:/ledger/entries",
				EndpointID: ledgerEpID.String(), Protocol: "rest", ContractDigest: "sha256:ledger-op",
			}},
		},
	}
	artifact, err := compileV2TestProject(t, fixture.ctx, source, services)
	recoveryAPIMust(t, err)

	seedRecoveryApp(t, fixture, artifact)
	selections, err := json.Marshal([]models.SDKSelection{
		{SchemaVersion: models.AppSelectionSchemaVersion, ServiceID: stripeSvcID, ServiceVersionID: stripeVerID, EndpointIDs: []uuid.UUID{stripeEpID}, OperationNames: []string{"createPayout"}},
		{SchemaVersion: models.AppSelectionSchemaVersion, ServiceID: adyenSvcID, ServiceVersionID: adyenVerID, EndpointIDs: []uuid.UUID{adyenEpID}, OperationNames: []string{"submitTransfer"}},
		{SchemaVersion: models.AppSelectionSchemaVersion, ServiceID: ledgerSvcID, ServiceVersionID: ledgerVerID, EndpointIDs: []uuid.UUID{ledgerEpID}, OperationNames: []string{"postEntry"}},
	})
	recoveryAPIMust(t, err)
	_, err = fixture.pool.Exec(fixture.ctx, `UPDATE fused_apps SET selections=$2 WHERE app_id=$1`, fixture.appID, selections)
	recoveryAPIMust(t, err)

	bucketID := uuid.New()
	_, err = fixture.pool.Exec(fixture.ctx, `INSERT INTO fused_buckets(id,name) VALUES($1,$2)`, bucketID, "called-svc-e2e-"+bucketID.String())
	recoveryAPIMust(t, err)
	_, err = fixture.pool.Exec(fixture.ctx, `INSERT INTO fused_app_family_buckets(app_family_id,bucket_id) VALUES($1,$2)`, fixture.familyID, bucketID)
	recoveryAPIMust(t, err)
	t.Cleanup(func() {
		_, _ = fixture.pool.Exec(context.Background(), `DELETE FROM fused_app_family_buckets WHERE app_family_id=$1`, fixture.familyID)
		_, _ = fixture.pool.Exec(context.Background(), `DELETE FROM fused_buckets WHERE id=$1`, bucketID)
	})

	// Mint a real runtime execution token in real PostgreSQL.
	rawToken := "fsk_e2e_called_services_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	sum := sha256.Sum256([]byte(rawToken))
	tokenHash := hex.EncodeToString(sum[:])
	tokenID := uuid.New()
	_, err = fixture.repository.CreateAppToken(fixture.ctx, store.AppTokenIssue{
		ID:          tokenID,
		AppFamilyID: fixture.familyID,
		TokenHash:   tokenHash,
		Name:        "e2e-called-services",
		BindingMode: store.AppTokenBindingDynamic,
		Policy:      store.AppTokenPolicy{AllowAll: true},
	})
	recoveryAPIMust(t, err)
	t.Cleanup(func() {
		_, _ = fixture.pool.Exec(context.Background(), `DELETE FROM fused_app_tokens WHERE id=$1`, tokenID)
	})

	// 1. Verify real Manifest v2 OpenAPI export respects public-export isolation and declares calledServices.
	appRow, err := fixture.repository.GetApp(fixture.ctx, fixture.appID)
	recoveryAPIMust(t, err)
	familyRow, err := fixture.repository.GetAppFamily(fixture.ctx, fixture.familyID)
	recoveryAPIMust(t, err)
	bundlesStore := fixture.repository.(store.UnifiedAppBundleStore)
	contractsStore := fixture.repository.(appOpenAPIContractStore)
	openapiBytes, err := buildStoredAppOpenAPIDocument(fixture.ctx, fixture.repository, contractsStore, bundlesStore, appRow, familyRow, "")
	recoveryAPIMust(t, err)

	var openapiDoc map[string]any
	recoveryAPIMust(t, json.Unmarshal(openapiBytes, &openapiDoc))
	routeReqSchema := openAPITestOperationRequest(t, openapiDoc, "payouts.route")
	// Manifest v2 public OpenAPI must never expose private internal service dependencies via x-fused-services.
	if _, leaked := routeReqSchema["x-fused-services"]; leaked {
		t.Fatalf("real v2 OpenAPI leaked x-fused-services = %#v", routeReqSchema["x-fused-services"])
	}
	lowerOpenAPI := strings.ToLower(string(openapiBytes))
	for _, privateName := range []string{"internal_ledger", "createpayout", "submittransfer", "postentry"} {
		// Private internal services and operations must not appear anywhere in the public v2 OpenAPI document.
		if strings.Contains(lowerOpenAPI, privateName) {
			t.Fatalf("real v2 OpenAPI leaked private identifier %q", privateName)
		}
	}
	schemas := openapiDoc["components"].(map[string]any)["schemas"].(map[string]any)
	routeRespSchema := schemas[openAPIOperationComponentKey("payouts.route")+"Response"].(map[string]any)
	routeRespProps := routeRespSchema["properties"].(map[string]any)
	// Response envelope schema must declare calledServices matching live execution responses.
	if _, ok := routeRespProps["calledServices"]; !ok {
		t.Fatalf("real v2 OpenAPI response schema missing calledServices: %#v", routeRespProps)
	}

	// 2. Mount real HTTP execution, result, and replay routes backed by real Postgres + QuickJS WASM worker.
	// Wire durable idempotency storage required by Manifest v2's default stepRecovery checkpointing.
	sandbox.SetIdempotencyStore(fixture.repository)
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })
	server := newRecoveryLiveServiceServer(t, fixture)
	router := chi.NewRouter()
	MountAppExecutionRoute(router, server)
	MountExecutionResultRoutes(router, server)
	MountUnifiedAppRoutes(router, server)

	// callRoute invokes the exported Manifest v2 payouts.route function over real HTTP.
	callRoute := func(provider string) capabilityExecutionEnvelope {
		req := httptest.NewRequest(http.MethodPost, "/v1/apps/"+fixture.familyID.String()+"/executions", strings.NewReader(`{"operation":"payouts.route","input":{"provider":"`+provider+`"}}`))
		req.Header.Set("Authorization", "Bearer "+rawToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		// Abort immediately if the live execution route rejects a valid v2 invocation.
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /executions (%s) status=%d body=%s", provider, rec.Code, rec.Body.String())
		}
		var env capabilityExecutionEnvelope
		recoveryAPIMust(t, json.Unmarshal(rec.Body.Bytes(), &env))
		return env
	}

	// 3. Execute with provider="stripe": must call ONLY stripe + internal_ledger, never adyen.
	stripeEnv := callRoute("stripe")
	// Surface stored execution diagnostics immediately if the live Stripe path fails.
	if stripeEnv.Status != "succeeded" {
		detail, _ := fixture.repository.(store.ExecutionDiagnosticsStore).GetExecutionDiagnostics(fixture.ctx, fixture.accountID, fixture.appID, stripeEnv.ExecutionID, server.masterKey)
		t.Fatalf("stripe run status=%q err=%+v diag=%s", stripeEnv.Status, stripeEnv.Error, string(detail))
	}
	// Verify live execution reports only the invoked Stripe and ledger services in call order.
	if !reflect.DeepEqual(stripeEnv.CalledServices, []string{"stripe", "internal_ledger"}) {
		t.Fatalf("stripe run calledServices = %v, want [stripe internal_ledger]", stripeEnv.CalledServices)
	}
	// Confirm the Adyen route was never contacted on the Stripe branch.
	if stripeHits.Load() != 1 || ledgerHits.Load() != 1 || adyenHits.Load() != 0 {
		t.Fatalf("unexpected provider hit counts: stripe=%d adyen=%d ledger=%d", stripeHits.Load(), adyenHits.Load(), ledgerHits.Load())
	}

	// 4. Verify GET /v1/apps/{family_id}/executions/{id} recovers calledServices from real Postgres replay evidence.
	getReq := httptest.NewRequest(http.MethodGet, "/v1/apps/"+fixture.familyID.String()+"/executions/"+stripeEnv.ExecutionID.String(), nil)
	getReq.Header.Set("Authorization", "Bearer "+rawToken)
	getReq.Header.Set("X-Execution-Read-Handle", stripeEnv.ReadHandle)
	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, getReq)
	// Result retrieval must succeed with the valid read handle.
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /executions/{id} status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var view executionResultView
	recoveryAPIMust(t, json.Unmarshal(getRec.Body.Bytes(), &view))
	// Confirm persisted replay evidence reconstructs the exact invoked service list.
	if !reflect.DeepEqual(view.CalledServices, []string{"stripe", "internal_ledger"}) {
		t.Fatalf("GET /executions/{id} calledServices = %v, want [stripe internal_ledger]", view.CalledServices)
	}

	// 5. Verify POST /v1/apps/{family_id}/executions/{id}/replay returns calledServices with zero provider hits.
	replayReq := httptest.NewRequest(http.MethodPost, "/v1/apps/"+fixture.familyID.String()+"/executions/"+stripeEnv.ExecutionID.String()+"/replay", nil)
	replayReq.Header.Set("Authorization", "Bearer "+rawToken)
	replayReq.Header.Set("X-Execution-Read-Handle", stripeEnv.ReadHandle)
	replayRec := httptest.NewRecorder()
	router.ServeHTTP(replayRec, replayReq)
	// Deterministic replay must succeed against sealed Postgres replay evidence.
	if replayRec.Code != http.StatusOK {
		t.Fatalf("POST /executions/{id}/replay status=%d body=%s", replayRec.Code, replayRec.Body.String())
	}
	var replayEnv capabilityExecutionEnvelope
	recoveryAPIMust(t, json.Unmarshal(replayRec.Body.Bytes(), &replayEnv))
	// Confirm replay succeeds and preserves the same invoked service list.
	if replayEnv.Status != "succeeded" || !reflect.DeepEqual(replayEnv.CalledServices, []string{"stripe", "internal_ledger"}) {
		t.Fatalf("replay status=%q calledServices=%v, want succeeded [stripe internal_ledger]", replayEnv.Status, replayEnv.CalledServices)
	}
	// Confirm replay performed zero live provider HTTP calls.
	if stripeHits.Load() != 1 || ledgerHits.Load() != 1 || adyenHits.Load() != 0 {
		t.Fatalf("replay unexpectedly dispatched live providers: stripe=%d adyen=%d ledger=%d", stripeHits.Load(), adyenHits.Load(), ledgerHits.Load())
	}

	// 6. Execute with provider="adyen": must report [adyen internal_ledger].
	adyenEnv := callRoute("adyen")
	// Abort if the second live execution branch fails.
	if adyenEnv.Status != "succeeded" {
		t.Fatalf("adyen run status=%q err=%+v", adyenEnv.Status, adyenEnv.Error)
	}
	// Confirm switching inputs dynamically updates calledServices to Adyen and ledger.
	if !reflect.DeepEqual(adyenEnv.CalledServices, []string{"adyen", "internal_ledger"}) {
		t.Fatalf("adyen run calledServices = %v, want [adyen internal_ledger]", adyenEnv.CalledServices)
	}
	t.Logf("E2E Fused verified: v2 OpenAPI isolated | run1 calledServices=%v | GET calledServices=%v | replay calledServices=%v | run2 calledServices=%v",
		stripeEnv.CalledServices, view.CalledServices, replayEnv.CalledServices, adyenEnv.CalledServices)
}
