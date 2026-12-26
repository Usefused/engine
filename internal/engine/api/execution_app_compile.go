package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

type executionPlanArtifact struct {
	ResolvedBridges []models.BridgeBinding `json:"-"`
	Digest          string                 `json:"digest"`
	BundleJS        string                 `json:"bundle_js"`
	Manifest        json.RawMessage        `json:"manifest"`
}

type executionCompilerSelection struct {
	Service          string `json:"service"`
	Operation        string `json:"operation"`
	ServiceID        string `json:"serviceId"`
	ServiceVersionID string `json:"serviceVersionId"`
	EndpointID       string `json:"endpointId"`
}

// validateCompiledExecutionPins requires the compiler declaration to preserve every Engine-selected physical identity.
func validateCompiledExecutionPins(raw json.RawMessage, pins []executionCompilerSelection) error {
	manifest, err := ParseUnifiedAppManifestV2(raw)
	// A malformed or non-v2 descriptor cannot be admitted even when the emitted JavaScript has a valid hash.
	if err != nil {
		return workspaceConfigHTTPError{status: 503, message: "unified app compiler produced invalid manifest v2"}
	}
	expected := make(map[string]executionCompilerSelection, len(pins))
	for _, pin := range pins {
		expected[executionOperationKey(pin.Service, pin.Operation)] = pin
	}
	// Verify the union of all operations pinned in the manifest matches Engine's approved selection.
	if len(manifest.Operations) != len(expected) {
		return workspaceConfigHTTPError{status: 503, message: "unified app compiler changed selected operations"}
	}
	for _, actual := range manifest.Operations {
		key := executionOperationKey(actual.Service, actual.Operation)
		pin, found := expected[key]
		// A compiler mismatch must fail before the plan can grant provider calls.
		if !found || pin.ServiceID != actual.ServiceID || pin.ServiceVersionID != actual.ServiceVersionID || pin.EndpointID != actual.EndpointID {
			return workspaceConfigHTTPError{status: 503, message: "unified app compiler changed selected operations"}
		}
		delete(expected, key)
	}
	// Equal counts alone cannot prove coverage when the compiler repeats one selected operation.
	if len(expected) != 0 {
		return workspaceConfigHTTPError{status: 503, message: "unified app compiler changed selected operations"}
	}
	return nil
}

