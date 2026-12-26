import vm from "node:vm";
import { createValidatedDispatchOptions, BridgeAuthAction, bridgeAuthActionForError, bridgeRecoveryForError, CallClientOptions, PhysicalCallOptions, remoteCall } from "./callClient.js";
import { SerializedJsonOutput, serializeBoundedJson } from "./outputLimits.js";
import { DeliveredResult, EXECUTE_ERROR_OUTPUT_POLICY, isResultReference, RetainedResults } from "./retainedResults.js";
import { executeOutputBudget, EXECUTE_INLINE_BYTES } from "./resultBudget.js";
import { pageResult, ResultPageOptions } from "./resultPaging.js";
import { Invocation, ExecutionOutcome } from "./invocation.js";
import { boundedAtob, decodeBase64, encodeBase64 } from "./base64.js";
import { ModelRecovery, modelVisibleExecuteErrorCode, recoveryForError } from "./sessionContract.js";

export interface ExecuteLimits {
  timeoutMs: number;
  maxCalls: number;
  outputBudgetBytes?: number;
}

export const DEFAULT_EXECUTE_LIMITS: ExecuteLimits = {
  timeoutMs: 30_000,
  maxCalls: 10,
};

// Only the host serialization boundary can issue this marker.
const SERIALIZATION_TIMEOUT = Symbol("serialization timeout");

const PHYSICAL_PAGINATION_CORRECTION = "Use {pagination:{maxPages:N}} only when search_docs exact operationId detail reports pagination.caller_bound_supported=true for this operation; otherwise omit the third argument and use call(operationId, params). Never reuse another operation's bound.";
const PHYSICAL_OPTIONS_CORRECTION = "Pass a non-empty options object containing only supported controls: pagination ({maxPages:N}) and/or idempotencyKey (non-empty string, max 256 bytes, no spaces).";
const IDEMPOTENCY_KEY_CORRECTION = "Provide idempotencyKey as a unique non-empty printable UTF-8 string without spaces (max 256 bytes), or omit it to auto-generate a UUIDv4.";

/** Exposes only admitted text so no caller can accidentally serialize an untrusted result again. */
export interface ExecuteOutcome extends DeliveredResult {
  access: ResultAccess;
  outputBudgetBytes: number;
  executionOutcome: ExecutionOutcome;
  authAction?: ExecuteAuthAction;
}

/** ExecuteAuthAction combines one trusted URL with aggregate script replay safety. */
export interface ExecuteAuthAction extends BridgeAuthAction {
  recovery: ModelRecovery;
}

/** Tracks only bounded retrieval counts; references and result values never become audit metadata. */
interface ResultAccess {
  retained_reads: number;
  unavailable_reads: number;
}

/** Counts only admitted bridge attempts so outer recovery can conservatively account for sibling calls. */
interface CallExecutionHistory {
  bridge_calls_started: number;
  bridge_calls_completed: number;
}

/**
 * One SessionState belongs to one MCP process, while each invocation gets a
 * fresh VM realm. Explicit script state keeps its existing API; automatic
 * result snapshots have independent byte/count/expiry bounds. Neither store
 * survives session closure or crosses a process/session boundary.
 */
export class SessionState {
  private readonly store = new Map<string, unknown>();
  private readonly results = new RetainedResults();

  /** Resolves retained results through the existing session API without a new provider invocation. */
  get(key: string, access?: ResultAccess): unknown {
    // Only the reserved namespace has expiry semantics; ordinary script state keeps its existing behavior.
    if (isResultReference(key)) {
      return this.readResult(key, access);
    }
    return this.store.get(key);
  }

  /** Preserves explicit script state without allowing it to overwrite runtime-owned result references. */
  set(key: string, value: unknown): void {
    // Runtime snapshots must remain immutable even when a script guesses their namespace.
    if (isResultReference(key)) {
      throw new Error("MCP_RESULT_REFERENCE_RESERVED: Retained result references cannot be overwritten.");
    }
    this.store.set(key, value);
  }

  /** Uses the invocation's budget for delivery as well as paging to prevent re-retaining a correctly sized page. */
  deliver(value: unknown, maxBytes = EXECUTE_INLINE_BYTES): DeliveredResult {
    return this.results.deliver(value, maxBytes);
  }

  /** Retrieves only immutable retained snapshots, sharing the existing payload-free read audit. */
  page(key: string, options: ResultPageOptions = {}, maxBytes = EXECUTE_INLINE_BYTES, access?: ResultAccess): unknown {
    executeOutputBudget(maxBytes);
    // Arbitrary session.set values may contain hooks and are not admitted result snapshots.
    if (!isResultReference(key)) throw new Error("MCP_RESULT_REFERENCE_INVALID: session.page requires a retained result reference.");
    return pageResult(this.readResult(key, access), key, options, maxBytes);
  }

