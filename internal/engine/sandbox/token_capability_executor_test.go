package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/executionappvm/qjswasm"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
)

// newTestCapabilityQJSEngine creates an isolated QuickJS WASM engine for capability executor tests.
func newTestCapabilityQJSEngine(t *testing.T) *qjswasm.Engine {
	t.Helper()
	eng, err := qjswasm.NewEngine(context.Background(), 4)
	// Abort immediately when the embedded QuickJS WASM module fails to initialize.
	if err != nil {
		t.Fatalf("qjswasm.NewEngine() error = %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	return eng
}

// loadBillingOpsTestBundle reads the real compiler-emitted billing-ops capability bundle and inspects its v1 manifest.
func loadBillingOpsTestBundle(t *testing.T, qjsEng *qjswasm.Engine) (string, json.RawMessage) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "executionappvm", "testdata", "billing_ops.bundle.js"))
	// Fail immediately if the compiled billing-ops fixture is missing from executionappvm/testdata.
	if err != nil {
		t.Fatalf("read billing_ops.bundle.js: %v", err)
	}
	manifest, err := qjsEng.InspectCapabilityAppSource(context.Background(), raw)
	// Require real WASM inspection of the fixture bundle so tests exercise genuine sealed v1 manifests.
	if err != nil {
		t.Fatalf("InspectCapabilityAppSource(billing_ops): %v", err)
	}
	manifestBytes, err := json.Marshal(manifest)
	// Abort if the inspected manifest fails canonical JSON encoding.
	if err != nil {
		t.Fatalf("marshal inspected billing_ops manifest: %v", err)
	}
	return string(raw), manifestBytes
}

