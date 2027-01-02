package qjswasm

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

// InspectCapabilityApp evaluates a compiled v1 Capability App Program with no host bridge and validates its manifest.
func (e *Engine) InspectCapabilityApp(ctx context.Context, program *Program) (executionappvm.CapabilityAppManifest, error) {
	// Reject empty or uncompiled programs before acquiring a WASM instance.
	if program == nil || len(program.bytecode) == 0 {
		return executionappvm.CapabilityAppManifest{}, errors.New("capability bundle is invalid")
	}
	inspectCtx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	inst, err := e.acquire(inspectCtx)
	// Fail immediately if the engine is closed or instance creation cannot complete before timeout.
	if err != nil {
		return executionappvm.CapabilityAppManifest{}, err
	}
	reusable := false
	defer func() { e.release(inst, reusable) }()
	// Pin WASI walltime to the fixed epoch so declaration inspection stays completely deterministic.
	inst.walltimeMs.Store(inspectEpochMs)

	ptr, length, freeBuf, err := inst.writeGuestBytes(inspectCtx, program.bytecode)
	// Abort inspection when bytecode cannot fit in WASM linear memory.
	if err != nil {
		return executionappvm.CapabilityAppManifest{}, err
	}
	defer freeBuf()

	rc, err := inst.inspectCapFn.Call(inspectCtx, uint64(ptr), uint64(length))
	// Preserve context timeouts while turning unexpected WASM traps into initialization diagnostics.
	if err != nil {
		return executionappvm.CapabilityAppManifest{}, mapWasmCallError(inspectCtx, err, "initialization")
	}
	raw, readErr := inst.readResult(inspectCtx)
	// Guard against out-of-bounds guest result pointers before parsing manifest bytes.
	if readErr != nil {
		return executionappvm.CapabilityAppManifest{}, readErr
	}
	// Cleanly completed guest failures can return the instance to the pool without accepting a manifest.
	if int32(rc[0]) != wasmStatusDone {
		reusable = true
		return executionappvm.CapabilityAppManifest{}, errors.New("capability declaration evaluation failed")
	}
	reusable = true
	return executionappvm.ParseCapabilityAppManifest(raw)
}

// InspectCapabilityAppSource compiles and inspects a raw v1 Capability App bundle in one isolated call.
func (e *Engine) InspectCapabilityAppSource(ctx context.Context, bundle []byte) (executionappvm.CapabilityAppManifest, error) {
	program, err := e.Compile(ctx, bundle)
	// Compilation errors fail closed before top-level declaration evaluation runs.
	if err != nil {
		return executionappvm.CapabilityAppManifest{}, errors.New("capability bundle is invalid")
	}
	return e.InspectCapabilityApp(ctx, program)
}

// RunCapabilityEntry executes one named entry from a precompiled Capability App Program under per-entry isolation.
func (e *Engine) RunCapabilityEntry(
	ctx context.Context,
	program *Program,
	entryName string,
	inputJSON []byte,
	entryManifest executionappvm.CapabilityEntryManifest,
	host executionappvm.CapabilityEntryHost,
	control executionappvm.RunControl,
) (executionappvm.RunResult, error) {
	// Require a precompiled bytecode program on the warm execution path.
	if program == nil || len(program.bytecode) == 0 {
		return executionappvm.RunResult{}, errors.New("capability bundle is invalid")
	}
	return e.runCapabilityEntry(ctx, nil, program, entryName, inputJSON, entryManifest, host, control)
}

// RunCapabilityEntrySource compiles a raw Capability App bundle and executes one named entry under per-entry isolation.
func (e *Engine) RunCapabilityEntrySource(
	ctx context.Context,
	bundle []byte,
	entryName string,
	inputJSON []byte,
	entryManifest executionappvm.CapabilityEntryManifest,
	host executionappvm.CapabilityEntryHost,
	control executionappvm.RunControl,
) (executionappvm.RunResult, error) {
	return e.runCapabilityEntry(ctx, bundle, nil, entryName, inputJSON, entryManifest, host, control)
}