  /** Counts retained reads without retaining IDs or confusing an unavailable result with JSON null. */
  private readResult(key: string, access?: ResultAccess): unknown {
    // Direct host tests have no invocation observation, while sandbox reads always supply one.
    if (access) {
      access.retained_reads = Math.min(access.retained_reads + 1, 100_000);
    }
    try {
      return this.results.get(key);
    } catch (error) {
      // The bounded unavailable count is enough to debug expiry without exposing a reference.
      if (access) {
        access.unavailable_reads = Math.min(access.unavailable_reads + 1, 100_000);
      }
      throw error;
    }
  }
}

/** The shape of "make one call() round trip" -- defaults to remoteCall's
 * real HTTP transport. Overridable so tests can exercise the sandbox's
 * allowlist/timeout/call-count behavior without a live Engine to talk to;
 * production code never passes this parameter. */
export type CallImpl = (
  options: CallClientOptions,
  operationId: string,
  params: Record<string, unknown>,
  signal?: AbortSignal,
  callOptions?: PhysicalCallOptions,
) => Promise<unknown>;

/**
 * runExecute runs one untrusted script in a fresh vm realm and returns an
 * admitted JSON result or bounded error text. Invocation-owned capabilities are revoked
 * on every exit; Promise timeout alone cannot stop a suspended script's later side effects.
 */
export async function runExecute(
  script: string,
  callOptions: CallClientOptions,
  session: SessionState,
  limits: ExecuteLimits = DEFAULT_EXECUTE_LIMITS,
  callImpl: CallImpl = remoteCall,
  signal?: AbortSignal,
): Promise<ExecuteOutcome> {
  const invocation = new Invocation(limits.timeoutMs, signal);
  const deadline = invocation.deadline;
  const callHistory: CallExecutionHistory = { bridge_calls_started: 0, bridge_calls_completed: 0 };
  const boundCall = buildBoundCall(callOptions, limits.maxCalls, callImpl, invocation, callHistory);
  const access: ResultAccess = { retained_reads: 0, unavailable_reads: 0 };
  const wrapped = `(async () => {\n${script}\n})()`;
  let outputBudget = EXECUTE_INLINE_BYTES;

  try {
    invocation.assertActive();
    outputBudget = executeOutputBudget(limits.outputBudgetBytes);
    const context = vm.createContext(buildSandboxGlobals(boundCall, session, access, outputBudget, invocation));
    const compiled = new vm.Script(wrapped, { filename: "execute.ts" });
    // vm's own `timeout` guards one specific failure mode: a synchronous,
    // CPU-bound infinite loop (e.g. `while (true) {}`) in the script's
    // pre-first-await code, which would otherwise block this single-
    // threaded process's event loop entirely -- including the ability to
    // run the invocation watchdog callback that cancellation relies
    // on. Async capabilities therefore share a separate cancellable invocation.
    const resultPromise = compiled.runInContext(context, { timeout: Math.max(1, deadline - Date.now()) }) as Promise<unknown>;
    const result = await invocation.wait(resultPromise);
    invocation.assertActive();
    // Serialization is synchronous and shares the deadline; finally revokes authority before yielding again.
    const output = withinSerializationDeadline(() => session.deliver(result ?? null, outputBudget), deadline);
    invocation.assertActive();
    return { ...output, access, outputBudgetBytes: outputBudget, executionOutcome: invocation.outcome(output.isError) };
  } catch (err) {
    // Error formatting must not leave callbacks or provider requests running in the background.
    invocation.close();
    const authAction = executeAuthAction(err, callHistory);
    const formatted = serializeExecuteError(err, deadline, limits.timeoutMs, outputBudget, callHistory);
    // Native VM interruption can precede the wall-clock check used for ordinary script failures.
    return { ...formatted, delivery: "error", access, outputBudgetBytes: outputBudget, executionOutcome: formatted.executionOutcome ?? invocation.outcome(true), ...(authAction ? { authAction } : {}) };
  } finally {
    invocation.close();
  }
}

/** Retains a trusted browser URL while downgrading replay safety for earlier sibling calls. */
function executeAuthAction(error: unknown, callHistory: CallExecutionHistory): ExecuteAuthAction | undefined {
  const action = bridgeAuthActionForError(error);
  // Script-thrown errors and malformed bridge responses cannot create URL elicitation.
  if (!action) return undefined;
  const recovery = executionAwareRecovery(error, "", callHistory);
  // Browser completion remains the next user action even when prior provider work forbids replaying the execute script.
  return { ...action, recovery: { ...recovery, recovery_action: "complete_authentication" } };
}

