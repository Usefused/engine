import { $ZodType, parseAsync, toJSONSchema, type $ZodTypeDef, type input, type output } from "zod/v4/core";
import {
  DEFAULT_RECOVERY_BACKOFF_SECONDS,
  DEFAULT_RECOVERY_MAX_ATTEMPTS,
  DEFAULT_STEP_RECOVERY_POLICY,
  IDEMPOTENCY_MODES,
  MAX_SEARCHABLE_PATHS,
  applyEntryRecoveryFields,
  assertNonEmptyString,
  computePublicContractDigest,
  hasDottedPrefixCollision,
  isNonEmptyString,
  isPlainObject,
  isValidAlias,
  resolveAppRefWith,
  resolveStepRecoveryFlag,
  validateExportReservationWith,
  validateExportSegmentWith,
  validateRecoveryFields,
  validateSdkLanguagesWith,
  validateSearchablePathsWith,
} from "./aliases";
export { applyEntryRecoveryFields, computePublicContractDigest };
import {
  beginBuildContext,
  freezeBuildContext,
  isNativeOperationRef,
  isValidTriggerId,
  materializeGlobalPolicies,
  recordTriggerHandler,
  requireBuildContext,
  type LifecyclePhase,
  type NativeOperationRef,
  type RegisteredLifecycleHandler,
  type RegisteredTriggerHandler,
  type ServiceRef,
} from "./services";
export type { NativeOperationRef };

export type JsonValue = null | boolean | number | string | JsonValue[] | { [key: string]: JsonValue };
export type JsonObject = { [key: string]: JsonValue };
export type IdempotencyMode = "on" | "off" | "required";

export interface WorkspaceOperationRequest {
  service: string;
  operation: string;
  input: JsonObject;
  idempotencyKey?: string;
  pagination?: { maxPages: number };
  selector?: {
    environment?: string;
    endUserRef?: string;
    authType?: string;
    authName?: string;
    resourceId?: string;
  };
}

export interface UnifiedAppCallResult {
  executionId: string;
  appFamilyId: string;
  version: string;
  status: string;
  output?: JsonObject;
  error?: { code: string; message: string };
}

export interface ExecutionHost {
  fetch(requestJson: string): Promise<string>;
  dbGet(): Promise<string>;
  dbSet(valueJson: string): Promise<void>;
}

declare global {
  // The isolated worker provides this bridge; the author bundle contains no credentials or transport.
  var __fusedHost: ExecutionHost | undefined;
}

export interface ExecutionContext<Input> {
  input: Input;
  /** Explicitly saved progress, or null in automatic provider-checkpoint mode. */
  snapshot: JsonValue;
}

export interface RecoveryPolicy {
  mode: "manual" | "automatic";
  maxAttempts: number;
  backoffSeconds: number;
}

export interface AppOptions {
  team?: string;
  /** Default bucket name declared as a static CLI/planner hint (not carried as runtime metadata on V2UnifiedApp). */
  bucket?: string;
  version: string;
  idempotency?: IdempotencyMode;
}

export interface FunctionDefinition<Input extends $ZodType = $ZodType, Output extends $ZodType = $ZodType> {
  input: Input;
  output: Output;
  description?: string;
  searchable?: readonly string[];
  idempotency?: IdempotencyMode;
  recovery?: Partial<RecoveryPolicy>;
  snapshot?: boolean;
  /** Enable durable per-step automatic recovery (defaults to true for v2 function entries). */
  stepRecovery?: boolean;
  /** Hard upper bound on dynamic provider operations when AST analysis cannot narrow them. */
  uses?: readonly string[];
  execute: (context: ExecutionContext<output<Input>>) => Promise<input<Output>> | input<Output>;
}

export interface RegisteredFunction<Input extends $ZodType = $ZodType, Output extends $ZodType = $ZodType> {
  readonly kind: "function";
  readonly input: Input;
  readonly output: Output;
  readonly description?: string;
  readonly searchable: readonly string[];
  readonly idempotency?: IdempotencyMode;
  readonly recovery?: Readonly<RecoveryPolicy>;
  readonly snapshot: boolean;
  readonly stepRecovery: boolean;
  readonly uses?: readonly string[];
  readonly execute: (context: ExecutionContext<output<Input>>) => Promise<input<Output>> | input<Output>;
}

export interface AppRefOptions {
  name: string;
  version?: string;
  team?: string;
}

export interface AppDependencyHandle {
  readonly kind: "app_ref";
  readonly name: string;
  readonly version?: string;
  readonly team?: string;
  readonly [key: string]: unknown;
}

export interface BucketHandle {
  readonly kind: "bucket_ref";
  readonly name: string;
  readonly values: Readonly<Record<string, string>>;
  readonly secrets: Readonly<Record<string, string>>;
}

export interface AppDeliveryMetadata {
  readonly rest: true;
  readonly mcp?: Readonly<{ enabled: true; description: string }>;
  readonly sdk?: Readonly<{ languages: readonly string[] }>;
}

