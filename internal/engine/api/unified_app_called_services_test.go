package api

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

type appOpenAPIAttachedUnifiedAppFixture struct {
	*appOpenAPIBundleFixture
	bindings     []models.UnifiedAppBinding
	targetBundle *store.UnifiedAppBundle
}

func (f *appOpenAPIAttachedUnifiedAppFixture) ResolveUnifiedAppBindings(context.Context, uuid.UUID, map[string]models.UnifiedAppReference) ([]models.UnifiedAppBinding, error) {
	return f.bindings, nil
}

func (f *appOpenAPIAttachedUnifiedAppFixture) ReadUnifiedAppBindings(_ context.Context, accountID, appID uuid.UUID) ([]models.UnifiedAppBinding, error) {
	if accountID == f.app.AccountID && appID == f.app.AppID {
		return f.bindings, nil
	}
	return nil, nil
}

func (f *appOpenAPIAttachedUnifiedAppFixture) GetUnifiedAppBundle(ctx context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	if f.targetBundle != nil && f.targetBundle.AppID == appID {
		copyBundle := *f.targetBundle
		return &copyBundle, nil
	}
	return f.appOpenAPIBundleFixture.GetUnifiedAppBundle(ctx, appID)
}

func TestAppOpenAPIExportsUnifiedAppServicesAndCalledServicesSchema(t *testing.T) {
	fixture := newAppOpenAPIBundleFixture(t)
	fixture.bundle.Manifest = json.RawMessage(`{
		"schemaVersion":1,
		"inputSchema":{"type":"object","properties":{"amount":{"type":"number"}},"required":["amount"]},
		"outputSchema":{"type":"object","properties":{"payoutId":{"type":"string"}},"required":["payoutId"]},
		"searchable":[],
		"selectedOperations":[
			{"service":"stripe","operation":"createPayout","serviceId":"11111111-1111-4111-8111-111111111111","serviceVersionId":"22222222-2222-4222-8222-222222222222","endpointId":"33333333-3333-4333-8333-333333333333"},
			{"service":"adyen","operation":"submitTransfer","serviceId":"44444444-4444-4444-8444-444444444444","serviceVersionId":"55555555-5555-4555-8555-555555555555","endpointId":"66666666-6666-4666-8666-666666666666"},
			{"service":"stripe","operation":"getPayout","serviceId":"11111111-1111-4111-8111-111111111111","serviceVersionId":"22222222-2222-4222-8222-222222222222","endpointId":"77777777-7777-4777-8777-777777777777"}
		]
	}`)

	document, err := buildAppOpenAPIDocumentWithBundle(context.Background(), fixture, fixture, fixture.app, fixture.family, "")
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatal(err)
	}
	execRequest := openAPITestOperationRequest(t, decoded, "execute")
	rawServices, ok := execRequest["x-fused-services"].([]any)
	if !ok {
		t.Fatalf("expected x-fused-services on execute request schema, got %#v", execRequest["x-fused-services"])
	}
	wantServices := []any{"adyen", "stripe"}
	if !reflect.DeepEqual(rawServices, wantServices) {
		t.Fatalf("x-fused-services = %#v, want %#v", rawServices, wantServices)
	}

	components := decoded["components"].(map[string]any)["schemas"].(map[string]any)
	execResponse := components[openAPIOperationComponentKey("execute")+"Response"].(map[string]any)
	respProps := execResponse["properties"].(map[string]any)
	if _, ok := respProps["calledServices"]; !ok {
		t.Fatalf("expected calledServices in execute response schema, got %#v", respProps)
	}

	// Now verify an SDK consumer attaching that Unified App as `unified_app:payouts`.
	sdkFixture := newAppOpenAPIBundleFixture(t)
	sdkFixture.family.Kind = store.AppKindSDK
	targetAppID := uuid.New()
	targetBundle := &store.UnifiedAppBundle{
		AppID:      targetAppID,
		SourceHash: "sha256:payouts-target",
		BundleJS:   "compiled payouts bundle",
		Manifest:   fixture.bundle.Manifest,
	}
	targetDigest := store.UnifiedAppBundleDigest([]byte(targetBundle.BundleJS))
	binding := models.UnifiedAppBinding{
		Alias:        "payouts",
		Name:         "payouts-app",
		Version:      "1.0.0",
		AppID:        targetAppID,
		AppFamilyID:  uuid.New(),
		SourceHash:   targetBundle.SourceHash,
		BundleDigest: targetDigest,
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"amount":{"type":"number"}}}`),
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"payoutId":{"type":"string"}}}`),
	}
	sdkFixture.app.CapabilityKeys = []string{"unified:" + targetAppID.String() + ":operation:unified_app:payouts"}
	attachedStore := &appOpenAPIAttachedUnifiedAppFixture{
		appOpenAPIBundleFixture: sdkFixture,
		bindings:                []models.UnifiedAppBinding{binding},
		targetBundle:            targetBundle,
	}

	sdkDoc, err := buildStoredAppOpenAPIDocument(context.Background(), attachedStore, attachedStore, attachedStore, sdkFixture.app, sdkFixture.family, "")
	if err != nil {
		t.Fatal(err)
	}
	var sdkDecoded map[string]any
	if err := json.Unmarshal(sdkDoc, &sdkDecoded); err != nil {
		t.Fatal(err)
	}
	attachedReq := openAPITestOperationRequest(t, sdkDecoded, "unified_app:payouts")
	attachedServices, ok := attachedReq["x-fused-services"].([]any)
	if !ok || !reflect.DeepEqual(attachedServices, wantServices) {
		t.Fatalf("attached unified_app:payouts x-fused-services = %#v, want %#v", attachedReq["x-fused-services"], wantServices)
	}
}

