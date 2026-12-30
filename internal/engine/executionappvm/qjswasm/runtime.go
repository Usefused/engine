package qjswasm

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/go-sourcemap/sourcemap"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

//go:embed quickjs_worker.wasm
var quickjsWorkerWASM []byte

const (
	wasmStatusError = -1
	wasmStatusDone  = 0
	wasmStatusYield = 1
	wasmStatusWait  = 2

	// 1536 WASM pages (96 MiB) gives headroom above QuickJS's 64 MiB JS heap limit while bounding OOMs.
	maxMemoryPages = 1536
	// Discard pooled instances whose linear memory expanded past 16 MiB so spikes do not linger in RAM.
	maxPooledMemoryBytes = 16 << 20
	inspectTimeout       = 5 * time.Second
	// inspectEpochMs pins WASI clocks to a fixed deterministic epoch whenever no execution determinism is active.
	inspectEpochMs int64 = 0
)

// Engine owns a compiled wazero QuickJS runtime and a bounded pool of clean instances.
type Engine struct {
	runtime  wazero.Runtime
	compiled wazero.CompiledModule
	pool     chan *wasmInstance
	closed   atomic.Bool
}

// Program holds immutable QuickJS bytecode and its parsed inline source map for warm reuse.
type Program struct {
	bytecode  []byte
	sourceMap *sourcemap.Consumer
}

type wasmInstance struct {
	module       api.Module
	walltimeMs   atomic.Int64
	allocFn      api.Function
	freeFn       api.Function
	resPtrFn     api.Function
	resLenFn     api.Function
	resetFn      api.Function
	compileFn    api.Function
	inspectFn    api.Function
	inspectCapFn api.Function
	startFn      api.Function
	startEntryFn api.Function
	settleFn     api.Function
}

type phaseTrackerKey struct{}

type phaseTracker struct {
	mu      sync.Mutex
	cached  bool
	entries []executionappvm.PhaseTiming
	started time.Time
}

var fixedExecutionPhases = []string{"compilation", "initialization", "input_validation", "execute", "output_validation"}

// next records one Engine-defined execution stage transition using real monotonic wall time.
func (tracker *phaseTracker) next(name string) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	now := time.Now()
	// Ignore unexpected or repeated stage names so authored code cannot invent telemetry labels.
	if len(tracker.entries) >= len(fixedExecutionPhases) || name != fixedExecutionPhases[len(tracker.entries)] {
		return
	}
	// Close the previous stage duration once a later stage begins.
	if len(tracker.entries) > 0 {
		// Cached bytecode skips compilation; keep compilation duration at zero when initialization starts.
		if tracker.cached && len(tracker.entries) == 1 {
			tracker.entries[0].Duration = 0
		} else {
			tracker.entries[len(tracker.entries)-1].Duration = now.Sub(tracker.started)
		}
	}
	tracker.started = now
	tracker.entries = append(tracker.entries, executionappvm.PhaseTiming{Name: name, StartedAt: now})
}

// finish closes the final observed stage and marks whether execution failed.
func (tracker *phaseTracker) finish(failed bool) []executionappvm.PhaseTiming {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	// Invocations rejected before starting compilation emit no synthetic phase measurements.
	if len(tracker.entries) == 0 {
		return nil
	}
	last := &tracker.entries[len(tracker.entries)-1]
	last.Duration = time.Since(tracker.started)
	last.Failed = failed
	return tracker.entries
}

type zeroRandReader struct{}

// Read fills buffers with deterministic zeros so WASI never leaks host OS entropy.
func (zeroRandReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// NewEngine compiles the embedded QuickJS WASM module once and prepares an instance pool.
func NewEngine(ctx context.Context, poolSize int) (*Engine, error) {
	// Ensure a finite positive pool size even if the caller passes zero.
	if poolSize <= 0 {
		poolSize = 8
	}
	cfg := wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(maxMemoryPages)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)

	// Register WASI preview1 imports without granting filesystem, network, env, or stdio access.
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("instantiate wasi: %w", err)
	}
	// Expose only the fixed Engine phase-timing callback to WASM guests.
	if _, err := rt.NewHostModuleBuilder("fused").
		NewFunctionBuilder().
		WithFunc(hostPhaseTiming).
		Export("phase_timing").
		Instantiate(ctx); err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("instantiate fused host module: %w", err)
	}
	compiled, err := rt.CompileModule(ctx, quickjsWorkerWASM)
	// Clean up the wazero runtime when embedded WASM compilation fails at startup.
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("compile quickjs wasm: %w", err)
	}
	return &Engine{
		runtime:  rt,
		compiled: compiled,
		pool:     make(chan *wasmInstance, poolSize),
	}, nil
}

