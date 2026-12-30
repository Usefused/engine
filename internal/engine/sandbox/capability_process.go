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

// Bound transient bundle inspections independently of live runtime execution capacity.
var capabilityProcessSlots = make(chan struct{}, 4)

var (
	// ErrCapabilityWorkerUnavailable distinguishes a QuickJS WASM runtime init failure from invalid declarations.
	ErrCapabilityWorkerUnavailable = errors.New("capability app worker is unavailable")
	// ErrCapabilityWorkerOverloaded signals all transient inspection slots are currently busy.
	ErrCapabilityWorkerOverloaded = errors.New("capability app worker queue is full")
)

var sharedWasmRuntime struct {
	once   sync.Once
	engine *qjswasm.Engine
	err    error
}

// capabilityWasmEngine initializes one shared compiled QuickJS WASM runtime for the Engine process.
func capabilityWasmEngine() (*qjswasm.Engine, error) {
	sharedWasmRuntime.once.Do(func() {
		poolSize := max(runtime.GOMAXPROCS(0)*2, 8)
		sharedWasmRuntime.engine, sharedWasmRuntime.err = qjswasm.NewEngine(context.Background(), poolSize)
	})
	// Surface initialization errors as unavailability so /health and API callers fail closed.
	if sharedWasmRuntime.err != nil {
		return nil, ErrCapabilityWorkerUnavailable
	}
	return sharedWasmRuntime.engine, nil
}

// IsCapabilityWorkerAvailable probes the real QuickJS WASM sandbox with a fixed, side-effect-free v1 capability declaration.
func IsCapabilityWorkerAvailable(ctx context.Context) bool {
	const probe = `globalThis.FusedExecutionManifest={schemaVersion:1,kind:"capability_app",app:{name:"health-probe",version:"1.0.0"},entries:{probe:{idempotency:"off",inputSchema:{type:"object"},outputSchema:{type:"object"},operations:[]}}};globalThis.FusedCapabilityApp={kind:"capability_app",entryNames:["probe"],invoke:async()=>"{}"};`
	manifest, err := InspectCapabilityApp(ctx, []byte(probe))
	// Availability requires real QuickJS WASM compilation and strict v1 capability manifest evaluation to succeed.
	return err == nil && manifest.Kind == executionappvm.CapabilityAppKind && manifest.App.Name == "health-probe" && len(manifest.Entries) == 1
}

// CapabilityCallOrdinal returns the authored host-call order assigned by the QuickJS WASM host bridge.
func CapabilityCallOrdinal(ctx context.Context) (int, bool) {
	return executionappvm.CallOrdinal(ctx)
}

// runCapabilityInspect evaluates one v1 Capability App bundle inside the bounded QuickJS WASM sandbox.
func runCapabilityInspect(ctx context.Context, bundle []byte) (executionappvm.CapabilityAppManifest, json.RawMessage, error) {
	// Exhausted inspection capacity must reject work before acquiring a WASM instance.
	select {
	case capabilityProcessSlots <- struct{}{}:
		defer func() { <-capabilityProcessSlots }()
	default:
		return executionappvm.CapabilityAppManifest{}, nil, ErrCapabilityWorkerOverloaded
	}
	engine, err := capabilityWasmEngine()
	// Missing runtime availability must reject inspection rather than running unsandboxed code.
	if err != nil {
		return executionappvm.CapabilityAppManifest{}, nil, err
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	manifest, err := engine.InspectCapabilityAppSource(inspectCtx, bundle)
	// Reject malformed, legacy, or runtime-failing declarations before returning any manifest bytes.
	if err != nil {
		return executionappvm.CapabilityAppManifest{}, nil, err
	}
	encoded, err := json.Marshal(manifest)
	// Marshal the validated v1 manifest so callers receive canonical schema-checked JSON.
	if err != nil {
		return executionappvm.CapabilityAppManifest{}, nil, err
	}
	return manifest, json.RawMessage(encoded), nil
}
