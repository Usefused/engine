import {
  PROTOTYPE_SEGMENTS,
  RESERVED_EXPORT_CONTROLS,
  SINGLE_SEGMENT_PATTERN,
  assertNonEmptyString,
  isNonEmptyString,
  isPlainObject,
} from "./aliases";

export type ServiceSourceKind =
  | "openapi"
  | "swagger2"
  | "graphql"
  | "googleDiscovery"
  | "postman"
  | "asyncapi";

export interface ServiceSourceFrom {
  kind: ServiceSourceKind;
  location: string;
}

export interface BearerAuthSpec {
  type: "bearer";
  name?: string;
  bearerFormat?: string;
}

export interface BasicAuthSpec {
  type: "basic";
  name?: string;
  emptyPassword?: boolean;
}

export interface ApiKeyAuthSpec {
  type: "apiKey";
  name?: string;
  in: "header" | "query" | "cookie";
  paramName: string;
}

export interface OAuth2FlowSpec {
  authorizationUrl?: string;
  tokenUrl?: string;
  refreshUrl?: string;
  scopes?: Readonly<Record<string, string>>;
}

export interface OAuth2AuthSpec {
  type: "oauth2";
  name?: string;
  tokenEndpointAuthMethod?: string;
  pkceRequired?: boolean;
  scopesDelimiter?: "space" | "comma";
  flows: Readonly<Record<string, OAuth2FlowSpec>>;
}

export interface OidcAuthSpec {
  type: "oidc";
  name?: string;
  issuerUrl?: string;
  openIdConnectUrl?: string;
}

export interface MtlsAuthSpec {
  type: "mtls";
  name?: string;
}

export type AuthDeclaration =
  | BearerAuthSpec
  | BasicAuthSpec
  | ApiKeyAuthSpec
  | OAuth2AuthSpec
  | OidcAuthSpec
  | MtlsAuthSpec;

export type SecuritySchemeTuple = readonly string[] | Readonly<Record<string, readonly string[]>>;

export interface ServiceSourceSpec {
  from: ServiceSourceFrom;
  auth?: AuthDeclaration | readonly AuthDeclaration[];
  security?: readonly SecuritySchemeTuple[];
  headers?: Readonly<Record<string, string>>;
}

export interface CachePolicyOptions {
  /**
   * Optional stale-while-revalidate window after ttl expires.
   * For example, cache("5m", { stale: "10m" }) serves fresh for 5 minutes
   * and may serve stale for up to 10 additional minutes (total max age = ttlMs + staleMs).
   */
  stale?: number | string;
  key?: readonly string[];
  /** Invalidation references only; clearedBy never grants execution authority. */
  clearedBy?: readonly string[];
  scope?: "global" | "user" | "tenant";
}

export interface CachePolicy {
  readonly category: "cache";
  readonly ttlMs: number;
  /** Additional stale-while-revalidate duration in ms after ttlMs (total max age = ttlMs + staleMs). */
  readonly staleMs?: number;
  readonly key: readonly string[];
  readonly clearedBy: readonly string[];
  readonly scope: "global" | "user" | "tenant";
}

export interface RetryPolicy {
  readonly category: "retry";
  readonly attempts: number;
}

export interface TimeoutPolicy {
  readonly category: "timeout";
  readonly durationMs: number;
}

export type ServicePolicy = CachePolicy | RetryPolicy | TimeoutPolicy;

export interface ServiceOptions {
  version: string;
  team?: string;
  description?: string;
}

export interface UseServiceOptions {
  version?: string;
  bucket?: string;
  auth?: AuthDeclaration | readonly AuthDeclaration[];
  headers?: Readonly<Record<string, string>>;
  policies?: readonly ServicePolicy[];
}

export interface NativeOperationRef {
  readonly kind: "native_op";
  readonly service: string;
  readonly operation: string;
}

export interface ServiceRef {
  readonly kind: "service_ref";
  readonly ref: string;
  readonly version?: string;
  readonly bucket?: string;
  readonly policies: readonly ServicePolicy[];
  /** Operation properties (e.g. jira.getIssue) resolve lazily to NativeOperationRef handles. */
  readonly [operation: string]: unknown;
}

// Own metadata properties exposed by ServiceRef that must never masquerade as native operations.
export const SERVICE_REF_OWN_KEYS = new Set<string>(["kind", "ref", "version", "bucket", "policies"]);