// Close shuts down the wazero runtime and every pooled WASM instance.
func (e *Engine) Close(ctx context.Context) error {
	// Make repeated Close calls idempotent.
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	for {
		// Drain and close all pooled instances before closing the parent runtime.
		select {
		case inst := <-e.pool:
			_ = inst.module.Close(ctx)
		default:
			return e.runtime.Close(ctx)
		}
	}
}

// hostPhaseTiming receives stage markers from the guest shim and records them on the caller's phaseTracker.
func hostPhaseTiming(ctx context.Context, mod api.Module, ptr, length uint32) {
	tracker, ok := ctx.Value(phaseTrackerKey{}).(*phaseTracker)
	// Ignore phase calls when no observer is attached (e.g., compile or inspect).
	if !ok || tracker == nil || length == 0 || length > 64 {
		return
	}
	raw, ok := mod.Memory().Read(ptr, length)
	// Ignore out-of-bounds guest pointers without failing execution.
	if !ok {
		return
	}
	tracker.next(string(raw))
}

// acquire returns a warm pooled WASM instance or instantiates a fresh isolated one.
func (e *Engine) acquire(ctx context.Context) (*wasmInstance, error) {
	// Refuse new executions once Engine shutdown has started.
	if e.closed.Load() {
		return nil, errors.New("quickjs wasm engine is closed")
	}
	// Reuse a clean pooled instance when available to avoid module instantiation overhead.
	select {
	case inst := <-e.pool:
		return inst, nil
	default:
		return e.newInstance(ctx)
	}
}

// release resets and returns a clean, bounded instance to the pool, or closes it if poisoned or oversized.
func (e *Engine) release(inst *wasmInstance, reusable bool) {
	// Acquire failures leave inst nil before defer runs.
	if inst == nil {
		return
	}
	// Never return instances that hit timeouts, traps, OOM, or grew beyond the pooled memory ceiling.
	if !reusable || e.closed.Load() || inst.module.Memory().Size() > maxPooledMemoryBytes {
		_ = inst.module.Close(context.Background())
		return
	}
	// Reset guest runtime state and clear pinned walltime before reusing the linear memory for another request.
	inst.walltimeMs.Store(inspectEpochMs)
	if _, err := inst.resetFn.Call(context.Background()); err != nil {
		_ = inst.module.Close(context.Background())
		return
	}
	// Return to the bounded pool when space remains; close surplus instances immediately.
	select {
	case e.pool <- inst:
	default:
		_ = inst.module.Close(context.Background())
	}
}

// newInstance creates one capability-empty WASM reactor instance with pinned deterministic clock hooks.
func (e *Engine) newInstance(ctx context.Context) (*wasmInstance, error) {
	inst := &wasmInstance{}
	// Start every instance at a fixed epoch so compile and inspect calls never observe live host wall time.
	inst.walltimeMs.Store(inspectEpochMs)
	modCfg := wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithRandSource(zeroRandReader{}).
		WithWalltime(func() (int64, int32) {
			ms := inst.walltimeMs.Load()
			return ms / 1000, int32((ms % 1000) * 1_000_000)
		}, 1_000_000).
		WithNanotime(func() int64 {
			return inst.walltimeMs.Load() * 1_000_000
		}, 1_000_000)

	mod, err := e.runtime.InstantiateModule(ctx, e.compiled, modCfg)
	if err != nil {
		return nil, fmt.Errorf("instantiate quickjs module: %w", err)
	}
	inst.module = mod
	inst.allocFn = mod.ExportedFunction("fused_alloc")
	inst.freeFn = mod.ExportedFunction("fused_free")
	inst.resPtrFn = mod.ExportedFunction("fused_result_ptr")
	inst.resLenFn = mod.ExportedFunction("fused_result_len")
	inst.resetFn = mod.ExportedFunction("fused_reset")
	inst.compileFn = mod.ExportedFunction("fused_compile")
	inst.inspectFn = mod.ExportedFunction("fused_inspect")
	inst.inspectCapFn = mod.ExportedFunction("fused_inspect_capability")
	inst.startFn = mod.ExportedFunction("fused_start")
	inst.startEntryFn = mod.ExportedFunction("fused_start_entry")
	inst.settleFn = mod.ExportedFunction("fused_settle")
	// Reject an incomplete WASM build before attempting to call into it.
	if inst.allocFn == nil || inst.freeFn == nil || inst.resPtrFn == nil || inst.resLenFn == nil ||
		inst.resetFn == nil || inst.compileFn == nil || inst.inspectFn == nil || inst.inspectCapFn == nil ||
		inst.startFn == nil || inst.startEntryFn == nil || inst.settleFn == nil {
		_ = mod.Close(ctx)
		return nil, errors.New("quickjs wasm exports are incomplete")
	}
	return inst, nil
}