// validateCompiledExecutionPinsV2 verifies the operation union, exact op.ID-to-pin mapping,
// every entry's metadata/edges/calls, public exports, triggers, and lifecycle bindings between
// the QuickJS-inspected manifest and the Pass 2 analyzed manifest.
func validateCompiledExecutionPinsV2(inspectedRaw json.RawMessage, admitted []compilerBundleSelection, analyzed *UnifiedAppManifestV2) error {
	// Refuse verification when Pass 2 analysis did not produce an authoritative baseline manifest.
	if analyzed == nil {
		return workspaceConfigHTTPError{status: 503, message: "unified app analyzed manifest v2 is missing"}
	}
	inspected, err := ParseUnifiedAppManifestV2(inspectedRaw)
	// Reject malformed or non-v2 manifests returned by the QuickJS WASM inspector.
	if err != nil {
		return workspaceConfigHTTPError{status: 503, message: "unified app bundle inspection produced invalid manifest v2"}
	}
	pins := make([]executionCompilerSelection, 0, len(admitted))
	for _, sel := range admitted {
		pins = append(pins, sel.executionCompilerSelection)
	}
	// First verify the overall operation union matches Engine-admitted endpoints.
	if err := validateCompiledExecutionPins(inspectedRaw, pins); err != nil {
		return err
	}
	// Verify exact op.ID -> (service, operation, serviceId, serviceVersionId, endpointId) mapping
	// so swapping two IDs (e.g. op_1 <-> op_2) cannot reassign entry authority silently.
	if len(inspected.Operations) != len(analyzed.Operations) {
		return workspaceConfigHTTPError{status: 503, message: "unified app bundle altered manifest operations"}
	}
	inspectedOps := indexOperationsByID(inspected.Operations)
	for _, wantOp := range analyzed.Operations {
		gotOp, ok := inspectedOps[wantOp.ID]
		// Reject any renamed op ID or rebound physical identity across analyzed and inspected manifests.
		if !ok || gotOp.Service != wantOp.Service || gotOp.Operation != wantOp.Operation ||
			gotOp.ServiceID != wantOp.ServiceID || gotOp.ServiceVersionID != wantOp.ServiceVersionID ||
			gotOp.EndpointID != wantOp.EndpointID {
			return workspaceConfigHTTPError{status: 503, message: fmt.Sprintf("unified app bundle altered operation pin %q", wantOp.ID)}
		}
	}
	// Verify every entry's edges, kind, native operation, durability flags, and call allowlists match Pass 2 analysis.
	if len(inspected.Entries) != len(analyzed.Entries) {
		return workspaceConfigHTTPError{status: 503, message: "unified app bundle altered manifest entries"}
	}
	inspectedByID := indexEntriesByID(inspected.Entries)
	for _, wantEntry := range analyzed.Entries {
		gotEntry, ok := inspectedByID[wantEntry.ID]
		// Missing entry or divergent direct/transitive edge sets fail closed before plan persistence.
		if !ok || !sameSortedStrings(gotEntry.DirectOperationIds, wantEntry.DirectOperationIds) || !sameSortedStrings(gotEntry.TransitiveOperationIds, wantEntry.TransitiveOperationIds) {
			return workspaceConfigHTTPError{status: 503, message: fmt.Sprintf("unified app bundle altered entry %q operation edges", wantEntry.ID)}
		}
		// Prevent tampering with entry kind, native operation binding, or cross-app/entry call allowlists.
		if gotEntry.Kind != wantEntry.Kind || gotEntry.NativeOperationID != wantEntry.NativeOperationID ||
			!sameSortedStrings(gotEntry.CalledAppExports, wantEntry.CalledAppExports) ||
			!sameSortedStrings(gotEntry.ApprovedEntryCalls, wantEntry.ApprovedEntryCalls) {
			return workspaceConfigHTTPError{status: 503, message: fmt.Sprintf("unified app bundle altered entry %q metadata or calls", wantEntry.ID)}
		}
		// Native entries must always retain a non-empty pinned operation identifier.
		if wantEntry.Kind == "native" && wantEntry.NativeOperationID == "" {
			return workspaceConfigHTTPError{status: 503, message: fmt.Sprintf("unified app native entry %q is missing nativeOperationId", wantEntry.ID)}
		}
		// Preserve snapshot mode, stepRecovery opt-in/out, and recovery policy exactly so durability guarantees cannot be downgraded.
		if gotEntry.Snapshot != wantEntry.Snapshot || !sameOptionalBool(gotEntry.StepRecovery, wantEntry.StepRecovery) || !sameRecoveryPolicy(gotEntry.Recovery, wantEntry.Recovery) {
			return workspaceConfigHTTPError{status: 503, message: fmt.Sprintf("unified app bundle altered entry %q durability policy", wantEntry.ID)}
		}
		// Preserve entry idempotency mode so QuickJS inspection/bundling cannot weaken replay guarantees.
		if gotEntry.Idempotency != wantEntry.Idempotency {
			return workspaceConfigHTTPError{status: 503, message: fmt.Sprintf("unified app bundle altered entry %q idempotency policy", wantEntry.ID)}
		}
	}
	// Verify public exports map matches Pass 2 analysis identically.
	if len(inspected.Exports) != len(analyzed.Exports) {
		return workspaceConfigHTTPError{status: 503, message: "unified app bundle altered public exports"}
	}
	for k, wantID := range analyzed.Exports {
		if inspected.Exports[k] != wantID {
			return workspaceConfigHTTPError{status: 503, message: fmt.Sprintf("unified app bundle altered export %q", k)}
		}
	}
	// Verify background triggers match Pass 2 analysis so bundling cannot inject or drop trigger handlers.
	if !sameJSONValue(inspected.Triggers, analyzed.Triggers) {
		return workspaceConfigHTTPError{status: 503, message: "unified app bundle altered manifest triggers"}
	}
	// Verify lifecycle bindings match Pass 2 analysis so bundling cannot alter hook wiring.
	if !sameJSONValue(inspected.Lifecycle, analyzed.Lifecycle) {
		return workspaceConfigHTTPError{status: 503, message: "unified app bundle altered manifest lifecycle"}
	}
	// Verify delivery SDK target languages match Pass 2 analysis so bundling cannot drop or inject SDK targets.
	if !sameSDKDelivery(inspected.Delivery.SDK, analyzed.Delivery.SDK) {
		return workspaceConfigHTTPError{status: 503, message: "unified app bundle altered delivery sdk languages"}
	}
	return nil
}

