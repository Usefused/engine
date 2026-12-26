package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// makeNativeManifestV2 delegates to makeTestManifestV2 to build a single-native-export v2 fixture.
func makeNativeManifestV2(t *testing.T, exportPath, entryID, opID string, serviceID, versionID, endpointID uuid.UUID, opName string) json.RawMessage {
	t.Helper()
	return makeTestManifestV2(t, testManifestV2Options{
		Name:              "native-app",
		Version:           "1.0.0",
		ExportPath:        exportPath,
		EntryID:           entryID,
		EntryKind:         "native",
		NativeOperationID: opID,
		Operations: []ManifestV2OperationPin{{
			ID:               opID,
			ServiceLocalID:   "svc_jira",
			Service:          "jira",
			Operation:        opName,
			StableKey:        "rest:GET:/jira/" + opName,
			ServiceID:        serviceID.String(),
			ServiceVersionID: versionID.String(),
			EndpointID:       endpointID.String(),
			Protocol:         "rest",
		}},
	})
}

// TestUnifiedAppNativeRESTZeroJSAndEnvelope proves native exports execute purely in Go
// with zero JS/WASM invocations and return the v2 JSON envelope hiding internal AppID.
func TestUnifiedAppNativeRESTZeroJSAndEnvelope(t *testing.T) {
	serviceID, versionID, endpointID := uuid.New(), uuid.New(), uuid.New()
	runtime := &restRuntimeTestDouble{
		physicalResult: sandbox.PhysicalExecutionResult{StatusCode: 200, Body: []byte(`{"id":"PROJ-1"}`)},
	}
	server, appID := newRESTPhysicalServer(runtime)
	base := server.store.(*grpcRuntimeStore)
	base.scope.Version = "1.0.0"
	base.scope.Kind = store.AppKindUnifiedApp
	familyID := uuid.New()
	base.scope.AppFamilyID = familyID
	identity := auth.RuntimeIdentity{
		AccountID: base.accountID, AppFamilyID: familyID, AppID: appID,
		TokenID: uuid.New(), AppVersion: "1.0.0", Kind: store.AppKindUnifiedApp, Status: store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}
	server.tokenValidator = appTestValidator{identity: identity}
	manifest := makeNativeManifestV2(t, "jira.getIssue", "entry_get_issue", "op_get_issue", serviceID, versionID, endpointID, "getIssue")
	fixture := &capabilityRouteStore{
		Store: base, server: server, familyID: familyID, activeAppID: appID,
		bundle: store.UnifiedAppBundle{AppID: appID, SourceHash: "sha256:native", BundleJS: "export default {};", Manifest: manifest},
	}
	server.store = fixture
	router := chi.NewRouter()
	MountAppExecutionRoute(router, server)

	resp := performRESTExecution(t, server, familyID, "fsk_test", `{"operation":"jira.getIssue","input":{"id":"PROJ-1"},"selector":{"environment":"prod"}}`, "idem-native-1")
	if resp.Code != http.StatusOK {
		t.Fatalf("native REST status=%d body=%s", resp.Code, resp.Body.String())
	}
	var env map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	// Verify v2 envelope fields and confirm hidden internal fields are omitted.
	if env["operation"] != "jira.getIssue" || env["appFamilyId"] != familyID.String() || env["version"] != "1.0.0" || env["status"] != "succeeded" || env["mode"] != "live" {
		t.Fatalf("unexpected v2 envelope: %#v", env)
	}
	for _, forbidden := range []string{"appId", "runId", "attempt", "readHandle"} {
		if _, leaked := env[forbidden]; leaked {
			t.Fatalf("v2 native envelope leaked field %q: %s", forbidden, resp.Body.String())
		}
	}
	// Zero durable JS/WASM execution records and exactly one exact-pin physical call.
	if len(fixture.records) != 0 || len(runtime.resolveBindings) != 1 || runtime.resolveBindings[0].EndpointID != endpointID || len(runtime.physicalCalls) != 1 {
		t.Fatalf("records=%d bindings=%#v calls=%d", len(fixture.records), runtime.resolveBindings, len(runtime.physicalCalls))
	}
	if runtime.physicalCalls[0].Environment != "prod" {
		t.Fatalf("selector environment = %q, want prod", runtime.physicalCalls[0].Environment)
	}
}

