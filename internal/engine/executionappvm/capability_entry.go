package executionappvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dop251/goja"
)

const capabilityInspectTimeout = 5 * time.Second
const capabilityResultEnvelopeKey = "__fused_capability_result__"

var capabilityResultEnvelopeKeyBytes = []byte(`"` + capabilityResultEnvelopeKey + `"`)

// RunControl bounds determinism, timeout, host concurrency, memory ceiling, and optional storage for one entry run.
type RunControl struct {
	Determinism    Determinism
	Timeout        time.Duration
	MaxHostCalls   int
	MaxParallel    int
	MaxMemoryBytes int64
	Storage        CapabilityStorageHost
	PhaseObserver  PhaseObserver
}

// ResolvedRunControl holds validated, Engine-bounded run controls shared by Goja and QuickJS WASM runtimes.
type ResolvedRunControl struct {
	Determinism    Determinism
	Timeout        time.Duration
	MaxHostCalls   int
	MaxParallel    int
	MaxMemoryBytes int64
	Storage        CapabilityStorageHost
	PhaseObserver  PhaseObserver
}

// CapabilityPIIMark identifies one output JSONPath explicitly marked via usePii() in a Capability App.
type CapabilityPIIMark struct {
	Path    string `json:"path"`
	MCPOnly bool   `json:"mcpOnly"`
}

// rawCapabilityPIIMark distinguishes explicit boolean mcpOnly values from omitted fields during strict envelope decoding.
type rawCapabilityPIIMark struct {
	Path    string `json:"path"`
	MCPOnly *bool  `json:"mcpOnly"`
}

// RunResult contains the Zod-validated JSON output, optional explicit PII marks, effective deterministic controls, and execution phases.
type RunResult struct {
	Output      json.RawMessage     `json:"output"`
	PIIMarks    []CapabilityPIIMark `json:"piiMarks,omitempty"`
	Determinism Determinism         `json:"determinism"`
	Phases      []PhaseTiming       `json:"phases,omitempty"`
}

// DecodeCapabilityRunOutput strips the reserved internal PII envelope when present and returns plain JSON output plus marks.
func DecodeCapabilityRunOutput(raw []byte) (json.RawMessage, []CapabilityPIIMark, error) {
	// Reject empty, oversized, or syntactically invalid JSON outputs fail-closed.
	if len(raw) == 0 || len(raw) > MaxOutputBytes || !json.Valid(raw) {
		return nil, nil, errors.New("capability output is invalid")
	}
	trimmed := bytes.TrimSpace(raw)
	// Fast-path plain non-object outputs and objects that cannot contain the reserved envelope key.
	if len(trimmed) == 0 || trimmed[0] != '{' || !bytes.Contains(trimmed, capabilityResultEnvelopeKeyBytes) {
		return json.RawMessage(raw), nil, nil
	}

	var fields map[string]json.RawMessage
	// Parse top-level object keys only when the reserved key substring appears in the JSON payload.
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, nil, errors.New("capability output is invalid")
	}
	versionRaw, isEnvelope := fields[capabilityResultEnvelopeKey]
	// Ignore payloads where the reserved key text appeared only inside nested fields or string values.
	if !isEnvelope {
		return json.RawMessage(raw), nil, nil
	}
	outputRaw, hasOutput := fields["output"]
	marksRaw, hasMarks := fields["piiMarks"]
	// Require strictly the three canonical envelope keys so extra smuggled metadata fails closed.
	if len(fields) != 3 || !hasOutput || !hasMarks {
		return nil, nil, errors.New("capability output envelope is invalid")
	}

	var version int
	// Enforce exact integer envelope version 1 so unknown or non-numeric versions fail closed.
	if err := json.Unmarshal(versionRaw, &version); err != nil || version != 1 {
		return nil, nil, errors.New("capability output envelope version is invalid")
	}
	trimmedOutput := bytes.TrimSpace(outputRaw)
	// Ensure the extracted output payload is non-empty valid JSON.
	if len(trimmedOutput) == 0 || !json.Valid(trimmedOutput) {
		return nil, nil, errors.New("capability output envelope payload is invalid")
	}
	marks, err := decodeCapabilityPIIMarks(marksRaw)
	// Reject malformed piiMarks arrays or invalid JSONPath entries fail-closed.
	if err != nil {
		return nil, nil, err
	}
	return append(json.RawMessage(nil), trimmedOutput...), marks, nil
}

