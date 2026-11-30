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

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

const isolatedProgramBundle = `
globalThis.FusedExecutionManifest = {schemaVersion:1};
let calls = 0;
globalThis.FusedUnifiedApp = {
  input: {parse(v) { return v; }}, output: {parse(v) { return v; }},
  execute: async ({input}) => {
    // A reused runtime would leak both module state and prototype mutations.
    if (++calls !== 1 || Object.prototype.previousCaller) throw new Error("state leaked");
    Object.prototype.previousCaller = input.name;
    // Cancellation must not poison the shared program or a subsequent runtime.
    if (input.spin) { while (true) {} }
    return {name: input.name, now: Date.now(), random: Math.random()};
  }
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

// loadZodFixture reads the compiled live-greeting Zod bundle fixture.
func loadZodFixture(t testing.TB) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "live_greeting.bundle.js"))
	if err != nil {
		t.Fatalf("read zod fixture: %v", err)
	}
	return raw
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
	wasmOut, err := eng.RunSource(context.Background(), []byte(isolatedProgramBundle), input, &testHost{}, control)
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
	if err != nil || string(manifest) != `{"schemaVersion":1}` {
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
				output, runErr := eng.Run(context.Background(), program, input, host, control)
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
	if err != nil || !strings.Contains(string(manifest), `"schemaVersion":1`) {
		t.Fatalf("inspect zod bundle: manifest=%s err=%v", manifest, err)
	}
	host := &testHost{}
	control := executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 99}
	output, err := eng.Run(context.Background(), program, json.RawMessage(`{"name":"Lin"}`), host, control)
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
	output, err := eng.RunSource(context.Background(), []byte(bundle), json.RawMessage(`{}`), host, control)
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
		bundle := `globalThis.FusedUnifiedApp={input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{throw {toString(){return "private getter"},get stack(){throw new Error("no")}}}};`
		_, err := eng.RunSource(context.Background(), []byte(bundle), json.RawMessage(`{}`), &testHost{}, control)
		detail := executionappvm.PrivateDiagnostic(err)
		if detail == nil || detail.Phase != "execute" || detail.Message != "private getter" || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected diagnostic: %#v, %v", detail, err)
		}
	})

	t.Run("inline source map remapping", func(t *testing.T) {
		sourceMap := base64.StdEncoding.EncodeToString([]byte(`{"version":3,"sources":["unified-app.ts"],"names":[],"mappings":"AAiBA;AAAA"}`))
		bundle := `globalThis.FusedUnifiedApp={input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{throw new Error("private mapped error")}};` + "\n//# sourceMappingURL=data:application/json;base64," + sourceMap
		program, err := eng.Compile(context.Background(), []byte(bundle))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		_, err = eng.Run(context.Background(), program, json.RawMessage(`{}`), &testHost{}, control)
		detail := executionappvm.PrivateDiagnostic(err)
		if detail == nil || !strings.Contains(detail.Stack, "unified-app.ts:18") || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected mapped stack: %#v, %v", detail, err)
		}
	})

	t.Run("external source map rejected", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})};` + "\n//# sourceMappingURL=https://evil.example/app.js.map"
		if _, err := eng.Compile(context.Background(), []byte(bundle)); err == nil {
			t.Fatal("expected external source map to be rejected")
		}
	})

	t.Run("output validation retains raw output", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={input:{parse(v){return v}},output:{parse(){throw new Error("private output path")}},execute:async()=>({privateOutput:"retained"})};`
		_, err := eng.RunSource(context.Background(), []byte(bundle), json.RawMessage(`{}`), &testHost{}, control)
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
		_, err = eng.Run(ctx, program, json.RawMessage(`{"spin":true}`), &testHost{}, control)
		detail := executionappvm.PrivateDiagnostic(err)
		if err == nil || detail == nil || detail.Phase != "timeout" {
			t.Fatalf("expected timeout diagnostic, got err=%v detail=%#v", err, detail)
		}
		// Subsequent invocation on the same program and engine must succeed.
		out, err := eng.Run(context.Background(), program, json.RawMessage(`{"name":"recovered"}`), &testHost{}, control)
		if err != nil || !strings.Contains(string(out), `"name":"recovered"`) {
			t.Fatalf("engine poisoned after timeout: out=%s err=%v", out, err)
		}
	})

	t.Run("memory bomb bounded by JS_SetMemoryLimit", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{const buf = new Uint8Array(80 * 1024 * 1024); buf[0] = 1; return {n: buf.length};}};`
		_, err := eng.RunSource(context.Background(), []byte(bundle), json.RawMessage(`{}`), &testHost{}, control)
		if err == nil {
			t.Fatal("expected memory bomb to fail")
		}
		out, err := eng.RunSource(context.Background(), []byte(isolatedProgramBundle), json.RawMessage(`{"name":"after-oom"}`), &testHost{}, control)
		if err != nil || !strings.Contains(string(out), `"name":"after-oom"`) {
			t.Fatalf("engine unhealthy after OOM: out=%s err=%v", out, err)
		}
	})

	t.Run("deep recursion bounded by stack limit", func(t *testing.T) {
		bundle := `globalThis.FusedUnifiedApp={input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{const f=(n)=>1+f(n+1); return {n:f(0)};}};`
		_, err := eng.RunSource(context.Background(), []byte(bundle), json.RawMessage(`{}`), &testHost{}, control)
		if err == nil {
			t.Fatal("expected stack overflow to fail")
		}
	})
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
			if _, err := eng.Run(context.Background(), wasmProg, input, &testHost{}, control); err != nil {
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
				if _, err := parallelEng.Run(context.Background(), prog, input, &testHost{}, control); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
