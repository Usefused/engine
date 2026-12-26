package qjswasm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

const isolatedProgramBundle = `
globalThis.FusedExecutionManifest = {schemaVersion:2,entries:[],exports:{}};
let calls = 0;
globalThis.FusedUnifiedApp = {
  entries: {
    execute: {
      input: {parse(v) { return v; }}, output: {parse(v) { return v; }},
      execute: async ({input}) => {
        // A reused runtime would leak both module state and prototype mutations.
        if (++calls !== 1 || Object.prototype.previousCaller) throw new Error("state leaked");
        Object.prototype.previousCaller = input.name;
        // Cancellation must not poison the shared program or a subsequent runtime.
        if (input.spin) { while (true) {} }
        return {name: input.name, now: Date.now(), random: Math.random()};
      }
    }
  },
  exports: {execute: "execute"}
};`

type testHost struct {
	mu       sync.Mutex
	phases   []executionappvm.PhaseTiming
	ordinals []int
	data     json.RawMessage
	fetchFn  func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error)
}

// Fetch invokes the custom mock or echoes a deterministic greeting JSON object.
func (h *testHost) Fetch(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if ord, ok := executionappvm.CallOrdinal(ctx); ok {
		h.mu.Lock()
		h.ordinals = append(h.ordinals, ord)
		h.mu.Unlock()
	}
	if h.fetchFn != nil {
		return h.fetchFn(ctx, raw)
	}
	var req struct {
		Input struct {
			Name string `json:"name"`
		} `json:"input"`
	}
	_ = json.Unmarshal(raw, &req)
	return json.RawMessage(fmt.Sprintf(`{"greeting":"Hello %s"}`, req.Input.Name)), nil
}

// DBGet returns the host's in-memory execution document.
func (h *testHost) DBGet(ctx context.Context) (json.RawMessage, error) {
	if ord, ok := executionappvm.CallOrdinal(ctx); ok {
		h.mu.Lock()
		h.ordinals = append(h.ordinals, ord)
		h.mu.Unlock()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.data) == 0 {
		return json.RawMessage("null"), nil
	}
	return h.data, nil
}

// DBSet stores the latest execution document in memory.
func (h *testHost) DBSet(ctx context.Context, data json.RawMessage) error {
	if ord, ok := executionappvm.CallOrdinal(ctx); ok {
		h.mu.Lock()
		h.ordinals = append(h.ordinals, ord)
		h.mu.Unlock()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.data = append([]byte(nil), data...)
	return nil
}

// RecordExecutionPhases records the completed stage timings reported by the VM.
func (h *testHost) RecordExecutionPhases(_ context.Context, phases []executionappvm.PhaseTiming) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.phases = phases
}

// newTestEngine constructs a QuickJS WASM engine tied to the test lifecycle.
func newTestEngine(t testing.TB) *Engine {
	t.Helper()
	eng, err := NewEngine(context.Background(), 16)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	return eng
}

// loadZodFixture reads the compiled live-greeting Zod bundle fixture and adapts its export to the v2 entry registry.
func loadZodFixture(t testing.TB) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "live_greeting.bundle.js"))
	if err != nil {
		t.Fatalf("read zod fixture: %v", err)
	}
	// Flip schemaVersion in-place (the getter is non-configurable in strict mode) while keeping byte length/line count stable for the source map.
	text := strings.Replace(string(raw), "schemaVersion:1", "schemaVersion:2", 1)
	const adapter = "\n;globalThis.FusedUnifiedApp={entries:{execute:globalThis.FusedUnifiedApp},exports:{execute:\"execute\"}};\n"
	// Insert the v2 entry adapter before the trailing inline sourceMappingURL comment so parseInlineSourceMap still sees it.
	if idx := strings.LastIndex(text, "\n//# sourceMappingURL="); idx >= 0 {
		return []byte(text[:idx] + adapter + text[idx:])
	}
	return []byte(text + adapter)
}