// decodeCapabilityPIIMarks strictly decodes and validates the piiMarks array from an internal capability result envelope.
func decodeCapabilityPIIMarks(raw json.RawMessage) ([]CapabilityPIIMark, error) {
	trimmed := bytes.TrimSpace(raw)
	// Reject null or non-array piiMarks values before strict element decoding.
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("capability output piiMarks must be an array")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var rawMarks []rawCapabilityPIIMark
	// Reject unknown mark properties or type mismatches fail-closed.
	if err := dec.Decode(&rawMarks); err != nil {
		return nil, errors.New("capability output piiMarks are invalid")
	}
	// Return nil when no marks are present so RunResult omits empty piiMarks cleanly.
	if len(rawMarks) == 0 {
		return nil, nil
	}
	marks := make([]CapabilityPIIMark, 0, len(rawMarks))
	for _, item := range rawMarks {
		// Every mark must specify an explicit boolean mcpOnly flag and a canonical $-prefixed JSONPath.
		if item.MCPOnly == nil || !isValidCapabilityPIIPath(item.Path) {
			return nil, errors.New("capability output piiMark entry is invalid")
		}
		marks = append(marks, CapabilityPIIMark{
			Path:    item.Path,
			MCPOnly: *item.MCPOnly,
		})
	}
	return marks, nil
}

// isValidCapabilityPIIPath verifies that a mark path is non-empty and uses canonical root "$" or "$."/"$[" JSONPath syntax.
func isValidCapabilityPIIPath(path string) bool {
	// Root "$" marks the entire output value.
	if path == "$" {
		return true
	}
	// Object property paths must begin with "$." and carry a non-empty property segment.
	if strings.HasPrefix(path, "$.") {
		return len(path) > 2
	}
	// Array element paths must begin with "$[" and contain a non-empty index before "]".
	if strings.HasPrefix(path, "$[") {
		return strings.IndexByte(path, ']') > 2
	}
	return false
}

// ResolveRunControl validates caller-supplied bounds against Engine hard ceilings and fills safe defaults.
func ResolveRunControl(control RunControl) (ResolvedRunControl, error) {
	det := control.Determinism
	// Auto-generate CSPRNG deterministic controls only when the entire Determinism struct was left unset.
	if det == (Determinism{}) {
		var err error
		det, err = NewDeterminism()
		// Entropy failure must fail closed rather than falling back to predictable time or seeds.
		if err != nil {
			return ResolvedRunControl{}, err
		}
	} else if !det.Valid() {
		// Partially populated or out-of-range deterministic evidence must fail closed.
		return ResolvedRunControl{}, errors.New("capability deterministic controls are invalid")
	}

	timeout := control.Timeout
	// Reject negative timeouts and never allow callers to widen past Engine's WallTime ceiling.
	if timeout < 0 || timeout > WallTime {
		return ResolvedRunControl{}, errors.New("capability timeout is invalid")
	}
	// Zero timeout defaults to Engine's maximum bounded WallTime.
	if timeout == 0 {
		timeout = WallTime
	}

	maxHostCalls := control.MaxHostCalls
	// Callers may narrow host call budgets but can never exceed MaxHostCalls.
	if maxHostCalls < 0 || maxHostCalls > MaxHostCalls {
		return ResolvedRunControl{}, errors.New("capability host call bound is invalid")
	}
	// Zero call budget defaults to Engine's MaxHostCalls limit.
	if maxHostCalls == 0 {
		maxHostCalls = MaxHostCalls
	}

	maxParallel := control.MaxParallel
	// Callers may narrow host concurrency but can never exceed MaxParallel.
	if maxParallel < 0 || maxParallel > MaxParallel {
		return ResolvedRunControl{}, errors.New("capability parallelism bound is invalid")
	}
	// Zero concurrency defaults to Engine's MaxParallel limit.
	if maxParallel == 0 {
		maxParallel = MaxParallel
	}

	maxMemoryBytes := control.MaxMemoryBytes
	// Callers may narrow per-run JS memory ceilings but can never exceed MaxCapabilityMemoryBytes.
	if maxMemoryBytes < 0 || maxMemoryBytes > MaxCapabilityMemoryBytes {
		return ResolvedRunControl{}, errors.New("capability memory bound is invalid")
	}
	// Zero memory ceiling defaults to Engine's MaxCapabilityMemoryBytes limit.
	if maxMemoryBytes == 0 {
		maxMemoryBytes = MaxCapabilityMemoryBytes
	}

	return ResolvedRunControl{
		Determinism:    det,
		Timeout:        timeout,
		MaxHostCalls:   maxHostCalls,
		MaxParallel:    maxParallel,
		MaxMemoryBytes: maxMemoryBytes,
		Storage:        control.Storage,
		PhaseObserver:  control.PhaseObserver,
	}, nil
}