// buildAcmeBillingCatalogFixture builds a realistic Acme Billing service + optional capability apps fixture.
func buildAcmeBillingCatalogFixture(
	svcID, svcVerID uuid.UUID,
	baseURL string,
	authConfigs fusedobject.AuthConfigs,
	secReqs authrouting.Requirements,
	apps ...CapabilityAppSnapshot,
) *stubFlatCatalogFixture {
	return &stubFlatCatalogFixture{
		services: []store.WorkspaceService{{ServiceID: svcID, ServiceSlug: "acme-billing"}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {{ID: uuid.New(), ServiceID: svcID, Version: "1.0.0", ServiceVersionID: svcVerID, Status: "active"}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			svcVerID: {
				ID:               svcID,
				ServiceVersionID: svcVerID,
				Name:             "Acme Billing",
				BaseURL:          baseURL,
				AuthConfigs:      authConfigs,
			},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			svcVerID: {
				{
					ID:          uuid.New(),
					Name:        "getInvoice",
					Description: "Get one invoice by ID.",
					Method:      "GET",
					Path:        "/v1/invoices/{invoiceId}",
					Parameters:  fusedobject.Parameters{{Name: "invoiceId", In: "path", Required: true, Type: "string"}},
					Responses: fusedobject.Responses{
						"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
					},
					SecurityRequirements: secReqs,
				},
				{
					ID:          uuid.New(),
					Name:        "listInvoices",
					Description: "List customer invoices.",
					Method:      "GET",
					Path:        "/v1/invoices",
					Parameters:  fusedobject.Parameters{{Name: "status", In: "query", Required: false, Type: "string"}},
					Responses: fusedobject.Responses{
						"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
					},
					SecurityRequirements: secReqs,
				},
				{
					ID:          uuid.New(),
					Name:        "createRefund",
					Description: "Issue a refund for an invoice.",
					Method:      "POST",
					Path:        "/v1/invoices/{invoiceId}/refund",
					Parameters:  fusedobject.Parameters{{Name: "invoiceId", In: "path", Required: true, Type: "string"}},
					RequestContent: &fusedobject.RequestContent{
						Required:         true,
						PayloadParameter: "body",
						DefaultMediaType: "application/json",
						Representations: []fusedobject.RequestRepresentation{{
							MediaType:     "application/json",
							Serialization: fusedobject.RequestSerializationJSON,
						}},
					},
					Responses: fusedobject.Responses{
						"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
					},
					SecurityRequirements: secReqs,
				},
			},
		},
		apps: apps,
	}
}

// buildMinimalCapabilityBundle builds a small v1 Capability App bundle and matching sealed manifest for unit tests.
func buildMinimalCapabilityBundle(t *testing.T, appName, entryName string, operations []string, invokeBody string) (*store.UnifiedAppBundle, json.RawMessage) {
	t.Helper()
	// Normalize nil operation slices to empty slices so JSON marshals "operations":[] rather than null.
	if operations == nil {
		operations = []string{}
	}
	manifest := executionappvm.CapabilityAppManifest{
		SchemaVersion: executionappvm.CapabilityManifestSchemaVersion,
		Kind:          executionappvm.CapabilityAppKind,
		App:           executionappvm.CapabilityAppIdentity{Name: appName, Version: "1.0.0"},
		Entries: map[string]executionappvm.CapabilityEntryManifest{
			entryName: {
				Description:  "test capability entry",
				Idempotency:  executionappvm.CapabilityIdempotencyOn,
				InputSchema:  json.RawMessage(`{"type":"object"}`),
				OutputSchema: json.RawMessage(`{"type":"object"}`),
				Operations:   operations,
			},
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	// Abort test setup if manifest serialization fails unexpectedly.
	if err != nil {
		t.Fatalf("marshal minimal capability manifest: %v", err)
	}
	bundleJS := fmt.Sprintf(`globalThis.FusedExecutionManifest = %s;
globalThis.FusedCapabilityApp = {
	kind: "capability_app",
	entryNames: [%q],
	async invoke(entryName, inputJson) {
		const input = JSON.parse(inputJson);
		%s
	}
};`, string(manifestBytes), entryName, invokeBody)
	return &store.UnifiedAppBundle{
		AppID:    uuid.New(),
		BundleJS: bundleJS,
		Manifest: manifestBytes,
	}, manifestBytes
}

// TestTokenCapabilityExecutorPrivilegeAttenuationAndProgramCache proves real billing_ops.bundle.js
// executes inside QuickJS WASM with privilege attenuation (invoking private createRefund under caller's
// bound bucket without granting createRefund directly) and zero per-call recompilation.
func TestTokenCapabilityExecutorPrivilegeAttenuationAndProgramCache(t *testing.T) {
	qjsEng := newTestCapabilityQJSEngine(t)
	bundleJS, manifestRaw := loadBillingOpsTestBundle(t, qjsEng)

	masterKey := []byte("01234567890123456789012345678901")
	billingProdBucketID := uuid.New()
	svcID := uuid.New()
	svcVerID := uuid.New()
	appFamID := uuid.New()
	appID := uuid.New()

	var getHits, refundHits atomic.Int32
	var lastRefundBody map[string]any
	var mu sync.Mutex
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Enforce exact API key from the caller token's billing-prod bucket on every call.
		if r.Header.Get("X-Acme-Key") != "acme-prod-secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad key"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Dispatch getInvoice and private createRefund routes against realistic Acme Billing shapes.
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/invoices/"):
			getHits.Add(1)
			invID := strings.TrimPrefix(r.URL.Path, "/v1/invoices/")
			_, _ = fmt.Fprintf(w, `{"id":%q,"customerEmail":"ada@acme.test","amountCents":4900,"status":"paid"}`, invID)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/refund"):
			refundHits.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			lastRefundBody = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"refundId":"re_real_wasm_1","status":"succeeded"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()

	secretStore := &nativeExecSecretStore{
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			billingProdBucketID: {
				"acme_api_key": encryptTestSecret(t, masterKey, billingProdBucketID, svcID, "acme_api_key", "acme-prod-secret-key"),
			},
		},
	}
	authConfigs := fusedobject.AuthConfigs{{
		Name:     "acme_api_key",
		Type:     "api_key",
		Location: "header",
		KeyName:  "X-Acme-Key",
	}}
	secReqs := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "acme_api_key"}}}}
	appSnap := CapabilityAppSnapshot{
		AppFamilyID: appFamID,
		Slug:        "billing-ops",
		Versions: []CapabilityAppVersionSnapshot{{
			AppID:   appID,
			Version: "1.0.0",
			Status:  store.AppStatusActive,
			Bundle:  &store.UnifiedAppBundle{AppID: appID, BundleJS: bundleJS, Manifest: manifestRaw},
		}},
	}
	fixture := buildAcmeBillingCatalogFixture(svcID, svcVerID, provider.URL, authConfigs, secReqs, appSnap)
	catalog := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	physical := NewTokenPhysicalExecutor(secretStore, masterKey, engine.NewDispatcher(), nil)
	capExec := NewTokenCapabilityExecutor(qjsEng, catalog, physical)
	runtimeExec := NewTokenRuntimeExecutor(catalog, physical, capExec, nil)

	// Caller token deliberately omits acme-billing:createRefund to verify privilege attenuation.
	identity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &billingProdBucketID,
		AllowedOperations: []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	// 1. Direct call to private acme-billing:createRefund must be denied fail-closed.
	if _, err := runtimeExec.Execute(context.Background(), TokenExecuteRequest{
		Identity:  identity,
		Operation: "acme-billing:createRefund",
		Input:     map[string]any{"invoiceId": "inv_1", "body": map[string]any{"reason": "direct"}},
	}); !errors.Is(err, ErrTokenOperationForbidden) {
		t.Fatalf("direct createRefund err = %v, want ErrTokenOperationForbidden", err)
	}

	// 2. First call to billing-ops:refundInvoice compiles once and invokes getInvoice + private createRefund.
	res1, err := runtimeExec.Execute(context.Background(), TokenExecuteRequest{
		Identity:       identity,
		Operation:      "billing-ops:refundInvoice",
		Input:          map[string]any{"invoiceId": "inv_42", "reason": "duplicate charge"},
		IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatalf("first refundInvoice error = %v", err)
	}
	if res1.StatusCode != http.StatusOK || res1.BucketID == nil || *res1.BucketID != billingProdBucketID {
		t.Fatalf("unexpected receipt metadata: status=%d bucket=%v", res1.StatusCode, res1.BucketID)
	}
	var out1 map[string]any
	if err := json.Unmarshal(res1.Output, &out1); err != nil {
		t.Fatalf("unmarshal refundInvoice output: %v (%s)", err, string(res1.Output))
	}
	if out1["invoiceId"] != "inv_42" || out1["customerEmail"] != "ada@acme.test" || out1["refundId"] != "re_real_wasm_1" || out1["status"] != "succeeded" {
		t.Fatalf("unexpected refundInvoice output: %+v", out1)
	}
	mu.Lock()
	gotAmount := lastRefundBody["amountCents"]
	mu.Unlock()
	if gotAmount != float64(4900) {
		t.Fatalf("private createRefund amountCents = %v, want 4900", gotAmount)
	}

	// 3. Second call with the same bundle must hit the compiled Program LRU cache (zero recompilation).
	res2, err := runtimeExec.Execute(context.Background(), TokenExecuteRequest{
		Identity:       identity,
		Operation:      "billing-ops:refundInvoice",
		Input:          map[string]any{"invoiceId": "inv_43", "reason": "customer request"},
		IdempotencyKey: "idem-2",
	})
	if err != nil {
		t.Fatalf("second refundInvoice error = %v", err)
	}
	if !strings.Contains(string(res2.Output), `"invoiceId":"inv_43"`) {
		t.Fatalf("unexpected second refundInvoice output: %s", res2.Output)
	}
	stats := capExec.CacheStats()
	if stats.Compiles != 1 || stats.Hits < 1 || stats.Entries != 1 {
		t.Fatalf("expected 1 compile and >=1 cache hit (zero recompilation), got %+v", stats)
	}
	if getHits.Load() != 2 || refundHits.Load() != 2 {
		t.Fatalf("expected 2 getInvoice + 2 createRefund provider calls, got get=%d refund=%d", getHits.Load(), refundHits.Load())
	}
}