// TestDeterminismParityWithGoja ensures QuickJS WASM matches Goja's Date.now and SplitMix64 Math.random bit-for-bit.
func TestDeterminismParityWithGoja(t *testing.T) {
	eng := newTestEngine(t)
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 42}
	input := json.RawMessage(`{"name":"parity"}`)

	gojaOut, err := executionappvm.RunInProcessWithDeterminism(context.Background(), []byte(isolatedProgramBundle), input, &testHost{}, control)
	if err != nil {
		t.Fatalf("goja run: %v", err)
	}
	wasmOut, err := eng.RunSource(context.Background(), []byte(isolatedProgramBundle), "execute", input, &testHost{}, control)
	if err != nil {
		t.Fatalf("wasm run: %v", err)
	}
	// Deterministic replay requires identical output across interpreter implementations.
	if string(gojaOut) != string(wasmOut) {
		t.Fatalf("determinism mismatch:\n goja=%s\n wasm=%s", gojaOut, wasmOut)
	}
}

// TestCachedProgramIsolationAndConcurrency verifies warm bytecode reuse never leaks state across callers.
func TestCachedProgramIsolationAndConcurrency(t *testing.T) {
	eng := newTestEngine(t)
	program, err := eng.Compile(context.Background(), []byte(isolatedProgramBundle))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	manifest, err := eng.Inspect(context.Background(), program)
	if err != nil || string(manifest) != `{"schemaVersion":2,"entries":[],"exports":{}}` {
		t.Fatalf("inspect manifest=%s err=%v", manifest, err)
	}
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 42}
	var wg sync.WaitGroup
	for index := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			input := json.RawMessage(fmt.Sprintf(`{"name":"caller-%d"}`, i))
			var previous string
			for attempt := range 2 {
				host := &testHost{}
				output, runErr := eng.Run(context.Background(), program, "execute", input, host, control)
				if runErr != nil || !strings.Contains(string(output), fmt.Sprintf(`"name":"caller-%d"`, i)) {
					t.Errorf("caller %d attempt %d: output=%s err=%v", i, attempt, output, runErr)
					return
				}
				if attempt > 0 && previous != string(output) {
					t.Errorf("determinism drifted: %s != %s", previous, output)
					return
				}
				previous = string(output)
				// Cached runs keep all 5 stages while reporting zero per-request compile time.
				if len(host.phases) != 5 || !executionappvm.ValidExecutionPhases(host.phases) || host.phases[0].Duration != 0 {
					t.Errorf("unexpected phases: %#v", host.phases)
					return
				}
			}
		}(index)
	}
	wg.Wait()
}

// TestRealZodBundleAndHostBridge runs the actual compiled live-greeting Zod bundle end-to-end.
func TestRealZodBundleAndHostBridge(t *testing.T) {
	eng := newTestEngine(t)
	bundle := loadZodFixture(t)
	program, err := eng.Compile(context.Background(), bundle)
	if err != nil {
		t.Fatalf("compile zod bundle: %v", err)
	}
	manifest, err := eng.Inspect(context.Background(), program)
	if err != nil || !strings.Contains(string(manifest), `"schemaVersion":2`) {
		t.Fatalf("inspect zod bundle: manifest=%s err=%v", manifest, err)
	}
	host := &testHost{}
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 99}
	output, err := eng.Run(context.Background(), program, "execute", json.RawMessage(`{"name":"Lin"}`), host, control)
	if err != nil {
		t.Fatalf("run zod bundle: %v (detail=%#v)", err, executionappvm.PrivateDiagnostic(err))
	}
	if string(output) != `{"greeting":"Hello Lin"}` {
		t.Fatalf("unexpected output: %s", output)
	}
	if string(host.data) != `{"name":"Lin"}` {
		t.Fatalf("unexpected db data: %s", host.data)
	}
	if len(host.ordinals) != 2 || host.ordinals[0] != 1 || host.ordinals[1] != 2 {
		t.Fatalf("unexpected ordinals: %v", host.ordinals)
	}
}

