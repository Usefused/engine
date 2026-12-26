package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

type executionCompileSelectionStore struct {
	requests []store.ServiceContractEndpointSelection
	matches  []store.ServiceContractEndpointMatch
	calls    int
}

type executionHTTPTestStore struct{ *workspaceTestStore }

// ResolveGenerationSelections models the local name-to-ID projection performed after a reviewed plan.
func (fixture *executionHTTPTestStore) ResolveGenerationSelections(_ context.Context, selections []models.SDKSelection) ([]models.SDKSelection, error) {
	for index := range selections {
		for _, name := range selections[index].OperationNames {
			selections[index].EndpointIDs = append(selections[index].EndpointIDs, uuid.NewSHA1(selections[index].ServiceVersionID, []byte(name)))
		}
	}
	return selections, nil
}

// ListServiceContractEndpointsForSelections records the bounded local snapshot read used for compiler pins.
func (fixture *executionCompileSelectionStore) ListServiceContractEndpointsForSelections(_ context.Context, requests []store.ServiceContractEndpointSelection, _ []string) ([]store.ServiceContractEndpointMatch, error) {
	fixture.calls++
	fixture.requests = requests
	return fixture.matches, nil
}

// TestExecutionCompilerSelectionsPinsExactEndpoint proves the Engine builds its own immutable operation map in one batch.
func TestExecutionCompilerSelectionsPinsExactEndpoint(t *testing.T) {
	serviceID, versionID, endpointID := uuid.New(), uuid.New(), uuid.New()
	fixture := &executionCompileSelectionStore{matches: []store.ServiceContractEndpointMatch{{SelectionIndex: 0, Endpoint: fusedobject.Endpoint{ID: endpointID, Name: "greet"}}}}
	selections := []models.SDKSelection{{ServiceID: serviceID, ServiceVersionID: versionID, OperationNames: []string{"greet"}}}
	services := []sdkResolvedService{{ServiceID: serviceID, ServiceVersionID: versionID, PublicTarget: "greeting"}}
	pins, err := executionCompilerSelections(context.Background(), fixture, selections, services)
	// The exact endpoint ID is the physical authority that the authored method name alone lacks.
	if err != nil || len(pins) != 1 || pins[0].EndpointID != endpointID.String() || pins[0].Service != "greeting" {
		t.Fatalf("pins/error = %#v/%v", pins, err)
	}
	// One set-based store call protects multi-operation planning from N+1 reads.
	if fixture.calls != 1 || len(fixture.requests) != 1 || fixture.requests[0].ServiceVersionID != versionID {
		t.Fatalf("requests = %#v, calls = %d", fixture.requests, fixture.calls)
	}
}

// TestExecutionCompilerSelectionsRejectsPartialScope prevents a missing local operation from becoming a smaller executable app.
func TestExecutionCompilerSelectionsRejectsPartialScope(t *testing.T) {
	serviceID, versionID := uuid.New(), uuid.New()
	fixture := &executionCompileSelectionStore{}
	_, err := executionCompilerSelections(context.Background(), fixture, []models.SDKSelection{{ServiceID: serviceID, ServiceVersionID: versionID, OperationNames: []string{"greet"}}}, []sdkResolvedService{{ServiceID: serviceID, PublicTarget: "greeting"}})
	// A partial result is a revision conflict, not permission to omit a method.
	if err == nil {
		t.Fatal("partial operation scope was admitted")
	}
}

// TestExecutionCompilerSelectionsPreservesAliasedService verifies two authored names can share one physical provider.
func TestExecutionCompilerSelectionsPreservesAliasedService(t *testing.T) {
	serviceID, versionID := uuid.New(), uuid.New()
	fixture := &executionCompileSelectionStore{matches: []store.ServiceContractEndpointMatch{
		{SelectionIndex: 1, Endpoint: fusedobject.Endpoint{ID: uuid.New(), Name: "read"}},
		{SelectionIndex: 0, Endpoint: fusedobject.Endpoint{ID: uuid.New(), Name: "write"}},
	}}
	selections := []models.SDKSelection{
		{ServiceID: serviceID, ServiceVersionID: versionID, OperationNames: []string{"write"}},
		{ServiceID: serviceID, ServiceVersionID: versionID, OperationNames: []string{"read"}},
	}
	services := []sdkResolvedService{
		{ServiceID: serviceID, ServiceVersionID: versionID, PublicTarget: "writer"},
		{ServiceID: serviceID, ServiceVersionID: versionID, PublicTarget: "reader"},
	}
	pins, err := executionCompilerSelections(context.Background(), fixture, selections, services)
	// Sorted compiler output retains each alias rather than letting service-ID map assignment choose one.
	if err != nil || len(pins) != 2 || pins[0].Service != "reader" || pins[1].Service != "writer" {
		t.Fatalf("aliased pins/error = %#v/%v", pins, err)
	}
}