// Precompiled Engine-owned inspection and multi-entry invocation wrappers hold no runtime state.
var (
	capabilityAppInspectProgram = goja.MustCompile("fused-capability-inspect.js", `(() => {
		const app = globalThis.FusedCapabilityApp;
		if (!app || app.kind !== "capability_app" || typeof app.invoke !== "function") {
			throw new Error("capability app declaration is invalid");
		}
		const raw = JSON.stringify(globalThis.FusedExecutionManifest);
		if (typeof raw !== "string" || raw.length === 0) {
			throw new Error("capability manifest is unavailable");
		}
		if (app.entryNames !== undefined) {
			const parsed = JSON.parse(raw);
			if (
				!Array.isArray(app.entryNames) ||
				!parsed ||
				typeof parsed !== "object" ||
				Array.isArray(parsed) ||
				!parsed.entries ||
				typeof parsed.entries !== "object" ||
				Array.isArray(parsed.entries)
			) {
				throw new Error("capability app declaration is invalid");
			}
			const runtimeEntries = [...app.entryNames].sort();
			const manifestEntries = Object.keys(parsed.entries).sort();
			if (runtimeEntries.length !== manifestEntries.length || runtimeEntries.some((k, i) => k !== manifestEntries[i])) {
				throw new Error("capability app entries do not match manifest");
			}
		}
		return raw;
	})()`, false)

	capabilityEntryInvocationProgram = goja.MustCompile("fused-capability-entry-invocation.js", `(async () => {
		const app = globalThis.FusedCapabilityApp;
		if (!app || app.kind !== "capability_app" || typeof app.invoke !== "function") {
			throw new Error("capability unavailable");
		}
		const out = await app.invoke(fusedEntryName, fusedInputJSON);
		if (typeof out !== "string") {
			throw new Error("capability output is invalid");
		}
		return out;
	})()`, false)
)

// InspectCapabilityApp evaluates a compiled Capability App bundle without __fusedHost and validates its v1 manifest.
func InspectCapabilityApp(ctx context.Context, bundle []byte) (CapabilityAppManifest, error) {
	program, err := compileCapabilityBundle(bundle)
	// Invalid or oversized source never reaches declaration evaluation.
	if err != nil {
		return CapabilityAppManifest{}, errors.New("capability bundle is invalid")
	}
	return inspectCapabilityAppProgram(ctx, program)
}

// inspectCapabilityAppProgram evaluates compiled bytecode in a host-free Goja realm and parses its manifest.
func inspectCapabilityAppProgram(ctx context.Context, program *goja.Program) (CapabilityAppManifest, error) {
	inspectCtx, cancel := context.WithTimeout(ctx, capabilityInspectTimeout)
	defer cancel()
	vm, stopInterrupt := newBoundedRuntime(inspectCtx, "capability declaration timed out")
	defer stopInterrupt()
	// No __fusedHost or Node modules exist here, keeping declaration inspection side-effect-free.
	if _, err := vm.RunProgram(program); err != nil {
		return CapabilityAppManifest{}, errors.New("capability declaration evaluation failed")
	}
	value, err := vm.RunProgram(capabilityAppInspectProgram)
	// Missing FusedCapabilityApp or throwing manifest getters must fail closed.
	if err != nil || goja.IsUndefined(value) || goja.IsNull(value) {
		return CapabilityAppManifest{}, errors.New("capability declaration evaluation failed")
	}
	raw := []byte(value.String())
	// Enforce strict v1 manifest schema validation before returning parsed metadata.
	return ParseCapabilityAppManifest(raw)
}