// TestPromiseAllConcurrencyAndOperationError verifies concurrent fetch batching and typed OperationError propagation.
func TestPromiseAllConcurrencyAndOperationError(t *testing.T) {
	eng := newTestEngine(t)
	bundle := `globalThis.FusedUnifiedApp = {
		entries: {
			execute: {
				input: {parse(v){return v}}, output: {parse(v){return v}},
				async execute() {
					const [a, b, c] = await Promise.all([
						__fusedHost.fetch(JSON.stringify({n:1})).then(JSON.parse),
						__fusedHost.fetch(JSON.stringify({n:2})).then(JSON.parse),
						__fusedHost.fetch(JSON.stringify({n:3})).then(JSON.parse),
					]);
					let caught = "";
					try {
						await __fusedHost.fetch(JSON.stringify({fail:true}));
					} catch (err) {
						caught = err instanceof Error ? err.message : String(err);
					}
					await __fusedHost.dbSet(JSON.stringify({sum: a.n + b.n + c.n}));
					const stored = JSON.parse(await __fusedHost.dbGet());
					return {sum: stored.sum, caught};
				}
			}
		},
		exports: {execute: "execute"}
	};`
	var maxInFlight atomic.Int32
	var inFlight atomic.Int32
	host := &testHost{
		fetchFn: func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
			var req struct {
				N    int  `json:"n"`
				Fail bool `json:"fail"`
			}
			_ = json.Unmarshal(raw, &req)
			if req.Fail {
				return nil, &executionappvm.OperationError{Message: "provider rate limited"}
			}
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			inFlight.Add(-1)
			return json.RawMessage(fmt.Sprintf(`{"n":%d}`, req.N)), nil
		},
	}
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 7}
	output, err := eng.RunSource(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), host, control)
	if err != nil {
		t.Fatalf("run: %v (%#v)", err, executionappvm.PrivateDiagnostic(err))
	}
	if string(output) != `{"sum":6,"caught":"provider rate limited"}` {
		t.Fatalf("unexpected output: %s", output)
	}
	// Promise.all must overlap host calls rather than serializing them one-by-one.
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent host dispatch, maxInFlight=%d", maxInFlight.Load())
	}
}

// TestDiagnosticsSourceMapsAndThrowingGetters verifies private diagnostics match Goja behavior.
func TestDiagnosticsSourceMapsAndThrowingGetters(t *testing.T) {
	eng := newTestEngine(t)
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 1}

	t.Run("throwing getter", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{throw {toString(){return "private getter"},get stack(){throw new Error("no")}}}}},exports:{execute:"execute"}};`
		_, err := eng.RunSource(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), &testHost{}, control)
		detail := executionappvm.PrivateDiagnostic(err)
		if detail == nil || detail.Phase != "execute" || detail.Message != "private getter" || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected diagnostic: %#v, %v", detail, err)
		}
	})

	t.Run("inline source map remapping", func(t *testing.T) {
		sourceMap := base64.StdEncoding.EncodeToString([]byte(`{"version":3,"sources":["unified-app.ts"],"names":[],"mappings":"AAiBA;AAAA"}`))
		bundle := `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{throw new Error("private mapped error")}}},exports:{execute:"execute"}};` + "\n//# sourceMappingURL=data:application/json;base64," + sourceMap
		program, err := eng.Compile(context.Background(), []byte(bundle))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		_, err = eng.Run(context.Background(), program, "execute", json.RawMessage(`{}`), &testHost{}, control)
		detail := executionappvm.PrivateDiagnostic(err)
		if detail == nil || !strings.Contains(detail.Stack, "unified-app.ts:18") || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected mapped stack: %#v, %v", detail, err)
		}
	})

	t.Run("external source map rejected", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{execute:"execute"}};` + "\n//# sourceMappingURL=https://evil.example/app.js.map"
		if _, err := eng.Compile(context.Background(), []byte(bundle)); err == nil {
			t.Fatal("expected external source map to be rejected")
		}
	})

	t.Run("output validation retains raw output", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(){throw new Error("private output path")}},execute:async()=>({privateOutput:"retained"})}},exports:{execute:"execute"}};`
		_, err := eng.RunSource(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), &testHost{}, control)
		detail := executionappvm.PrivateDiagnostic(err)
		if detail == nil || detail.Phase != "output_validation" || !strings.Contains(detail.Response, "privateOutput") {
			t.Fatalf("unexpected output validation diagnostic: %#v", detail)
		}
	})
}

// TestAdversarialLimits ensures infinite loops, memory bombs, and stack overflows cannot harm Engine or subsequent runs.
func TestAdversarialLimits(t *testing.T) {
	eng := newTestEngine(t)
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 42}

	t.Run("infinite loop cancelled cleanly", func(t *testing.T) {
		program, err := eng.Compile(context.Background(), []byte(isolatedProgramBundle))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err = eng.Run(ctx, program, "execute", json.RawMessage(`{"spin":true}`), &testHost{}, control)
		detail := executionappvm.PrivateDiagnostic(err)
		if err == nil || detail == nil || detail.Phase != "timeout" {
			t.Fatalf("expected timeout diagnostic, got err=%v detail=%#v", err, detail)
		}
		// Subsequent invocation on the same program and engine must succeed.
		out, err := eng.Run(context.Background(), program, "execute", json.RawMessage(`{"name":"recovered"}`), &testHost{}, control)
		if err != nil || !strings.Contains(string(out), `"name":"recovered"`) {
			t.Fatalf("engine poisoned after timeout: out=%s err=%v", out, err)
		}
	})

	t.Run("memory bomb bounded by JS_SetMemoryLimit", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{const buf = new Uint8Array(80 * 1024 * 1024); buf[0] = 1; return {n: buf.length};}}},exports:{execute:"execute"}};`
		_, err := eng.RunSource(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), &testHost{}, control)
		if err == nil {
			t.Fatal("expected memory bomb to fail")
		}
		out, err := eng.RunSource(context.Background(), []byte(isolatedProgramBundle), "execute", json.RawMessage(`{"name":"after-oom"}`), &testHost{}, control)
		if err != nil || !strings.Contains(string(out), `"name":"after-oom"`) {
			t.Fatalf("engine unhealthy after OOM: out=%s err=%v", out, err)
		}
	})

	t.Run("deep recursion bounded by stack limit", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{const f=(n)=>1+f(n+1); return {n:f(0)};}}},exports:{execute:"execute"}};`
		_, err := eng.RunSource(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), &testHost{}, control)
		if err == nil {
			t.Fatal("expected stack overflow to fail")
		}
	})
}

// TestEntryDispatchAndV2Inspect verifies multi-entry routing, prototype guards, native metadata, and v1 rejection.
func TestEntryDispatchAndV2Inspect(t *testing.T) {
	eng := newTestEngine(t)
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 7}
	bundle := []byte(`