/** Executes all user-provided serialization hooks under the invocation's remaining deadline. */
function withinSerializationDeadline<T extends SerializedJsonOutput>(serialize: () => T, deadline: number): T {
  const remainingMs = deadline - Date.now();
  // An exhausted execution cannot acquire another timeout window while formatting its result.
  if (remainingMs <= 0) {
    throw SERIALIZATION_TIMEOUT;
  }
  const context = vm.createContext({ serialize });
  // Return hook exceptions as data so only the VM itself can throw into the host timeout check.
  const script = new vm.Script("try { ({ value: serialize() }) } catch (error) { ({ error }) }", { filename: "execute-output.js" });
  let result: { value: T } | { error: unknown };
  try {
    result = script.runInContext(context, { timeout: remainingMs, displayErrors: false });
  } catch (vmError) {
    // Node's watchdog runs independently of Date.now() and is authoritative when it interrupts execution.
    if ((vmError as NodeJS.ErrnoException).code === "ERR_SCRIPT_EXECUTION_TIMEOUT") throw SERIALIZATION_TIMEOUT;
    throw vmError;
  }
  // Preserve ordinary exceptions without inspecting the thrown value or invoking more user code.
  if ("error" in result) throw result.error;
  return result.value;
}

/** Renders hostile error hooks inside the deadline and honors smaller client output budgets. */
function serializeExecuteError(error: unknown, deadline: number, timeoutMs: number, maxBytes: number, callHistory: CallExecutionHistory): SerializedJsonOutput & { executionOutcome?: "timed_out" } {
  try {
    // A result hook already used the available VM budget; skip formatting the host marker.
    if (error === SERIALIZATION_TIMEOUT) throw error;
    return withinSerializationDeadline(() => boundedExecuteError(error, describeError(error), maxBytes, callHistory), deadline);
  } catch (failure) {
    // Compare by identity so even a proxy thrown from a formatting hook stays opaque here.
    const timedOut = failure === SERIALIZATION_TIMEOUT || Date.now() >= deadline;
    const code = timedOut ? "MCP_EXECUTE_TIMEOUT" : "MCP_EXECUTE_ERROR_SERIALIZATION_FAILED";
    return {
      text: JSON.stringify({
        code,
        message: timedOut ? `execute timed out after ${timeoutMs}ms` : "execute error could not be rendered safely",
        ...recoveryForError(`${code}:`),
      }),
      isError: true,
      // Keep audit status consistent with a VM timeout even if the wall clock has not advanced.
      executionOutcome: timedOut ? "timed_out" : undefined,
    };
  }
}

/** Errors cannot be paged, so the smaller of the error policy and invocation budget is authoritative. */
function boundedExecuteError(error: unknown, message: string, maxBytes: number, callHistory: CallExecutionHistory): SerializedJsonOutput {
  const policy = { ...EXECUTE_ERROR_OUTPUT_POLICY, maxBytes: Math.min(maxBytes, EXECUTE_ERROR_OUTPUT_POLICY.maxBytes) };
  const output = serializeBoundedJson({
    code: modelVisibleExecuteErrorCode(message),
    message,
    ...executionAwareRecovery(error, message, callHistory),
  }, policy);
  // Oversized hostile messages collapse to the fixed limit failure plus one closed recovery action.
  if (output.isError) {
    const failure = JSON.parse(output.text) as Record<string, unknown>;
    return { text: JSON.stringify({ ...failure, ...recoveryForError("MCP_EXECUTE_ERROR_OUTPUT_LIMIT_EXCEEDED:") }), isError: true };
  }
  return { ...output, isError: true };
}

/** Reports completed calls separately from uncertain dispatch while retaining the no-replay invariant. */
function executionAwareRecovery(error: unknown, message: string, callHistory: CallExecutionHistory): ModelRecovery {
  const bridgeRecovery = bridgeRecoveryForError(error);
  const candidate = bridgeRecovery ?? recoveryForError(message);
  // Pure script failures before any bridge attempt can be corrected without risking a duplicated provider action.
  if (candidate.provider_execution === "unknown" && callHistory.bridge_calls_started === 0) {
    return recoveryForError("MCP_EXECUTE_ARGUMENTS_INVALID:");
  }
  // A later script failure cannot erase successful provider responses; it also must not authorize replay.
  if (candidate.provider_execution === "unknown" && callHistory.bridge_calls_started > 0 && callHistory.bridge_calls_completed === callHistory.bridge_calls_started) {
    return { ...candidate, provider_execution: "complete" };
  }
  // Outcomes other than not-started do not make a claim that sibling provider work was absent.
  if (candidate.provider_execution !== "not_started") return candidate;
  const safeBridgeCalls = bridgeRecovery ? 1 : 0;
  // A bridge-proven rejection owns one attempt; local validation must precede every bridge attempt.
  if (callHistory.bridge_calls_started <= safeBridgeCalls) return candidate;
  const noReplay = recoveryForError("MCP_EXECUTE_FAILED:");
  // An argument error after successful sibling calls forbids replay while accurately reporting those calls as complete.
  return callHistory.bridge_calls_completed === callHistory.bridge_calls_started ? { ...noReplay, provider_execution: "complete" } : noReplay;
}