export interface UseEventOptions {
  /** Optional stable identifier overriding the default trg_<n> trigger ID. */
  id: string;
}

export interface TriggerEntry extends RegisteredTriggerHandler {
  readonly kind: "trigger";
}

export interface LifecycleEntry extends RegisteredLifecycleHandler {
  readonly kind: "lifecycle";
}

export interface V2UnifiedApp {
  readonly kind: "app";
  readonly name: string;
  readonly version: string;
  readonly team?: string;
  readonly idempotency: IdempotencyMode;
  readonly entries: Readonly<Record<string, RegisteredFunction>>;
  readonly nativeEntries: Readonly<Record<string, NativeOperationRef>>;
  readonly triggerEntries: Readonly<Record<string, TriggerEntry>>;
  readonly lifecycleEntries: Readonly<Record<string, LifecycleEntry>>;
  readonly exports: Readonly<Record<string, string>>;
  readonly delivery: AppDeliveryMetadata;
  readonly services: readonly ServiceRef[];
  readonly triggers: readonly Readonly<{ id: string; service: string; eventName: string }>[];
  readonly lifecycle: readonly Readonly<{ entryId: string; phase: LifecyclePhase; service: string }>[];
}

export interface RunnableEntry {
  readonly input: $ZodType;
  readonly output: $ZodType;
  readonly snapshot?: boolean;
  readonly execute: (context: ExecutionContext<any>) => Promise<unknown> | unknown;
}

export interface RunnableApp {
  readonly entries: Readonly<Record<string, RunnableEntry>>;
  readonly exports?: Readonly<Record<string, string>>;
}

const MAX_JSON_BYTES = 512 * 1024;
const HANDLE_OBJECT_KINDS = new Set(["service_ref", "app_ref", "bucket_ref"]);

// Identify values that need no recursive JSON validation.
function isJsonScalar(value: unknown): value is null | string | boolean {
  return value === null || typeof value === "string" || typeof value === "boolean";
}

// Validate an idempotency setting against the closed v2 contract modes.
function assertIdempotency(value: unknown, label: string): IdempotencyMode {
  // Reject unknown modes instead of weakening replay guarantees silently.
  if (typeof value !== "string" || !IDEMPOTENCY_MODES.has(value)) {
    throw new Error(`${label} must be "on", "off", or "required"`);
  }
  return value as IdempotencyMode;
}

// Reject malformed, duplicate, prototype, or prefix-colliding searchable paths for v2 apps.
export function validateSearchablePaths(paths: readonly string[]): readonly string[] {
  return validateSearchablePathsWith(paths, {
    maxPaths: MAX_SEARCHABLE_PATHS,
    // Manifest v2 forbids ancestor prefix collisions such as "order" alongside "order.id".
    rejectPrefixCollisions: true,
    onError: (kind, detail) => {
      // Preserve clear diagnostic phrasing for each searchable path violation.
      if (kind === "too_many") throw new Error(`searchable supports at most ${detail} data paths`);
      if (kind === "duplicate") throw new Error(`Duplicate searchable data path: ${detail}`);
      if (kind === "prefix_collision") throw new Error(`Ambiguous searchable data path prefix: ${detail}`);
      throw new Error(`Invalid searchable data path: ${detail}`);
    },
  });
}

// Validate immutable retry policy before an app can be published with automatic effects.
export function validateRecoveryPolicy(policy?: Partial<RecoveryPolicy>): Readonly<RecoveryPolicy> {
  const value = {
    mode: "manual",
    maxAttempts: DEFAULT_RECOVERY_MAX_ATTEMPTS,
    backoffSeconds: DEFAULT_RECOVERY_BACKOFF_SECONDS,
    ...policy,
  } as RecoveryPolicy;
  // Share bounds and mode checks with Manifest v2 so runtime and manifest validation never drift.
  validateRecoveryFields(value as unknown as Record<string, unknown>, (_field, message) => {
    throw new Error(message);
  });
  return Object.freeze(value);
}

// Validate one export path segment against identifier syntax, dots, prototypes, and JS controls.
function assertExportSegment(segment: string, fullPath: string): void {
  // Reuse the shared segment validator so runtime and Pass 1 discovery reject identical keys.
  validateExportSegmentWith(segment, fullPath, (_kind, message) => {
    throw new Error(message);
  });
}

// Reserve and validate a unique flattened export path, returning its deterministic entry ID.
function reserveExportId(
  fullPath: string,
  exportsMap: Record<string, string>,
  sdkNames: Set<string>,
): string {
  // Reuse the shared export reservation validator so runtime and Pass 1 discovery agree on collisions and grammar.
  const reserved = validateExportReservationWith(fullPath, exportsMap, sdkNames, (_kind, message) => {
    throw new Error(message);
  })!;
  sdkNames.add(reserved.sdkName);
  exportsMap[fullPath] = reserved.entryId;
  return reserved.entryId;
}