// Reserved JavaScript and Object.prototype keys forbidden as native operation names on ServiceRef proxies.
export const SERVICE_REF_RESERVED_KEYS = new Set<string>([
  "then",
  "toJSON",
  "__defineGetter__",
  "__defineSetter__",
  "__lookupGetter__",
  "__lookupSetter__",
  ...PROTOTYPE_SEGMENTS,
  ...RESERVED_EXPORT_CONTROLS,
]);

// Runtime brand registry preventing forged plain objects from posing as issued NativeOperationRef handles.
const ISSUED_NATIVE_OPS = new WeakSet<object>();

// Check whether a value is an authentic frozen native operation reference produced by wrapServiceRef.
export function isNativeOperationRef(value: unknown): value is NativeOperationRef {
  // Reject non-objects and plain forged literals that were never branded when issued by a ServiceRef proxy.
  return typeof value === "object" && value !== null && ISSUED_NATIVE_OPS.has(value);
}

// Wrap a ServiceRef metadata object in a Proxy so dot-access on operation names yields branded NativeOperationRef leaves.
function wrapServiceRef(target: ServiceRef): ServiceRef {
  return new Proxy(target, {
    // Serve own metadata directly, block reserved/Object.prototype keys, and mint branded native op handles.
    get(obj, prop, receiver) {
      // Leave symbol probes (such as Symbol.toStringTag) on the underlying target.
      if (typeof prop !== "string") {
        return Reflect.get(obj, prop, receiver);
      }
      // Return only genuine own ServiceRef metadata properties verbatim.
      if (Object.prototype.hasOwnProperty.call(obj, prop) && SERVICE_REF_OWN_KEYS.has(prop)) {
        return Reflect.get(obj, prop, receiver);
      }
      // Return undefined for prototype, control, legacy __define*/__lookup*, or non-identifier keys so Object.prototype.* never leaks.
      if (SERVICE_REF_RESERVED_KEYS.has(prop) || !SINGLE_SEGMENT_PATTERN.test(prop)) {
        return undefined;
      }
      const handle: NativeOperationRef = Object.freeze({ kind: "native_op" as const, service: obj.ref, operation: prop });
      ISSUED_NATIVE_OPS.add(handle);
      return handle;
    },
  });
}

export interface ServiceSourceHandle {
  readonly kind: "service_source";
  readonly name: string;
  readonly from: Readonly<ServiceSourceFrom>;
}

export interface ServiceDefinition<T> {
  readonly kind: "service";
  readonly name: string;
  readonly version: string;
  readonly team?: string;
  readonly description?: string;
  readonly exports: T;
  readonly sources: readonly ServiceSourceHandle[];
  readonly services: readonly ServiceRef[];
  readonly policies: readonly ServicePolicy[];
}

export interface WebhookHooks {
  register?: (...args: unknown[]) => Promise<unknown> | unknown;
  remove?: (...args: unknown[]) => Promise<unknown> | unknown;
}

export type LifecyclePhase = "connect" | "webhook_register" | "webhook_remove";

export interface RegisteredTriggerHandler {
  readonly id: string;
  readonly service: string;
  readonly eventName: string;
  readonly handler: (...args: unknown[]) => unknown;
}

export interface RegisteredLifecycleHandler {
  readonly entryId: string;
  readonly phase: LifecyclePhase;
  readonly service: string;
  readonly handler: (...args: unknown[]) => unknown;
}

// Shared error message prohibiting custom JS webhook signature verifiers across runtime and Pass 1 AST discovery.
export const CUSTOM_WEBHOOK_VERIFIER_MESSAGE =
  "Custom JavaScript webhook signature verifiers are not allowed; Engine owns verification via signature_policy";

// Validate a static trigger identifier against identifier syntax and prototype-polluting keys.
export function isValidTriggerId(id: string): boolean {
  // Reject empty, dotted, whitespace, or prototype-chain names so entry_${id} remains safe in JS/Go registries.
  return SINGLE_SEGMENT_PATTERN.test(id) && !PROTOTYPE_SEGMENTS.has(id);
}

