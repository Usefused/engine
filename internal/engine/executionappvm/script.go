package executionappvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dop251/goja"
)

const (
	MaxBundleBytes = 2 << 20
	MaxInputBytes  = 1 << 20
	MaxOutputBytes = 1 << 20
	MaxDataBytes   = 512 << 10
	MaxHostCalls   = 32
	MaxParallel    = 4
	WallTime       = 30 * time.Second
)

// Host owns the only effects available to authored JavaScript.
type Host interface {
	Fetch(context.Context, json.RawMessage) (json.RawMessage, error)
	DBGet(context.Context) (json.RawMessage, error)
	DBSet(context.Context, json.RawMessage) error
}

type capabilityHostResult struct {
	resolve func(interface{}) error
	reject  func(interface{}) error
	value   any
	err     error
}

type capabilityScriptSession struct {
	ctx       context.Context
	vm        *goja.Runtime
	host      Host
	results   chan capabilityHostResult
	semaphore chan struct{}
	hostCalls int
}

// ValidEntryID rejects empty, padded, NUL-containing, oversized, or prototype-polluting entry identifiers.
func ValidEntryID(entryID string) bool {
	// Require a bounded, trimmed identifier before crossing into JS property lookup.
	if entryID == "" || len(entryID) > 256 || strings.TrimSpace(entryID) != entryID || strings.ContainsRune(entryID, 0) {
		return false
	}
	// Block JavaScript prototype keys even when callers validate entries via hasOwnProperty.
	switch entryID {
	case "__proto__", "constructor", "prototype":
		return false
	default:
		return true
	}
}

// RunInProcess runs only inside the already-confined child worker.
func RunInProcess(ctx context.Context, bundle []byte, input json.RawMessage, host Host) (json.RawMessage, error) {
	control, err := NewDeterminism()
	// Direct interpreter tests use the same controlled runtime as the worker path.
	if err != nil {
		return nil, err
	}
	return RunInProcessWithDeterminism(ctx, bundle, input, host, control)
}

// RunInProcessWithDeterminism compiles one-off requests inside the confined worker for the default execute entry.
func RunInProcessWithDeterminism(ctx context.Context, bundle []byte, input json.RawMessage, host Host, control Determinism) (output json.RawMessage, runErr error) {
	return runInProcessWithProgram(ctx, bundle, nil, "execute", input, host, control)
}