// Recursively flatten the plain object returned by setup() into dotted function or native export entries.
function flattenNamespace(
  node: Record<string, unknown>,
  prefix: string,
  entries: Record<string, RegisteredFunction>,
  nativeEntries: Record<string, NativeOperationRef>,
  exportsMap: Record<string, string>,
  sdkNames: Set<string>,
): void {
  for (const key of Object.keys(node)) {
    const fullPath = prefix ? `${prefix}.${key}` : key;
    assertExportSegment(key, fullPath);
    const value = node[key];
    // Leaf values may be registered useFunction() entries or native service operation refs.
    if (isRegisteredFunction(value)) {
      entries[reserveExportId(fullPath, exportsMap, sdkNames)] = value;
      continue;
    }
    if (isNativeOperationRef(value)) {
      nativeEntries[reserveExportId(fullPath, exportsMap, sdkNames)] = value;
      continue;
    }
    // Nested plain objects establish sub-namespaces, except Fused dependency handles which are never namespaces.
    if (isPlainObject(value) && !(typeof value.kind === "string" && HANDLE_OBJECT_KINDS.has(value.kind))) {
      flattenNamespace(value, fullPath, entries, nativeEntries, exportsMap, sdkNames);
      continue;
    }
    throw new Error(`Export "${fullPath}" must be a useFunction() result, native service operation, or nested plain object`);
  }
}

// Check whether an object value represents a registered useFunction() entry.
function isRegisteredFunction(value: unknown): value is RegisteredFunction {
  return isPlainObject(value) && value.kind === "function" && value.input instanceof $ZodType && value.output instanceof $ZodType && typeof value.execute === "function";
}

// Declare a typed, Engine-validated function entry exposed through the app's setup() return object.
export function useFunction<Input extends $ZodType, Output extends $ZodType>(
  def: FunctionDefinition<Input, Output>,
): RegisteredFunction<Input, Output> {
  // Every entry requires Zod runtime contracts and an executable handler.
  if (!isPlainObject(def) || !(def.input instanceof $ZodType) || !(def.output instanceof $ZodType) || typeof def.execute !== "function") {
    throw new Error("useFunction requires Zod input/output schemas and execute()");
  }
  return buildRegisteredFunction(def);
}

// Validate raw boolean and coupling rules for snapshot, stepRecovery, and recovery options.
function assertFunctionRecoveryFlags(def: FunctionDefinition<any, any>): void {
  // Reject non-boolean snapshot flags so truthy values never silently alter replay semantics.
  if (def.snapshot !== undefined && typeof def.snapshot !== "boolean") {
    throw new Error("useFunction snapshot must be a boolean");
  }
  // Reject non-boolean stepRecovery flags so invalid options never weaken durability defaults.
  if (def.stepRecovery !== undefined && typeof def.stepRecovery !== "boolean") {
    throw new Error("useFunction stepRecovery must be a boolean");
  }
  // Manifest v2 requires an explicit recovery policy whenever automatic snapshots are enabled directly.
  if (def.snapshot === true && def.recovery === undefined) {
    throw new Error("useFunction snapshot: true requires an explicit recovery policy");
  }
}

// Resolve effective stepRecovery, snapshot, and bounded recovery policy for a registered function.
function resolveFunctionRecovery(def: FunctionDefinition<any, any>): {
  stepRecovery: boolean;
  snapshot: boolean;
  recovery?: Readonly<RecoveryPolicy>;
} {
  assertFunctionRecoveryFlags(def);
  // Derive effective stepRecovery via the shared runtime/discovery rule so lowering never drifts.
  const stepRecovery = resolveStepRecoveryFlag(def.snapshot, def.stepRecovery, def.recovery !== undefined);
  // Lower enabled stepRecovery to automatic snapshot + bounded default recovery while preserving overrides.
  if (stepRecovery) {
    return {
      stepRecovery: true,
      snapshot: true,
      recovery: validateRecoveryPolicy({ ...DEFAULT_STEP_RECOVERY_POLICY, ...def.recovery }),
    };
  }
  // Keep explicit recovery blocks validated even when stepRecovery is disabled so manual retry policies stay bounded.
  const recovery = def.recovery !== undefined ? validateRecoveryPolicy(def.recovery) : undefined;
  return { stepRecovery: false, snapshot: def.snapshot === true, recovery };
}

// Validate optional function policy fields and freeze the registered entry descriptor.
function buildRegisteredFunction<Input extends $ZodType, Output extends $ZodType>(
  def: FunctionDefinition<Input, Output>,
): RegisteredFunction<Input, Output> {
  const searchable = validateSearchablePaths(def.searchable ?? []);
  const { stepRecovery, snapshot, recovery } = resolveFunctionRecovery(def);
  const idempotency = def.idempotency !== undefined ? assertIdempotency(def.idempotency, "useFunction idempotency") : undefined;
  return Object.freeze({
    kind: "function",
    input: def.input,
    output: def.output,
    description: def.description,
    searchable,
    idempotency,
    recovery,
    snapshot,
    stepRecovery,
    uses: validateUsesList(def.uses),
    execute: def.execute,
  });
}

