package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

type appOpenAPIBundleFixture struct {
	*appOpenAPITestStore
	bundle *store.UnifiedAppBundle
}

// CreateUnifiedAppBundle is unavailable because schema export reads only immutable bundle state.
func (fixture *appOpenAPIBundleFixture) CreateUnifiedAppBundle(context.Context, store.UnifiedAppBundle) error {
	return errors.New("bundle fixture is read only")
}

// GetUnifiedAppBundle returns only the exact fixture version's persisted artifact.
func (fixture *appOpenAPIBundleFixture) GetUnifiedAppBundle(_ context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	// Another version must never receive the fixture's authored schema.
	if fixture.bundle == nil || fixture.bundle.AppID != appID {
		return nil, store.ErrUnifiedAppBundleNotFound
	}
	copy := *fixture.bundle
	return &copy, nil
}

// newAppOpenAPIBundleFixture models a planned version with one authored function export
// whose private underlying operation (createIssue) must not leak into OpenAPI.
func newAppOpenAPIBundleFixture(t *testing.T) *appOpenAPIBundleFixture {
	t.Helper()
	base, _ := newAppOpenAPIFixture(t)
	manifest := makeTestManifestV2(t, testManifestV2Options{
		Name:       "openapi-app",
		Version:    "1.0.0",
		ExportPath: "execute",
		EntryID:    "entry_execute",
		Input:      map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []string{"name"}},
		Output:     map[string]any{"type": "object", "properties": map[string]any{"greeting": map[string]any{"type": "string"}}, "required": []string{"greeting"}},
		Operations: []ManifestV2OperationPin{{
			ID:               "op_create_issue",
			ServiceLocalID:   "svc_issues",
			Service:          "issues",
			Operation:        "createIssue",
			ServiceID:        "11111111-1111-4111-8111-111111111111",
			ServiceVersionID: "22222222-2222-4222-8222-222222222222",
			EndpointID:       "33333333-3333-4333-8333-333333333333",
		}},
	})
	bundle := &store.UnifiedAppBundle{
		AppID: base.app.AppID, SourceHash: "sha256:authored-source", BundleJS: "compiled script",
		Manifest: manifest,
	}
	base.app.SourceHash = bundle.SourceHash
	base.app.BundleDigest = store.UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	base.family.Kind = store.AppKindUnifiedApp
	return &appOpenAPIBundleFixture{appOpenAPITestStore: base, bundle: bundle}
}

// TestAppOpenAPIExportsPublicSurfaceOnly verifies Unified Apps export strictly their
// Manifest v2 public exports with appFamilyId and omit private app.Selections operations.
func TestAppOpenAPIExportsPublicSurfaceOnly(t *testing.T) {
	fixture := newAppOpenAPIBundleFixture(t)
	document, err := buildAppOpenAPIDocumentWithBundle(context.Background(), fixture, fixture, fixture.app, fixture.family, "")
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatal(err)
	}
	// The exported function must retain typed input/output without selector or pagination controls.
	request := openAPITestOperationRequest(t, decoded, "execute")
	props := request["properties"].(map[string]any)
	input := props["input"].(map[string]any)
	if _, ok := input["properties"].(map[string]any)["name"]; !ok {
		t.Fatal("authored input schema is missing name")
	}
	if _, hasSelector := props["selector"]; hasSelector {
		t.Fatal("function export must not expose selector")
	}
	if _, hasPagination := props["pagination"]; hasPagination {
		t.Fatal("function export must not expose pagination")
	}
	components := decoded["components"].(map[string]any)["schemas"].(map[string]any)
	security := decoded["components"].(map[string]any)["securitySchemes"].(map[string]any)
	// The distinct app kind must not claim to issue SDK tokens.
	if _, ok := security["UnifiedAppToken"]; !ok {
		t.Fatal("Unified App bearer scheme is unavailable")
	}
	response := components[openAPIOperationComponentKey("execute")+"Response"].(map[string]any)
	respProps := response["properties"].(map[string]any)
	// Response uses v2 envelope with operation const and appFamilyId, never internal appId or data.
	if _, ok := respProps["appFamilyId"]; !ok {
		t.Fatal("v2 response schema is missing appFamilyId")
	}
	if _, ok := respProps["appId"]; ok {
		t.Fatal("v2 response schema must not expose internal appId")
	}
	if opConst, _ := respProps["operation"].(map[string]any)["const"].(string); opConst != "execute" {
		t.Fatalf("v2 response schema operation.const = %q, want execute", opConst)
	}
	output := respProps["output"].(map[string]any)
	if _, ok := output["properties"].(map[string]any)["greeting"]; !ok {
		t.Fatal("authored output schema is missing greeting")
	}
	if _, ok := respProps["data"]; ok {
		t.Fatal("authored response schema exposes stored search data")
	}
	// Private raw operation createIssue must NOT leak into the Unified App OpenAPI document.
	if _, leaked := components[openAPIOperationComponentKey("createIssue")+"Request"]; leaked {
		t.Fatal("private operation createIssue leaked into Unified App OpenAPI export")
	}
	// x-fused-public-operations lists exactly the public exports.
	pubOps, ok := decoded["x-fused-public-operations"].([]any)
	if !ok || len(pubOps) != 1 || pubOps[0] != "execute" {
		t.Fatalf("x-fused-public-operations = %#v, want [execute]", decoded["x-fused-public-operations"])
	}
	if decoded["x-fused-operation-count"] != float64(1) {
		t.Fatalf("x-fused-operation-count = %#v, want 1", decoded["x-fused-operation-count"])
	}
}

// TestAppOpenAPIExportsFilteredExecute keeps a bound app's private operations out of filtered exports.
func TestAppOpenAPIExportsFilteredExecute(t *testing.T) {
	fixture := newAppOpenAPIBundleFixture(t)
	document, err := buildAppOpenAPIDocumentWithBundle(context.Background(), fixture, fixture, fixture.app, fixture.family, "execute")
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatal(err)
	}
	openAPITestOperationRequest(t, decoded, "execute")
	// Function-only filtered exports must not query raw provider endpoints at all.
	if len(fixture.queryNames) != 0 || decoded["x-fused-operation-count"] != float64(1) {
		t.Fatalf("filtered export query=%#v count=%#v", fixture.queryNames, decoded["x-fused-operation-count"])
	}
}

// TestSDKOpenAPIExcludesAuthoredExecute preserves the SDK's raw-only export when a fixture has bundle bytes.
func TestSDKOpenAPIExcludesAuthoredExecute(t *testing.T) {
	fixture := newAppOpenAPIBundleFixture(t)
	fixture.family.Kind = store.AppKindSDK
	document, err := buildAppOpenAPIDocumentWithBundle(context.Background(), fixture, fixture, fixture.app, fixture.family, "")
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatal(err)
	}
	components := decoded["components"].(map[string]any)["schemas"].(map[string]any)
	// Only the selected physical SDK operation remains in the generated contract.
	if _, exists := components[openAPIOperationComponentKey("execute")+"Request"]; exists {
		t.Fatal("SDK export acquired authored execute")
	}
	openAPITestOperationRequest(t, decoded, "createIssue")
}