export interface BuildContextState {
  readonly kind: "app" | "service";
  frozen: boolean;
  readonly disabledFeatures: ReadonlySet<string>;
  readonly policies: Map<string, ServicePolicy>;
  readonly policyCandidates: ServicePolicy[];
  readonly consumedPolicies: WeakSet<ServicePolicy>;
  readonly sources: Map<string, string>;
  readonly services: ServiceRef[];
  readonly serviceDefs: Map<string, string>;
  readonly apps: Map<string, string>;
  readonly buckets: Set<string>;
  readonly triggers: Array<{ id: string; service: string; eventName: string }>;
  readonly lifecycle: Array<{ entryId: string; phase: LifecyclePhase; service: string }>;
  readonly triggerHandlers: RegisteredTriggerHandler[];
  readonly lifecycleHandlers: RegisteredLifecycleHandler[];
  mcp?: string;
  sdkLanguages?: readonly string[];
}

export const MAX_RETRY_ATTEMPTS = 10;
export const MAX_TIMEOUT_MS = 300_000;
export const MAX_CACHE_TTL_MS = 86_400_000;

const DURATION_UNITS: Readonly<Record<string, number>> = {
  ms: 1,
  s: 1_000,
  m: 60_000,
  h: 3_600_000,
};

const DURATION_PATTERN = /^([1-9][0-9]*)(ms|s|m|h)$/;

let activeContext: BuildContextState | null = null;

// Start a synchronous per-build registration context before running setup declarations.
export function beginBuildContext(
  kind: "app" | "service",
  disabledFeatures: readonly string[] = [],
): BuildContextState {
  // Overlapping build contexts would allow registrations from one file to leak into another.
  if (activeContext && !activeContext.frozen) {
    throw new Error("A Fused build context is already active");
  }
  activeContext = {
    kind,
    frozen: false,
    disabledFeatures: new Set(disabledFeatures),
    policies: new Map(),
    policyCandidates: [],
    consumedPolicies: new WeakSet(),
    sources: new Map(),
    services: [],
    serviceDefs: new Map(),
    apps: new Map(),
    buckets: new Set(),
    triggers: [],
    lifecycle: [],
    triggerHandlers: [],
    lifecycleHandlers: [],
  };
  return activeContext;
}

// Seal the active build context so no registrations can mutate policy state during execution.
export function freezeBuildContext(): BuildContextState {
  // Freezing without an active build indicates caller lifecycle misuse.
  if (!activeContext) {
    throw new Error("No active Fused build context to freeze");
  }
  activeContext.frozen = true;
  const completed = activeContext;
  activeContext = null;
  return completed;
}

// Return the active mutable registration context, rejecting calls outside setup or after freeze.
export function requireBuildContext(apiName: string): BuildContextState {
  // Declarations outside setup() cannot be tracked deterministically by the compiler.
  if (!activeContext) {
    throw new Error(`${apiName} must be called inside app() or service() setup`);
  }
  // Once sealed, late registrations could expand authority after planning.
  if (activeContext.frozen) {
    throw new Error(`${apiName} cannot be called after the build context is frozen`);
  }
  return activeContext;
}

// Reject phased authoring primitives when the caller or branch disables that feature gate.
export function assertFeatureEnabled(feature: string, phase: number, ctx: BuildContextState): void {
  // Explicit feature gates prevent unshipped runtime hooks from silently succeeding during planning.
  if (ctx.disabledFeatures.has(feature)) {
    throw new Error(`${feature} is disabled in this environment (Phase ${phase} feature gate)`);
  }
}

// Parse finite positive durations expressed as integer milliseconds or unit-suffixed strings.
export function parseDurationMs(value: number | string, maxMs: number, label: string): number {
  // Numeric durations must already be positive finite integers within the ceiling.
  if (typeof value === "number") {
    // Reject NaN, Infinity, floats, and zero/negative values so policies stay bounded.
    if (!Number.isInteger(value) || value < 1 || value > maxMs) {
      throw new Error(`${label} must be an integer between 1 and ${maxMs}ms`);
    }
    return value;
  }
  // Non-string values cannot express a bounded duration literal.
  if (typeof value !== "string") {
    throw new Error(`${label} must be a finite duration string or millisecond integer`);
  }
  const match = DURATION_PATTERN.exec(value.trim());
  // Reject malformed or zero-length strings to avoid unbounded or ambiguous timers.
  if (!match) {
    throw new Error(`${label} must match <positive-int>(ms|s|m|h)`);
  }
  const ms = Number(match[1]) * DURATION_UNITS[match[2]];
  // Guard scaled values against exceeding the contract ceiling.
  if (!Number.isSafeInteger(ms) || ms < 1 || ms > maxMs) {
    throw new Error(`${label} must be between 1ms and ${maxMs}ms`);
  }
  return ms;
}