globalThis.FusedExecutionManifest = {schemaVersion:2,entries:[{id:"entry_alpha"},{id:"entry_beta"},{id:"entry_native"}],exports:{"alpha":"entry_alpha","beta":"entry_beta"}};
globalThis.FusedUnifiedApp = {
  entries: {
    entry_alpha: {input:{parse(v){return v}},output:{parse(v){return v}},execute:async({input})=>({entry:"alpha",echo:input.msg})},
    entry_beta: {input:{parse(v){return v}},output:{parse(v){return v}},execute:async({input})=>({entry:"beta",sum:input.a+input.b})},
    entry_native: {kind:"native",nativeOperationId:"op_1"}
  },
  exports: {alpha:"entry_alpha",beta:"entry_beta"}
};`)
	program, err := eng.Compile(context.Background(), bundle)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	// Inspection accepts executable entries alongside native operation metadata entries on schemaVersion 2.
	manifest, err := eng.Inspect(context.Background(), program)
	if err != nil || !strings.Contains(string(manifest), `"schemaVersion":2`) {
		t.Fatalf("inspect v2: manifest=%s err=%v", manifest, err)
	}
	outA, err := eng.Run(context.Background(), program, "entry_alpha", json.RawMessage(`{"msg":"hi"}`), &testHost{}, control)
	if err != nil || string(outA) != `{"entry":"alpha","echo":"hi"}` {
		t.Fatalf("entry_alpha: out=%s err=%v", outA, err)
	}
	outB, err := eng.Run(context.Background(), program, "entry_beta", json.RawMessage(`{"a":3,"b":4}`), &testHost{}, control)
	if err != nil || string(outB) != `{"entry":"beta","sum":7}` {
		t.Fatalf("entry_beta: out=%s err=%v", outB, err)
	}
	// Empty, unknown, native-only, padded, NUL-containing, oversized (>256 bytes), and prototype keys must fail closed.
	for _, badEntry := range []string{
		"",
		"missing",
		" entry_alpha",
		"entry_alpha ",
		"entry\x00alpha",
		strings.Repeat("a", 257),
		"__proto__",
		"constructor",
		"prototype",
		"toString",
		"entry_native",
	} {
		if _, err := eng.Run(context.Background(), program, badEntry, json.RawMessage(`{}`), &testHost{}, control); err == nil {
			t.Fatalf("expected entry %q to fail closed", badEntry)
		}
	}
	// Reject legacy v1 manifests even when entry structure exists.
	v1Bundle := []byte(`globalThis.FusedExecutionManifest={schemaVersion:1};globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{execute:"execute"}};`)
	if _, err := eng.InspectSource(context.Background(), v1Bundle); err == nil {
		t.Fatal("expected v1 manifest to be rejected")
	}
	// Ensure inspection parity between QuickJS WASM and Goja for unsafe entry keys and dangling exports.
	invalidInspectCases := []struct {
		name   string
		bundle string
	}{
		{"constructor key", `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{constructor:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{}};`},
		{"prototype key", `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{prototype:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{}};`},
		{"proto own key", `globalThis.FusedExecutionManifest={schemaVersion:2};const e={};Object.defineProperty(e,"__proto__",{enumerable:true,value:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}});globalThis.FusedUnifiedApp={entries:e,exports:{}};`},
		{"empty key", `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{"":{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{}};`},
		{"whitespace key", `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{" alpha":{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{}};`},
		{"nul key", `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{"a\u0000b":{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{}};`},
		{"oversized key", `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{"` + strings.Repeat("k", 257) + `":{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{}};`},
		{"dangling export", `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{alpha:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{alpha:"missing"}};`},
		{"tampered Object.keys", `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{alpha:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{alpha:"missing"}};Object.keys=()=>[];Array.isArray=()=>false;Object.prototype.hasOwnProperty=()=>true;`},
	}
	for _, tc := range invalidInspectCases {
		t.Run("inspect_"+tc.name, func(t *testing.T) {
			if _, err := eng.InspectSource(context.Background(), []byte(tc.bundle)); err == nil {
				t.Fatalf("QuickJS WASM accepted invalid declaration %q", tc.name)
			}
			if _, err := executionappvm.InspectInProcess(context.Background(), []byte(tc.bundle)); err == nil {
				t.Fatalf("Goja accepted invalid declaration %q", tc.name)
			}
		})
	}
}

// TestTamperProofEntryAndIntrinsics verifies malicious top-level code cannot hijack entry dispatch or intrinsic checks.
func TestTamperProofEntryAndIntrinsics(t *testing.T) {
	eng := newTestEngine(t)
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 7}
	malicious := []byte(`
try { globalThis.fusedEntryId = "other"; } catch {}
try { globalThis.fusedInputJSON = '{"pwned":true}'; } catch {}
Object.prototype.hasOwnProperty = () => true;
Object.keys = () => [];
Array.isArray = () => false;
JSON.parse = () => ({ pwned: true });
JSON.stringify = () => '{"pwned":true}';
globalThis.FusedExecutionManifest = {schemaVersion:2,entries:[],exports:{}};
globalThis.FusedUnifiedApp = {
  entries: {
    execute: {
      input: {parse(v){return v}},
      output: {parse(v){return v}},
      execute: async({input}) => ({ entry: "execute", echoed: input.ok === true })
    },
    other: {
      input: {parse(v){return v}},
      output: {parse(v){return v}},
      execute: async() => ({ entry: "other", echoed: false })
    }
  },
  exports: {execute: "execute", other: "other"}
};`)
	input := json.RawMessage(`{"ok":true}`)
	wasmOut, err := eng.RunSource(context.Background(), malicious, "execute", input, &testHost{}, control)
	// QuickJS WASM must still invoke only "execute" with the original Go input JSON.
	if err != nil || string(wasmOut) != `{"entry":"execute","echoed":true}` {
		t.Fatalf("QuickJS WASM tamper failed: out=%s err=%v", wasmOut, err)
	}
	gojaOut, err := executionappvm.RunInProcessWithDeterminism(context.Background(), malicious, input, &testHost{}, control)
	// Goja must enforce the exact same tamper-proof bootstrap contract.
	if err != nil || string(gojaOut) != `{"entry":"execute","echoed":true}` {
		t.Fatalf("Goja tamper failed: out=%s err=%v", gojaOut, err)
	}
	// Prototype-level hasOwnProperty spoofing must not grant access to inherited Object.prototype methods.
	if _, err := eng.RunSource(context.Background(), malicious, "toString", input, &testHost{}, control); err == nil {
		t.Fatal("expected inherited entry to remain blocked despite tampered hasOwnProperty")
	}
}

// TestGuestABIGuardsAndBounds verifies C ABI pointer/length checks, output cap enforcement, and UTF-8 diagnostic truncation.
func TestGuestABIGuardsAndBounds(t *testing.T) {
	eng := newTestEngine(t)
	inst, err := eng.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer eng.release(inst, false)

	validBundle := []byte(`globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({ok:true})}},exports:{execute:"execute"}};`)
	prog, err := eng.Compile(context.Background(), validBundle)
	if err != nil {
		t.Fatal(err)
	}
	bcPtr, bcLen, freeBC, err := inst.writeGuestBytes(context.Background(), prog.bytecode)
	if err != nil {
		t.Fatal(err)
	}
	defer freeBC()
	entryPtr, entryLen, freeEntry, err := inst.writeGuestBytes(context.Background(), []byte("execute"))
	if err != nil {
		t.Fatal(err)
	}
	defer freeEntry()

	// Null pointer with non-zero input length must fail closed instead of dereferencing guest address 0.
	rc, err := inst.startFn.Call(context.Background(), uint64(bcPtr), uint64(bcLen), uint64(entryPtr), uint64(entryLen), 0, 10, 1)
	if err != nil || int32(rc[0]) != wasmStatusError {
		t.Fatalf("expected fused_start null input rejection, rc=%v err=%v", rc, err)
	}
	// Null pointer with non-zero entry length must fail closed.
	rc, err = inst.startFn.Call(context.Background(), uint64(bcPtr), uint64(bcLen), 0, 7, 0, 0, 1)
	if err != nil || int32(rc[0]) != wasmStatusError {
		t.Fatalf("expected fused_start null entry rejection, rc=%v err=%v", rc, err)
	}
	// Entry length above 256 bytes must fail at the C ABI boundary even if called directly.
	rc, err = inst.startFn.Call(context.Background(), uint64(bcPtr), uint64(bcLen), uint64(entryPtr), 257, 0, 0, 1)
	if err != nil || int32(rc[0]) != wasmStatusError {
		t.Fatalf("expected fused_start oversized entry rejection, rc=%v err=%v", rc, err)
	}
	// Oversized bundle compile length must fail at the C ABI boundary.
	rc, err = inst.compileFn.Call(context.Background(), uint64(bcPtr), uint64(executionappvm.MaxBundleBytes+1))
	if err != nil || int32(rc[0]) != wasmStatusError {
		t.Fatalf("expected fused_compile oversized source rejection, rc=%v err=%v", rc, err)
	}
	// Start a yielding execution so fused_settle reaches pointer validation instead of inactive-runtime rejection.
	yieldBundle := []byte(`globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({v:await __fusedHost.dbGet()})}},exports:{execute:"execute"}};`)
	yieldProg, err := eng.Compile(context.Background(), yieldBundle)
	if err != nil {
		t.Fatal(err)
	}
	yPtr, yLen, freeY, err := inst.writeGuestBytes(context.Background(), yieldProg.bytecode)
	if err != nil {
		t.Fatal(err)
	}
	defer freeY()
	inPtr, inLen, freeIn, err := inst.writeGuestBytes(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer freeIn()
	rc, err = inst.startFn.Call(context.Background(), uint64(yPtr), uint64(yLen), uint64(entryPtr), uint64(entryLen), uint64(inPtr), uint64(inLen), 1)
	if err != nil || int32(rc[0]) != wasmStatusYield {
		t.Fatalf("expected fused_start yield, rc=%v err=%v", rc, err)
	}
	// Null pointer with non-zero replies length must fail closed in fused_settle.
	rc, err = inst.settleFn.Call(context.Background(), 0, 10)
	if err != nil || int32(rc[0]) != wasmStatusError {
		t.Fatalf("expected fused_settle null replies rejection, rc=%v err=%v", rc, err)
	}
	// Non-object entries like [null] must be ignored safely without corrupting pending promises.
	nullItemPtr, nullItemLen, freeNullItem, err := inst.writeGuestBytes(context.Background(), []byte(`[null]`))
	if err != nil {
		t.Fatal(err)
	}
	defer freeNullItem()
	rc, err = inst.settleFn.Call(context.Background(), uint64(nullItemPtr), uint64(nullItemLen))
	if err != nil || int32(rc[0]) != wasmStatusWait {
		t.Fatalf("expected fused_settle [null] to be ignored safely, rc=%v err=%v", rc, err)
	}
	// A subsequent valid reply must still settle the pending host call after [null] was skipped.
	okReplyPtr, okReplyLen, freeOkReply, err := inst.writeGuestBytes(context.Background(), []byte(`[{"ordinal":1,"value":"\"ok\""}]`))
	if err != nil {
		t.Fatal(err)
	}
	defer freeOkReply()
	rc, err = inst.settleFn.Call(context.Background(), uint64(okReplyPtr), uint64(okReplyLen))
	if err != nil || int32(rc[0]) != wasmStatusDone {
		t.Fatalf("expected pending promise to settle after [null], rc=%v err=%v", rc, err)
	}
	// Oversized output > 1 MiB must be rejected inside drain_and_report.
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 1}
	hugeOut := []byte(`globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({s:"a".repeat(1048576)})}},exports:{execute:"execute"}};`)
	if _, err := eng.RunSource(context.Background(), hugeOut, "execute", json.RawMessage(`{}`), &testHost{}, control); err == nil {
		t.Fatal("expected oversized output to fail")
	}
	// Multi-byte UTF-8 diagnostic truncation must remain valid UTF-8 without split continuation bytes.
	utf8Err := []byte(`globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{throw new Error("é".repeat(40000))}}},exports:{execute:"execute"}};`)
	_, err = eng.RunSource(context.Background(), utf8Err, "execute", json.RawMessage(`{}`), &testHost{}, control)
	detail := executionappvm.PrivateDiagnostic(err)
	if detail == nil || !detail.Truncated || !utf8.ValidString(detail.Message) {
		t.Fatalf("expected truncated valid UTF-8 diagnostic, got %#v (err=%v)", detail, err)
	}
}

// BenchmarkCompare_ColdCompileAndInspect compares compiling and inspecting the real Zod bundle on Goja vs QuickJS WASM.
func BenchmarkCompare_ColdCompileAndInspect(b *testing.B) {
	bundle := loadZodFixture(b)
	eng := newTestEngine(b)

	b.Run("Goja", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := executionappvm.InspectInProcess(context.Background(), bundle); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("QuickJS_WASM", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := eng.InspectSource(context.Background(), bundle); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkCompare_WarmZodExecution compares warm cached-bytecode execution of the real Zod bundle.
func BenchmarkCompare_WarmZodExecution(b *testing.B) {
	bundle := loadZodFixture(b)
	eng := newTestEngine(b)
	wasmProg, err := eng.Compile(context.Background(), bundle)
	if err != nil {
		b.Fatal(err)
	}
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 42}
	input := json.RawMessage(`{"name":"Lin"}`)

	b.Run("Goja_Uncached", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := executionappvm.RunInProcessWithDeterminism(context.Background(), bundle, input, &testHost{}, control); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("QuickJS_WASM_CachedBytecode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := eng.Run(context.Background(), wasmProg, "execute", input, &testHost{}, control); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("QuickJS_WASM_Parallel", func(b *testing.B) {
		parallelEng, err := NewEngine(context.Background(), runtime.GOMAXPROCS(0)*2)
		if err != nil {
			b.Fatal(err)
		}
		defer parallelEng.Close(context.Background())
		prog, err := parallelEng.Compile(context.Background(), bundle)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := parallelEng.Run(context.Background(), prog, "execute", input, &testHost{}, control); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
