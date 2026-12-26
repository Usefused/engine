package api

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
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

// ResolveUnifiedAppBindings returns the fixture's pre-seeded attachments for interface satisfaction.
func (f *appOpenAPIAttachedUnifiedAppFixture) ResolveUnifiedAppBindings(context.Context, uuid.UUID, map[string]models.UnifiedAppReference) ([]models.UnifiedAppBinding, error) {
	return f.bindings, nil
}

// ReadUnifiedAppBindings returns attached Unified App contracts strictly for the fixture consumer app.
func (f *appOpenAPIAttachedUnifiedAppFixture) ReadUnifiedAppBindings(_ context.Context, accountID, appID uuid.UUID) ([]models.UnifiedAppBinding, error) {
	// Return fixture attachments only for the matching account and consumer app version.
	if accountID == f.app.AccountID && appID == f.app.AppID {
		return f.bindings, nil
	}
	return nil, nil
}

// GetUnifiedAppBundle serves the attached target bundle when requested, otherwise delegating to the base fixture.
func (f *appOpenAPIAttachedUnifiedAppFixture) GetUnifiedAppBundle(ctx context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	// Return a copy of the target bundle when appID matches the attached Unified App version.
	if f.targetBundle != nil && f.targetBundle.AppID == appID {
		copyBundle := *f.targetBundle
		return &copyBundle, nil
	}
	return f.appOpenAPIBundleFixture.GetUnifiedAppBundle(ctx, appID)
}