// Enforce at most one policy per category inside a single service or app declaration layer.
function recordPolicy(target: Map<string, ServicePolicy>, policy: ServicePolicy): void {
  // Duplicate categories in one layer create ambiguous precedence rules.
  if (target.has(policy.category)) {
    throw new Error(`Duplicate ${policy.category} policy in the same layer`);
  }
  target.set(policy.category, policy);
}

// Validate a list of optional string references used by cache keys or invalidation tags.
export function validateStringList(values: unknown, label: string): readonly string[] {
  // Omitted lists normalize to an empty frozen array.
  if (values === undefined) {
    return Object.freeze([]);
  }
  // Reject non-arrays so malformed options cannot be coerced silently.
  if (!Array.isArray(values)) {
    throw new Error(`${label} must be an array of non-empty strings`);
  }
  for (const item of values) {
    assertNonEmptyString(item, label);
  }
  return Object.freeze([...values] as string[]);
}

// Restrict cache partitioning to documented isolation scopes across runtime and AST discovery.
export function validateCacheScope(scope: unknown): "global" | "user" | "tenant" {
  // Unknown or non-string scopes cannot safely partition cached provider responses.
  if (scope !== "global" && scope !== "user" && scope !== "tenant") {
    throw new Error("cache scope must be global, user, or tenant");
  }
  return scope;
}

// Enforce finite, bounded retry attempt counts across runtime and AST discovery.
export function validateRetryAttempts(attempts: unknown): number {
  // Reject floats, negative counts, and unbounded retry loops.
  if (typeof attempts !== "number" || !Number.isInteger(attempts) || attempts < 0 || attempts > MAX_RETRY_ATTEMPTS) {
    throw new Error(`retry attempts must be an integer between 0 and ${MAX_RETRY_ATTEMPTS}`);
  }
  return attempts;
}

// Declare a bounded cache policy; stale extends serving past ttlMs (total max age = ttlMs + staleMs),
// and clearedBy registers invalidation dependencies only, never execution authority.
export function cache(ttl: number | string, opts: CachePolicyOptions = {}): CachePolicy {
  const ctx = requireBuildContext("cache");
  assertFeatureEnabled("cache", 6, ctx);
  const ttlMs = parseDurationMs(ttl, MAX_CACHE_TTL_MS, "cache ttl");
  // Validate optional stale window against the same 24h ceiling so total max age stays bounded.
  const staleMs = opts.stale !== undefined ? parseDurationMs(opts.stale, MAX_CACHE_TTL_MS, "cache stale") : undefined;
  const scope = validateCacheScope(opts.scope ?? "global");
  const policy: CachePolicy = Object.freeze({
    category: "cache",
    ttlMs,
    // Omit staleMs when unset so serialized cache metadata stays canonical without undefined keys.
    ...(staleMs !== undefined ? { staleMs } : {}),
    key: validateStringList(opts.key, "cache.key"),
    // clearedBy only tracks invalidation edges and never grants execution authority.
    clearedBy: validateStringList(opts.clearedBy, "cache.clearedBy"),
    scope,
  });
  // Defer layer assignment until finalization so inline useService arguments cannot collide with the top-level layer.
  ctx.policyCandidates.push(policy);
  return policy;
}

// Declare a bounded retry count for deterministic request failure handling.
export function retry(attempts: number): RetryPolicy {
  const ctx = requireBuildContext("retry");
  const validated = validateRetryAttempts(attempts);
  const policy: RetryPolicy = Object.freeze({ category: "retry", attempts: validated });
  // Defer layer assignment until finalization so inline useService arguments cannot collide with the top-level layer.
  ctx.policyCandidates.push(policy);
  return policy;
}

// Declare a bounded per-request timeout duration for service calls.
export function timeout(duration: number | string): TimeoutPolicy {
  const ctx = requireBuildContext("timeout");
  const durationMs = parseDurationMs(duration, MAX_TIMEOUT_MS, "timeout");
  const policy: TimeoutPolicy = Object.freeze({ category: "timeout", durationMs });
  // Defer layer assignment until finalization so inline useService arguments cannot collide with the top-level layer.
  ctx.policyCandidates.push(policy);
  return policy;
}