// TestUnifiedAppFunctionRejectsSelectorAndPagination verifies function exports still
// return 400 invalid_request when callers supply selector or pagination controls.
func TestUnifiedAppFunctionRejectsSelectorAndPagination(t *testing.T) {
	_, fixture, familyID := newCapabilityRouteFixture(&restRuntimeTestDouble{}, nil)
	for _, payload := range []string{
		`{"operation":"execute","input":{"value":"ok"},"selector":{"environment":"prod"}}`,
		`{"operation":"execute","input":{"value":"ok"},"pagination":{"max_pages":2}}`,
	} {
		resp := performRESTExecution(t, fixture.server, familyID, "fsk_test", payload, "")
		if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "invalid_request") {
			t.Fatalf("function control %s -> %d %s, want 400 invalid_request", payload, resp.Code, resp.Body.String())
		}
	}
}

// warmTargetTestStore supplies controlled warm bundles for reconcileUnifiedAppWarmTargets tests.
type warmTargetTestStore struct {
	store.Store
	bundles []store.WarmUnifiedAppBundle
}

// ListWarmUnifiedAppBundles returns the fixture's active warm bundle rows.
func (s *warmTargetTestStore) ListWarmUnifiedAppBundles(context.Context) ([]store.WarmUnifiedAppBundle, error) {
	return s.bundles, nil
}

// TestReconcileUnifiedAppWarmTargetsSkipsNativeOnlyApps verifies native-only apps
// never warm JS/WASM workers while function-bearing apps do.
func TestReconcileUnifiedAppWarmTargetsSkipsNativeOnlyApps(t *testing.T) {
	prev := entitlement.LiveEntitlement.Load()
	next := prev
	next.UnifiedAppAlwaysOnEnabled = true
	entitlement.LiveEntitlement.Store(next)
	t.Cleanup(func() { entitlement.LiveEntitlement.Store(prev) })

	nativeManifest := makeNativeManifestV2(t, "jira.getIssue", "entry_native", "op_get", uuid.New(), uuid.New(), uuid.New(), "getIssue")
	nativeAppID := uuid.New()
	server := &EngineGRPCServer{
		store: &warmTargetTestStore{
			bundles: []store.WarmUnifiedAppBundle{
				{FamilyID: uuid.New(), AppID: nativeAppID, BundleJS: "export default {};", Manifest: nativeManifest},
			},
		},
	}
	server.reconcileUnifiedAppWarmTargets(context.Background())
	// Manager must have zero resident/loading workers after reconciling a native-only bundle.
	if got := server.capabilityWorkerManager().WorkerCount(); got != 0 {
		t.Fatalf("resident worker count = %d, want 0", got)
	}
	server.capabilityWorkerManager().Close()
	// Also verify the shared predicate agrees on native-only vs function manifests.
	parsedNative, err := ParseUnifiedAppManifestV2(nativeManifest)
	if err != nil {
		t.Fatal(err)
	}
	if manifestHasNonNativeEntries(parsedNative) {
		t.Fatal("native-only manifest unexpectedly reported non-native entries")
	}
	fnManifest, err := ParseUnifiedAppManifestV2(makeTestManifestV2(t, testManifestV2Options{}))
	if err != nil {
		t.Fatal(err)
	}
	if !manifestHasNonNativeEntries(fnManifest) {
		t.Fatal("function manifest failed to report non-native entries")
	}
}