// sameSDKDelivery compares optional SDK language configurations identically (nil vs empty vs sorted contents).
func sameSDKDelivery(a, b *ManifestV2SDKDeliveryConfig) bool {
	// Treat nil and non-nil configs as distinct even when the non-nil slice is empty.
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return sameSortedStrings(a.Languages, b.Languages)
}

// sameOptionalBool compares optional boolean pointers identically (nil vs *false vs *true).
func sameOptionalBool(a, b *bool) bool {
	// Distinguish omitted (nil) from explicit false/true so defaults and opt-outs cannot drift.
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// sameRecoveryPolicy compares optional recovery policies field-by-field.
func sameRecoveryPolicy(a, b *ManifestV2RecoveryPolicy) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Mode == b.Mode && a.MaxAttempts == b.MaxAttempts && a.BackoffSeconds == b.BackoffSeconds
}

// sameSortedStrings reports whether two string slices contain the exact same multiset regardless of order.
func sameSortedStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ac := append([]string(nil), a...)
	bc := append([]string(nil), b...)
	sort.Strings(ac)
	sort.Strings(bc)
	for i := range ac {
		if ac[i] != bc[i] {
			return false
		}
	}
	return true
}

// executionPlanBundleForApply promotes only the compiler output pinned inside the reviewed immutable plan.
func executionPlanBundleForApply(doc sdkConfigDocument, artifact *executionPlanArtifact, sourceHash string, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	// Only Unified Apps carry a compiled execution bundle.
	if doc.Kind != store.AppKindUnifiedApp.String() {
		return nil, nil
	}
	// Apply rejects missing or modified artifacts so persisted bytes always match the reviewed plan digest.
	if artifact == nil || artifact.Digest != doc.BundleDigest || store.UnifiedAppBundleDigest([]byte(artifact.BundleJS)) != doc.BundleDigest {
		return nil, workspaceConfigHTTPError{status: 409, message: "unified app compiled plan artifact is missing or changed"}
	}
	// Reject non-v2 manifests even if a stored plan payload somehow bypassed v2 planning.
	if _, err := ParseUnifiedAppManifestV2(artifact.Manifest); err != nil {
		return nil, workspaceConfigHTTPError{status: 409, message: "unified app compiled plan manifest must be v2"}
	}
	return &store.UnifiedAppBundle{AppID: appID, SourceHash: sourceHash, BundleJS: artifact.BundleJS, Manifest: artifact.Manifest}, nil
}

// executionCompilerSelections uses one set-based contract read and requires an exact result for every reviewed operation.
func executionCompilerSelections(ctx context.Context, repository store.ServiceContractEndpointSelectionBatchStore, selections []models.SDKSelection, services []sdkResolvedService) ([]executionCompilerSelection, error) {
	keys, err := executionCompilerServiceKeys(selections, services)
	if err != nil {
		return nil, err
	}
	requests := make([]store.ServiceContractEndpointSelection, 0, len(selections))
	want := make(map[int]map[string]bool, len(selections))
	for index, selection := range selections {
		// Event-only services contribute no physical method bindings to the compiler.
		if len(selection.OperationNames) == 0 {
			continue
		}
		// A changing operation catalogue cannot be represented by stable source-level methods.
		if selection.SelectAll {
			return nil, workspaceConfigHTTPError{status: 400, message: "unified app source requires explicit operations"}
		}
		want[index] = make(map[string]bool, len(selection.OperationNames))
		for _, name := range selection.OperationNames {
			want[index][name] = true
		}
		requests = append(requests, store.ServiceContractEndpointSelection{SelectionIndex: index, ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID, OperationNames: selection.OperationNames, EndpointNames: selection.OperationNames})
	}
	// Event-only code has no physical contract rows to resolve.
	if len(requests) == 0 {
		return []executionCompilerSelection{}, nil
	}
	matches, err := repository.ListServiceContractEndpointsForSelections(ctx, requests, nil)
	// A failed local snapshot read cannot be replaced by broader workspace discovery.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: 503, message: "unified app operation contracts are unavailable"}
	}
	return bindExecutionCompilerMatches(selections, keys, want, matches)
}

