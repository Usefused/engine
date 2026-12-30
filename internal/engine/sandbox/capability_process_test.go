package sandbox

import (
	"context"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

// TestInspectCapabilityBundleInWasm exercises a large authored v1 capability_app bundle in the QuickJS WASM runtime.
func TestInspectCapabilityBundleInWasm(t *testing.T) {
	const declaration = `globalThis.FusedExecutionManifest={schemaVersion:1,kind:"capability_app",app:{name:"large-app",version:"1.0.0"},entries:{run:{idempotency:"off",inputSchema:{type:"object"},outputSchema:{type:"object"},operations:[]}}};globalThis.FusedCapabilityApp={kind:"capability_app",entryNames:["run"],invoke:async()=>"{}"};`
	bundle := []byte(declaration + strings.Repeat("/* bundled dependency padding */", 25000))
	raw, err := InspectCapabilityBundle(context.Background(), bundle)
	// Real WASM compilation and inspection must succeed for large v1 bundles.
	if err != nil {
		t.Fatalf("wasm bundle inspection: %v", err)
	}
	parsed, err := executionappvm.ParseCapabilityAppManifest(raw)
	// Parsed manifest must preserve exact app identity and entries without legacy fields.
	if err != nil || parsed.App.Name != "large-app" || parsed.App.Version != "1.0.0" || len(parsed.Entries) != 1 {
		t.Fatalf("wasm manifest = %s, parsed = %+v, err = %v", raw, parsed, err)
	}
}

// TestCapabilityWorkerAvailable verifies the embedded QuickJS WASM sandbox probes ready out of the box.
func TestCapabilityWorkerAvailable(t *testing.T) {
	// Embedded QuickJS WASM must initialize without OS-specific confinement helpers.
	if !IsCapabilityWorkerAvailable(context.Background()) {
		t.Fatal("QuickJS WASM worker must be available")
	}
}
