package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/executionappvm/qjswasm"
)

// Bound transient inspection independently of resident app families and their per-family queues.
var capabilityProcessSlots = make(chan struct{}, 4)

// ErrCapabilityWorkerUnavailable distinguishes a runtime initialization failure from invalid authored declarations.
var ErrCapabilityWorkerUnavailable = errors.New("unified app worker is unavailable")

type capabilityCallOrdinalKey struct{}

var sharedWasmRuntime struct {
	once   sync.Once
	engine *qjswasm.Engine
	err    error
}

// capabilityWasmEngine initializes one shared compiled QuickJS WASM runtime for the Engine process.
func capabilityWasmEngine() (*qjswasm.Engine, error) {
	sharedWasmRuntime.once.Do(func() {
		// Tie warm instance pool size to configured execution concurrency while keeping a small floor for transient inspections.
		poolSize := max(runtime.GOMAXPROCS(0)*2, 8)
		// Override the default pool bound when deployment admission limits are explicitly configured.
		if gate, err := configuredCapabilityAdmission(); err == nil && gate.limit > 0 {
			poolSize = min(max(gate.limit+cap(capabilityProcessSlots), 4), 64)
		}
		sharedWasmRuntime.engine, sharedWasmRuntime.err = qjswasm.NewEngine(context.Background(), poolSize)
	})
	// Surface initialization errors as unavailability so /health and API callers fail closed.
	if sharedWasmRuntime.err != nil {
		return nil, ErrCapabilityWorkerUnavailable
	}
	return sharedWasmRuntime.engine, nil
}

// IsCapabilityWorkerAvailable probes the real QuickJS WASM sandbox with a fixed, side-effect-free v2 declaration.
func IsCapabilityWorkerAvailable(ctx context.Context) bool {
	const probe = `globalThis.FusedExecutionManifest={schemaVersion:2,entries:[],exports:{}};globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>({})}},exports:{execute:"execute"}};`
	manifest, err := InspectCapabilityBundle(ctx, []byte(probe))
	// Availability requires real WASM compilation and v2 manifest evaluation to succeed.
	return err == nil && string(manifest) == `{"schemaVersion":2,"entries":[],"exports":{}}`
}

// CapabilityCallOrdinal returns the authored host-call order assigned by the interpreter.
func CapabilityCallOrdinal(ctx context.Context) (int, bool) {
	// Prefer the canonical executionappvm ordinal attached by the WASM host bridge.
	if ordinal, ok := executionappvm.CallOrdinal(ctx); ok {
		return ordinal, true
	}
	ordinal, ok := ctx.Value(capabilityCallOrdinalKey{}).(int)
	// Replay treats missing or out-of-range sequence numbers as unauthenticated ordering.
	if !ok || ordinal < 1 || ordinal > maxCapabilityHostCalls {
		return 0, false
	}
	return ordinal, true
}

// withCapabilityWasmEngine reserves one transient worker slot, resolves the shared WASM engine, and bounds execution with timeout.
func withCapabilityWasmEngine(ctx context.Context, timeout time.Duration, fn func(context.Context, *qjswasm.Engine) (json.RawMessage, error)) (json.RawMessage, error) {
	// Exhausted transient capacity must reject work before acquiring a WASM instance.
	select {
	case capabilityProcessSlots <- struct{}{}:
		defer func() { <-capabilityProcessSlots }()
	default:
		return nil, ErrCapabilityWorkerOverloaded
	}
	engine, err := capabilityWasmEngine()
	// Missing runtime availability must reject work rather than running unsandboxed code.
	if err != nil {
		return nil, err
	}
	boundedCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return fn(boundedCtx, engine)
}

// runCapabilityInspect evaluates one bundle declaration inside the bounded QuickJS WASM sandbox.
func runCapabilityInspect(ctx context.Context, bundle []byte) (json.RawMessage, error) {
	return withCapabilityWasmEngine(ctx, 5*time.Second, func(inspectCtx context.Context, engine *qjswasm.Engine) (json.RawMessage, error) {
		return engine.InspectSource(inspectCtx, bundle)
	})
}

// runCapabilityOneShot compiles and executes one authored entry request inside the bounded QuickJS WASM sandbox.
func runCapabilityOneShot(ctx context.Context, bundle []byte, entryID string, input json.RawMessage, host CapabilityScriptHost, control CapabilityDeterminism) (json.RawMessage, error) {
	return withCapabilityWasmEngine(ctx, capabilityWallTime, func(runCtx context.Context, engine *qjswasm.Engine) (json.RawMessage, error) {
		return engine.RunSource(runCtx, bundle, entryID, input, host, control)
	})
}