// runCapabilityEntry orchestrates validation, WASM entry startup, concurrent host settlement, and policy enforcement.
func (e *Engine) runCapabilityEntry(
	ctx context.Context,
	bundle []byte,
	program *Program,
	entryName string,
	inputJSON []byte,
	entryManifest executionappvm.CapabilityEntryManifest,
	host executionappvm.CapabilityEntryHost,
	control executionappvm.RunControl,
) (result executionappvm.RunResult, runErr error) {
	// Validate entry identity and sealed manifest before allocating any WASM resources.
	if err := executionappvm.ValidateCapabilityEntryManifest(entryName, entryManifest); err != nil {
		return executionappvm.RunResult{}, err
	}
	// Reject missing hosts and malformed or oversized JSON inputs fail-closed.
	if host == nil || len(inputJSON) == 0 || len(inputJSON) > executionappvm.MaxInputBytes || !json.Valid(inputJSON) {
		return executionappvm.RunResult{}, errors.New("capability invocation is invalid")
	}
	resolved, err := executionappvm.ResolveRunControl(control)
	// Reject invalid deterministic controls or widened ceilings before acquiring a WASM instance.
	if err != nil {
		return executionappvm.RunResult{}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, resolved.Timeout)
	defer cancel()

	// Wrap the caller's catalog host with per-entry operation enforcement and immediate abort on escalation.
	enforced := executionappvm.EnforceEntryHost(
		entryManifest,
		host,
		executionappvm.WithEntryStorage(resolved.Storage),
		executionappvm.WithEntryPhaseObserver(resolved.PhaseObserver),
		executionappvm.WithEntryViolationHandler(func(error) { cancel() }),
	)

	var (
		inst     *wasmInstance
		reusable bool
	)
	// Release the WASM instance after phase timings are finalized (LIFO defer ordering).
	defer func() { e.release(inst, reusable) }()

	cached := program != nil
	tracker := &phaseTracker{cached: cached}
	defer func() {
		// Record finalized execution stages on both success and failure and copy them onto RunResult.
		enforced.RecordExecutionPhases(runCtx, tracker.finish(runErr != nil))
		result.Phases = enforced.Phases()
	}()

	tracker.next("compilation")
	// Compile uncached source bundles under the same run deadline before acquiring the execution instance.
	if !cached {
		program, err = e.Compile(runCtx, bundle)
		// Compilation errors abort immediately with their diagnostic phase preserved.
		if err != nil {
			return executionappvm.RunResult{Determinism: resolved.Determinism}, err
		}
	}

	inst, err = e.acquire(runCtx)
	// Fail cleanly when the WASM engine is closed or cannot allocate a fresh instance.
	if err != nil {
		return executionappvm.RunResult{Determinism: resolved.Determinism}, err
	}

	// Pin deterministic WASI walltime before loading or evaluating any guest code.
	inst.walltimeMs.Store(resolved.Determinism.StartedAtUnixMs)
	wasmCtx := context.WithValue(runCtx, phaseTrackerKey{}, tracker)

	status, err := startCapabilityEntryInWASM(wasmCtx, inst, program, entryName, inputJSON, resolved)
	// Any recorded cross-entry policy violation takes precedence over startup cancellation or trap errors.
	if violation := enforced.Violation(); violation != nil {
		return executionappvm.RunResult{Determinism: resolved.Determinism}, violation
	}
	// Surface startup traps or context cancellation before entering the yield/settle loop.
	if err != nil {
		return executionappvm.RunResult{Determinism: resolved.Determinism}, err
	}

	rawOutput, canReuse, err := driveCapabilityHostLoop(runCtx, wasmCtx, inst, program, enforced, resolved, status)
	// Discard instances on any policy violation and surface ErrCapabilityOperationForbidden unconditionally.
	if violation := enforced.Violation(); violation != nil {
		return executionappvm.RunResult{Determinism: resolved.Determinism}, violation
	}
	reusable = canReuse
	// Return runtime diagnostics or timeout errors when execution did not fulfill cleanly.
	if err != nil {
		return executionappvm.RunResult{Determinism: resolved.Determinism}, err
	}
	output, piiMarks, err := executionappvm.DecodeCapabilityRunOutput(rawOutput)
	// Reject malformed internal PII envelopes before surfacing output to Engine callers.
	if err != nil {
		return executionappvm.RunResult{Determinism: resolved.Determinism}, err
	}
	return executionappvm.RunResult{
		Output:      output,
		PIIMarks:    piiMarks,
		Determinism: resolved.Determinism,
	}, nil
}