// executionCompilerServiceKeys binds authored aliases by resolver index instead of collapsing identical service IDs.
func executionCompilerServiceKeys(selections []models.SDKSelection, services []sdkResolvedService) ([]string, error) {
	// Resolver output preserves authored selection order, including two aliases of one service ID.
	if len(services) != len(selections) {
		return nil, workspaceConfigHTTPError{status: 409, message: "unified app service scope changed during planning"}
	}
	keys := make([]string, len(services))
	for index, service := range services {
		// Index binding prevents one alias from replacing a sibling with the same provider identity.
		if service.ServiceID != selections[index].ServiceID || service.ServiceVersionID != selections[index].ServiceVersionID || service.PublicTarget == "" {
			return nil, workspaceConfigHTTPError{status: 409, message: "unified app service scope changed during planning"}
		}
		keys[index] = service.PublicTarget
	}
	return keys, nil
}

// bindExecutionCompilerMatches checks cardinality and identity before producing a deterministic compiler specification.
func bindExecutionCompilerMatches(selections []models.SDKSelection, keys []string, want map[int]map[string]bool, matches []store.ServiceContractEndpointMatch) ([]executionCompilerSelection, error) {
	pins := make([]executionCompilerSelection, 0, len(matches))
	for _, match := range matches {
		index := match.SelectionIndex
		// A row outside the requested batch, missing ID, or duplicate name cannot gain capability authority.
		if index < 0 || index >= len(selections) || match.Endpoint.ID == [16]byte{} || !want[index][match.Endpoint.Name] {
			return nil, workspaceConfigHTTPError{status: 409, message: "unified app operation scope changed during planning"}
		}
		delete(want[index], match.Endpoint.Name)
		selection := selections[index]
		key := keys[index]
		// A missing authored alias would make fused.fetch route to a different method name.
		if key == "" {
			return nil, workspaceConfigHTTPError{status: 409, message: "unified app service scope changed during planning"}
		}
		pins = append(pins, executionCompilerSelection{Service: key, Operation: match.Endpoint.Name, ServiceID: selection.ServiceID.String(), ServiceVersionID: selection.ServiceVersionID.String(), EndpointID: match.Endpoint.ID.String()})
	}
	for _, remaining := range want {
		// Partial snapshot results must fail instead of silently dropping an authored method.
		if len(remaining) != 0 {
			return nil, workspaceConfigHTTPError{status: 409, message: "unified app operation scope changed during planning"}
		}
	}
	sort.Slice(pins, func(left, right int) bool {
		if pins[left].Service == pins[right].Service {
			return pins[left].Operation < pins[right].Operation
		}
		return pins[left].Service < pins[right].Service
	})
	return pins, nil
}

// runExecutionCompiler invokes the Engine-owned compiler with bounded source and private temporary artifacts.
func runExecutionCompiler(ctx context.Context, source string, pins []executionCompilerSelection, bridgeGroups ...[]models.BridgeBinding) (*executionPlanArtifact, error) {
	release, err := admitExecutionCompile(ctx)
	// Limit the aggregate compiler and inspection footprint before creating temporary files or processes.
	if err != nil {
		return nil, err
	}
	defer release()
	compiler := resolveCompilerBinaryPath()
	dir, err := os.MkdirTemp("", "fused-execution-compile-")
	// Compilation cannot isolate temporary inputs without a writable scratch directory.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: 503, message: "unified app compiler storage is unavailable"}
	}
	defer os.RemoveAll(dir)
	paths := []string{filepath.Join(dir, "app.ts"), filepath.Join(dir, "spec.json"), filepath.Join(dir, "bundle.js"), filepath.Join(dir, "digest.json")}
	var bridges []models.BridgeBinding
	// Accept an optional single bridge binding slice so callers without bridges keep the signature concise.
	if len(bridgeGroups) > 0 {
		bridges = bridgeGroups[0]
	}
	spec, _ := json.Marshal(map[string]any{"entryFile": paths[0], "selectedOperations": pins, "selectedBridges": bridges})
	// Source and spec remain private to this one bounded compiler invocation.
	if err := os.WriteFile(paths[0], []byte(source), 0600); err != nil {
		return nil, workspaceConfigHTTPError{status: 503, message: "unified app compiler storage is unavailable"}
	}
	if err := os.WriteFile(paths[1], spec, 0600); err != nil {
		return nil, workspaceConfigHTTPError{status: 503, message: "unified app compiler storage is unavailable"}
	}
	// One deadline covers trusted compilation and the subsequent confined declaration inspection.
	compileCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	command := exec.CommandContext(compileCtx, "node", "--max-old-space-size=256", compiler, "--config", paths[1], "--out", paths[2], "--bundle-only", "true", "--digest", paths[3])
	command.Env = []string{"PATH=" + os.Getenv("PATH")}
	output := &executionCompilerOutput{}
	command.Stdout, command.Stderr = output, output
	err = command.Run()
	// Compiler diagnostics are returned in bounded form for source correction, never written to OTEL.
	if err != nil {
		return nil, executionCompilerFailure(compileCtx, err, output.bytes)
	}
	return readExecutionCompilerArtifacts(compileCtx, paths[2], paths[3])
}