// Validate an optional explicit operation upper-bound list on useFunction().
function validateUsesList(uses: readonly string[] | undefined): readonly string[] | undefined {
  // Omitted uses leaves static AST inference as the complete operation set.
  if (uses === undefined) return undefined;
  // Require a list of non-empty target strings so bounds remain unambiguous.
  if (!Array.isArray(uses)) {
    throw new Error("useFunction uses must be an array of operation strings");
  }
  for (const item of uses) {
    assertNonEmptyString(item, "useFunction uses entry");
  }
  return Object.freeze([...uses]);
}

// Normalize string ("name@version"), string + opts, or object useApp() arguments into one validated reference.
function normalizeAppRefArgs(
  ref: string | AppRefOptions,
  opts?: Omit<AppRefOptions, "name">,
): { name: string; version?: string; team?: string } {
  const rawName = typeof ref === "string" ? ref : ref?.name;
  assertNonEmptyString(rawName, "useApp ref");
  const explicitOpts = typeof ref === "object" ? ref : opts;
  // Share ref parsing and inline-vs-options conflict detection with Pass 1 AST discovery.
  return resolveAppRefWith(rawName, explicitOpts, (_kind, message) => {
    throw new Error(message);
  })!;
}

// Declare a cross-app dependency handle inside setup(); callable members are enforced by AST analysis.
export function useApp(ref: string | AppRefOptions, opts?: Omit<AppRefOptions, "name">): AppDependencyHandle {
  const ctx = requireBuildContext("useApp");
  const { name, version, team } = normalizeAppRefArgs(ref, opts);
  const prior = ctx.apps.get(name);
  const fingerprint = `${version ?? ""}:${team ?? ""}`;
  // Conflicting version or team pins for the same app name cannot be merged silently.
  if (prior !== undefined && prior !== fingerprint) {
    throw new Error(`Conflicting useApp declaration for ${name}`);
  }
  ctx.apps.set(name, fingerprint);
  return Object.freeze({ kind: "app_ref", name, version, team });
}

// Create a symbolic handle for bucket values/secrets templates used in service header bindings.
function makeTemplateNamespace(section: "values" | "secrets"): Readonly<Record<string, string>> {
  return new Proxy(Object.create(null) as Record<string, string>, {
    // Emit deterministic template strings without reading any real credential values.
    get(_target, prop) {
      return typeof prop === "string" ? `\${bucket.${section}.${prop}}` : undefined;
    },
  });
}

// Declare a bucket reference inside setup() for symbolic value and secret header bindings.
export function useBucket(name: string): BucketHandle {
  const ctx = requireBuildContext("useBucket");
  assertNonEmptyString(name, "useBucket name");
  ctx.buckets.add(name);
  return Object.freeze({
    kind: "bucket_ref",
    name,
    values: makeTemplateNamespace("values"),
    secrets: makeTemplateNamespace("secrets"),
  });
}

// Enable MCP delivery metadata for this app version inside setup().
export function useMcp(description: string): void {
  const ctx = requireBuildContext("useMcp");
  assertNonEmptyString(description, "useMcp description");
  // Allowing multiple MCP declarations would make the published server description ambiguous.
  if (ctx.mcp !== undefined) {
    throw new Error("useMcp may only be called once per app");
  }
  ctx.mcp = description;
}

// Extract the raw languages list from either useSdk({ languages }) or useSdk(...languages).
function extractSdkLanguagesArg(args: readonly unknown[]): readonly unknown[] {
  // Support the canonical object form useSdk({ languages: [...] }) alongside legacy variadic string args.
  if (args.length === 1 && isPlainObject(args[0])) {
    // Reject missing or non-array languages field loudly instead of treating it as empty.
    if (!Array.isArray(args[0].languages)) {
      throw new Error("useSdk({ languages }) requires a languages array");
    }
    return args[0].languages;
  }
  return args;
}

// Enable generated SDK delivery for one or more unique target languages inside setup().
export function useSdk(...args: [opts: { readonly languages: readonly string[] }] | string[]): void {
  const ctx = requireBuildContext("useSdk");
  // Reject duplicate declarations so generated language sets remain singular and deterministic.
  if (ctx.sdkLanguages !== undefined) {
    throw new Error("useSdk may only be called once per app");
  }
  const languages = extractSdkLanguagesArg(args);
  // Reuse the shared language validator so runtime errors match discovery and Manifest v2 policy.
  const validated = validateSdkLanguagesWith(languages, (kind, _index, value) => {
    // Reject empty lists explicitly before inspecting individual target names.
    if (kind === "empty") throw new Error("useSdk requires at least one target language");
    // Preserve clear blank/non-string diagnostics ahead of unsupported/duplicate errors.
    if (!isNonEmptyString(value)) throw new Error("useSdk language must be a non-empty string");
    throw new Error(`Invalid or duplicate useSdk language "${value}"`);
  })!;
  ctx.sdkLanguages = validated;
}