// startCapabilityEntryInWASM copies bytecode, entry name, and input JSON into WASM memory and invokes fused_start_entry.
func startCapabilityEntryInWASM(
	wasmCtx context.Context,
	inst *wasmInstance,
	program *Program,
	entryName string,
	inputJSON []byte,
	resolved executionappvm.ResolvedRunControl,
) (int32, error) {
	bcPtr, bcLen, freeBC, err := inst.writeGuestBytes(wasmCtx, program.bytecode)
	// Abort before allocating subsequent guest buffers if bytecode copy fails.
	if err != nil {
		return wasmStatusError, err
	}
	entryPtr, entryLen, freeEntry, err := inst.writeGuestBytes(wasmCtx, []byte(entryName))
	// Release bytecode staging memory if copying the entry name fails.
	if err != nil {
		freeBC()
		return wasmStatusError, err
	}
	inPtr, inLen, freeIn, err := inst.writeGuestBytes(wasmCtx, inputJSON)
	// Release earlier staging buffers if copying the input JSON fails.
	if err != nil {
		freeEntry()
		freeBC()
		return wasmStatusError, err
	}

	rc, err := inst.startEntryFn.Call(
		wasmCtx,
		uint64(bcPtr),
		uint64(bcLen),
		uint64(entryPtr),
		uint64(entryLen),
		uint64(inPtr),
		uint64(inLen),
		resolved.Determinism.RandomSeed,
		uint64(uint32(resolved.MaxMemoryBytes)),
	)
	// Guest copies bytecode, entry name, and input into QuickJS memory; release staging buffers immediately.
	freeIn()
	freeEntry()
	freeBC()
	// Normalize WASM traps and preserve context deadlines cleanly.
	if err != nil {
		return wasmStatusError, mapWasmCallError(wasmCtx, err, "execute")
	}
	return int32(rc[0]), nil
}

// driveCapabilityHostLoop handles WASM yield/wait/settle turns under caller-bounded host concurrency and call budgets.
func driveCapabilityHostLoop(
	runCtx context.Context,
	wasmCtx context.Context,
	inst *wasmInstance,
	program *Program,
	enforced *executionappvm.EntryHost,
	resolved executionappvm.ResolvedRunControl,
	status int32,
) (json.RawMessage, bool, error) {
	semaphore := make(chan struct{}, resolved.MaxParallel)
	repliesCh := make(chan guestHostReply, resolved.MaxHostCalls)
	seenOrdinals := make(map[int]struct{}, resolved.MaxHostCalls)
	inFlight := 0

	for {
		// Dispatch each guest status transition until fulfillment, rejection, timeout, or violation.
		switch status {
		case wasmStatusDone:
			raw, readErr := inst.readResult(wasmCtx)
			// Discard instances whose guest result buffer cannot be read safely.
			if readErr != nil {
				return nil, false, readErr
			}
			// Bound output payload size and JSON validity independently of guest Zod validation.
			if len(raw) == 0 || len(raw) > executionappvm.MaxOutputBytes || !json.Valid(raw) {
				return nil, true, errors.New("capability output is invalid")
			}
			return json.RawMessage(raw), true, nil

		case wasmStatusError:
			raw, readErr := inst.readResult(wasmCtx)
			// Discard instances whose diagnostic payload pointer is invalid.
			if readErr != nil {
				return nil, false, readErr
			}
			return nil, true, decodeDiagnostic(raw, "execute", program.sourceMap)

		case wasmStatusYield:
			dispatched, err := enqueueGuestHostCalls(runCtx, wasmCtx, inst, enforced, resolved.MaxHostCalls, seenOrdinals, semaphore, repliesCh)
			// Protocol or host-call budget failures terminate execution and discard the WASM instance.
			if err != nil {
				return nil, false, err
			}
			inFlight += dispatched
			fallthrough

		case wasmStatusWait:
			nextStatus, settled, err := settleReadyHostReplies(runCtx, wasmCtx, inst, inFlight, repliesCh)
			// Timeout or guest settlement failures abort execution and discard the instance.
			if err != nil {
				return nil, false, err
			}
			inFlight -= settled
			status = nextStatus

		default:
			return nil, false, errors.New("capability worker protocol failed")
		}
	}
}

// enqueueGuestHostCalls atomically validates a yielded batch in Pass 1 before committing ordinals and launching goroutines in Pass 2.
func enqueueGuestHostCalls(
	runCtx context.Context,
	wasmCtx context.Context,
	inst *wasmInstance,
	enforced *executionappvm.EntryHost,
	maxHostCalls int,
	seenOrdinals map[int]struct{},
	semaphore chan struct{},
	repliesCh chan<- guestHostReply,
) (int, error) {
	raw, readErr := inst.readResult(wasmCtx)
	// Reject unreadable guest yield payloads before decoding call batches.
	if readErr != nil {
		return 0, readErr
	}
	var calls []guestHostCall
	// Reject corrupted guest protocol batches before dispatching any host effects.
	if err := json.Unmarshal(raw, &calls); err != nil {
		return 0, errors.New("capability worker protocol failed")
	}
	// Pass 1 (synchronous, zero goroutines): verify batch non-emptiness, budget, unique ordinals, and host authorization.
	if err := validateGuestHostCallBatch(calls, enforced, maxHostCalls, seenOrdinals); err != nil {
		return 0, err
	}
	// Pass 2: commit ordinals and launch concurrent dispatches only after the entire batch passes validation.
	for _, call := range calls {
		seenOrdinals[call.Ordinal] = struct{}{}
		go dispatchHostCall(runCtx, enforced, call, semaphore, repliesCh)
	}
	return len(calls), nil
}