// runInProcessWithProgram shares only immutable bytecode; globals, promises and host authority remain invocation-local.
func runInProcessWithProgram(ctx context.Context, bundle []byte, program *goja.Program, entryID string, input json.RawMessage, host Host, control Determinism) (output json.RawMessage, runErr error) {
	// Cached bytecode never bypasses request limits or the requirement for an Engine-owned host.
	if err := validateCapabilityScriptInput(input, host); err != nil {
		return nil, err
	}
	// Fail closed on missing or unsafe entry IDs before initializing the interpreter.
	if !ValidEntryID(entryID) {
		return nil, errors.New("capability invocation is invalid")
	}
	// Invalid controls may indicate corrupted replay evidence or a malformed worker request.
	if !control.Valid() {
		return nil, errors.New("capability deterministic controls are invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, WallTime)
	defer cancel()
	// Each invocation gets new globals; no provider credential or Node module enters the interpreter.
	vm, stopInterrupt := newBoundedRuntime(ctx, "capability timed out")
	defer stopInterrupt()
	vm.SetTimeSource(func() time.Time { return time.UnixMilli(control.StartedAtUnixMs).UTC() })
	vm.SetRandSource(capabilityRandomSource(control.RandomSeed))
	session := &capabilityScriptSession{
		ctx: ctx, vm: vm, host: host,
		results:   make(chan capabilityHostResult, MaxHostCalls),
		semaphore: make(chan struct{}, MaxParallel),
	}
	// A missing invocation bridge must fail before any authored code runs.
	if err := session.installGlobals(entryID, input); err != nil {
		return nil, err
	}
	clock := &phaseClock{}
	// Observations are returned through trusted IPC and never consume an authored host-call ordinal.
	defer func() {
		if observer, ok := host.(PhaseObserver); ok {
			observer.RecordExecutionPhases(ctx, clock.finish(runErr != nil))
		}
	}()
	// Capture intrinsic helpers and phase timing BEFORE untrusted bundle top-level code executes.
	_ = vm.Set("__fusedExecutionPhaseTiming", clock.next)
	_, invokeFn, err := captureCapabilityBootstrap(vm)
	if err != nil {
		return nil, errors.New("capability runtime is unavailable")
	}
	clock.next("compilation")
	cached := program != nil
	// Resident workers supply immutable bytecode; only one-off requests compile during execution.
	if !cached {
		var err error
		program, err = compileCapabilityBundle(bundle)
		// Compilation never falls back to interpreting request data as JavaScript.
		if err != nil {
			return nil, runtimeDiagnostic(err, "compilation")
		}
	}
	clock.next("initialization")
	// Preserve the fixed telemetry schema without charging load-time compilation to each cached request.
	if cached {
		clock.entries[0].Duration = 0
	}
	// Initialization errors retain private source context before any authored execute call.
	if _, err := vm.RunProgram(program); err != nil {
		return nil, runtimeDiagnostic(err, "initialization")
	}
	return invokeCapabilityScript(ctx, vm, invokeFn, entryID, input, session.results)
}

// validateCapabilityScriptInput bounds request material even when the bundle was compiled at load time.
func validateCapabilityScriptInput(input json.RawMessage, host Host) error {
	// A missing Engine-owned host cannot acquire execution authority.
	if host == nil {
		return errors.New("capability invocation is invalid")
	}
	// Input limits remain independent of the caller's HTTP body limit and the cached program.
	if len(input) > MaxInputBytes || !json.Valid(input) {
		return errors.New("capability invocation is invalid")
	}
	return nil
}

// installGlobals passes only entry ID, raw JSON text, and three host functions into the fresh interpreter.
func (session *capabilityScriptSession) installGlobals(entryID string, input json.RawMessage) error {
	bridge := map[string]any{
		"fetch": session.fetch,
		"dbGet": session.dbGet,
		"dbSet": session.dbSet,
	}
	if err := session.vm.Set("__fusedHost", bridge); err != nil {
		return errors.New("capability host bridge is unavailable")
	}
	// Define fusedEntryId and fusedInputJSON as non-writable, non-configurable data properties so bundle code cannot mutate them.
	if err := session.vm.GlobalObject().DefineDataProperty("fusedEntryId", session.vm.ToValue(entryID), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE); err != nil {
		return errors.New("capability entry is unavailable")
	}
	if err := session.vm.GlobalObject().DefineDataProperty("fusedInputJSON", session.vm.ToValue(string(input)), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE); err != nil {
		return errors.New("capability input is unavailable")
	}
	return nil
}

// fetch preserves selected operation explanations while keeping private evidence outside authored code.
func (session *capabilityScriptSession) fetch(raw string) *goja.Promise {
	return scheduleCapabilityHostCall(session.ctx, session.vm, session.results, session.semaphore, &session.hostCalls, func(callCtx context.Context) (any, error) {
		return ExecuteHostFetch(callCtx, session.host, raw)
	})
}

// dbGet schedules one read of this execution's JSONB document.
func (session *capabilityScriptSession) dbGet() *goja.Promise {
	return scheduleCapabilityHostCall(session.ctx, session.vm, session.results, session.semaphore, &session.hostCalls, func(callCtx context.Context) (any, error) {
		return ExecuteHostDBGet(callCtx, session.host)
	})
}

// dbSet schedules one bounded document replacement through Engine-owned storage.
func (session *capabilityScriptSession) dbSet(raw string) *goja.Promise {
	return scheduleCapabilityHostCall(session.ctx, session.vm, session.results, session.semaphore, &session.hostCalls, func(callCtx context.Context) (any, error) {
		return nil, ExecuteHostDBSet(callCtx, session.host, raw)
	})
}

// scheduleCapabilityHostCall runs a trusted Engine effect outside the interpreter and resolves it on the interpreter goroutine.
func scheduleCapabilityHostCall(ctx context.Context, vm *goja.Runtime, results chan<- capabilityHostResult, semaphore chan struct{}, callCount *int, work func(context.Context) (any, error)) *goja.Promise {
	promise, resolve, reject := vm.NewPromise()
	*callCount++
	// The interpreter assigns call order before concurrent work can race to the host bridge.
	ordinal := *callCount
	// An authored loop cannot allocate unlimited provider or database work.
	if *callCount > MaxHostCalls {
		_ = reject("capability host call limit exceeded")
		return promise
	}
	go func() {
		// Concurrent provider work is bounded independently of the total call budget.
		select {
		case semaphore <- struct{}{}:
		case <-ctx.Done():
			results <- capabilityHostResult{resolve: resolve, reject: reject, err: ctx.Err()}
			return
		}
		defer func() { <-semaphore }()
		value, err := work(context.WithValue(ctx, callOrdinalKey{}, ordinal))
		results <- capabilityHostResult{resolve: resolve, reject: reject, value: value, err: err}
	}()
	return promise
}

// These Engine-owned programs hold no runtime values and can be shared by independent interpreters.
// capabilityBootstrapProgram implements the same v2 inspection/invocation contract as FUSED_BOOTSTRAP_JS in qjswasm/guest/shim.c.
var capabilityBootstrapProgram = goja.MustCompile("fused-bootstrap.js", `(() => {
		const call = Function.prototype.call;
		const hasOwn = call.bind(Object.prototype.hasOwnProperty);
		const objectKeys = Object.keys;
		const arrayIsArray = Array.isArray;
		const jsonParse = JSON.parse;
		const jsonStringify = JSON.stringify;
		const strTrim = call.bind(String.prototype.trim);
		const strIndexOf = call.bind(String.prototype.indexOf);
		const strCharCodeAt = call.bind(String.prototype.charCodeAt);
		const ErrorCtor = Error;
		const phaseTiming = typeof globalThis.__fusedExecutionPhaseTiming === "function"
			? globalThis.__fusedExecutionPhaseTiming
			: null;
		const isValidEntryKey = (key) => {
			// Mirror ValidEntryID: non-empty, trimmed, no NUL, no prototype keys, <= 256 UTF-8 bytes.
			if (typeof key !== "string" || key.length === 0 || key.length > 256) return false;
			if (strTrim(key) !== key || strIndexOf(key, "\u0000") !== -1) return false;
			if (key === "__proto__" || key === "constructor" || key === "prototype") return false;
			let bytes = 0;
			for (let i = 0; i < key.length; i++) {
				const code = strCharCodeAt(key, i);
				if (code < 0x80) bytes += 1;
				else if (code < 0x800) bytes += 2;
				else if (code >= 0xd800 && code <= 0xdbff && i + 1 < key.length) {
					const next = strCharCodeAt(key, i + 1);
					if (next >= 0xdc00 && next <= 0xdfff) {
						bytes += 4;
						i++;
					} else {
						bytes += 3;
					}
				} else bytes += 3;
				if (bytes > 256) return false;
			}
			return true;
		};
		const inspect = () => {
			const manifest = globalThis.FusedExecutionManifest;
			// Reject v1 or malformed manifests before inspecting authored entries.
			if (!manifest || typeof manifest !== "object" || arrayIsArray(manifest) || manifest.schemaVersion !== 2) {
				throw new ErrorCtor("capability manifest is invalid");
			}
			const app = globalThis.FusedUnifiedApp;
			// Require object registries for both entries and exports.
			if (!app || typeof app !== "object" || arrayIsArray(app) ||
				!app.entries || typeof app.entries !== "object" || arrayIsArray(app.entries) ||
				!app.exports || typeof app.exports !== "object" || arrayIsArray(app.exports)) {
				throw new ErrorCtor("unified app declaration is invalid");
			}
			const entryKeys = objectKeys(app.entries);
			for (let i = 0; i < entryKeys.length; i++) {
				const key = entryKeys[i];
				// Reject prototype-polluting, empty, padded, NUL, or oversized entry keys.
				if (!isValidEntryKey(key)) {
					throw new ErrorCtor("unified app declaration is invalid");
				}
				const entry = app.entries[key];
				const hasHandlers = entry && typeof entry.input?.parse === "function" &&
					typeof entry.output?.parse === "function" && typeof entry.execute === "function";
				const hasNativeMeta = entry && entry.kind === "native" &&
					typeof entry.nativeOperationId === "string" && entry.nativeOperationId.length > 0;
				// Every registered entry must be executable or bound to native operation metadata.
				if (!entry || typeof entry !== "object" || arrayIsArray(entry) || (!hasHandlers && !hasNativeMeta)) {
					throw new ErrorCtor("unified app declaration is invalid");
				}
			}
			const exportKeys = objectKeys(app.exports);
			for (let i = 0; i < exportKeys.length; i++) {
				const target = app.exports[exportKeys[i]];
				// Every export alias must target an own valid entry declared in app.entries.
				if (!isValidEntryKey(target) || !hasOwn(app.entries, target)) {
					throw new ErrorCtor("unified app declaration is invalid");
				}
			}
			const raw = jsonStringify(manifest);
			// Require non-empty serialized JSON output.
			if (typeof raw !== "string" || raw.length === 0) {
				throw new ErrorCtor("capability manifest is unavailable");
			}
			return raw;
		};
		const invoke = async (entryId, inputJSON) => {
			const app = globalThis.FusedUnifiedApp;
			const entries = app && typeof app === "object" && !arrayIsArray(app) ? app.entries : null;
			// Runtime initialization must expose an own verified v2 entry before any input is parsed.
			if (!isValidEntryKey(entryId) ||
				!entries || typeof entries !== "object" || arrayIsArray(entries) ||
				!hasOwn(entries, entryId)) {
				throw new ErrorCtor("capability unavailable");
			}
			const entry = entries[entryId];
			// Only entries exposing input/output schemas and an execute function may run in the VM.
			if (!entry || typeof entry !== "object" || arrayIsArray(entry) ||
				typeof entry.input?.parse !== "function" ||
				typeof entry.output?.parse !== "function" || typeof entry.execute !== "function") {
				throw new ErrorCtor("capability unavailable");
			}
			globalThis.__fusedExecutionPhase = "input_validation";
			if (phaseTiming) phaseTiming("input_validation");
			const input = entry.input.parse(jsonParse(inputJSON));
			globalThis.__fusedExecutionPhase = "execute";
			if (phaseTiming) phaseTiming("execute");
			const output = await entry.execute({ input });
			globalThis.__fusedExecutionPhase = "output_validation";
			if (phaseTiming) phaseTiming("output_validation");
			globalThis.__fusedRawOutput = jsonStringify(output);
			return jsonStringify(entry.output.parse(output));
		};
		return { inspect, invoke };
	})()`, false)
var capabilityContinuationProgram = goja.MustCompile("fused-continuation.js", "", false)

// captureCapabilityBootstrap evaluates capabilityBootstrapProgram before untrusted code so intrinsics stay tamper-proof.
func captureCapabilityBootstrap(vm *goja.Runtime) (goja.Callable, goja.Callable, error) {
	helpersVal, err := vm.RunProgram(capabilityBootstrapProgram)
	// Reject runtime bootstrap failures before loading any untrusted bundle code.
	if err != nil {
		return nil, nil, errors.New("capability bootstrap failed")
	}
	helpers := helpersVal.ToObject(vm)
	inspectFn, okInspect := goja.AssertFunction(helpers.Get("inspect"))
	invokeFn, okInvoke := goja.AssertFunction(helpers.Get("invoke"))
	// Both inspector and invoker closures must be callable functions.
	if !okInspect || !okInvoke {
		return nil, nil, errors.New("capability bootstrap failed")
	}
	return inspectFn, invokeFn, nil
}

// invokeCapabilityScript calls the pre-captured invoker closure with Go-owned entryId and input JSON.
func invokeCapabilityScript(ctx context.Context, vm *goja.Runtime, invokeFn goja.Callable, entryID string, input json.RawMessage, results <-chan capabilityHostResult) (json.RawMessage, error) {
	value, err := invokeFn(goja.Undefined(), vm.ToValue(entryID), vm.ToValue(string(input)))
	// Authored exceptions stay private because they can include input or provider data.
	if err != nil {
		return nil, errors.New("capability execution failed")
	}
	promise, ok := value.Export().(*goja.Promise)
	// Only the asynchronous wrapper may supply the result promise.
	if !ok {
		return nil, errors.New("capability result is invalid")
	}
	// Cancellation must stop this invocation before its output can be accepted.
	if err := waitCapabilityPromise(ctx, vm, promise, results); err != nil {
		return nil, err
	}
	// Rejected promises retain private exception details before the public result projection.
	if promise.State() == goja.PromiseStateRejected {
		return nil, exceptionDiagnostic(vm, promise.Result())
	}
	return decodeCapabilityPromise(promise)
}

// waitCapabilityPromise delivers completed host work on the interpreter goroutine.
func waitCapabilityPromise(ctx context.Context, vm *goja.Runtime, promise *goja.Promise, results <-chan capabilityHostResult) error {
	for promise.State() == goja.PromiseStatePending {
		select {
		case result := <-results:
			resolveCapabilityHostResult(vm, result)
			// A zero-length interpreter turn drains the author's await continuations.
			if _, err := vm.RunProgram(capabilityContinuationProgram); err != nil {
				return errors.New("capability execution failed")
			}
		case <-ctx.Done():
			return fmt.Errorf("capability execution ended: %w", ctx.Err())
		}
	}
	return nil
}

// resolveCapabilityHostResult creates a JavaScript Error for selected messages without exposing a Go object.
func resolveCapabilityHostResult(vm *goja.Runtime, result capabilityHostResult) {
	// New operation errors support catch(error).message; legacy string rejections keep their replay behavior.
	if message := OperationErrorMessage(result.err); message != "" {
		exception, err := vm.New(vm.Get("Error"), vm.ToValue(message))
		// An authored replacement of Error must not discard the original failure explanation.
		if err != nil {
			_ = result.reject(message)
			return
		}
		_ = result.reject(exception)
		return
	}
	// Provider or storage failures reject only the awaited operation, so authored code can catch them.
	if result.err != nil {
		_ = result.reject(result.err.Error())
		return
	}
	_ = result.resolve(result.value)
}

// decodeCapabilityPromise accepts only a fulfilled JSON value after Zod output parsing.
func decodeCapabilityPromise(promise *goja.Promise) (json.RawMessage, error) {
	// Only a fulfilled, bounded JSON value can become a public typed output.
	if promise.State() != goja.PromiseStateFulfilled {
		return nil, errors.New("capability execution failed")
	}
	encoded, ok := promise.Result().Export().(string)
	// Reject non-string, oversized, or malformed JSON outputs before returning to Engine callers.
	if !ok || len(encoded) > MaxOutputBytes || !json.Valid([]byte(encoded)) {
		return nil, errors.New("capability output is invalid")
	}
	return json.RawMessage(encoded), nil
}