type pendingEntryHostCall struct {
	ordinal int
	resolve func(interface{}) error
	reject  func(interface{}) error
	work    func(context.Context) (any, error)
}

type capabilityEntrySession struct {
	ctx          context.Context
	vm           *goja.Runtime
	host         *EntryHost
	results      chan capabilityHostResult
	semaphore    chan struct{}
	pending      []pendingEntryHostCall
	batchErr     error
	hostCalls    int
	maxHostCalls int
}

// RunCapabilityEntry executes one named v1 Capability App entry in Goja under strict per-entry host isolation.
func RunCapabilityEntry(
	ctx context.Context,
	bundle []byte,
	entryName string,
	inputJSON []byte,
	entryManifest CapabilityEntryManifest,
	host CapabilityEntryHost,
	control RunControl,
) (RunResult, error) {
	return runCapabilityEntryWithProgram(ctx, bundle, nil, entryName, inputJSON, entryManifest, host, control)
}

// runCapabilityEntryWithProgram runs one named entry from source or cached Goja bytecode with isolated globals.
func runCapabilityEntryWithProgram(
	ctx context.Context,
	bundle []byte,
	program *goja.Program,
	entryName string,
	inputJSON []byte,
	entryManifest CapabilityEntryManifest,
	host CapabilityEntryHost,
	control RunControl,
) (result RunResult, runErr error) {
	// Validate entry identity and sealed manifest before allocating a JS runtime.
	if err := ValidateCapabilityEntryManifest(entryName, entryManifest); err != nil {
		return RunResult{}, err
	}
	// Reject missing hosts and malformed or oversized JSON inputs fail-closed.
	if host == nil || len(inputJSON) == 0 || len(inputJSON) > MaxInputBytes || !json.Valid(inputJSON) {
		return RunResult{}, errors.New("capability invocation is invalid")
	}
	resolved, err := ResolveRunControl(control)
	// Invalid deterministic controls or widened limits must abort before creating a VM.
	if err != nil {
		return RunResult{}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, resolved.Timeout)
	defer cancel()

	// Wrap the caller's catalog host with per-entry operation enforcement and immediate abort on escalation.
	enforced := EnforceEntryHost(
		entryManifest,
		host,
		WithEntryStorage(resolved.Storage),
		WithEntryPhaseObserver(resolved.PhaseObserver),
		WithEntryViolationHandler(func(error) { cancel() }),
	)

	clock := &phaseClock{}
	defer func() {
		// Record finalized phase timings on both success and failure and surface them in RunResult.
		phases := clock.finish(runErr != nil)
		enforced.RecordExecutionPhases(runCtx, phases)
		result.Phases = enforced.Phases()
	}()

	vm, stopInterrupt := newBoundedRuntime(runCtx, "capability timed out")
	defer stopInterrupt()
	vm.SetTimeSource(func() time.Time { return time.UnixMilli(resolved.Determinism.StartedAtUnixMs).UTC() })
	vm.SetRandSource(capabilityRandomSource(resolved.Determinism.RandomSeed))

	session := &capabilityEntrySession{
		ctx:          runCtx,
		vm:           vm,
		host:         enforced,
		results:      make(chan capabilityHostResult, resolved.MaxHostCalls),
		semaphore:    make(chan struct{}, resolved.MaxParallel),
		maxHostCalls: resolved.MaxHostCalls,
	}
	// Install base globals first while keeping __fusedHost absent during top-level module evaluation.
	if err := session.installBaseGlobals(entryName, inputJSON, clock.next); err != nil {
		return RunResult{Determinism: resolved.Determinism}, err
	}

	clock.next("compilation")
	cached := program != nil
	// Compile source only when no cached Goja program was provided.
	if !cached {
		program, err = compileCapabilityBundle(bundle)
		// Syntax or size failures report a compilation diagnostic without executing any guest code.
		if err != nil {
			return RunResult{Determinism: resolved.Determinism}, runtimeDiagnostic(err, "compilation")
		}
	}

	clock.next("initialization")
	// Keep compilation duration zero for precompiled bytecode without dropping the stage slot.
	if cached && len(clock.entries) > 0 {
		clock.entries[0].Duration = 0
	}
	// Evaluate top-level registration code without __fusedHost so module init remains side-effect-free.
	if _, err := vm.RunProgram(program); err != nil {
		return RunResult{Determinism: resolved.Determinism}, runtimeDiagnostic(err, "initialization")
	}
	// Expose __fusedHost only after side-effect-free module initialization completes cleanly.
	if err := session.installHostBridge(); err != nil {
		return RunResult{Determinism: resolved.Determinism}, err
	}

	rawOutput, err := session.invokeEntryScript()
	// Any recorded cross-entry policy violation overrides normal rejections or caught-and-swallowed outputs.
	if violation := enforced.Violation(); violation != nil {
		return RunResult{Determinism: resolved.Determinism}, violation
	}
	// Return execution or validation diagnostics directly once policy compliance is confirmed.
	if err != nil {
		return RunResult{Determinism: resolved.Determinism}, err
	}
	output, piiMarks, err := DecodeCapabilityRunOutput(rawOutput)
	// Reject malformed internal PII envelopes before returning output to Engine callers.
	if err != nil {
		return RunResult{Determinism: resolved.Determinism}, err
	}
	return RunResult{
		Output:      output,
		PIIMarks:    piiMarks,
		Determinism: resolved.Determinism,
	}, nil
}

