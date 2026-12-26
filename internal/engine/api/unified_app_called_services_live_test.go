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

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// TestUnifiedAppCalledServicesRealPostgresAndWorkerE2E compiles real TypeScript with 3 configured
// services (stripe, adyen, internal_ledger), verifies OpenAPI exports x-fused-services for all 3,
// executes the real resident worker over HTTP, and verifies calledServices reports only the exact
// services invoked on each run (both in POST /executions and GET /executions/{id}).
func TestUnifiedAppCalledServicesRealPostgresAndWorkerE2E(t *testing.T) {
	fixture := openMCPAppOperationPostgresFixture(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	var stripeHits, adyenHits, ledgerHits atomic.Int32
	providers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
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
import { buildUnifiedApp } from "@fused/unified-app";
import { fused } from "@fused/operations";

export default buildUnifiedApp({
  input: z.object({ provider: z.enum(["stripe", "adyen"]) }),
  output: z.object({ railId: z.string(), ledgerId: z.string() }),
  async execute({ input }) {
    const rail = input.provider === "stripe"
      ? z.object({ id: z.string() }).parse(await fused.stripe.createPayout({}))
      : z.object({ id: z.string() }).parse(await fused.adyen.submitTransfer({}));
    const ledger = z.object({ entryId: z.string() }).parse(await fused.internalLedger.postEntry({}));
    return { railId: rail.id, ledgerId: ledger.entryId };
  },
});`

	pins := []executionCompilerSelection{
		{Service: "stripe", Operation: "createPayout", ServiceID: stripeSvcID.String(), ServiceVersionID: stripeVerID.String(), EndpointID: stripeEpID.String()},
		{Service: "adyen", Operation: "submitTransfer", ServiceID: adyenSvcID.String(), ServiceVersionID: adyenVerID.String(), EndpointID: adyenEpID.String()},
		{Service: "internal_ledger", Operation: "postEntry", ServiceID: ledgerSvcID.String(), ServiceVersionID: ledgerVerID.String(), EndpointID: ledgerEpID.String()},
	}
	artifact, err := runExecutionCompiler(fixture.ctx, source, pins)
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

	// 1. Verify real OpenAPI export against real PostgreSQL shows all 3 configured services (Option 2).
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
	execReqSchema := openAPITestOperationRequest(t, openapiDoc, "execute")
	wantAllConfigured := []any{"adyen", "internal_ledger", "stripe"}
	if !reflect.DeepEqual(execReqSchema["x-fused-services"], wantAllConfigured) {
		t.Fatalf("real OpenAPI x-fused-services = %#v, want %#v", execReqSchema["x-fused-services"], wantAllConfigured)
	}

	// 2. Mount real HTTP execution & result routes backed by real Postgres + real Node/V8 worker.
	server := newRecoveryLiveServiceServer(t, fixture)
	router := chi.NewRouter()
	MountAppExecutionRoute(router, server)
	MountExecutionResultRoutes(router, server)

	callExecute := func(provider string) capabilityExecutionEnvelope {
		req := httptest.NewRequest(http.MethodPost, "/v1/apps/"+fixture.familyID.String()+"/executions", strings.NewReader(`{"operation":"execute","input":{"provider":"`+provider+`"}}`))
		req.Header.Set("Authorization", "Bearer "+rawToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /executions (%s) status=%d body=%s", provider, rec.Code, rec.Body.String())
		}
		var env capabilityExecutionEnvelope
		recoveryAPIMust(t, json.Unmarshal(rec.Body.Bytes(), &env))
		return env
	}

	// 3. Execute with provider="stripe": must call ONLY stripe + internal_ledger, never adyen.
	stripeEnv := callExecute("stripe")
	if stripeEnv.Status != "succeeded" {
		t.Fatalf("stripe run status=%q err=%+v", stripeEnv.Status, stripeEnv.Error)
	}
	if !reflect.DeepEqual(stripeEnv.CalledServices, []string{"stripe", "internal_ledger"}) {
		t.Fatalf("stripe run calledServices = %v, want [stripe internal_ledger]", stripeEnv.CalledServices)
	}
	if stripeHits.Load() != 1 || ledgerHits.Load() != 1 || adyenHits.Load() != 0 {
		t.Fatalf("unexpected provider hit counts: stripe=%d adyen=%d ledger=%d", stripeHits.Load(), adyenHits.Load(), ledgerHits.Load())
	}

	// 4. Verify GET /v1/apps/{family_id}/executions/{id} recovers calledServices from real Postgres replay evidence.
	getReq := httptest.NewRequest(http.MethodGet, "/v1/apps/"+fixture.familyID.String()+"/executions/"+stripeEnv.ExecutionID.String(), nil)
	getReq.Header.Set("Authorization", "Bearer "+rawToken)
	getReq.Header.Set("X-Execution-Read-Handle", stripeEnv.ReadHandle)
	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /executions/{id} status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var view executionResultView
	recoveryAPIMust(t, json.Unmarshal(getRec.Body.Bytes(), &view))
	if !reflect.DeepEqual(view.CalledServices, []string{"stripe", "internal_ledger"}) {
		t.Fatalf("GET /executions/{id} calledServices = %v, want [stripe internal_ledger]", view.CalledServices)
	}

	// 5. Execute with provider="adyen": must report [adyen internal_ledger].
	adyenEnv := callExecute("adyen")
	if adyenEnv.Status != "succeeded" {
		t.Fatalf("adyen run status=%q err=%+v", adyenEnv.Status, adyenEnv.Error)
	}
	if !reflect.DeepEqual(adyenEnv.CalledServices, []string{"adyen", "internal_ledger"}) {
		t.Fatalf("adyen run calledServices = %v, want [adyen internal_ledger]", adyenEnv.CalledServices)
	}
	t.Logf("E2E OpenSync verified: OpenAPI x-fused-services=%v | run1 calledServices=%v | GET calledServices=%v | run2 calledServices=%v",
		execReqSchema["x-fused-services"], stripeEnv.CalledServices, view.CalledServices, adyenEnv.CalledServices)
}