// Resolve and validate trigger ID and callback from either 3-arg or 4-arg useEvent() invocation.
function resolveUseEventArgs(
  ctx: ReturnType<typeof requireBuildContext>,
  optsOrHandler: UseEventOptions | ((...args: unknown[]) => unknown),
  maybeHandler: ((...args: unknown[]) => unknown) | undefined,
): { id: string; handler: (...args: unknown[]) => unknown } {
  // Handle the default 3-arg form useEvent(service, eventName, handler).
  if (typeof optsOrHandler === "function") {
    // Reject stray 4th arguments so malformed calls fail loudly rather than dropping options.
    if (maybeHandler !== undefined) {
      throw new Error("useEvent accepts (service, eventName, handler) or (service, eventName, { id }, handler)");
    }
    return { id: `trg_${ctx.triggerHandlers.length + 1}`, handler: optsOrHandler };
  }
  // Handle the 4-arg form useEvent(service, eventName, { id }, handler) with explicit stable trigger ID.
  if (!isPlainObject(optsOrHandler) || typeof optsOrHandler.id !== "string" || !isValidTriggerId(optsOrHandler.id)) {
    throw new Error("useEvent options.id must be a valid non-empty identifier");
  }
  // Event triggers require a callable handler so Engine can bind delivery routes.
  if (typeof maybeHandler !== "function") {
    throw new Error("useEvent requires a handler function");
  }
  return { id: optsOrHandler.id, handler: maybeHandler };
}

// Register a provider event trigger handler inside the active app setup context.
export function useEvent(
  serviceRef: string | ServiceRef,
  eventName: string,
  handler: (...args: unknown[]) => unknown,
): void;
export function useEvent(
  serviceRef: string | ServiceRef,
  eventName: string,
  opts: UseEventOptions,
  handler: (...args: unknown[]) => unknown,
): void;
export function useEvent(
  serviceRef: string | ServiceRef,
  eventName: string,
  optsOrHandler: UseEventOptions | ((...args: unknown[]) => unknown),
  maybeHandler?: (...args: unknown[]) => unknown,
): void {
  const ctx = requireBuildContext("useEvent");
  const target = typeof serviceRef === "string" ? serviceRef : serviceRef?.ref;
  assertNonEmptyString(target, "useEvent service");
  assertNonEmptyString(eventName, "useEvent eventName");
  const { id, handler } = resolveUseEventArgs(ctx, optsOrHandler, maybeHandler);
  // Reject duplicate trigger IDs so event delivery routing and deduplication stay unambiguous.
  if (ctx.triggerHandlers.some((item) => item.id === id)) {
    throw new Error(`Duplicate useEvent trigger id "${id}"`);
  }
  recordTriggerHandler(ctx, id, target, eventName, handler);
}

// Assemble the immutable delivery metadata captured during app setup.
function buildDeliveryMetadata(mcp?: string, sdkLanguages?: readonly string[]): AppDeliveryMetadata {
  const delivery: { rest: true; mcp?: Readonly<{ enabled: true; description: string }>; sdk?: Readonly<{ languages: readonly string[] }> } = { rest: true };
  // Include MCP metadata only when explicitly opted in via useMcp().
  if (mcp !== undefined) {
    delivery.mcp = Object.freeze({ enabled: true, description: mcp });
  }
  // Include SDK metadata only when explicitly opted in via useSdk().
  if (sdkLanguages !== undefined) {
    delivery.sdk = Object.freeze({ languages: sdkLanguages });
  }
  return Object.freeze(delivery);
}

// Index registered trigger handlers by their canonical entry_<id> key matching Pass 2 analysis.
function buildTriggerEntries(handlers: readonly RegisteredTriggerHandler[]): Readonly<Record<string, TriggerEntry>> {
  const map: Record<string, TriggerEntry> = {};
  for (const item of handlers) {
    map[`entry_${item.id}`] = Object.freeze({ kind: "trigger", ...item });
  }
  return Object.freeze(map);
}

// Index registered lifecycle handlers by their canonical entry_lc_<phase>_<n> key matching Pass 2 analysis.
function buildLifecycleEntries(handlers: readonly RegisteredLifecycleHandler[]): Readonly<Record<string, LifecycleEntry>> {
  const map: Record<string, LifecycleEntry> = {};
  for (const item of handlers) {
    map[item.entryId] = Object.freeze({ kind: "lifecycle", ...item });
  }
  return Object.freeze(map);
}