// installBaseGlobals binds only entry metadata, JSON input text, and phase telemetry prior to module initialization.
func (session *capabilityEntrySession) installBaseGlobals(entryName string, inputJSON []byte, phaseFn func(string)) error {
	// Bind the target capability entry key as a plain string before running the invocation wrapper.
	if err := session.vm.Set("fusedEntryName", entryName); err != nil {
		return errors.New("capability entry name is unavailable")
	}
	// Pass serialized JSON text across the VM boundary so host Go values never enter JS.
	if err := session.vm.Set("fusedInputJSON", string(inputJSON)); err != nil {
		return errors.New("capability input is unavailable")
	}
	// Bind Engine's stage-timing hook so Zod validation and execution phases record accurately.
	if err := session.vm.Set("__fusedExecutionPhaseTiming", phaseFn); err != nil {
		return errors.New("capability phase timing is unavailable")
	}
	return nil
}

// installHostBridge binds __fusedHost only after top-level module registration completes without side effects.
func (session *capabilityEntrySession) installHostBridge() error {
	bridge := map[string]any{
		"fetch": session.fetch,
		"dbGet": session.dbGet,
		"dbSet": session.dbSet,
	}
	// Expose the isolated host bridge without leaking Go host structs or credentials.
	if err := session.vm.Set("__fusedHost", bridge); err != nil {
		return errors.New("capability host bridge is unavailable")
	}
	return nil
}

// recordBatchError keeps the earliest batch-level policy or budget error so no sibling calls in the turn launch.
func (session *capabilityEntrySession) recordBatchError(err error) {
	// Preserve the first violation or budget error observed within the synchronous JS turn.
	if session.batchErr == nil {
		session.batchErr = err
	}
}

// rejectImmediate creates an already-rejected Goja Promise without launching a background goroutine.
func (session *capabilityEntrySession) rejectImmediate(reason string) *goja.Promise {
	promise, _, reject := session.vm.NewPromise()
	_ = reject(reason)
	return promise
}

