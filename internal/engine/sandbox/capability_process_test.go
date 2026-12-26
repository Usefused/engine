package sandbox

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

type operationFailureProcessHost struct{ capabilityScriptTestHost }

// Fetch models the recorder's selected explanation without sending private provider data into the sandbox.
func (*operationFailureProcessHost) Fetch(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, &executionappvm.OperationError{Message: "No such price: price_example"}
}

// TestCapabilityWasmHostReplyPreservesOperationMessage verifies typed OperationError messages cross the WASM bridge as Error instances.
func TestCapabilityWasmHostReplyPreservesOperationMessage(t *testing.T) {
	const bundle = `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){try{await __fusedHost.fetch(JSON.stringify({}));return {caught:""};}catch(e){return {caught:e instanceof Error ? e.message : String(e)};}}}},exports:{execute:"execute"}};`
	control := CapabilityDeterminism{StartedAtUnixMs: 1700000000123, RandomSeed: 42}
	output, err := RunCapabilityScriptWithDeterminism(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), &operationFailureProcessHost{}, control)
	if err != nil || string(output) != `{"caught":"No such price: price_example"}` {
		t.Fatalf("unexpected operation failure result: output=%s err=%v", output, err)
	}
}

// TestCapabilityWasmPreservesInterpreterOrdinal verifies parent host context observes monotonic authored call order.
func TestCapabilityWasmPreservesInterpreterOrdinal(t *testing.T) {
	const bundle = `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},async execute({input}){const first=JSON.parse(await __fusedHost.fetch(JSON.stringify({input:{value:input.name}})));await __fusedHost.dbSet(JSON.stringify({id:first.id}));const second=JSON.parse(await __fusedHost.fetch(JSON.stringify({input:{value:first.id}})));return {id:second.id};}}},exports:{execute:"execute"}};`
	host := &capabilityScriptTestHost{}
	output, err := RunCapabilityScript(context.Background(), []byte(bundle), "execute", json.RawMessage(`{"name":"Jane"}`), host)
	if err != nil || string(output) != `{"id":"Jane"}` || string(host.data) != `{"id":"Jane"}` {
		t.Fatalf("wasm output=%s data=%s error=%v", output, host.data, err)
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	// Ordinal 2 belongs to dbSet, so the second fetch receives ordinal 3.
	if len(host.ordinals) != 2 || host.ordinals[0] != 1 || host.ordinals[1] != 3 {
		t.Fatalf("host ordinals = %v", host.ordinals)
	}
}

// TestInspectCapabilityBundleInWasm exercises a large authored bundle in the QuickJS WASM runtime.
func TestInspectCapabilityBundleInWasm(t *testing.T) {
	const declaration = `globalThis.FusedExecutionManifest={schemaVersion:2,entries:[],exports:{}};globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{execute:"execute"}};`
	bundle := []byte(declaration + strings.Repeat("/* bundled dependency padding */", 25000))
	manifest, err := InspectCapabilityBundle(context.Background(), bundle)
	if err != nil {
		t.Fatalf("wasm bundle inspection: %v", err)
	}
	const want = `{"schemaVersion":2,"entries":[],"exports":{}}`
	if string(manifest) != want {
		t.Fatalf("wasm manifest = %s", manifest)
	}
}

// TestCapabilityWorkerRoundTripsDeterminism verifies the WASM sandbox preserves the parent clock and seed.
func TestCapabilityWorkerRoundTripsDeterminism(t *testing.T) {
	if !IsCapabilityWorkerAvailable(context.Background()) {
		t.Fatal("QuickJS WASM worker must be available without OS-specific confinement")
	}
	const bundle = `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){return {time:Date.now(),random:Math.random()}}}},exports:{execute:"execute"}};`
	control := CapabilityDeterminism{StartedAtUnixMs: 1700000000123, RandomSeed: 42}
	host := &capabilityScriptTestHost{}
	first, err := RunCapabilityScriptWithDeterminism(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), host, control)
	if err != nil {
		t.Fatalf("first worker execution: %v", err)
	}
	second, err := RunCapabilityScriptWithDeterminism(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), host, control)
	if err != nil || string(first) != string(second) {
		t.Fatalf("worker replay differs: first=%s second=%s error=%v", first, second, err)
	}
}