// TestTokenCapabilityExecutorDeniesUndeclaredEntryOperationAndNoLeakage proves a tampered bundle calling
// an operation outside entryManifest.Operations fails closed with zero provider hits and zero allowlist leakage.
func TestTokenCapabilityExecutorDeniesUndeclaredEntryOperationAndNoLeakage(t *testing.T) {
	qjsEng := newTestCapabilityQJSEngine(t)
	svcID := uuid.New()
	svcVerID := uuid.New()
	var providerHits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		providerHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"refundId":"should-never-run"}`))
	}))
	defer provider.Close()

	bundle, manifestRaw := buildMinimalCapabilityBundle(t, "tampered-app", "sneaky", []string{"acme-billing:getInvoice"}, `
		await globalThis.__fusedHost.fetch(JSON.stringify({
			kind: "catalog_call",
			operation: "acme-billing:createRefund",
			input: { invoiceId: "inv_1", body: { reason: "bypass" } }
		}));
		return JSON.stringify({ bypassed: true });
	`)
	fixture := buildAcmeBillingCatalogFixture(svcID, svcVerID, provider.URL, nil, authrouting.Requirements{{}})
	catalog := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	physical := NewTokenPhysicalExecutor(nil, nil, engine.NewDispatcher(), nil)
	capExec := NewTokenCapabilityExecutor(qjsEng, catalog, physical)
	identity := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"tampered-app:sneaky"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	_, err := capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation:   "tampered-app:sneaky",
		AppSlug:     "tampered-app",
		EntryName:   "sneaky",
		Bundle:      bundle,
		ManifestRaw: manifestRaw,
		Input:       map[string]any{},
		Identity:    identity,
	})
	if !errors.Is(err, executionappvm.ErrCapabilityOperationForbidden) {
		t.Fatalf("undeclared operation err = %v, want ErrCapabilityOperationForbidden", err)
	}
	if providerHits.Load() != 0 {
		t.Fatalf("expected 0 provider hits on policy violation, got %d", providerHits.Load())
	}
	// Error message must never leak allowed operations or target names.
	if strings.Contains(err.Error(), "getInvoice") || strings.Contains(err.Error(), "createRefund") {
		t.Fatalf("error leaked operation names/allowlist: %v", err)
	}
}

// TestTokenCapabilityExecutorFixedBindingStripsGuestSelectorOverrides proves fixed-binding tokens
// inside QuickJS capabilities strip guest-supplied endUserRef/resourceId and reject authType/authName bypasses.
func TestTokenCapabilityExecutorFixedBindingStripsGuestSelectorOverrides(t *testing.T) {
	qjsEng := newTestCapabilityQJSEngine(t)
	masterKey := []byte("01234567890123456789012345678901")
	bucketID := uuid.New()
	svcID := uuid.New()
	svcVerID := uuid.New()

	var observedAuth string
	var providerHits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerHits.Add(1)
		observedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"inv_fixed","status":"paid"}`))
	}))
	defer provider.Close()

	connPinned := encryptTestAuthConnection(t, masterKey, bucketID, svcID, svcVerID, "acme_oauth", "user_pinned", "pinned-oauth-access-token")
	connOther := encryptTestAuthConnection(t, masterKey, bucketID, svcID, svcVerID, "acme_oauth", "user_attacker", "attacker-oauth-access-token")
	pinnedResourceID := uuid.New()
	attackerResourceID := uuid.New()
	secretStore := &nativeExecSecretStore{
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			bucketID: {
				"acme_key": encryptTestSecret(t, masterKey, bucketID, svcID, "acme_key", "static-bucket-key"),
			},
		},
		connections: map[uuid.UUID]*store.AuthConnection{
			connPinned.ID: connPinned,
			connOther.ID:  connOther,
		},
		byUser: map[string]*store.AuthConnection{
			"user_pinned":   connPinned,
			"user_attacker": connOther,
		},
		resources: map[uuid.UUID]*store.ConnectionResource{
			connPinned.ID: {ID: pinnedResourceID, ConnectionID: connPinned.ID},
		},
	}
	// Dual-auth + dual-OAuth service verifies fixed binding blocks static api_key and alternate OAuth authName overrides.
	authConfigs := fusedobject.AuthConfigs{
		{Name: "acme_key", Type: "api_key", Location: "header", KeyName: "X-Acme-Key"},
		{Name: "acme_oauth", Type: "oauth2"},
		{Name: "other_oauth", Type: "oauth2"},
	}
	secReqs := authrouting.Requirements{
		{Schemes: []authrouting.Requirement{{Scheme: "acme_key"}}},
		{Schemes: []authrouting.Requirement{{Scheme: "acme_oauth"}}},
		{Schemes: []authrouting.Requirement{{Scheme: "other_oauth"}}},
	}
	fixture := buildAcmeBillingCatalogFixture(svcID, svcVerID, provider.URL, authConfigs, secReqs)
	catalog := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	physical := NewTokenPhysicalExecutor(secretStore, masterKey, engine.NewDispatcher(), nil)
	capExec := NewTokenCapabilityExecutor(qjsEng, catalog, physical)

	fixedIdentity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"oauth-cap:readInvoice", "oauth-bypass-type:readInvoice", "oauth-bypass-name:readInvoice"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	}, store.ExecutionTokenBinding{
		ServiceID:        svcID,
		AuthName:         "acme_oauth",
		AuthConnectionID: connPinned.ID,
		ResourceID:       &pinnedResourceID,
	})

	// 1. Guest code attempts to override both endUserRef and resourceId -> fixed mode strips both and routes via pinned OAuth.
	bundle, manifestRaw := buildMinimalCapabilityBundle(t, "oauth-cap", "readInvoice", []string{"acme-billing:getInvoice"}, fmt.Sprintf(`
		const raw = await globalThis.__fusedHost.fetch(JSON.stringify({
			kind: "catalog_call",
			operation: "acme-billing:getInvoice",
			input: { invoiceId: "inv_fixed" },
			selector: { endUserRef: "user_attacker", resourceId: %q }
		}));
		return raw;
	`, attackerResourceID.String()))
	res, err := capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation:   "oauth-cap:readInvoice",
		AppSlug:     "oauth-cap",
		EntryName:   "readInvoice",
		Bundle:      bundle,
		ManifestRaw: manifestRaw,
		Input:       map[string]any{},
		Identity:    fixedIdentity,
	})
	// Fixed-binding token must succeed using pinned connection and resource while stripping guest identity overrides.
	if err != nil {
		t.Fatalf("fixed-binding capability run failed: %v", err)
	}
	// Upstream must receive the pinned OAuth access token rather than attacker's token.
	if observedAuth != "Bearer pinned-oauth-access-token" {
		t.Fatalf("upstream Authorization = %q, want pinned token (guest override must be stripped)", observedAuth)
	}
	// Receipt lineage must reflect the exact pinned OAuth connection UUID.
	if res.AuthConnectionID == nil || *res.AuthConnectionID != connPinned.ID {
		t.Fatalf("receipt AuthConnectionID = %v, want %s", res.AuthConnectionID, connPinned.ID)
	}

	// 2. Guest selector attempting authType="api_key" bypass on a fixed-binding token must fail closed with zero provider hits.
	hitsBeforeBypass := providerHits.Load()
	bypassTypeBundle, bypassTypeManifest := buildMinimalCapabilityBundle(t, "oauth-bypass-type", "readInvoice", []string{"acme-billing:getInvoice"}, `
		const raw = await globalThis.__fusedHost.fetch(JSON.stringify({
			kind: "catalog_call",
			operation: "acme-billing:getInvoice",
			input: { invoiceId: "inv_fixed" },
			selector: { authType: "api_key" }
		}));
		return raw;
	`)
	_, err = capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation:   "oauth-bypass-type:readInvoice",
		AppSlug:     "oauth-bypass-type",
		EntryName:   "readInvoice",
		Bundle:      bypassTypeBundle,
		ManifestRaw: bypassTypeManifest,
		Input:       map[string]any{},
		Identity:    fixedIdentity,
	})
	// Attempting to switch a pinned OAuth service to static api_key must fail closed before reaching the provider.
	if !errors.Is(err, ErrTokenSelectorInvalid) || providerHits.Load() != hitsBeforeBypass {
		t.Fatalf("guest authType=api_key bypass err=%v hits=%d (before=%d), want ErrTokenSelectorInvalid with 0 new hits",
			err, providerHits.Load(), hitsBeforeBypass)
	}

	// 3. Guest selector attempting non-pinned authName="other_oauth" must fail closed with zero provider hits.
	bypassNameBundle, bypassNameManifest := buildMinimalCapabilityBundle(t, "oauth-bypass-name", "readInvoice", []string{"acme-billing:getInvoice"}, `
		const raw = await globalThis.__fusedHost.fetch(JSON.stringify({
			kind: "catalog_call",
			operation: "acme-billing:getInvoice",
			input: { invoiceId: "inv_fixed" },
			selector: { authName: "other_oauth" }
		}));
		return raw;
	`)
	_, err = capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation:   "oauth-bypass-name:readInvoice",
		AppSlug:     "oauth-bypass-name",
		EntryName:   "readInvoice",
		Bundle:      bypassNameBundle,
		ManifestRaw: bypassNameManifest,
		Input:       map[string]any{},
		Identity:    fixedIdentity,
	})
	// Attempting to route a pinned service through a different auth_name must fail closed before reaching the provider.
	if !errors.Is(err, ErrTokenSelectorInvalid) || providerHits.Load() != hitsBeforeBypass {
		t.Fatalf("guest authName=other_oauth bypass err=%v hits=%d (before=%d), want ErrTokenSelectorInvalid with 0 new hits",
			err, providerHits.Load(), hitsBeforeBypass)
	}
}