// fetch validates payload bounds and entry authorization synchronously before queuing downstream catalog work.
func (session *capabilityEntrySession) fetch(raw string) *goja.Promise {
	// Charge the host call ceiling first so over-budget Promise.all batches abort atomically with zero calls.
	if session.hostCalls >= session.maxHostCalls {
		session.recordBatchError(errors.New("capability host call limit exceeded"))
		return session.rejectImmediate("capability host call limit exceeded")
	}
	// Reject oversized or malformed JSON payloads before decoding or queuing any work.
	if len(raw) == 0 || len(raw) > MaxInputBytes || !json.Valid([]byte(raw)) {
		session.hostCalls++
		session.recordBatchError(fmt.Errorf("%w: payload size or JSON invalid", ErrInvalidCatalogCall))
		return session.rejectImmediate("workspace operation input is invalid")
	}
	req, err := session.host.authorizeRequest(json.RawMessage(raw))
	// Synchronous authorization catches forbidden operations in Promise.all or unawaited calls before any goroutine runs.
	if err != nil {
		session.hostCalls++
		session.recordBatchError(err)
		return session.rejectImmediate("workspace operation failed")
	}
	return session.queueHostCall(func(callCtx context.Context) (any, error) {
		value, callErr := session.host.callAuthorized(callCtx, req)
		// Surface explicitly approved typed OperationError messages without revealing raw provider bodies.
		if message := OperationErrorMessage(callErr); message != "" {
			return nil, &OperationError{Message: message}
		}
		// Preserve structured missing-credential guidance emitted by trusted Engine hosts.
		if callErr != nil && strings.HasPrefix(callErr.Error(), "bucket_credentials_missing:") {
			return nil, errors.New(BoundDiagnostic(callErr.Error()))
		}
		// Keep policy violations and internal errors sanitized inside the sandbox while Go enforces the hard block.
		if callErr != nil || len(value) > MaxOutputBytes || !json.Valid(value) {
			return nil, errors.New("workspace operation failed")
		}
		return string(value), nil
	})
}

// dbGet validates storage authority and call budget synchronously before queuing an execution storage read.
func (session *capabilityEntrySession) dbGet() *goja.Promise {
	// Reject calls when the invocation has exhausted its host call budget.
	if session.hostCalls >= session.maxHostCalls {
		session.recordBatchError(errors.New("capability host call limit exceeded"))
		return session.rejectImmediate("capability host call limit exceeded")
	}
	// Fail closed upfront when storage is disabled so sibling calls in the same turn never execute.
	if !session.host.StorageEnabled() {
		session.hostCalls++
		session.recordBatchError(ErrCapabilityStorageDisabled)
		return session.rejectImmediate("execution data read failed")
	}
	return session.queueHostCall(func(callCtx context.Context) (any, error) {
		value, err := session.host.DBGet(callCtx)
		// Reject backend read errors before translating empty payloads to null.
		if err != nil {
			return nil, errors.New("execution data read failed")
		}
		// Represent unset execution documents as JSON null rather than an empty string.
		if len(value) == 0 {
			return "null", nil
		}
		// Bound stored document size and JSON validity before crossing into the sandbox.
		if len(value) > 512<<10 || !json.Valid(value) {
			return nil, errors.New("execution data read failed")
		}
		return string(value), nil
	})
}

// dbSet validates storage authority, payload size, and call budget synchronously before queuing a write.
func (session *capabilityEntrySession) dbSet(raw string) *goja.Promise {
	// Reject calls when the invocation has exhausted its host call budget.
	if session.hostCalls >= session.maxHostCalls {
		session.recordBatchError(errors.New("capability host call limit exceeded"))
		return session.rejectImmediate("capability host call limit exceeded")
	}
	// Fail closed upfront when storage is disabled so sibling calls in the same turn never execute.
	if !session.host.StorageEnabled() {
		session.hostCalls++
		session.recordBatchError(ErrCapabilityStorageDisabled)
		return session.rejectImmediate("execution data write failed")
	}
	// Bound execution document size and JSON validity before queuing the host write.
	if len(raw) == 0 || len(raw) > 512<<10 || !json.Valid([]byte(raw)) {
		session.hostCalls++
		return session.rejectImmediate("execution data exceeds its limit or is invalid")
	}
	return session.queueHostCall(func(callCtx context.Context) (any, error) {
		// Sanitize storage backend failures before rejecting the guest promise.
		if err := session.host.DBSet(callCtx, json.RawMessage(raw)); err != nil {
			return nil, errors.New("execution data write failed")
		}
		return nil, nil
	})
}

// queueHostCall records an authorized host call for atomic two-phase dispatch once the JS turn finishes cleanly.
func (session *capabilityEntrySession) queueHostCall(work func(context.Context) (any, error)) *goja.Promise {
	promise, resolve, reject := session.vm.NewPromise()
	session.hostCalls++
	session.pending = append(session.pending, pendingEntryHostCall{
		ordinal: session.hostCalls,
		resolve: resolve,
		reject:  reject,
		work:    work,
	})
	return promise
}