// Promote policies not claimed by any useService layer into the app/service-level policy map.
export function materializeGlobalPolicies(ctx: BuildContextState): void {
  // Drain candidates so repeated materialization calls stay idempotent without reporting phantom duplicates.
  const pending = ctx.policyCandidates.splice(0);
  for (const policy of pending) {
    // Skip policies already attached to at least one useService layer (including shared constants reused across services).
    if (ctx.consumedPolicies.has(policy)) {
      continue;
    }
    recordPolicy(ctx.policies, policy);
  }
}

// Validate a list of policies supplied directly on a useService layer and claim them out of the top-level layer.
function validateLayerPolicies(
  policies: readonly ServicePolicy[] | undefined,
  ctx: BuildContextState,
): readonly ServicePolicy[] {
  // Omitted policies leave the service layer inheriting parent defaults.
  if (policies === undefined) {
    return Object.freeze([]);
  }
  const layer = new Map<string, ServicePolicy>();
  for (const policy of policies) {
    recordPolicy(layer, policy);
    // Mark after local validation so inline policies stay scoped to useService instead of leaking into ctx.policies.
    ctx.consumedPolicies.add(policy);
  }
  return Object.freeze([...layer.values()]);
}

// Register an external service source definition inside the active service setup context.
export function defineServiceSource(name: string, spec: ServiceSourceSpec): ServiceSourceHandle {
  const ctx = requireBuildContext("defineServiceSource");
  assertNonEmptyString(name, "defineServiceSource name");
  // Every source requires a concrete machine-readable origin object.
  if (!isPlainObject(spec) || !isPlainObject(spec.from)) {
    throw new Error("defineServiceSource requires a plain spec with from");
  }
  const kind = assertNonEmptyString(spec.from.kind, "defineServiceSource from.kind") as ServiceSourceKind;
  const location = assertNonEmptyString(spec.from.location, "defineServiceSource from.location");
  const fingerprint = `${kind}:${location}`;
  const prior = ctx.sources.get(name);
  // Conflicting shared source definitions under the same name cannot be merged silently.
  if (prior !== undefined && prior !== fingerprint) {
    throw new Error(`Conflicting defineServiceSource definition for ${name}`);
  }
  ctx.sources.set(name, fingerprint);
  return Object.freeze({ kind: "service_source", name, from: Object.freeze({ kind, location }) });
}

// Bind a service dependency reference inside the active app or service setup context.
export function useService(ref: string | ServiceRef, opts: UseServiceOptions = {}): ServiceRef {
  const ctx = requireBuildContext("useService");
  const target = typeof ref === "string" ? ref : ref?.ref;
  assertNonEmptyString(target, "useService ref");
  const version = opts.version ?? (typeof ref === "object" ? ref?.version : undefined);
  const bucket = opts.bucket ?? (typeof ref === "object" ? ref?.bucket : undefined);
  const policies = validateLayerPolicies(opts.policies, ctx);
  const handle: ServiceRef = wrapServiceRef(Object.freeze({
    kind: "service_ref",
    ref: target,
    version,
    bucket,
    policies,
  }));
  ctx.services.push(handle);
  return handle;
}

// Record a trigger handler and keep metadata synchronized using the same stable ID.
export function recordTriggerHandler(
  ctx: BuildContextState,
  id: string,
  service: string,
  eventName: string,
  handler: (...args: unknown[]) => unknown,
): void {
  ctx.triggerHandlers.push(Object.freeze({ id, service, eventName, handler }));
  ctx.triggers.push({ id, service, eventName });
}

// Record a lifecycle handler using the same 1-based cross-phase numbering as Pass 2 analyze.ts.
function recordLifecycleHandler(
  ctx: BuildContextState,
  phase: LifecyclePhase,
  service: string,
  handler: (...args: unknown[]) => unknown,
): void {
  const entryId = `entry_lc_${phase}_${ctx.lifecycleHandlers.length + 1}`;
  ctx.lifecycleHandlers.push(Object.freeze({ entryId, phase, service, handler }));
  ctx.lifecycle.push({ entryId, phase, service });
}