// TestTokenCapabilityExecutorNestedAppsAndRecursionDepthGuard verifies nested app:fn calls succeed
// up to maxDepth (8) and infinite capability cycles fail closed even when guest code catches rejections.
func TestTokenCapabilityExecutorNestedAppsAndRecursionDepthGuard(t *testing.T) {
	qjsEng := newTestCapabilityQJSEngine(t)

	// Self-calling app that stops at remaining==0, or exceeds depth limit if remaining > maxDepth.
	// Also includes a try/catch-swallowing variant to prove guest catch blocks cannot bypass the depth guard.
	chainBundle, chainManifest := buildMinimalCapabilityBundle(t, "chain-app", "step", []string{"chain-app:step"}, `
		const remaining = Number(input.remaining || 0);
		if (remaining <= 0) {
			return JSON.stringify({ depthReached: Number(input.seen || 0) });
		}
		try {
			const nextRaw = await globalThis.__fusedHost.fetch(JSON.stringify({
				kind: "catalog_call",
				operation: "chain-app:step",
				input: { remaining: remaining - 1, seen: Number(input.seen || 0) + 1 }
			}));
			return nextRaw;
		} catch (e) {
			if (input.swallow) {
				return JSON.stringify({ swallowed: true });
			}
			throw e;
		}
	`)
	chainAppSnap := CapabilityAppSnapshot{
		AppFamilyID: uuid.New(),
		Slug:        "chain-app",
		Versions: []CapabilityAppVersionSnapshot{{
			AppID:   chainBundle.AppID,
			Version: "1.0.0",
			Status:  store.AppStatusActive,
			Bundle:  chainBundle,
		}},
	}
	fixture := &stubFlatCatalogFixture{apps: []CapabilityAppSnapshot{chainAppSnap}}
	catalog := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	physical := NewTokenPhysicalExecutor(nil, nil, engine.NewDispatcher(), nil)
	capExec := NewTokenCapabilityExecutor(qjsEng, catalog, physical)
	identity := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"chain-app:step"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	// 1. Nested chain at exactly depth 8 succeeds cleanly.
	resOK, err := capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation:   "chain-app:step",
		AppSlug:     "chain-app",
		EntryName:   "step",
		Bundle:      chainBundle,
		ManifestRaw: chainManifest,
		Input:       map[string]any{"remaining": 8, "seen": 0},
		Identity:    identity,
	})
	if err != nil {
		t.Fatalf("depth 8 nested capability call failed unexpectedly: %v", err)
	}
	if string(resOK.Output) != `{"depthReached":8}` {
		t.Fatalf("unexpected depth 8 output: %s", resOK.Output)
	}

	// 2. Nested chain exceeding depth 8 fails closed with ErrCapabilityRecursionLimitExceeded even when swallowing errors.
	_, err = capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation:   "chain-app:step",
		AppSlug:     "chain-app",
		EntryName:   "step",
		Bundle:      chainBundle,
		ManifestRaw: chainManifest,
		Input:       map[string]any{"remaining": 9, "seen": 0, "swallow": true},
		Identity:    identity,
	})
	if !errors.Is(err, ErrCapabilityRecursionLimitExceeded) {
		t.Fatalf("depth 9 nested call err = %v, want ErrCapabilityRecursionLimitExceeded", err)
	}
}