// flushPending launches queued authorized host calls under the bounded parallelism semaphore after a clean JS turn.
func (session *capabilityEntrySession) flushPending() int {
	// Nothing to launch when the synchronous JS turn queued zero host effects.
	if len(session.pending) == 0 {
		return 0
	}
	batch := session.pending
	session.pending = nil
	for _, call := range batch {
		call := call
		go func() {
			// Bound concurrent in-flight calls independently of the total per-invocation call ceiling.
			select {
			case session.semaphore <- struct{}{}:
			case <-session.ctx.Done():
				session.results <- capabilityHostResult{resolve: call.resolve, reject: call.reject, err: session.ctx.Err()}
				return
			}
			defer func() { <-session.semaphore }()
			value, err := call.work(WithCallOrdinal(session.ctx, call.ordinal))
			session.results <- capabilityHostResult{resolve: call.resolve, reject: call.reject, value: value, err: err}
		}()
	}
	return len(batch)
}

// invokeEntryScript runs FusedCapabilityApp.invoke and drives two-phase atomic host dispatch until settlement.
func (session *capabilityEntrySession) invokeEntryScript() (json.RawMessage, error) {
	value, err := session.vm.RunProgram(capabilityEntryInvocationProgram)
	// Policy violations or atomic batch errors abort immediately before flushing any pending host calls.
	if violation := session.host.Violation(); violation != nil {
		return nil, violation
	}
	if session.batchErr != nil {
		return nil, session.batchErr
	}
	// Wrapper startup errors stay private behind DiagnosticError while preserving timeout phases.
	if err != nil {
		return nil, runtimeDiagnostic(err, "execute")
	}
	promise, ok := value.Export().(*goja.Promise)
	// Only the async invocation wrapper may return the root execution promise.
	if !ok {
		return nil, errors.New("capability result is invalid")
	}
	// Drive concurrent host settlement until fulfillment, rejection, timeout, or policy failure.
	if err := session.waitEntryPromise(promise); err != nil {
		return nil, err
	}
	// Rejected promises preserve private exception details in DiagnosticError while keeping Error() safe.
	if promise.State() == goja.PromiseStateRejected {
		return nil, exceptionDiagnostic(session.vm, promise.Result())
	}
	return decodeCapabilityPromise(promise)
}

// waitEntryPromise flushes validated batches, delivers completed host replies, and maps post-await interrupts to timeout.
func (session *capabilityEntrySession) waitEntryPromise(promise *goja.Promise) error {
	for promise.State() == goja.PromiseStatePending {
		// Re-check policy violations and batch errors before launching any queued calls.
		if violation := session.host.Violation(); violation != nil {
			return violation
		}
		if session.batchErr != nil {
			return session.batchErr
		}
		session.flushPending()

		// Wait for the next completed host call or context timeout/cancellation.
		select {
		case result := <-session.results:
			resolveCapabilityHostResult(session.vm, result)
			// Drain authored await continuations and map post-await Goja interrupts to timeout diagnostics.
			if _, err := session.vm.RunProgram(capabilityContinuationProgram); err != nil {
				// Prioritize policy violations triggered inside the continuation turn over generic interrupt errors.
				if violation := session.host.Violation(); violation != nil {
					return violation
				}
				if session.batchErr != nil {
					return session.batchErr
				}
				var interrupted *goja.InterruptedError
				// Preserve timeout classification when deadline interruption occurs after an await resumes.
				if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &interrupted) || session.ctx.Err() != nil {
					return runtimeDiagnostic(err, "timeout")
				}
				return runtimeDiagnostic(err, "execute")
			}
			// Check whether the continuation turn triggered a policy violation or over-budget batch.
			if violation := session.host.Violation(); violation != nil {
				return violation
			}
			if session.batchErr != nil {
				return session.batchErr
			}
		case <-session.ctx.Done():
			return fmt.Errorf("capability execution ended: %w", session.ctx.Err())
		}
	}
	return nil
}