/**
 * describeError extracts a message from a thrown value, without relying on
 * `instanceof Error`. An error thrown inside the vm sandbox is an instance
 * of *that context's own* Error constructor, not this file's -- each vm
 * realm has its own distinct built-ins, so `instanceof Error` silently
 * fails across the sandbox boundary even for a completely ordinary
 * `throw new Error(...)`. Duck-typing on `.message` works regardless of
 * which realm the value came from.
 */
function describeError(err: unknown): string {
  // Cross-realm errors are identified structurally, and the caller bounds any property hooks in a VM.
  if (typeof err === "object" && err !== null && "message" in err) {
    const message = (err as { message: unknown }).message;
    // Reading once prevents a stateful getter from changing an admitted string into an object.
    if (typeof message === "string") {
      return message;
    }
  }
  return String(err);
}

/**
 * buildBoundCall checks lifetime before dispatch and after resolution so even an
 * abort-ignoring transport cannot release a stale response into another operation.
 */
function buildBoundCall(callOptions: CallClientOptions, maxCalls: number, callImpl: CallImpl, invocation: Invocation, callHistory: CallExecutionHistory) {
  let callCount = 0;
  // Track every child key allocated in this script so no two calls ever share an idempotency_key.
  const usedIdempotencyKeys = new Set<string>();
  // Observe fire-and-forget rejections as well; callers still receive the original rejected promise.
  return (operationId: string, params: Record<string, unknown> = {}, rawOptions?: unknown): Promise<unknown> => {
    // Keep validation inside a promise so call() consistently supports await/catch.
    const pending = (async () => {
      invocation.assertActive();
      const physicalOptions = physicalCallOptions(rawOptions);
      // Allocate and validate before incrementing bridge_calls_started so invalid/duplicate keys fail as not_started.
      const dispatchOptions = createValidatedDispatchOptions(
        physicalOptions?.idempotencyKey,
        usedIdempotencyKeys,
        physicalOptions?.pagination,
      );
      callCount++;
      // Only admitted calls consume transport resources, regardless of script error handling.
      if (callCount > maxCalls) throw new Error(`call() limit exceeded (max ${maxCalls} per execute invocation)`);
      // Starting the trusted transport is enough to make any sibling error's aggregate provider outcome uncertain.
      callHistory.bridge_calls_started = Math.min(callHistory.bridge_calls_started + 1, maxCalls);
      const result = await invocation.wait(callImpl(callOptions, operationId, params, invocation.signal, dispatchOptions));
      invocation.assertActive();
      // Only a fully received success counts as completed; timeouts and caught bridge errors stay uncertain.
      callHistory.bridge_calls_completed++;
      return result;
    })();
    // Cleanup may abort a request the script deliberately did not await.
    void pending.catch(() => {});
    return pending;
  };
}