// TestAppOpenAPIExportsUnifiedAppServicesAndCalledServicesSchema verifies that:
//   - Manifest v2 Unified Apps include calledServices in their response schema while keeping private backing services out of public OpenAPI, and
//   - SDK consumers attaching unified_app:<alias> export x-fused-services and calledServices for both Manifest v2 and legacy v1 target bundles.
func TestAppOpenAPIExportsUnifiedAppServicesAndCalledServicesSchema(t *testing.T) {
	v2Manifest := makeTestManifestV2(t, testManifestV2Options{
		Name:       "payouts-app",
		Version:    "1.0.0",
		ExportPath: "payouts.route",
		EntryID:    "entry_route",
		Input:      map[string]any{"type": "object", "properties": map[string]any{"amount": map[string]any{"type": "number"}}, "required": []string{"amount"}},
		Output:     map[string]any{"type": "object", "properties": map[string]any{"payoutId": map[string]any{"type": "string"}}, "required": []string{"payoutId"}},
		Operations: []ManifestV2OperationPin{
			{ID: "op_stripe_create", ServiceLocalID: "svc_stripe", Service: "stripe", Operation: "createPayout", ServiceID: "11111111-1111-4111-8111-111111111111", ServiceVersionID: "22222222-2222-4222-8222-222222222222", EndpointID: "33333333-3333-4333-8333-333333333333"},
			{ID: "op_adyen_submit", ServiceLocalID: "svc_adyen", Service: "adyen", Operation: "submitTransfer", ServiceID: "44444444-4444-4444-8444-444444444444", ServiceVersionID: "55555555-5555-4555-8555-555555555555", EndpointID: "66666666-6666-4666-8666-666666666666"},
			{ID: "op_stripe_get", ServiceLocalID: "svc_stripe", Service: "stripe", Operation: "getPayout", ServiceID: "11111111-1111-4111-8111-111111111111", ServiceVersionID: "22222222-2222-4222-8222-222222222222", EndpointID: "77777777-7777-4777-8777-777777777777"},
		},
	})
	v1Manifest := json.RawMessage(`{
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

	// 1. Verify direct Manifest v2 Unified App OpenAPI preserves public-export isolation and includes calledServices.
	fixture := newAppOpenAPIBundleFixture(t)
	fixture.bundle.Manifest = v2Manifest
	document, err := buildAppOpenAPIDocumentWithBundle(context.Background(), fixture, fixture, fixture.app, fixture.family, "")
	// Abort if direct Manifest v2 OpenAPI document generation fails.
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	// Generated OpenAPI output must decode cleanly as JSON before inspecting schemas.
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatal(err)
	}
	routeRequest := openAPITestOperationRequest(t, decoded, "payouts.route")
	// Manifest v2 public OpenAPI must never expose private internal service dependencies via x-fused-services.
	if _, leaked := routeRequest["x-fused-services"]; leaked {
		t.Fatalf("Manifest v2 Unified App OpenAPI must not leak private services via x-fused-services, got %#v", routeRequest["x-fused-services"])
	}
	lowerDoc := strings.ToLower(string(document))
	for _, privateName := range []string{`"stripe"`, `"adyen"`, "createpayout", "submittransfer"} {
		// Private internal service and operation identifiers must remain absent from the v2 OpenAPI document.
		if strings.Contains(lowerDoc, privateName) {
			t.Fatalf("Manifest v2 Unified App OpenAPI leaked private identifier %s", privateName)
		}
	}
	components := decoded["components"].(map[string]any)["schemas"].(map[string]any)
	routeResponse := components[openAPIOperationComponentKey("payouts.route")+"Response"].(map[string]any)
	respProps := routeResponse["properties"].(map[string]any)
	// Response schema must advertise calledServices matching the runtime execution envelope.
	if _, ok := respProps["calledServices"]; !ok {
		t.Fatalf("expected calledServices in payouts.route response schema, got %#v", respProps)
	}

	// 2. Verify an SDK consumer attaching either a Manifest v2 or legacy v1 Unified App as `unified_app:payouts`.
	wantServices := []any{"adyen", "stripe"}
	for _, tc := range []struct {
		name     string
		manifest json.RawMessage
	}{
		{name: "v2_attached_target", manifest: v2Manifest},
		{name: "v1_attached_target", manifest: v1Manifest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sdkFixture := newAppOpenAPIBundleFixture(t)
			sdkFixture.family.Kind = store.AppKindSDK
			targetAppID := uuid.New()
			targetBundle := &store.UnifiedAppBundle{
				AppID:      targetAppID,
				SourceHash: "sha256:payouts-target-" + tc.name,
				BundleJS:   "compiled payouts bundle",
				Manifest:   tc.manifest,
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
			// Abort if attached SDK OpenAPI document generation fails.
			if err != nil {
				t.Fatal(err)
			}
			var sdkDecoded map[string]any
			// Generated consumer SDK OpenAPI output must decode cleanly as JSON.
			if err := json.Unmarshal(sdkDoc, &sdkDecoded); err != nil {
				t.Fatal(err)
			}
			attachedReq := openAPITestOperationRequest(t, sdkDecoded, "unified_app:payouts")
			attachedServices, ok := attachedReq["x-fused-services"].([]any)
			// Attached SDK operations must expose sorted distinct services for both v2 and v1 targets.
			if !ok || !reflect.DeepEqual(attachedServices, wantServices) {
				t.Fatalf("attached unified_app:payouts x-fused-services = %#v, want %#v", attachedReq["x-fused-services"], wantServices)
			}
			sdkComponents := sdkDecoded["components"].(map[string]any)["schemas"].(map[string]any)
			attachedResp := sdkComponents[openAPIOperationComponentKey("unified_app:payouts")+"Response"].(map[string]any)
			attachedProps := attachedResp["properties"].(map[string]any)
			// Attached operation response schemas must also expose calledServices.
			if _, ok := attachedProps["calledServices"]; !ok {
				t.Fatalf("expected calledServices in attached unified_app:payouts response schema, got %#v", attachedProps)
			}
		})
	}
}

// TestUnifiedAppCalledServicesTracksOnlyInvokedAdmittedServices checks host recording,
// unadmitted-call filtering, and replay reconstruction across legacy and Manifest v2 cross-app calls.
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
	// Failed unadmitted fetches must leave calledServices empty.
	if got := host.calledServiceNames(); len(got) != 0 {
		t.Fatalf("expected no recorded services for unadmitted call, got %v", got)
	}

	// Record dynamic calls to stripe and ledger (while adyen stays uncalled), plus a nested child service.
	host.recordCalledServices("stripe", "ledger", "stripe")
	host.recordCalledServices("wise")
	want := []string{"stripe", "ledger", "wise"}
	// Deduplicated recording must preserve first-invocation order across direct and child services.
	if got := host.calledServiceNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calledServiceNames = %v, want %v", got, want)
	}

	// Verify replay extraction filters unadmitted calls, skips snapshots/bridges, and merges both legacy and v2 useApp child responses.
	calls := []capabilityReplayCall{
		{Ordinal: 1, Request: json.RawMessage(`{"snapshot":"step1"}`), Completion: 1},
		{Ordinal: 2, Request: json.RawMessage(`{"bridge":"local","input":{}}`), Completion: 2},
		{Ordinal: 3, Request: json.RawMessage(`{"service":"paypal","operation":"send","input":{}}`), Completion: 3},
		{Ordinal: 4, Request: json.RawMessage(`{"service":"stripe","operation":"createPayout","input":{}}`), Completion: 4},
		{Ordinal: 5, Request: json.RawMessage(`{"unifiedApp":"audit_child","input":{}}`), Response: json.RawMessage(`{"status":"succeeded","calledServices":["ledger","stripe"]}`), Completion: 5},
		{Ordinal: 6, Request: json.RawMessage(`{"unifiedApp":"directory:lookupOnCall","input":{}}`), Response: json.RawMessage(`{"status":"succeeded","calledServices":["pagerduty"]}`), Completion: 6},
	}
	replayed := extractReplayCalledServices(calls, bindings)
	wantReplayed := []string{"stripe", "ledger", "pagerduty"}
	// Replay extraction must yield only admitted direct services plus child calledServices.
	if !reflect.DeepEqual(replayed, wantReplayed) {
		t.Fatalf("extractReplayCalledServices = %v, want %v", replayed, wantReplayed)
	}
}