// TestMCPAppOperationsExcludesPrivateSelectionsForUnifiedApp verifies GraphQL
// mcpAppOperations exposes strictly Manifest v2 exports for Unified Apps.
func TestMCPAppOperationsExcludesPrivateSelectionsForUnifiedApp(t *testing.T) {
	appID := uuid.New()
	manifest := makeTestManifestV2(t, testManifestV2Options{
		Name:       "graphql-app",
		Version:    "1.0.0",
		ExportPath: "orders.summarize",
		EntryID:    "entry_summarize",
		Operations: []ManifestV2OperationPin{{
			ID:               "op_slack_post",
			ServiceLocalID:   "svc_slack",
			Service:          "slack",
			Operation:        "postMessage",
			ServiceID:        "11111111-1111-4111-8111-111111111111",
			ServiceVersionID: "22222222-2222-4222-8222-222222222222",
			EndpointID:       "33333333-3333-4333-8333-333333333333",
		}},
	})
	fixture := &capabilityRouteStore{
		activeAppID: appID,
		bundle:      store.UnifiedAppBundle{AppID: appID, SourceHash: "sha256:gql", Manifest: manifest},
	}
	catalogue, err := loadMCPAppOperationCatalogue(context.Background(), fixture, store.AppCatalogItem{
		AppFamilyID: uuid.New(),
		AppID:       appID,
		Name:        "graphql-app",
		Version:     "1.0.0",
		Kind:        store.AppKindUnifiedApp,
		Selections: []models.SDKSelection{{
			SchemaVersion:    models.AppSelectionSchemaVersion,
			ServiceID:        uuid.MustParse("11111111-1111-4111-8111-111111111111"),
			ServiceVersionID: uuid.MustParse("22222222-2222-4222-8222-222222222222"),
			OperationNames:   []string{"postMessage"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(catalogue.Operations) != 1 || catalogue.Operations[0].OperationID != "orders.summarize" || catalogue.Operations[0].Kind != "function" {
		t.Fatalf("unexpected Unified App catalogue: %#v", catalogue.Operations)
	}
}

// TestFilterSelectionsToOperationPinsNarrowsReadiness proves inspecting one export
// never leaks unrelated service selections (e.g., Slack when inspecting Jira).
func TestFilterSelectionsToOperationPinsNarrowsReadiness(t *testing.T) {
	jiraSvc, jiraVer, jiraEP := uuid.New(), uuid.New(), uuid.New()
	slackSvc, slackVer, slackEP := uuid.New(), uuid.New(), uuid.New()
	selections := []models.SDKSelection{
		{SchemaVersion: models.AppSelectionSchemaVersion, ServiceID: jiraSvc, ServiceVersionID: jiraVer, EndpointIDs: []uuid.UUID{jiraEP}},
		{SchemaVersion: models.AppSelectionSchemaVersion, ServiceID: slackSvc, ServiceVersionID: slackVer, EndpointIDs: []uuid.UUID{slackEP}},
	}
	pins := map[string]sandbox.ExactOperationBinding{
		"jira.getIssue": {ServiceID: jiraSvc, ServiceVersionID: jiraVer, EndpointID: jiraEP, EndpointName: "getIssue"},
	}
	filtered := filterSelectionsToOperationPins(selections, pins)
	if len(filtered) != 1 || filtered[0].ServiceID != jiraSvc || len(filtered[0].EndpointIDs) != 1 || filtered[0].EndpointIDs[0] != jiraEP {
		t.Fatalf("filtered selections = %#v, want only jira.getIssue", filtered)
	}
}

// TestValidateCompiledExecutionPinsV2ChecksSDKDeliveryLanguages ensures tampering
// with delivery.sdk.languages is rejected before plan persistence.
func TestValidateCompiledExecutionPinsV2ChecksSDKDeliveryLanguages(t *testing.T) {
	svcID, verID, epID := uuid.New(), uuid.New(), uuid.New()
	base := makeNativeManifestV2(t, "jira.getIssue", "entry_native", "op_get", svcID, verID, epID, "getIssue")
	analyzed, err := ParseUnifiedAppManifestV2(base)
	if err != nil {
		t.Fatal(err)
	}
	analyzed.Delivery.SDK = &ManifestV2SDKDeliveryConfig{Languages: []string{"typescript", "python"}}
	admitted := []compilerBundleSelection{{
		executionCompilerSelection: executionCompilerSelection{
			Service: "jira", Operation: "getIssue",
			ServiceID: svcID.String(), ServiceVersionID: verID.String(), EndpointID: epID.String(),
		},
	}}
	// Tampered inspected manifest omits python from delivery.sdk.languages.
	tampered := makeNativeManifestV2(t, "jira.getIssue", "entry_native", "op_get", svcID, verID, epID, "getIssue")
	var doc map[string]any
	if err := json.Unmarshal(tampered, &doc); err != nil {
		t.Fatal(err)
	}
	doc["delivery"].(map[string]any)["sdk"] = map[string]any{"languages": []string{"typescript"}}
	tamperedRaw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateCompiledExecutionPinsV2(tamperedRaw, admitted, analyzed); err == nil {
		t.Fatal("expected validateCompiledExecutionPinsV2 to reject altered delivery.sdk.languages")
	}
	// Matching languages pass verification.
	doc["delivery"].(map[string]any)["sdk"] = map[string]any{"languages": []string{"python", "typescript"}}
	matchingRaw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateCompiledExecutionPinsV2(matchingRaw, admitted, analyzed); err != nil {
		t.Fatalf("matching delivery.sdk.languages rejected: %v", err)
	}
}

// TestReconcileManifestPublicContractDigest preserves the canonical Pass 2 analyzed digest.
func TestReconcileManifestPublicContractDigest(t *testing.T) {
	raw := makeNativeManifestV2(t, "jira.getIssue", "entry_native", "op_get", uuid.New(), uuid.New(), uuid.New(), "getIssue")
	want := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	updated, err := reconcileManifestPublicContractDigest(raw, want)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseUnifiedAppManifestV2(updated)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Delivery.PublicContractDigest != want {
		t.Fatalf("reconciled digest = %q, want %q", parsed.Delivery.PublicContractDigest, want)
	}
}

// echoSelectionIndexOpenAPIStore mirrors Postgres by echoing each request's
// dense SelectionIndex back on the returned endpoint match.
type echoSelectionIndexOpenAPIStore struct {
	*appOpenAPIBundleFixture
	endpoints map[uuid.UUID]fusedobject.Endpoint
	seenIdxs  []int
}

// ListServiceContractEndpointsForSelections returns only matching pinned endpoints
// while preserving each caller-supplied SelectionIndex.
func (s *echoSelectionIndexOpenAPIStore) ListServiceContractEndpointsForSelections(_ context.Context, requests []store.ServiceContractEndpointSelection, _ []string) ([]store.ServiceContractEndpointMatch, error) {
	out := make([]store.ServiceContractEndpointMatch, 0, len(requests))
	for _, req := range requests {
		s.seenIdxs = append(s.seenIdxs, req.SelectionIndex)
		// Match strictly on the requested endpoint UUID like the production store query.
		for _, id := range req.EndpointIDs {
			if ep, ok := s.endpoints[id]; ok {
				out = append(out, store.ServiceContractEndpointMatch{SelectionIndex: req.SelectionIndex, Endpoint: ep})
			}
		}
	}
	return out, nil
}

// TestAppOpenAPIMixedFunctionBeforeNativeExport guards against sparse-to-dense
// SelectionIndex drift when a function export sorts before a native export.
func TestAppOpenAPIMixedFunctionBeforeNativeExport(t *testing.T) {
	serviceID, versionID, endpointID := uuid.New(), uuid.New(), uuid.New()
	parsed, err := ParseUnifiedAppManifestV2(makeNativeManifestV2(t, "jira.getIssue", "entry_jira", "op_get_issue", serviceID, versionID, endpointID, "getIssue"))
	if err != nil {
		t.Fatal(err)
	}
	// Add a function export whose path sorts lexicographically before jira.getIssue.
	parsed.Entries = append(parsed.Entries, ManifestV2EntryDefinition{
		ID:                     "entry_alpha",
		Kind:                   "function",
		HandlerID:              "entry_alpha",
		InputSchema:            map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "number"}}},
		OutputSchema:           map[string]any{"type": "object", "properties": map[string]any{"score": map[string]any{"type": "number"}}, "required": []string{"score"}},
		Idempotency:            "on",
		DirectOperationIds:     []string{},
		TransitiveOperationIds: []string{},
		CalledAppExports:       []string{},
		ApprovedEntryCalls:     []string{},
		SourceSpan:             ManifestV2SourceSpan{File: "app.ts", Line: 2, Column: 1},
	})
	parsed.Exports["alpha.compute"] = "entry_alpha"
	manifest, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	// Confirm the mixed manifest passes strict Manifest v2 validation before export.
	if _, err := ParseUnifiedAppManifestV2(manifest); err != nil {
		t.Fatalf("mixed manifest invalid: %v", err)
	}
	base, _ := newAppOpenAPIFixture(t)
	bundle := &store.UnifiedAppBundle{
		AppID: base.app.AppID, SourceHash: "sha256:mixed", BundleJS: "export default {};", Manifest: manifest,
	}
	base.app.SourceHash = bundle.SourceHash
	base.app.BundleDigest = store.UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	base.family.Kind = store.AppKindUnifiedApp
	endpoint := fusedobject.Endpoint{
		ID:     endpointID,
		Name:   "getIssue",
		Method: "GET",
		Path:   "/issues/{id}",
		Responses: fusedobject.Responses{
			"200": {Representations: []fusedobject.ResponseRepresentation{{
				MediaType: "application/json",
				Schema:    rawOpenAPISchema(`{"type":"object","properties":{"issueKey":{"type":"string"}},"required":["issueKey"]}`),
			}}},
		},
	}
	fixture := &echoSelectionIndexOpenAPIStore{
		appOpenAPIBundleFixture: &appOpenAPIBundleFixture{appOpenAPITestStore: base, bundle: bundle},
		endpoints:               map[uuid.UUID]fusedobject.Endpoint{endpointID: endpoint},
	}

	document, err := buildUnifiedAppOpenAPIDocument(context.Background(), fixture, fixture, fixture.app, fixture.family, "")
	if err != nil {
		t.Fatalf("buildUnifiedAppOpenAPIDocument failed: %v", err)
	}
	// Request indices must be dense (0, not sparse 1) so selList indexing cannot panic.
	if len(fixture.seenIdxs) != 1 || fixture.seenIdxs[0] != 0 {
		t.Fatalf("request SelectionIndex values = %v, want [0]", fixture.seenIdxs)
	}
	var decoded map[string]any
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatal(err)
	}
	pubOps, ok := decoded["x-fused-public-operations"].([]any)
	if !ok || len(pubOps) != 2 || pubOps[0] != "alpha.compute" || pubOps[1] != "jira.getIssue" {
		t.Fatalf("x-fused-public-operations = %#v, want [alpha.compute jira.getIssue]", decoded["x-fused-public-operations"])
	}
	components := decoded["components"].(map[string]any)["schemas"].(map[string]any)
	alphaOut := components[openAPIOperationComponentKey("alpha.compute")+"Response"].(map[string]any)["properties"].(map[string]any)["output"].(map[string]any)
	if _, hasScore := alphaOut["properties"].(map[string]any)["score"]; !hasScore {
		t.Fatalf("alpha.compute output schema missing score: %#v", alphaOut)
	}
	jiraOut := components[openAPIOperationComponentKey("jira.getIssue")+"Response"].(map[string]any)["properties"].(map[string]any)["output"].(map[string]any)
	// Native endpoint schemas are hoisted into version-namespaced component refs by appOpenAPISchemaScope.
	ref, _ := jiraOut["$ref"].(string)
	if !strings.HasPrefix(ref, "#/components/schemas/") {
		t.Fatalf("jira.getIssue output schema = %#v, want component $ref", jiraOut)
	}
	resolvedJira, ok := components[strings.TrimPrefix(ref, "#/components/schemas/")].(map[string]any)
	if !ok {
		t.Fatalf("jira.getIssue output $ref %q missing from components", ref)
	}
	if _, hasKey := resolvedJira["properties"].(map[string]any)["issueKey"]; !hasKey {
		t.Fatalf("jira.getIssue resolved output schema missing issueKey: %#v", resolvedJira)
	}
}