// TestValidateCompiledExecutionPinsRejectsRepeatedBinding requires one-to-one coverage of every reviewed operation.
func TestValidateCompiledExecutionPinsRejectsRepeatedBinding(t *testing.T) {
	first := ManifestV2OperationPin{
		ID: "op_1", ServiceLocalID: "svc_greeting", Service: "greeting", Operation: "greet",
		StableKey: "rest:GET:/greet", ServiceID: uuid.New().String(), ServiceVersionID: uuid.New().String(), EndpointID: uuid.New().String(),
		Protocol: "rest", ContractDigest: "sha256:" + strings.Repeat("a", 64),
	}
	dup := first
	dup.ID = "op_2"
	second := executionCompilerSelection{Service: "greeting", Operation: "farewell", ServiceID: first.ServiceID, ServiceVersionID: first.ServiceVersionID, EndpointID: uuid.New().String()}
	// Build a valid base manifest and inject a duplicate pin bypassing the helper's self-check
	// so validateCompiledExecutionPins itself must reject the repeated binding.
	baseRaw := makeTestManifestV2(t, testManifestV2Options{Operations: []ManifestV2OperationPin{first}})
	var m UnifiedAppManifestV2
	if err := json.Unmarshal(baseRaw, &m); err != nil {
		t.Fatal(err)
	}
	m.Operations = append(m.Operations, dup)
	raw, _ := json.Marshal(m)
	firstPin := executionCompilerSelection{Service: first.Service, Operation: first.Operation, ServiceID: first.ServiceID, ServiceVersionID: first.ServiceVersionID, EndpointID: first.EndpointID}
	// Repeating one pin cannot replace the other even when manifest count is unchanged.
	if err := validateCompiledExecutionPins(raw, []executionCompilerSelection{firstPin, second}); err == nil {
		t.Fatal("duplicate compiler pin was admitted")
	}
}

// TestRunExecutionCompilerProducesPlanArtifact exercises Engine-owned TypeScript compilation with v2 app(...) authoring.
func TestRunExecutionCompilerProducesPlanArtifact(t *testing.T) {
	requireCompileIsolation(t)
	pins := []executionCompilerSelection{{Service: "greeting", Operation: "greet", ServiceID: uuid.New().String(), ServiceVersionID: uuid.New().String(), EndpointID: uuid.New().String()}}
	source := `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
export default app("compile-test", { version: "1.0.0" }, () => {
  const greet = useFunction({
    input: z.object({ name: z.string() }),
    output: z.object({ greeting: z.string() }),
    searchable: ["name"],
    async execute({ input }) { return { greeting: input.name }; },
  });
  return { greeting: { say: greet } };
});`
	artifact, err := compileV2TestSource(t, context.Background(), source, pins)
	// The compiler must produce a digest-pinned script and its public contract from source alone.
	if err != nil || artifact == nil || artifact.Digest != store.UnifiedAppBundleDigest([]byte(artifact.BundleJS)) {
		t.Fatalf("artifact/error = %#v/%v", artifact, err)
	}
	manifest, err := ParseUnifiedAppManifestV2(artifact.Manifest)
	// The v2 manifest must validate and export greeting.say.
	if err != nil || manifest.Exports["greeting.say"] == "" {
		t.Fatalf("manifest/error = %#v/%v", manifest, err)
	}
	// The plan artifact must be small enough for durable immutable storage.
	if len(artifact.BundleJS) > 2<<20 || !strings.Contains(artifact.BundleJS, "FusedExecutionManifest") {
		t.Fatalf("bundle length/content = %d", len(artifact.BundleJS))
	}
}

// TestUnifiedAppConfigHTTPPlanRejectsLegacyV1Source verifies removed v1 inline config plans
// return a 400 migration error pointing to v2 fused/apps/*.ts authoring.
func TestUnifiedAppConfigHTTPPlanRejectsLegacyV1Source(t *testing.T) {
	serviceID, versionID := uuid.New(), uuid.New()
	workspace := &executionHTTPTestStore{&workspaceTestStore{accountID: uuid.New(), workspaceID: uuid.New(), workspaceServices: []store.WorkspaceService{{ServiceID: serviceID, ServiceName: "greeting", Version: "1.0"}}, workspaceServiceVersions: map[uuid.UUID][]store.WorkspaceServiceVersion{serviceID: {{ServiceID: serviceID, ServiceVersionID: versionID, Version: "1.0"}}}}}
	registry := &mockRegistryClient{contractRevisions: map[string]sandbox.ServiceVersionRevision{serviceID.String() + "|1.0": {ServiceID: serviceID, ServiceVersionID: versionID, Version: "1.0", Revision: 1, SourceHash: "contract-hash"}}}
	configStore := &mockConfigStore{}
	router := newControlTestRouter(workspace.accountID)
	router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configStore, workspace, registry))
	source := `import * as z from "zod/mini";
import { buildUnifiedApp } from "@fused/unified-app";
export default buildUnifiedApp({input:z.object({name:z.string()}),output:z.object({greeting:z.string()}),fetch:{searchable:["name"]},async execute({input}){return {greeting:input.name}}});`
	requestBody, _ := json.Marshal(map[string]any{"source_hash": "sha256:cart", "config_key": "unified_app:greeting-app:1.0.0", "owner_team": "platform", "config": map[string]any{"apiVersion": "fused/v1", "kind": "unified_app", "name": "greeting-app", "version": "1.0.0", "bucket": "default", "source": source, "services": map[string]any{"greeting": map[string]any{"version": "1.0", "operations": []string{"greet"}}}}})
	request := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(requestBody))
	request.Header.Set("X-API-Key", "fsk_test")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	// Legacy v1 inline requests must fail cleanly with migration instructions and zero persisted plan.
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "export default app(...)") || configStore.createdPlan != nil {
		t.Fatalf("status/body = %d/%s", response.Code, response.Body.String())
	}
}