// writeGuestBytes allocates guest memory, writes payload bytes, and returns the pointer and cleanup func.
func (inst *wasmInstance) writeGuestBytes(ctx context.Context, data []byte) (uint32, uint32, func(), error) {
	length := uint32(len(data))
	res, err := inst.allocFn.Call(ctx, uint64(length))
	if err != nil || len(res) == 0 || res[0] == 0 {
		return 0, 0, func() {}, errors.New("guest memory allocation failed")
	}
	ptr := uint32(res[0])
	if length > 0 && !inst.module.Memory().Write(ptr, data) {
		_, _ = inst.freeFn.Call(context.Background(), uint64(ptr))
		return 0, 0, func() {}, errors.New("guest memory write failed")
	}
	cleanup := func() {
		_, _ = inst.freeFn.Call(context.Background(), uint64(ptr))
	}
	return ptr, length, cleanup, nil
}

// readResult copies the last guest output buffer out of WASM linear memory into Go-owned bytes.
func (inst *wasmInstance) readResult(ctx context.Context) ([]byte, error) {
	ptrRes, err := inst.resPtrFn.Call(ctx)
	if err != nil || len(ptrRes) == 0 {
		return nil, err
	}
	lenRes, err := inst.resLenFn.Call(ctx)
	if err != nil || len(lenRes) == 0 {
		return nil, err
	}
	ptr := uint32(ptrRes[0])
	length := uint32(lenRes[0])
	if ptr == 0 || length == 0 {
		return nil, nil
	}
	view, ok := inst.module.Memory().Read(ptr, length)
	if !ok {
		return nil, errors.New("guest result out of bounds")
	}
	out := make([]byte, len(view))
	copy(out, view)
	return out, nil
}

// Compile validates source bounds and inline-only source maps, then compiles the bundle to QuickJS bytecode.
func (e *Engine) Compile(ctx context.Context, bundle []byte) (*Program, error) {
	// Bound bundle size before allocating guest linear memory.
	if len(bundle) == 0 || len(bundle) > executionappvm.MaxBundleBytes {
		return nil, errors.New("capability bundle is invalid")
	}
	consumer, err := parseInlineSourceMap(bundle)
	if err != nil {
		return nil, err
	}
	compileCtx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	inst, err := e.acquire(compileCtx)
	if err != nil {
		return nil, err
	}
	reusable := false
	defer func() { e.release(inst, reusable) }()

	ptr, length, freeBuf, err := inst.writeGuestBytes(compileCtx, bundle)
	if err != nil {
		return nil, err
	}
	defer freeBuf()

	rc, err := inst.compileFn.Call(compileCtx, uint64(ptr), uint64(length))
	if err != nil {
		return nil, mapWasmCallError(compileCtx, err, "compilation")
	}
	raw, readErr := inst.readResult(compileCtx)
	if readErr != nil {
		return nil, readErr
	}
	if int32(rc[0]) != wasmStatusDone {
		reusable = true
		return nil, decodeDiagnostic(raw, "compilation", consumer)
	}
	reusable = true
	return &Program{bytecode: raw, sourceMap: consumer}, nil
}