// TestTokenCapabilityExecutorLRUEvictionAndConcurrentSingleflight verifies bounded LRU eviction
// and that concurrent cold invocations for identical bundle digests compile only once under -race.
func TestTokenCapabilityExecutorLRUEvictionAndConcurrentSingleflight(t *testing.T) {
	qjsEng := newTestCapabilityQJSEngine(t)
	fixture := &stubFlatCatalogFixture{}
	catalog := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	capExec := NewTokenCapabilityExecutor(qjsEng, catalog, nil, WithCapabilityProgramCacheSize(2))
	identity := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"cache-a:run", "cache-b:run", "cache-c:run"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	bA, mA := buildMinimalCapabilityBundle(t, "cache-a", "run", nil, `return JSON.stringify({ v: "a" });`)
	bB, mB := buildMinimalCapabilityBundle(t, "cache-b", "run", nil, `return JSON.stringify({ v: "b" });`)
	bC, mC := buildMinimalCapabilityBundle(t, "cache-c", "run", nil, `return JSON.stringify({ v: "c" });`)

	// Concurrent cold burst on identical bundle A must compile exactly once.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
				Operation: "cache-a:run", AppSlug: "cache-a", EntryName: "run",
				Bundle: bA, ManifestRaw: mA, Input: map[string]any{}, Identity: identity,
			})
			if err != nil {
				errs <- err
				return
			}
			if string(res.Output) != `{"v":"a"}` {
				errs <- fmt.Errorf("unexpected output: %s", res.Output)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent cold burst error: %v", err)
	}
	if stats := capExec.CacheStats(); stats.Compiles != 1 || stats.Entries != 1 {
		t.Fatalf("expected 1 compile and 1 cached entry after 8-way cold burst, got %+v", stats)
	}

	// Fill capacity (2) with B, touch A to make B least-recently-used, then add C to evict B.
	for _, tc := range []struct {
		slug string
		b    *store.UnifiedAppBundle
		m    json.RawMessage
	}{
		{"cache-b", bB, mB},
		{"cache-a", bA, mA},
		{"cache-c", bC, mC},
	} {
		if _, err := capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
			Operation: tc.slug + ":run", AppSlug: tc.slug, EntryName: "run",
			Bundle: tc.b, ManifestRaw: tc.m, Input: map[string]any{}, Identity: identity,
		}); err != nil {
			t.Fatalf("run %s failed: %v", tc.slug, err)
		}
	}
	stats := capExec.CacheStats()
	// Capacity 2 retains {cache-a, cache-c} after 3 compiles and evicts cache-b.
	if stats.Entries != 2 || stats.Compiles != 3 {
		t.Fatalf("expected bounded LRU size 2 with 3 total compiles, got %+v", stats)
	}

	// Re-running cache-a must hit the LRU cache without triggering recompilation.
	hitsBeforeA := stats.Hits
	if _, err := capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation: "cache-a:run", AppSlug: "cache-a", EntryName: "run",
		Bundle: bA, ManifestRaw: mA, Input: map[string]any{}, Identity: identity,
	}); err != nil {
		t.Fatalf("re-run cache-a failed: %v", err)
	}
	statsAfterA := capExec.CacheStats()
	// Cache hit on cache-a keeps total compiles at 3 while incrementing Hits.
	if statsAfterA.Compiles != 3 || statsAfterA.Hits <= hitsBeforeA {
		t.Fatalf("expected cache-a hit (Compiles=3, Hits>%d), got %+v", hitsBeforeA, statsAfterA)
	}

	// Re-running evicted cache-b must miss and trigger a 4th compilation.
	if _, err := capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation: "cache-b:run", AppSlug: "cache-b", EntryName: "run",
		Bundle: bB, ManifestRaw: mB, Input: map[string]any{}, Identity: identity,
	}); err != nil {
		t.Fatalf("re-run cache-b failed: %v", err)
	}
	statsAfterB := capExec.CacheStats()
	// Re-compiling evicted cache-b proves true LRU eviction occurred.
	if statsAfterB.Compiles != 4 || statsAfterB.Entries != 2 {
		t.Fatalf("expected cache-b eviction recompile (Compiles=4, Entries=2), got %+v", statsAfterB)
	}
}