// validateGuestHostCallBatch performs atomic synchronous Pass 1 checks with zero goroutines launched.
func validateGuestHostCallBatch(
	calls []guestHostCall,
	enforced *executionappvm.EntryHost,
	maxHostCalls int,
	seenOrdinals map[int]struct{},
) error {
	// A yield with an empty batch violates the guest-host protocol.
	if len(calls) == 0 {
		return errors.New("capability worker protocol failed")
	}
	// Reject over-budget batches upfront so Promise.all([op1, op2]) under MaxHostCalls=1 executes zero calls.
	if len(seenOrdinals)+len(calls) > maxHostCalls {
		return errors.New("capability host call limit exceeded")
	}
	batchOrdinals := make(map[int]struct{}, len(calls))
	for _, call := range calls {
		// Enforce ordinal range bounds against the effective per-invocation call ceiling.
		if call.Ordinal < 1 || call.Ordinal > maxHostCalls {
			return errors.New("capability host call limit exceeded")
		}
		// Reject duplicate ordinals already consumed by prior turns.
		if _, dup := seenOrdinals[call.Ordinal]; dup {
			return errors.New("capability worker protocol failed")
		}
		// Reject duplicate ordinals repeated within the same batch.
		if _, dup := batchOrdinals[call.Ordinal]; dup {
			return errors.New("capability worker protocol failed")
		}
		batchOrdinals[call.Ordinal] = struct{}{}
		// Synchronously enforce catalog operation allowlists and storage authority before any goroutine runs.
		if err := authorizeGuestHostCall(call, enforced); err != nil {
			return err
		}
	}
	return nil
}

// authorizeGuestHostCall validates one yielded guest host call synchronously against EntryHost policies.
func authorizeGuestHostCall(call guestHostCall, enforced *executionappvm.EntryHost) error {
	// Route pre-authorization strictly by the three declared bridge methods.
	switch call.Method {
	case "fetch":
		// Validate CatalogCallRequest and entry.Operations upfront so forbidden siblings abort atomically.
		return enforced.AuthorizeFetch(call.Payload)
	case "dbGet", "dbSet":
		// Reject disabled storage upfront so Promise.all([allowedOp, dbGet]) never invokes allowedOp.
		if !enforced.StorageEnabled() {
			return executionappvm.ErrCapabilityStorageDisabled
		}
		return nil
	default:
		return errors.New("capability worker protocol failed")
	}
}

// settleReadyHostReplies waits for at least one in-flight host call to finish, drains ready peers, and resumes QuickJS.
func settleReadyHostReplies(
	runCtx context.Context,
	wasmCtx context.Context,
	inst *wasmInstance,
	inFlight int,
	repliesCh <-chan guestHostReply,
) (int32, int, error) {
	// A pending root promise with zero in-flight host calls can never resolve before context cancellation.
	if inFlight == 0 {
		<-runCtx.Done()
		return wasmStatusError, 0, mapWasmCallError(runCtx, runCtx.Err(), "timeout")
	}
	var batch []guestHostReply
	// Block until at least one host call finishes or the run context ends.
	select {
	case first := <-repliesCh:
		batch = append(batch, first)
	case <-runCtx.Done():
		return wasmStatusError, 0, mapWasmCallError(runCtx, runCtx.Err(), "timeout")
	}
drainReady:
	for len(batch) < inFlight {
		// Batch any already-completed concurrent replies into one guest settle transition.
		select {
		case next := <-repliesCh:
			batch = append(batch, next)
		default:
			break drainReady
		}
	}

	encoded, err := json.Marshal(batch)
	// Abort settlement if host replies fail JSON marshaling unexpectedly.
	if err != nil {
		return wasmStatusError, len(batch), err
	}
	repPtr, repLen, freeRep, err := inst.writeGuestBytes(wasmCtx, encoded)
	// Abort settlement if the serialized reply batch cannot fit in guest linear memory.
	if err != nil {
		return wasmStatusError, len(batch), err
	}
	rc, err := inst.settleFn.Call(wasmCtx, uint64(repPtr), uint64(repLen))
	freeRep()
	// Normalize WASM traps and context cancellations arising during JS promise resumption.
	if err != nil {
		return wasmStatusError, len(batch), mapWasmCallError(wasmCtx, err, "execute")
	}
	return int32(rc[0]), len(batch), nil
}