// Reject entry ID collisions across exported entries, triggers, and lifecycle hooks before dispatch tables merge.
function assertUniqueEntryIds(
  entries: Readonly<Record<string, unknown>>,
  nativeEntries: Readonly<Record<string, unknown>>,
  triggerEntries: Readonly<Record<string, unknown>>,
  lifecycleEntries: Readonly<Record<string, unknown>>,
): void {
  const seen = new Set<string>([...Object.keys(entries), ...Object.keys(nativeEntries)]);
  for (const namespace of [triggerEntries, lifecycleEntries]) {
    for (const id of Object.keys(namespace)) {
      // Fail loudly so a trigger or lifecycle hook can never shadow an exported entry or sibling hook ID.
      if (seen.has(id)) {
        throw new Error(`Duplicate entry ID "${id}" across exports, triggers, and lifecycle hooks`);
      }
      seen.add(id);
    }
  }
}

// Author a v2 Fused Unified App whose public namespace comes solely from setup()'s return object.
export function app(name: string, opts: AppOptions, setup: () => Record<string, unknown>): V2UnifiedApp {
  assertNonEmptyString(name, "app name");
  // Explicit versions ensure immutable deployment identity across plans and rollbacks.
  if (!isPlainObject(opts)) {
    throw new Error("app requires an options object with version");
  }
  const version = assertNonEmptyString(opts.version, "app opts.version");
  const idempotency = opts.idempotency !== undefined ? assertIdempotency(opts.idempotency, "app opts.idempotency") : "on";
  // Setup must be a synchronous factory returning the complete public namespace.
  if (typeof setup !== "function") {
    throw new Error("app requires a setup function");
  }
  const ctx = beginBuildContext("app");
  let returned: unknown;
  try {
    returned = setup();
  } finally {
    freezeBuildContext();
  }
  // Materialize after freezing so setup errors are never masked by deferred duplicate top-level policy checks.
  materializeGlobalPolicies(ctx);
  // Public namespace derives exclusively from a plain object returned by setup().
  if (!isPlainObject(returned)) {
    throw new Error("app setup() must return a plain object namespace");
  }
  const entries: Record<string, RegisteredFunction> = {};
  const nativeEntries: Record<string, NativeOperationRef> = {};
  const exportsMap: Record<string, string> = {};
  flattenNamespace(returned, "", entries, nativeEntries, exportsMap, new Set());
  // Prefix collision check defends against any subtle nesting ambiguity.
  if (hasDottedPrefixCollision(Object.keys(exportsMap))) {
    throw new Error("App export paths cannot collide by prefix");
  }
  const triggerEntries = buildTriggerEntries(ctx.triggerHandlers);
  const lifecycleEntries = buildLifecycleEntries(ctx.lifecycleHandlers);
  assertUniqueEntryIds(entries, nativeEntries, triggerEntries, lifecycleEntries);
  return Object.freeze({
    kind: "app",
    name,
    version,
    team: opts.team,
    idempotency,
    entries: Object.freeze(entries),
    nativeEntries: Object.freeze(nativeEntries),
    triggerEntries,
    lifecycleEntries,
    exports: Object.freeze(exportsMap),
    delivery: buildDeliveryMetadata(ctx.mcp, ctx.sdkLanguages),
    services: Object.freeze([...ctx.services]),
    triggers: Object.freeze(ctx.triggers.map((item) => Object.freeze(item))),
    lifecycle: Object.freeze(ctx.lifecycle.map((item) => Object.freeze(item))),
  });
}

// Load only explicitly saved JSON progress; a fresh run returns null.
async function loadSnapshot<T extends JsonValue = JsonValue>(): Promise<T | null> {
  return JSON.parse(await host().fetch(JSON.stringify({ snapshot: "load" }))) as T | null;
}

// Resolve only after Engine acknowledges the durable snapshot, independently of buffered execution data.
async function saveSnapshot(state: JsonValue): Promise<void> {
  await host().fetch(encodeJson({ snapshot: "save", state }, "snapshot", MAX_JSON_BYTES));
}

export const snapshot = Object.freeze({ load: loadSnapshot, save: saveSnapshot });

// Restore explicit progress only in manual checkpoint mode; automatic provider replay stays inside Engine.
export async function executeWithSnapshot(entry: RunnableEntry, inputValue: unknown): Promise<unknown> {
  // Automatic checkpoints live in Engine provider results; authored code always restarts with ordinary input.
  const restored = entry.snapshot ? null : await loadSnapshot();
  return entry.execute({ input: inputValue, snapshot: restored });
}

// Ensure host-bound effects cannot run while build declarations are evaluated.
function host(): ExecutionHost {
  // A missing bridge means this code is outside an admitted Engine execution.
  if (!globalThis.__fusedHost) {
    throw new Error("Fused execution host bridge is unavailable");
  }
  return globalThis.__fusedHost;
}