// Inspect evaluates a compiled program with no host bridge and validates its published JSON manifest.
func (e *Engine) Inspect(ctx context.Context, program *Program) (json.RawMessage, error) {
	if program == nil || len(program.bytecode) == 0 {
		return nil, errors.New("capability bundle is invalid")
	}
	inspectCtx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	inst, err := e.acquire(inspectCtx)
	if err != nil {
		return nil, err
	}
	reusable := false
	defer func() { e.release(inst, reusable) }()
	// Pin WASI walltime to the fixed epoch so declaration inspection stays completely deterministic.
	inst.walltimeMs.Store(inspectEpochMs)

	ptr, length, freeBuf, err := inst.writeGuestBytes(inspectCtx, program.bytecode)
	if err != nil {
		return nil, err
	}
	defer freeBuf()

	rc, err := inst.inspectFn.Call(inspectCtx, uint64(ptr), uint64(length))
	if err != nil {
		return nil, mapWasmCallError(inspectCtx, err, "initialization")
	}
	raw, readErr := inst.readResult(inspectCtx)
	if readErr != nil {
		return nil, readErr
	}
	if int32(rc[0]) != wasmStatusDone {
		reusable = true
		return nil, errors.New("capability declaration evaluation failed")
	}
	// Manifest bytes remain bounded independently of the bundle size.
	if len(raw) == 0 || len(raw) > executionappvm.MaxOutputBytes || !json.Valid(raw) {
		reusable = true
		return nil, errors.New("capability manifest is invalid")
	}
	reusable = true
	return json.RawMessage(raw), nil
}

// InspectSource compiles and inspects raw bundle source in one isolated call.
func (e *Engine) InspectSource(ctx context.Context, bundle []byte) (json.RawMessage, error) {
	program, err := e.Compile(ctx, bundle)
	if err != nil {
		return nil, errors.New("capability bundle is invalid")
	}
	return e.Inspect(ctx, program)
}

// RunSource compiles and executes raw bundle source with deterministic controls.
func (e *Engine) RunSource(ctx context.Context, bundle []byte, input json.RawMessage, host executionappvm.Host, control executionappvm.Determinism) (json.RawMessage, error) {
	return e.run(ctx, bundle, nil, input, host, control)
}

// Run executes a precompiled immutable Program in a fresh JS realm with deterministic controls.
func (e *Engine) Run(ctx context.Context, program *Program, input json.RawMessage, host executionappvm.Host, control executionappvm.Determinism) (json.RawMessage, error) {
	return e.run(ctx, nil, program, input, host, control)
}

type guestHostCall struct {
	Ordinal int    `json:"ordinal"`
	Method  string `json:"method"`
	Payload string `json:"payload"`
}

type guestHostReply struct {
	Ordinal      int     `json:"ordinal"`
	Value        *string `json:"value,omitempty"`
	Error        string  `json:"error,omitempty"`
	ErrorMessage string  `json:"errorMessage,omitempty"`
}