// assertExecutionHTTPApply checks that the public apply route passes the compiler artifact into persistence.
func assertExecutionHTTPApply(t *testing.T, response *httptest.ResponseRecorder, configStore *mockConfigStore) {
	t.Helper()
	// A successful response requires an exact bundle in the same app publication call.
	if response.Code != http.StatusOK || configStore.artifactApply == nil || configStore.artifactApply.ExecutionBundle == nil {
		t.Fatalf("apply status/body/artifact = %d/%s/%#v", response.Code, response.Body.String(), configStore.artifactApply)
	}
	// The artifact must retain the reviewed source identity and one generated app version ID.
	if configStore.artifactApply.ExecutionBundle.AppID == uuid.Nil || configStore.artifactApply.ExecutionBundle.SourceHash != "sha256:cart" {
		t.Fatal("apply did not bind the compiled artifact to an app ID")
	}
}

// TestValidateCompiledExecutionPinsV2ChecksIdempotencyAndStepRecovery ensures QuickJS inspection
// cannot downgrade entry idempotency or alter optional stepRecovery flags.
func TestValidateCompiledExecutionPinsV2ChecksIdempotencyAndStepRecovery(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	svcID, verID, epID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	baseRaw := makeTestManifestV2(t, testManifestV2Options{
		Operations: []ManifestV2OperationPin{
			{ID: "op_1", ServiceLocalID: "svc_a", Service: "svc", Operation: "write", ServiceID: svcID, ServiceVersionID: verID, EndpointID: epID},
		},
	})
	analyzed, err := ParseUnifiedAppManifestV2(baseRaw)
	if err != nil {
		t.Fatal(err)
	}
	analyzed.Entries[0].Idempotency = "required"
	analyzed.Entries[0].StepRecovery = boolPtr(true)
	analyzed.Entries[0].Snapshot = true
	analyzed.Entries[0].Recovery = &ManifestV2RecoveryPolicy{Mode: "automatic", MaxAttempts: 3, BackoffSeconds: 5}
	analyzedJSON, _ := json.Marshal(analyzed)
	admitted := []compilerBundleSelection{{Service: "svc", Operation: "write", ServiceID: svcID, ServiceVersionID: verID, EndpointID: epID}}
	// Identical idempotency and stepRecovery must be admitted cleanly.
	if err := validateCompiledExecutionPinsV2(analyzedJSON, admitted, analyzed); err != nil {
		t.Fatalf("matching manifest rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(m *UnifiedAppManifestV2)
	}{
		{"idempotency downgraded to on", func(m *UnifiedAppManifestV2) { m.Entries[0].Idempotency = "on" }},
		{"idempotency downgraded to off", func(m *UnifiedAppManifestV2) { m.Entries[0].Idempotency = "off" }},
		{"stepRecovery omitted", func(m *UnifiedAppManifestV2) { m.Entries[0].StepRecovery = nil }},
		{"stepRecovery flipped to false", func(m *UnifiedAppManifestV2) { m.Entries[0].StepRecovery = boolPtr(false) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			copyM := *analyzed
			copyM.Entries = append([]ManifestV2EntryDefinition(nil), analyzed.Entries...)
			tc.mutate(&copyM)
			raw, _ := json.Marshal(copyM)
			// Any downgrade in idempotency or stepRecovery must fail closed with an error.
			if err := validateCompiledExecutionPinsV2(raw, admitted, analyzed); err == nil {
				t.Fatalf("tampered %s was accepted", tc.name)
			}
		})
	}
	// Distinguishing nil from *false must also hold when the baseline omits stepRecovery.
	nilBaseline := *analyzed
	nilBaseline.Entries = append([]ManifestV2EntryDefinition(nil), analyzed.Entries...)
	nilBaseline.Entries[0].StepRecovery = nil
	falseCopy := nilBaseline
	falseCopy.Entries = append([]ManifestV2EntryDefinition(nil), nilBaseline.Entries...)
	falseCopy.Entries[0].StepRecovery = boolPtr(false)
	falseRaw, _ := json.Marshal(falseCopy)
	if err := validateCompiledExecutionPinsV2(falseRaw, admitted, &nilBaseline); err == nil {
		t.Fatal("nil vs false stepRecovery mismatch was accepted")
	}
}