func TestUnifiedAppCalledServicesTracksOnlyInvokedAdmittedServices(t *testing.T) {
	bindings := map[string]sandbox.ExactOperationBinding{
		executionOperationKey("stripe", "createPayout"): {EndpointName: "createPayout"},
		executionOperationKey("adyen", "submitPayout"):  {EndpointName: "submitPayout"},
		executionOperationKey("ledger", "postEntry"):    {EndpointName: "postEntry"},
	}
	host := &executionCapabilityHost{bindings: bindings}

	// Unadmitted service calls must fail before recording calledServices.
	if _, err := host.Fetch(context.Background(), json.RawMessage(`{"service":"paypal","operation":"send","input":{}}`)); err == nil {
		t.Fatal("expected unadmitted service call to fail")
	}
	if got := host.calledServiceNames(); len(got) != 0 {
		t.Fatalf("expected no recorded services for unadmitted call, got %v", got)
	}

	// Record dynamic calls to stripe and ledger (while adyen stays uncalled), plus a nested child service.
	host.recordCalledServices("stripe", "ledger", "stripe")
	host.recordCalledServices("wise")
	want := []string{"stripe", "ledger", "wise"}
	if got := host.calledServiceNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calledServiceNames = %v, want %v", got, want)
	}

	// Verify replay extraction filters unadmitted calls, skips snapshots/bridges, and merges nested unifiedApp responses.
	calls := []capabilityReplayCall{
		{Ordinal: 1, Request: json.RawMessage(`{"snapshot":"step1"}`), Completion: 1},
		{Ordinal: 2, Request: json.RawMessage(`{"bridge":"local","input":{}}`), Completion: 2},
		{Ordinal: 3, Request: json.RawMessage(`{"service":"paypal","operation":"send","input":{}}`), Completion: 3},
		{Ordinal: 4, Request: json.RawMessage(`{"service":"stripe","operation":"createPayout","input":{}}`), Completion: 4},
		{Ordinal: 5, Request: json.RawMessage(`{"unifiedApp":"audit_child","input":{}}`), Response: json.RawMessage(`{"status":"succeeded","calledServices":["ledger","stripe"]}`), Completion: 5},
	}
	replayed := extractReplayCalledServices(calls, bindings)
	wantReplayed := []string{"stripe", "ledger"}
	if !reflect.DeepEqual(replayed, wantReplayed) {
		t.Fatalf("extractReplayCalledServices = %v, want %v", replayed, wantReplayed)
	}
}