// Check actual JSON values before serialization can silently discard unsupported data.
function assertJsonValue(value: unknown, label: string, ancestors: Set<object>): void {
  // JSON scalars must be finite when represented as numbers.
  if (isJsonScalar(value)) return;
  // JSON.stringify otherwise changes non-finite numbers into null.
  if (typeof value === "number") {
    if (!Number.isFinite(value)) throw new Error(`${label} contains a non-finite number`);
    return;
  }
  // Undefined, functions, symbols, and bigint have no stable JSON representation.
  if (typeof value !== "object") throw new Error(`${label} must be JSON-serializable`);
  // Only plain objects and arrays preserve their meaning across the Engine boundary.
  if (!Array.isArray(value) && !isPlainObject(value)) throw new Error(`${label} must contain plain JSON objects`);
  // Cycles cannot become a bounded provider request or JSONB document.
  if (ancestors.has(value)) throw new Error(`${label} contains a cycle`);
  ancestors.add(value);
  for (const child of Object.values(value)) {
    assertJsonValue(child, label, ancestors);
  }
  ancestors.delete(value);
}

// Serialize a validated value using primitives available in the isolated worker.
function encodeJson(value: unknown, label: string, byteLimit?: number): string {
  assertJsonValue(value, label, new Set<object>());
  const encoded = JSON.stringify(value);
  // The Engine repeats this limit at storage; this catches oversized data before IPC.
  if (byteLimit !== undefined && encodeURIComponent(encoded).replace(/%[0-9A-F]{2}/g, "x").length > byteLimit) {
    throw new Error(`${label} exceeds ${byteLimit} bytes`);
  }
  return encoded;
}

// Invoke an admitted workspace operation through the Engine-owned sandbox bridge.
export async function fetch(request: WorkspaceOperationRequest): Promise<JsonValue> {
  // The bridge accepts identities, never a caller-controlled URL.
  if (!request || !request.service || !request.operation || typeof request.service !== "string" || typeof request.operation !== "string") {
    throw new Error("fused.fetch requires service and operation identities");
  }
  // Provider parameters must remain a named JSON object at the Engine dispatch boundary.
  if (!isPlainObject(request.input)) {
    throw new Error("fused.fetch input must be a JSON object");
  }
  validateFetchPagination(request.pagination);
  const response = await host().fetch(encodeJson(request, "fused.fetch request"));
  return JSON.parse(response) as JsonValue;
}

// Validate a reviewed target alias and dispatch one JSON payload through the recorded host channel.
async function callHostTarget<T>(
  alias: string,
  payload: Record<string, unknown>,
  targetLabel: string,
  aliasError: string,
  byteLimit?: number,
  validatePayload?: () => void,
): Promise<T> {
  // Aliases identify reviewed dependencies; URLs and runtime IDs cannot select another target.
  if (!isValidAlias(alias)) {
    throw new Error(aliasError);
  }
  validatePayload?.();
  const response = await host().fetch(encodeJson(payload, `${targetLabel} request`, byteLimit));
  return JSON.parse(response) as T;
}

// Call an explicitly attached app through the recorded host bridge without exposing its token.
export async function callApp(alias: string, inputValue: JsonObject): Promise<UnifiedAppCallResult> {
  return callHostTarget<UnifiedAppCallResult>(
    alias,
    { unifiedApp: alias, input: inputValue },
    "fused.callApp",
    "fused.callApp requires a selected Unified App alias",
    undefined,
    // Validate the child payload shape before encoding so malformed calls fail locally.
    () => {
      // Hosted app contracts have object roots, matching their normal execution API.
      if (!isPlainObject(inputValue)) {
        throw new Error("fused.callApp input must be a JSON object");
      }
    },
  );
}

// Call an explicitly selected Bridge capability through the recorded host effect channel.
export async function callBridge(alias: string, inputValue: JsonValue): Promise<JsonValue> {
  return callHostTarget<JsonValue>(
    alias,
    { bridge: alias, input: inputValue },
    "fused.callBridge",
    "fused.callBridge requires a selected Bridge alias",
    1 << 20,
  );
}

// Check the author-owned page ceiling locally while leaving operation policy to the Engine.
function validateFetchPagination(pagination: WorkspaceOperationRequest["pagination"]): void {
  // Omission retains automatic pagination exactly as configured for the selected provider operation.
  if (pagination === undefined) return;
  // A supplied bound must be a positive JSON integer before it crosses the worker bridge.
  if (!pagination || !Number.isSafeInteger(pagination.maxPages) || pagination.maxPages < 1) {
    throw new Error("fused.fetch pagination.maxPages must be a positive integer");
  }
}

type UserBoundFetch = Readonly<{ fetch: (request: WorkspaceOperationRequest) => Promise<JsonValue> }>;

// Validate a stable OAuth connection key before an authored helper can dispatch with it.
function validateBoundUserRef(endUserRef: string): void {
  // Empty or padded references would select a different connection from the one used during OAuth consent.
  if (typeof endUserRef !== "string" || !endUserRef || endUserRef.trim() !== endUserRef) {
    throw new Error("Fused user reference must be non-empty and unpadded");
  }
}