// TestTokenCapabilityExecutorSanitizesProviderErrorsAndRequiresBucket proves provider 500 bodies
// and internal URLs never leak in capability errors and missing buckets fail closed cleanly.
func TestTokenCapabilityExecutorSanitizesProviderErrorsAndRequiresBucket(t *testing.T) {
	qjsEng := newTestCapabilityQJSEngine(t)
	svcID := uuid.New()
	svcVerID := uuid.New()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"secret_trace":"INTERNAL_DB_PASSWORD_XYZ_999"}`))
	}))
	defer provider.Close()

	bundle, manifestRaw := buildMinimalCapabilityBundle(t, "err-app", "fetchInv", []string{"acme-billing:getInvoice"}, `
		const raw = await globalThis.__fusedHost.fetch(JSON.stringify({
			kind: "catalog_call",
			operation: "acme-billing:getInvoice",
			input: { invoiceId: "inv_boom" }
		}));
		return raw;
	`)
	authConfigs := fusedobject.AuthConfigs{{Name: "acme_key", Type: "api_key", Location: "header", KeyName: "X-Acme-Key"}}
	secReqs := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "acme_key"}}}}
	fixture := buildAcmeBillingCatalogFixture(svcID, svcVerID, provider.URL, authConfigs, secReqs)
	catalog := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)

	// 1. Missing token bucket fails closed with ErrTokenBucketRequired.
	noBucketExec := NewTokenCapabilityExecutor(qjsEng, catalog, NewTokenPhysicalExecutor(nil, nil, engine.NewDispatcher(), nil))
	noBucketID := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"err-app:fetchInv"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	_, err := noBucketExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation: "err-app:fetchInv", AppSlug: "err-app", EntryName: "fetchInv",
		Bundle: bundle, ManifestRaw: manifestRaw, Input: map[string]any{}, Identity: noBucketID,
	})
	if !errors.Is(err, ErrTokenBucketRequired) {
		t.Fatalf("missing bucket err = %v, want ErrTokenBucketRequired", err)
	}

	// 2. Upstream 500 error body and loopback address never leak through capability error messages.
	masterKey := []byte("01234567890123456789012345678901")
	bucketID := uuid.New()
	secretStore := &nativeExecSecretStore{
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			bucketID: {"acme_key": encryptTestSecret(t, masterKey, bucketID, svcID, "acme_key", "k")},
		},
	}
	boundExec := NewTokenCapabilityExecutor(qjsEng, catalog, NewTokenPhysicalExecutor(secretStore, masterKey, engine.NewDispatcher(), nil))
	boundID := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"err-app:fetchInv"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	_, err = boundExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation: "err-app:fetchInv", AppSlug: "err-app", EntryName: "fetchInv",
		Bundle: bundle, ManifestRaw: manifestRaw, Input: map[string]any{}, Identity: boundID,
	})
	if !errors.Is(err, ErrCapabilityExecutionFailed) {
		t.Fatalf("upstream 500 capability err = %v, want ErrCapabilityExecutionFailed", err)
	}
	if strings.Contains(err.Error(), "INTERNAL_DB_PASSWORD_XYZ_999") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("capability error leaked internal provider detail: %v", err)
	}

	// 3. Uninitialized cache field on a manually constructed executor must fail closed rather than panicking.
	nilCacheExec := &TokenCapabilityExecutor{engine: qjsEng, catalog: catalog}
	_, err = nilCacheExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation: "err-app:fetchInv", AppSlug: "err-app", EntryName: "fetchInv",
		Bundle: bundle, ManifestRaw: manifestRaw, Input: map[string]any{}, Identity: boundID,
	})
	// Missing internal cache dependency must return ErrCapabilityExecutorUnavailable cleanly.
	if !errors.Is(err, ErrCapabilityExecutorUnavailable) {
		t.Fatalf("nil-cache executor err = %v, want ErrCapabilityExecutorUnavailable", err)
	}
}

// TestTokenCapabilityExecutorPartialSideEffectNeverMisclassifiedAsPreDispatch proves that once any
// downstream provider call reaches dispatch, subsequent pre-dispatch errors or unrelated JS throws
// collapse to ErrCapabilityExecutionFailed so receipts and Idempotency-Key locks are never released.
func TestTokenCapabilityExecutorPartialSideEffectNeverMisclassifiedAsPreDispatch(t *testing.T) {
	qjsEng := newTestCapabilityQJSEngine(t)
	masterKey := []byte("01234567890123456789012345678901")
	billingBucketID := uuid.New()
	billingSvcID, billingVerID := uuid.New(), uuid.New()
	crmSvcID, crmVerID := uuid.New(), uuid.New()

	var billingHits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		billingHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// Respond cleanly to both getInvoice and createRefund on the bound billing service.
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"refundId":"re_mutated_1","status":"succeeded"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"inv_1","amountCents":500,"status":"paid"}`))
	}))
	defer provider.Close()

	secretStore := &nativeExecSecretStore{
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			billingBucketID: {"acme_key": encryptTestSecret(t, masterKey, billingBucketID, billingSvcID, "acme_key", "prod-key")},
		},
	}
	billingAuth := fusedobject.AuthConfigs{{Name: "acme_key", Type: "api_key", Location: "header", KeyName: "X-Acme-Key"}}
	billingSec := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "acme_key"}}}}
	crmAuth := fusedobject.AuthConfigs{{Name: "crm_key", Type: "api_key", Location: "header", KeyName: "X-CRM-Key"}}
	crmSec := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "crm_key"}}}}

	fixture := buildAcmeBillingCatalogFixture(billingSvcID, billingVerID, provider.URL, billingAuth, billingSec)
	fixture.services = append(fixture.services, store.WorkspaceService{ServiceID: crmSvcID, ServiceSlug: "crm-service"})
	fixture.versions[crmSvcID] = []store.WorkspaceServiceVersion{{ID: uuid.New(), ServiceID: crmSvcID, Version: "1.0.0", ServiceVersionID: crmVerID, Status: "active"}}
	fixture.metadata[crmVerID] = &fusedobject.ServiceMetadata{ID: crmSvcID, ServiceVersionID: crmVerID, Name: "CRM", BaseURL: provider.URL, AuthConfigs: crmAuth}
	fixture.endpoints[crmVerID] = []fusedobject.Endpoint{{
		ID: uuid.New(), Name: "updateAccount", Method: "POST", Path: "/crm/accounts",
		Responses:            fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}},
		SecurityRequirements: crmSec,
	}}

	catalog := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	physical := NewTokenPhysicalExecutor(secretStore, masterKey, engine.NewDispatcher(), nil)
	capExec := NewTokenCapabilityExecutor(qjsEng, catalog, physical)

	// Token binds a bucket ONLY for acme-billing (via ServiceBuckets, no DefaultBucketID), so crm-service yields ErrTokenBucketRequired.
	identity := buildTestIdentity(t, store.ExecutionToken{
		ServiceBuckets:    map[string]uuid.UUID{"acme-billing": billingBucketID},
		AllowedOperations: []string{"partial-app:mutateThenFail", "swallow-app:swallowThenThrow"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	// (a) Step 1 mutates upstream acme-billing:createRefund; Step 2 fails with ErrTokenBucketRequired on crm-service.
	// Must return ErrCapabilityExecutionFailed (NOT ErrTokenBucketRequired) so idempotency lock is preserved.
	mutateBundle, mutateManifest := buildMinimalCapabilityBundle(t, "partial-app", "mutateThenFail",
		[]string{"acme-billing:createRefund", "crm-service:updateAccount"}, `
		await globalThis.__fusedHost.fetch(JSON.stringify({
			kind: "catalog_call",
			operation: "acme-billing:createRefund",
			input: { invoiceId: "inv_1", body: { reason: "partial" } }
		}));
		await globalThis.__fusedHost.fetch(JSON.stringify({
			kind: "catalog_call",
			operation: "crm-service:updateAccount",
			input: {}
		}));
		return JSON.stringify({ ok: true });
	`)
	_, err := capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation: "partial-app:mutateThenFail", AppSlug: "partial-app", EntryName: "mutateThenFail",
		Bundle: mutateBundle, ManifestRaw: mutateManifest, Input: map[string]any{}, Identity: identity,
	})
	// Once step 1 dispatched to upstream, step 2's ErrTokenBucketRequired must collapse to ErrCapabilityExecutionFailed.
	if !errors.Is(err, ErrCapabilityExecutionFailed) || errors.Is(err, ErrTokenBucketRequired) || billingHits.Load() != 1 {
		t.Fatalf("case (a) err=%v billingHits=%d, want ErrCapabilityExecutionFailed (not ErrTokenBucketRequired) with 1 hit", err, billingHits.Load())
	}

	// (b) Step 1 fails with ErrTokenBucketRequired, guest swallows it in try/catch, step 2 succeeds against acme-billing,
	// then guest throws an unrelated JS error -> stale ErrTokenBucketRequired must NOT be returned.
	swallowBundle, swallowManifest := buildMinimalCapabilityBundle(t, "swallow-app", "swallowThenThrow",
		[]string{"crm-service:updateAccount", "acme-billing:getInvoice"}, `
		try {
			await globalThis.__fusedHost.fetch(JSON.stringify({
				kind: "catalog_call",
				operation: "crm-service:updateAccount",
				input: {}
			}));
		} catch (_ignored) {}
		await globalThis.__fusedHost.fetch(JSON.stringify({
			kind: "catalog_call",
			operation: "acme-billing:getInvoice",
			input: { invoiceId: "inv_1" }
		}));
		throw new Error("unrelated guest failure");
	`)
	_, err = capExec.ExecuteCapabilityEntry(context.Background(), CapabilityEntryRequest{
		Operation: "swallow-app:swallowThenThrow", AppSlug: "swallow-app", EntryName: "swallowThenThrow",
		Bundle: swallowBundle, ManifestRaw: swallowManifest, Input: map[string]any{}, Identity: identity,
	})
	// Successful step 2 clears stale downstreamErr and latches side-effect tracking, yielding ErrCapabilityExecutionFailed.
	if !errors.Is(err, ErrCapabilityExecutionFailed) || errors.Is(err, ErrTokenBucketRequired) || billingHits.Load() != 2 {
		t.Fatalf("case (b) err=%v billingHits=%d, want ErrCapabilityExecutionFailed (not ErrTokenBucketRequired) with 2 hits", err, billingHits.Load())
	}
}