// run orchestrates compilation (when uncached), WASM execution, and the concurrent yield/resume host loop.
func (e *Engine) run(ctx context.Context, bundle []byte, program *Program, input json.RawMessage, host executionappvm.Host, control executionappvm.Determinism) (output json.RawMessage, runErr error) {
	// Validate request inputs and authority before touching a WASM instance.
	if host == nil || len(input) > executionappvm.MaxInputBytes || !json.Valid(input) {
		return nil, errors.New("capability invocation is invalid")
	}
	// Invalid deterministic controls must fail before execution starts.
	if !control.Valid() {
		return nil, errors.New("capability deterministic controls are invalid")
	}
	runCtx, cancel := context.WithTimeout(ctx, executionappvm.WallTime)
	defer cancel()

	var (
		inst     *wasmInstance
		reusable bool
	)
	// Register instance release BEFORE phase recording so LIFO defer records output_validation before teardown runs.
	defer func() { e.release(inst, reusable) }()

	cached := program != nil
	tracker := &phaseTracker{cached: cached}
	defer func() {
		if observer, ok := host.(executionappvm.PhaseObserver); ok {
			observer.RecordExecutionPhases(runCtx, tracker.finish(runErr != nil))
		}
	}()

	tracker.next("compilation")
	if !cached {
		var err error
		program, err = e.Compile(runCtx, bundle)
		if err != nil {
			return nil, err
		}
	}

	var err error
	inst, err = e.acquire(runCtx)
	if err != nil {
		return nil, err
	}

	// Pin WASI walltime to StartedAtUnixMs before evaluating any authored code.
	inst.walltimeMs.Store(control.StartedAtUnixMs)
	wasmCtx := context.WithValue(runCtx, phaseTrackerKey{}, tracker)

	bcPtr, bcLen, freeBC, err := inst.writeGuestBytes(wasmCtx, program.bytecode)
	if err != nil {
		return nil, err
	}
	inPtr, inLen, freeIn, err := inst.writeGuestBytes(wasmCtx, input)
	if err != nil {
		freeBC()
		return nil, err
	}

	rc, err := inst.startFn.Call(wasmCtx, uint64(bcPtr), uint64(bcLen), uint64(inPtr), uint64(inLen), control.RandomSeed)
	// Guest has already copied bytecode and input into QuickJS memory; release both staging buffers immediately.
	freeIn()
	freeBC()
	if err != nil {
		return nil, mapWasmCallError(wasmCtx, err, "execute")
	}

	semaphore := make(chan struct{}, executionappvm.MaxParallel)
	repliesCh := make(chan guestHostReply, executionappvm.MaxHostCalls)
	seenOrdinals := make(map[int]struct{}, executionappvm.MaxHostCalls)
	inFlight := 0

	status := int32(rc[0])
	for {
		switch status {
		case wasmStatusDone:
			raw, readErr := inst.readResult(wasmCtx)
			if readErr != nil {
				return nil, readErr
			}
			reusable = true
			if len(raw) == 0 || len(raw) > executionappvm.MaxOutputBytes || !json.Valid(raw) {
				return nil, errors.New("capability output is invalid")
			}
			return json.RawMessage(raw), nil

		case wasmStatusError:
			raw, readErr := inst.readResult(wasmCtx)
			if readErr != nil {
				return nil, readErr
			}
			reusable = true
			return nil, decodeDiagnostic(raw, "execute", program.sourceMap)

		case wasmStatusYield:
			raw, readErr := inst.readResult(wasmCtx)
			if readErr != nil {
				return nil, readErr
			}
			var calls []guestHostCall
			if err := json.Unmarshal(raw, &calls); err != nil {
				return nil, errors.New("capability worker protocol failed")
			}
			for _, call := range calls {
				// Enforce monotonic unique ordinals and total call budget independently on the Go host.
				if call.Ordinal < 1 || call.Ordinal > executionappvm.MaxHostCalls || len(seenOrdinals) >= executionappvm.MaxHostCalls {
					return nil, errors.New("capability host call limit exceeded")
				}
				if _, dup := seenOrdinals[call.Ordinal]; dup {
					return nil, errors.New("capability worker protocol failed")
				}
				seenOrdinals[call.Ordinal] = struct{}{}
				inFlight++
				go dispatchHostCall(runCtx, host, call, semaphore, repliesCh)
			}
			fallthrough

		case wasmStatusWait:
			// An unresolved promise with no in-flight host calls can never finish before timeout.
			if inFlight == 0 {
				<-runCtx.Done()
				return nil, mapWasmCallError(runCtx, runCtx.Err(), "timeout")
			}
			// Wait for the first completed host call, then drain any others already ready into one settle batch.
			var batch []guestHostReply
			select {
			case first := <-repliesCh:
				inFlight--
				batch = append(batch, first)
			case <-runCtx.Done():
				return nil, mapWasmCallError(runCtx, runCtx.Err(), "timeout")
			}
		drainReady:
			for inFlight > 0 {
				select {
				case next := <-repliesCh:
					inFlight--
					batch = append(batch, next)
				default:
					break drainReady
				}
			}

			encoded, err := json.Marshal(batch)
			if err != nil {
				return nil, err
			}
			repPtr, repLen, freeRep, err := inst.writeGuestBytes(wasmCtx, encoded)
			if err != nil {
				return nil, err
			}
			rc, err = inst.settleFn.Call(wasmCtx, uint64(repPtr), uint64(repLen))
			freeRep()
			if err != nil {
				return nil, mapWasmCallError(wasmCtx, err, "execute")
			}
			status = int32(rc[0])

		default:
			return nil, errors.New("capability worker protocol failed")
		}
	}
}