// executionCompilerFailure distinguishes authoring errors from missing or stalled Engine compiler infrastructure.
func executionCompilerFailure(ctx context.Context, err error, output []byte) error {
	// A bounded compiler deadline should tell the caller the Engine build stalled, not blame TypeScript syntax.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || strings.Contains(string(output), "ETIMEDOUT") {
		return workspaceConfigHTTPError{status: 504, message: "unified app compiler timed out"}
	}
	var executableError *exec.Error
	// A missing Node runtime or compiler executable is a deployment fault.
	if errors.As(err, &executableError) {
		return workspaceConfigHTTPError{status: 503, message: "unified app compiler is unavailable"}
	}
	// Build errors can include source locations, but never full source or unbounded child output.
	return workspaceConfigHTTPError{status: 400, message: fmt.Sprintf("unified app compile failed: %.1024s", strings.TrimSpace(string(output)))}
}

// readExecutionCompilerArtifacts validates byte identity before a plan can retain executable source.
func readExecutionCompilerArtifacts(ctx context.Context, bundlePath, digestPath string) (*executionPlanArtifact, error) {
	bundle, digest, err := readBoundedCompilerOutputs(bundlePath, digestPath)
	if err != nil {
		return nil, err
	}
	var identity struct {
		BundleDigest string `json:"bundle_digest"`
	}
	// The digest sidecar must identify exactly the bytes retained in the plan.
	if json.Unmarshal(digest, &identity) != nil || identity.BundleDigest != store.UnifiedAppBundleDigest(bundle) {
		return nil, workspaceConfigHTTPError{status: 503, message: "unified app compiler artifact digest mismatch"}
	}
	manifest, err := sandbox.InspectCapabilityBundle(ctx, bundle)
	// Top-level source is executable too: evaluate it only inside the OS-confined worker.
	if err != nil {
		return nil, unifiedAppBundleInspectionError(err)
	}
	// Reject malformed or non-v2 manifests before returning executable bundle bytes to the planner.
	if _, err := ParseUnifiedAppManifestV2(manifest); err != nil {
		return nil, workspaceConfigHTTPError{status: 400, message: "unified app manifest is invalid"}
	}
	return &executionPlanArtifact{Digest: identity.BundleDigest, BundleJS: string(bundle), Manifest: manifest}, nil
}

// readBoundedCompilerOutputs keeps compiler products finite before the plan serializes them into JSONB.
func readBoundedCompilerOutputs(bundlePath, digestPath string) ([]byte, []byte, error) {
	bundle, bundleErr := readBoundedCompilerFile(bundlePath, 2<<20)
	digest, digestErr := readBoundedCompilerFile(digestPath, 1<<10)
	// Missing outputs indicate a compiler packaging fault rather than an authoring error.
	if bundleErr != nil || digestErr != nil {
		return nil, nil, workspaceConfigHTTPError{status: 503, message: "unified app compiler produced invalid artifacts"}
	}
	// Size checks also cap the in-transaction immutable artifact write.
	if len(bundle) == 0 {
		return nil, nil, workspaceConfigHTTPError{status: 503, message: "unified app compiler produced invalid artifacts"}
	}
	return bundle, digest, nil
}