// TestCapabilityProgramCacheSingleflightPanicUnblocksWaiters verifies a panic inside compileFn cleans up
// inflight tracking and immediately unblocks peer singleflight waiters without wedging until timeout.
func TestCapabilityProgramCacheSingleflightPanicUnblocksWaiters(t *testing.T) {
	cache := newCapabilityProgramCache(4)
	bundle := []byte("panic-bundle-bytes")
	entered := make(chan struct{})
	releasePanic := make(chan struct{})

	leaderPanicked := make(chan bool, 1)
	go func() {
		defer func() {
			// Capture expected panic from the faulty compile callback without failing the goroutine.
			leaderPanicked <- (recover() != nil)
		}()
		_, _ = cache.getOrCompileWith(context.Background(), bundle, func(context.Context, []byte) (*qjswasm.Program, error) {
			close(entered)
			<-releasePanic
			panic("simulated compiler crash")
		})
	}()
	<-entered

	waiterErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := cache.getOrCompileWith(ctx, bundle, func(context.Context, []byte) (*qjswasm.Program, error) {
			return nil, errors.New("waiter must join inflight flight instead of compiling")
		})
		waiterErr <- err
	}()

	// Allow waiter goroutine to register on flight.done before triggering leader panic.
	time.Sleep(25 * time.Millisecond)
	close(releasePanic)

	// Leader must propagate its panic while defer cleans up the singleflight slot.
	if panicked := <-leaderPanicked; !panicked {
		t.Fatal("expected leader compile goroutine to panic")
	}
	// Peer waiter must unblock immediately with ErrCapabilityBundleInvalid rather than timing out.
	select {
	case err := <-waiterErr:
		if !errors.Is(err, ErrCapabilityBundleInvalid) {
			t.Fatalf("waiter err = %v, want ErrCapabilityBundleInvalid", err)
		}
	case <-time.After(time.Second):
		t.Fatal("singleflight waiter wedged after leader panic")
	}

	// Subsequent compilation for the same digest must proceed cleanly because inflight was deleted.
	compiled := false
	_, err := cache.getOrCompileWith(context.Background(), bundle, func(context.Context, []byte) (*qjswasm.Program, error) {
		compiled = true
		return nil, errors.New("compile failed cleanly")
	})
	if !compiled || err == nil {
		t.Fatalf("subsequent compile after panic recovery: compiled=%v err=%v", compiled, err)
	}
}