// dispatchHostCall executes one bounded host effect concurrently and posts its JSON-only reply.
func dispatchHostCall(ctx context.Context, host executionappvm.Host, call guestHostCall, semaphore chan struct{}, out chan<- guestHostReply) {
	// Host effects run concurrently up to MaxParallel; wait for a slot or cancellation.
	select {
	case semaphore <- struct{}{}:
	case <-ctx.Done():
		out <- guestHostReply{Ordinal: call.Ordinal, Error: ctx.Err().Error()}
		return
	}
	defer func() { <-semaphore }()

	callCtx := executionappvm.WithCallOrdinal(ctx, call.Ordinal)
	// Route only the three declared capability host effects.
	switch call.Method {
	case "fetch":
		// Validate JSON payload before dispatching to Engine's provider boundary.
		if len(call.Payload) > executionappvm.MaxInputBytes || !json.Valid([]byte(call.Payload)) {
			out <- guestHostReply{Ordinal: call.Ordinal, Error: "workspace operation input is invalid"}
			return
		}
		val, err := host.Fetch(callCtx, json.RawMessage(call.Payload))
		// Typed OperationErrors cross as real JS Error instances without revealing raw provider bodies.
		if msg := executionappvm.OperationErrorMessage(err); msg != "" {
			out <- guestHostReply{Ordinal: call.Ordinal, ErrorMessage: msg}
			return
		}
		// Missing bucket credential guidance stays visible so authored apps can surface actionable recovery hints.
		if err != nil && strings.HasPrefix(err.Error(), "bucket_credentials_missing:") {
			out <- guestHostReply{Ordinal: call.Ordinal, Error: executionappvm.BoundDiagnostic(err.Error())}
			return
		}
		// Reject untrusted or oversized provider responses before returning them into the sandbox.
		if err != nil || len(val) > executionappvm.MaxOutputBytes || !json.Valid(val) {
			out <- guestHostReply{Ordinal: call.Ordinal, Error: "workspace operation failed"}
			return
		}
		str := string(val)
		out <- guestHostReply{Ordinal: call.Ordinal, Value: &str}

	case "dbGet":
		val, err := host.DBGet(callCtx)
		// Represent unset execution documents as JSON null rather than an empty string.
		if len(val) == 0 && err == nil {
			nullStr := "null"
			out <- guestHostReply{Ordinal: call.Ordinal, Value: &nullStr}
			return
		}
		// Enforce the 512 KiB document cap and JSON validity on reads.
		if err != nil || len(val) > 512<<10 || !json.Valid(val) {
			out <- guestHostReply{Ordinal: call.Ordinal, Error: "execution data read failed"}
			return
		}
		str := string(val)
		out <- guestHostReply{Ordinal: call.Ordinal, Value: &str}

	case "dbSet":
		// Enforce the 512 KiB document cap before persisting execution state.
		if len(call.Payload) > 512<<10 || !json.Valid([]byte(call.Payload)) {
			out <- guestHostReply{Ordinal: call.Ordinal, Error: "execution data exceeds its limit or is invalid"}
			return
		}
		// Surface storage failures as generic rejections without leaking internal DB errors.
		if err := host.DBSet(callCtx, json.RawMessage(call.Payload)); err != nil {
			out <- guestHostReply{Ordinal: call.Ordinal, Error: "execution data write failed"}
			return
		}
		out <- guestHostReply{Ordinal: call.Ordinal}

	default:
		out <- guestHostReply{Ordinal: call.Ordinal, Error: "capability host call is unavailable"}
	}
}

// decodeDiagnostic parses guest error JSON and remaps stack frames through any cached inline source map.
func decodeDiagnostic(raw []byte, fallbackPhase string, consumer *sourcemap.Consumer) error {
	var detail executionappvm.DiagnosticError
	// Fall back to a safe generic error when the guest emitted empty or malformed diagnostic JSON.
	if len(raw) == 0 || json.Unmarshal(raw, &detail) != nil {
		return &executionappvm.DiagnosticError{Phase: fallbackPhase, Message: "capability execution failed"}
	}
	// Preserve caller-supplied phase when guest error JSON omitted it.
	if detail.Phase == "" {
		detail.Phase = fallbackPhase
	}
	detail.Stack = remapStack(detail.Stack, consumer)
	return &detail
}

// mapWasmCallError preserves caller cancellation/deadlines while normalizing WASM traps into DiagnosticErrors.
func mapWasmCallError(ctx context.Context, err error, phase string) error {
	// Return context errors unwrapped so errors.Is(err, context.Canceled/DeadlineExceeded) holds and PrivateDiagnostic maps timeouts.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// Preserve already-typed context errors even if ctx was already cleaned up.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return &executionappvm.DiagnosticError{Phase: phase, Message: executionappvm.BoundDiagnostic(err.Error())}
}
