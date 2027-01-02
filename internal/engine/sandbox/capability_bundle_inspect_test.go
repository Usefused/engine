package sandbox

import (
	"context"
	"testing"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

// TestInspectCapabilityBundleReadsActualDeclarations checks QuickJS WASM evaluation of a clean v1 capability_app bundle.
func TestInspectCapabilityBundleReadsActualDeclarations(t *testing.T) {
	const source = `globalThis.FusedExecutionManifest={schemaVersion:1,kind:"capability_app",app:{name:"demo-app",version:"1.0.0"},entries:{ping:{idempotency:"off",inputSchema:{type:"object"},outputSchema:{type:"object"},operations:[]}}};globalThis.FusedCapabilityApp={kind:"capability_app",entryNames:["ping"],invoke:async()=>"{}"};`
	manifest, err := InspectCapabilityApp(context.Background(), []byte(source))
	// The inspected manifest must come from executing the immutable script itself and pass v1 schema checks.
	if err != nil || manifest.Kind != executionappvm.CapabilityAppKind || manifest.App.Name != "demo-app" || len(manifest.Entries) != 1 {
		t.Fatalf("manifest = %+v, err = %v", manifest, err)
	}
	raw, err := InspectCapabilityBundle(context.Background(), []byte(source))
	// JSON serialization must round-trip cleanly through ParseCapabilityAppManifest.
	if err != nil {
		t.Fatalf("InspectCapabilityBundle failed: %v", err)
	}
	if _, err := executionappvm.ParseCapabilityAppManifest(raw); err != nil {
		t.Fatalf("round-trip manifest failed: %v", err)
	}
}

// TestInspectCapabilityBundleHasNoHostBridge ensures top-level declarations cannot call provider effects or emit legacy manifests.
func TestInspectCapabilityBundleHasNoHostBridge(t *testing.T) {
	const effectSource = `globalThis.__fusedHost.fetch("{}"); globalThis.FusedExecutionManifest={schemaVersion:1};`
	// A top-level effect must fail without exposing any host primitive to the declaration evaluator.
	if _, err := InspectCapabilityBundle(context.Background(), []byte(effectSource)); err == nil {
		t.Fatal("expected top-level host effect to fail")
	}
	const legacySource = `globalThis.FusedExecutionManifest={schemaVersion:1,inputSchema:{type:"object"},outputSchema:{type:"object"},searchable:[],selectedOperations:[]};globalThis.FusedUnifiedApp={input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})};`
	// Legacy v0 buildUnifiedApp manifests must be rejected unconditionally with zero fallback.
	if _, err := InspectCapabilityBundle(context.Background(), []byte(legacySource)); err == nil {
		t.Fatal("expected legacy FusedUnifiedApp manifest to fail closed")
	}
}