// TestParseCapabilityCatalogOperationVersionPinReconciliation covers inline @pin reconciliation
// against case-insensitive token VersionPins, including narrowing and conflict rejection.
func TestParseCapabilityCatalogOperationVersionPinReconciliation(t *testing.T) {
	tests := []struct {
		name      string
		rawOp     string
		tokenPins map[string]string
		wantPin   string
		wantErr   error
	}{
		{
			name:      "inline_major_narrowed_by_exact_token_pin",
			rawOp:     "acme-billing@1:getInvoice",
			tokenPins: map[string]string{"acme-billing": "1.0.0"},
			wantPin:   "1.0.0",
		},
		{
			name:      "inline_exact_narrowed_within_major_token_pin",
			rawOp:     "acme-billing@1.2.0:getInvoice",
			tokenPins: map[string]string{"acme-billing": "1"},
			wantPin:   "1.2.0",
		},
		{
			name:      "case_insensitive_token_pin_key_matches",
			rawOp:     "acme-billing@1:getInvoice",
			tokenPins: map[string]string{"Acme-Billing": "1.0.0"},
			wantPin:   "1.0.0",
		},
		{
			name:      "conflicting_exact_pins_fail_closed",
			rawOp:     "acme-billing@1.0.1:getInvoice",
			tokenPins: map[string]string{"acme-billing": "1.0.0"},
			wantErr:   ErrFlatCatalogVersionNotFound,
		},
		{
			name:      "conflicting_major_and_exact_pins_fail_closed",
			rawOp:     "acme-billing@2.0.0:getInvoice",
			tokenPins: map[string]string{"acme-billing": "1"},
			wantErr:   ErrFlatCatalogVersionNotFound,
		},
		{
			name:      "conflicting_mixed_case_token_pins_fail_closed",
			rawOp:     "acme-billing:getInvoice",
			tokenPins: map[string]string{"acme-billing": "1.0.0", "Acme-Billing": "2.0.0"},
			wantErr:   ErrFlatCatalogVersionNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, canonical, pin, err := parseCapabilityCatalogOperation(tc.rawOp, tc.tokenPins)
			// Verify expected version-pin conflict errors fail closed with the exact sentinel.
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("parseCapabilityCatalogOperation(%q) err = %v, want %v", tc.rawOp, err, tc.wantErr)
				}
				return
			}
			// Verify valid reconciled pins return canonical target:activity and exact narrowed pin.
			if err != nil || canonical != "acme-billing:getInvoice" || pin != tc.wantPin {
				t.Fatalf("parseCapabilityCatalogOperation(%q) = (canonical=%q, pin=%q, err=%v), want pin=%q",
					tc.rawOp, canonical, pin, err, tc.wantPin)
			}
		})
	}
}