// Apply a reviewed binding without permitting one call to switch provider connections.
async function fetchWithBoundUserRef(request: WorkspaceOperationRequest, endUserRef: string): Promise<JsonValue> {
  // Conflicting refs are an authoring error; the helper must never dispatch under another user's connection.
  if (request?.selector?.endUserRef && request.selector.endUserRef !== endUserRef) {
    throw new Error("Fused bound fetch cannot override the bound user reference");
  }
  return fetch({ ...request, selector: { ...request.selector, endUserRef } });
}

// Bind one stable connected-user reference to every workspace call made through this helper.
export function forUserRef(endUserRef: string): UserBoundFetch {
  validateBoundUserRef(endUserRef);
  return Object.freeze({
    // The same immutable binding is reused by each call through this helper.
    async fetch(request: WorkspaceOperationRequest): Promise<JsonValue> {
      return fetchWithBoundUserRef(request, endUserRef);
    },
  });
}

// Bind each selected service to its own stable connected-user reference.
export function forServiceUserRefs(refs: Readonly<Record<string, string>>): UserBoundFetch {
  // An empty or non-object map has no safe default for an OAuth-backed service.
  if (!refs || !isPlainObject(refs) || Object.keys(refs).length === 0) {
    throw new Error("fused.forServiceUserRefs requires a non-empty service map");
  }
  const bindings = new Map<string, string>();
  for (const [serviceName, endUserRef] of Object.entries(refs)) {
    // Exact service keys and validated references match the immutable operation selection and OAuth connection.
    if (!serviceName || serviceName.trim() !== serviceName) {
      throw new Error("fused.forServiceUserRefs requires unpadded service names");
    }
    validateBoundUserRef(endUserRef);
    bindings.set(serviceName, endUserRef);
  }
  return Object.freeze({
    // A service absent from the map must not inherit another provider's user reference.
    async fetch(request: WorkspaceOperationRequest): Promise<JsonValue> {
      const endUserRef = bindings.get(request?.service);
      // An unmapped service requires an explicit binding before it can use this helper.
      if (!endUserRef) {
        throw new Error("fused.forServiceUserRefs has no user reference for this service");
      }
      return fetchWithBoundUserRef(request, endUserRef);
    },
  });
}

// Read the current execution's single JSONB document through the Engine bridge.
async function dbGet(): Promise<JsonValue> {
  return JSON.parse(await host().dbGet()) as JsonValue;
}

// Replace the current execution's JSONB document after the local size check.
async function dbSet(value: JsonValue): Promise<void> {
  await host().dbSet(encodeJson(value, "fused.db data", MAX_JSON_BYTES));
}

export const db = Object.freeze({ get: dbGet, set: dbSet });

export const fused = Object.freeze({
  snapshot,
  fetch,
  callApp,
  callBridge,
  forUserRef,
  forServiceUserRefs,
  db,
});

// Reject Zod checks that JSON Schema would silently omit from public adapters.
function rejectUnrepresentedChecks(value: unknown, seen: Set<object>): void {
  // Only schema definitions and their collections can contain executable checks.
  if (!value || typeof value !== "object" || seen.has(value)) return;
  seen.add(value);
  // A custom refinement has no equivalent validator in the published JSON Schema.
  if (value instanceof $ZodType) {
    const definition = value._zod.def as $ZodTypeDef & { checks?: Array<{ _zod: { def: { check: string } } }> };
    // Refined fields must not have weaker REST or MCP validation than the worker.
    if (definition.checks?.some((check) => check._zod.def.check === "custom")) {
      throw new Error("Unified App schemas cannot use custom Zod refinements");
    }
    rejectUnrepresentedChecks(definition, seen);
    return;
  }
  for (const child of Object.values(value)) {
    rejectUnrepresentedChecks(child, seen);
  }
}

// Convert a Zod contract into the JSON Schema understood by public adapters.
export function toPublicSchema(schema: $ZodType): Record<string, unknown> {
  rejectUnrepresentedChecks(schema, new Set<object>());
  const converted = toJSONSchema(schema, { unrepresentable: "throw" });
  // Public app inputs and outputs are objects with named fields.
  if (!converted || converted.type !== "object") {
    throw new Error("Unified App input and output must be JSON objects");
  }
  return converted as Record<string, unknown>;
}

// Parse both boundaries for a specific v2 entry ID and restore progress through the Engine host contract.
export async function runUnifiedApp(appDef: RunnableApp, entryId: string, rawInput: unknown): Promise<unknown> {
  // Reject missing or inherited keys so prototype properties cannot masquerade as entries.
  if (!appDef || !appDef.entries || !Object.prototype.hasOwnProperty.call(appDef.entries, entryId)) {
    throw new Error(`Unknown Unified App entry "${entryId}"`);
  }
  const entry = appDef.entries[entryId];
  const parsedInput = await parseAsync(entry.input, rawInput);
  const rawOutput = await executeWithSnapshot(entry, parsedInput);
  const parsedOutput = await parseAsync(entry.output, rawOutput);
  encodeJson(parsedOutput, "Unified App output");
  return parsedOutput;
}