/** physicalCallOptions rejects ambiguous controls before any provider transport is acquired. */
function physicalCallOptions(value: unknown): PhysicalCallOptions | undefined {
  // Absence retains the operation's reviewed automatic pagination policy and auto-allocates a child key.
  if (value === undefined) return undefined;
  // Reject non-objects and empty option bags so unknown or typoed controls never pass silently.
  if (!isPlainRecord(value)) {
    throw new Error(`MCP_CALL_OPTIONS_INVALID: ${PHYSICAL_PAGINATION_CORRECTION}`);
  }
  const keys = Object.keys(value);
  if (keys.length === 0 || keys.some((key) => key !== "pagination" && key !== "idempotencyKey")) {
    throw new Error(`MCP_CALL_OPTIONS_INVALID: ${PHYSICAL_OPTIONS_CORRECTION}`);
  }
  const resolved: PhysicalCallOptions = {};
  if ("pagination" in value) {
    const pagination = value.pagination;
    // The nested shape stays distinct from provider page-size parameters such as Gmail maxResults.
    if (!isPlainRecord(pagination) || Object.keys(pagination).length !== 1 || !("maxPages" in pagination)) {
      throw new Error(`MCP_CALL_PAGINATION_INVALID: pagination must contain only maxPages. ${PHYSICAL_PAGINATION_CORRECTION}`);
    }
    const maxPages = pagination.maxPages;
    // Exact integer admission avoids coercing model-authored values into a different execution intent.
    if (typeof maxPages !== "number" || !Number.isSafeInteger(maxPages) || maxPages < 1) {
      throw new Error(`MCP_CALL_PAGINATION_INVALID: maxPages must be a positive safe integer. ${PHYSICAL_PAGINATION_CORRECTION}`);
    }
    resolved.pagination = { maxPages };
  }
  // Forward caller-supplied idempotencyKey for validation and per-script uniqueness enforcement.
  if ("idempotencyKey" in value) {
    if (typeof value.idempotencyKey !== "string") {
      throw new Error(`MCP_CALL_OPTIONS_INVALID: idempotencyKey must be a string. ${IDEMPOTENCY_KEY_CORRECTION}`);
    }
    resolved.idempotencyKey = value.idempotencyKey;
  }
  return resolved;
}

/** isPlainRecord excludes null and arrays while accepting objects created inside the VM realm. */
function isPlainRecord(value: unknown): value is Record<string, unknown> {
  // Cross-realm objects have a distinct Object prototype, so structural admission is required here.
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/**
 * buildSandboxGlobals is an explicit allowlist, built from scratch, not a
 * copy of the outer global scope with a few dangerous things deleted. That
 * distinction matters: an allowlist can't accidentally leak a capability
 * that gets added to Node's globals later; a denylist can. Only `call`,
 * `session`, `console`, managed delays, and bounded decoding helpers are placed here --
 * everything else the script sees (JSON, Math, Array, Object, Promise,
 * Function, ...) is inherent to any JS realm and was never something this
 * function granted or could withhold. Timers are invocation-owned and decoding
 * helpers return bounded strings, never Node Buffer objects. Nothing with an I/O path (fetch,
 * process, require, http, net, fs, child_process, dns) is ever added.
 *
 * Caveat, stated plainly rather than implied: this allowlist reduces the
 * *convenient* attack surface, it is not itself the security boundary. The
 * injected `call`/`session` function references were created in the outer
 * (trusted) realm, so their prototype chains still lead back to that
 * realm's Function/Object constructors -- a sufficiently sophisticated
 * script could in principle pivot through that chain (this is the
 * well-documented reason `vm` escapes exist and don't require
 * sophistication to find). The real boundary is the OS process (one per
 * session, never pooled). Provider credentials stay in Engine, but session
 * authority and provider responses are still sensitive; process separation
 * and this allowlist alone must not be described as complete OS isolation.
 * See sprint/lighter_mcp_runtime_design.md, Sandbox and Isolation Rules.
 */
function buildSandboxGlobals(
  boundCall: (operationId: string, params?: Record<string, unknown>, options?: PhysicalCallOptions) => Promise<unknown>,
  session: SessionState,
  access: ResultAccess,
  maxBytes: number,
  invocation: Invocation,
): Record<string, unknown> {
  return {
    call: boundCall,
    session: {
      // Admit one explicit key before reading state or attributing retained-result access to this invocation.
      get: (...args: unknown[]) => {
        invocation.assertActive();
        // Rejecting before the read prevents a misleading root result and keeps audit counts exact.
        if (args.length !== 1 || typeof args[0] !== "string") {
          throw new Error("MCP_SESSION_GET_ARGUMENTS_INVALID: use session.get(key) with exactly one string key previously stored by session.set(key, value), or a returned result_ref. session.get() does not list keys, and stateHandle is not a stored-value key. Use Object.keys(session.get(key)) for an object's keys or session.page(ref, {path, fields, offset}) for retained arrays.");
        }
        return session.get(args[0], access);
      },
      // Writes retain the existing explicit-state API but cannot replace runtime snapshots.
      set: (key: string, value: unknown) => { invocation.assertActive(); session.set(key, value); },
      // Paging shares this invocation's output budget and retained-read audit without any provider transport.
      page: (key: string, options?: ResultPageOptions) => { invocation.assertActive(); return session.page(key, options, maxBytes, access); },
    },
    console,
    setTimeout: invocation.setTimeout.bind(invocation),
    clearTimeout: invocation.clearTimeout.bind(invocation),
    sleep: invocation.sleep.bind(invocation),
    decodeBase64,
    encodeBase64,
    atob: boundedAtob,
  };
}