// Reject custom JS webhook signature verifiers so Engine always owns signature_policy verification.
function assertNoCustomWebhookVerifier(hooks: WebhookHooks): void {
  // Check own property presence (even if undefined) to match Pass 1 and avoid false positives on inherited keys.
  if (Object.prototype.hasOwnProperty.call(hooks, "verify")) {
    throw new Error(CUSTOM_WEBHOOK_VERIFIER_MESSAGE);
  }
}

// Validate and register a single optional webhook lifecycle hook phase.
function registerWebhookHook(
  ctx: BuildContextState,
  target: string,
  key: keyof WebhookHooks,
  phase: LifecyclePhase,
  fn: unknown,
): boolean {
  // Absent hooks are permitted when only a subset of webhook phases are needed.
  if (fn === undefined) return false;
  // Present hooks must be functions so lifecycle dispatch cannot fail at invocation time.
  if (typeof fn !== "function") {
    throw new Error(`useWebhook.${key} must be a function`);
  }
  recordLifecycleHandler(ctx, phase, target, fn as (...args: unknown[]) => unknown);
  return true;
}

// Register a Phase 5 connection lifecycle handler for a declared service reference.
export function useConnect(serviceRef: string | ServiceRef, handler: (...args: unknown[]) => unknown): void {
  const ctx = requireBuildContext("useConnect");
  assertFeatureEnabled("useConnect", 5, ctx);
  const target = typeof serviceRef === "string" ? serviceRef : serviceRef?.ref;
  assertNonEmptyString(target, "useConnect service");
  // Connect hooks must be callable functions before planning can bind them.
  if (typeof handler !== "function") {
    throw new Error("useConnect requires a handler function");
  }
  recordLifecycleHandler(ctx, "connect", target, handler);
}

// Register Phase 5 webhook lifecycle hooks (register, remove) for a declared service.
export function useWebhook(serviceRef: string | ServiceRef, hooks: WebhookHooks): void {
  const ctx = requireBuildContext("useWebhook");
  assertFeatureEnabled("useWebhook", 5, ctx);
  const target = typeof serviceRef === "string" ? serviceRef : serviceRef?.ref;
  assertNonEmptyString(target, "useWebhook service");
  // Hooks must be provided as a plain object containing at least one callable lifecycle handler.
  if (!isPlainObject(hooks)) {
    throw new Error("useWebhook requires a hooks object");
  }
  assertNoCustomWebhookVerifier(hooks);
  const phases: Array<[keyof WebhookHooks, LifecyclePhase]> = [
    ["register", "webhook_register"],
    ["remove", "webhook_remove"],
  ];
  let count = 0;
  for (const [key, phase] of phases) {
    if (registerWebhookHook(ctx, target, key, phase, hooks[key])) {
      count += 1;
    }
  }
  // Empty webhook registrations provide no executable behavior and are rejected early.
  if (count === 0) {
    throw new Error("useWebhook requires at least one lifecycle hook");
  }
}

// Author a reusable Fused service definition with synchronous context isolation and freezing.
export function service<T>(name: string, opts: ServiceOptions, setup: () => T): ServiceDefinition<T> {
  assertNonEmptyString(name, "service name");
  // Service versions must be declared explicitly so consumers can pin immutable contracts.
  if (!isPlainObject(opts) || !isNonEmptyString(opts.version)) {
    throw new Error("service requires opts.version");
  }
  // Setup must be a synchronous factory returning service exports or defaults.
  if (typeof setup !== "function") {
    throw new Error("service requires a setup function");
  }
  const ctx = beginBuildContext("service");
  let exportsObj: T;
  try {
    exportsObj = setup();
  } finally {
    freezeBuildContext();
  }
  // Materialize after freezing so setup errors are never masked by deferred duplicate top-level policy checks.
  materializeGlobalPolicies(ctx);
  const sources = [...ctx.sources.entries()].map(([sourceName, fp]) => {
    const sep = fp.indexOf(":");
    return Object.freeze({
      kind: "service_source" as const,
      name: sourceName,
      from: Object.freeze({ kind: fp.slice(0, sep) as ServiceSourceKind, location: fp.slice(sep + 1) }),
    });
  });
  return Object.freeze({
    kind: "service",
    name,
    version: opts.version,
    team: opts.team,
    description: opts.description,
    exports: exportsObj,
    sources: Object.freeze(sources),
    services: Object.freeze([...ctx.services]),
    policies: Object.freeze([...ctx.policies.values()]),
  });
}
