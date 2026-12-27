import {
  JS_OBJECT_CONTROLS,
  PROTOTYPE_SEGMENTS,
  SINGLE_SEGMENT_PATTERN,
  assertNonEmptyString,
  isNonEmptyString,
  isPlainObject,
  resolveServiceRefWith,
} from "./aliases";
import {
  lowerServiceSourceAuth,
  lowerUseServiceAuth,
  splitAndValidateHeaders,
  type LoweredAuthPolicy,
  type LoweredServiceAuthPolicy,
  type LoweredUseServiceAuthSelector,
  type UseServiceAuthMode,
} from "./auth_headers";
export {
  lowerUseServiceAuth,
  type LoweredServiceAuthPolicy,
  type LoweredUseServiceAuthSelector,
  type UseServiceAuthMode,
};

export type ServiceSourceKind =
  | "openapi"
  | "mcp"
  | "a2a"
  | "swagger2"
  | "graphql"
  | "googleDiscovery"
  | "postman"
  | "asyncapi";

export interface ServiceSourceFrom {
  kind: ServiceSourceKind;
  location: string;
}

export type ServiceSourceFromShorthand =
  | { openapi: string; kind?: never; location?: never }
  | { mcp: string; kind?: never; location?: never }
  | { a2a: string; kind?: never; location?: never }
  | { googleDiscovery: string; kind?: never; location?: never }
  | { graphql: string; kind?: never; location?: never }
  | { swagger2: string; kind?: never; location?: never }
  | { postman: string; kind?: never; location?: never }
  | { asyncapi: string; kind?: never; location?: never };

// Protocols that can be attached as additional surfaces onto an endpoint contract's service version.
export type AttachableServiceSourceKind = "a2a" | "mcp";

// Protocols that define a service version's endpoint/webhook contract and can anchor attachments.
export type EndpointServiceSourceKind = Exclude<ServiceSourceKind, AttachableServiceSourceKind>;

// Multi-surface shorthand: one endpoint contract plus optional A2A Agent Card and/or MCP attachments,
// e.g. { openapi: "./billing.yaml", a2a: "./billing-agent.json" } onboards both onto one service version.
export type MultiSurfaceServiceSourceFrom = Partial<Record<EndpointServiceSourceKind, string>> & {
  a2a?: string;
  mcp?: string;
  kind?: never;
  location?: never;
};

export type ServiceSourceFromInput = ServiceSourceFrom | ServiceSourceFromShorthand | MultiSurfaceServiceSourceFrom;

// Canonical normalized origin: the primary contract plus any surfaces attached onto the same version.
export interface NormalizedServiceSourceFrom extends ServiceSourceFrom {
  attach?: readonly Readonly<ServiceSourceFrom>[];
}

export const SUPPORTED_SERVICE_SOURCE_KINDS = new Set<string>([
  "openapi",
  "mcp",
  "a2a",
  "swagger2",
  "graphql",
  "googleDiscovery",
  "postman",
  "asyncapi",
]);

// Surfaces Registry can attach onto an existing version (import target agent/mcp + destination version).
export const ATTACHABLE_SERVICE_SOURCE_KINDS = new Set<string>(["a2a", "mcp"]);

export interface BearerAuthSpec {
  type?: "bearer";
  name?: string;
  scheme?: "bearer";
  bearerFormat?: string;
}

export interface BasicAuthSpec {
  type?: "basic";
  name?: string;
  scheme?: "basic";
  emptyPassword?: boolean;
}

export interface ApiKeyAuthSpec {
  type?: "apiKey";
  name?: string;
  in?: "header" | "query" | "cookie";
  location?: "header" | "query" | "cookie";
  paramName?: string;
  keyName?: string;
}

export interface OAuth2FlowSpec {
  authorizationUrl?: string;
  deviceAuthorizationUrl?: string;
  tokenUrl?: string;
  refreshUrl?: string;
  scopes?: Readonly<Record<string, string>>;
}

export interface OAuth2AuthSpec {
  type?: "oauth2";
  name?: string;
  tokenEndpointAuthMethod?: string;
  pkceRequired?: boolean;
  scopesDelimiter?: "space" | "comma";
  oauth2MetadataUrl?: string;
  flows: Readonly<Record<string, OAuth2FlowSpec>>;
}

export interface OidcAuthSpec {
  type?: "oidc";
  name?: string;
  issuerUrl?: string;
  openIdConnectUrl?: string;
}

export interface MtlsAuthSpec {
  type?: "mtls";
  name?: string;
}

export type TaggedAuthDeclaration =
  | (BearerAuthSpec & { type: "bearer" })
  | (BasicAuthSpec & { type: "basic" })
  | (ApiKeyAuthSpec & { type: "apiKey" })
  | (OAuth2AuthSpec & { type: "oauth2" })
  | (OidcAuthSpec & { type: "oidc" })
  | (MtlsAuthSpec & { type: "mtls" });

export interface KeyedAuthDeclaration {
  bearer?: BearerAuthSpec | boolean;
  basic?: BasicAuthSpec | boolean;
  apiKey?: ApiKeyAuthSpec;
  oauth2?: OAuth2AuthSpec;
  oidc?: OidcAuthSpec;
  mtls?: MtlsAuthSpec | boolean;
  [schemeName: string]: TaggedAuthDeclaration | BearerAuthSpec | BasicAuthSpec | ApiKeyAuthSpec | OAuth2AuthSpec | OidcAuthSpec | MtlsAuthSpec | boolean | undefined;
}

export type AuthDeclaration = TaggedAuthDeclaration | KeyedAuthDeclaration;

export type SecuritySchemeTuple = readonly string[] | Readonly<Record<string, readonly string[]>>;

export interface ServiceSourceSpec {
  from: ServiceSourceFromInput;
  auth?: AuthDeclaration | readonly TaggedAuthDeclaration[];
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
  /** Invalidation references only (operation names or useService operation handles); clearedBy never grants execution authority. */
  clearedBy?: readonly (string | NativeOperationRef)[];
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

// Exact scheme selector accepted by useService(ref, { auth }) to pin an existing contract scheme or mode without redefining flows.
export type UseServiceAuthSelector =
  | { ref: string }
  | { type: "none" }
  | { type: "http"; scheme: "bearer" | "basic" | "digest"; name?: string }
  | { type: "bearer"; name?: string; scheme?: "bearer" }
  | { type: "basic"; name?: string; scheme?: "basic" }
  | { type: "oauth2" | "oidc" | "apiKey" | "mtls"; name?: string }
  | { mode: "none" }
  | {
      mode: Exclude<UseServiceAuthMode, "none">;
      name?: string;
      authName?: string;
      ref?: string;
      location?: "header" | "query" | "cookie";
      in?: "header" | "query" | "cookie";
      key_name?: string;
      keyName?: string;
      paramName?: string;
    };

export interface UseServiceOptions {
  version?: string;
  bucket?: string;
  auth?: UseServiceAuthSelector | AuthDeclaration | readonly TaggedAuthDeclaration[];
  headers?: Readonly<Record<string, string>>;
  policies?: readonly ServicePolicy[];
}

export interface NativeOperationCallOptions {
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

export interface NativeOperationRef {
  readonly kind: "native_op";
  readonly service: string;
  readonly operation: string;
}

export interface NativeOperationHandle extends NativeOperationRef {
  (input?: Record<string, unknown>, callOpts?: NativeOperationCallOptions): Promise<any>;
  readonly serviceLocalId: string;
  readonly policies: readonly ServicePolicy[];
  use(...policies: ServicePolicy[]): NativeOperationHandle;
}

export interface ServiceRef {
  readonly kind: "service_ref";
  readonly ref: string;
  readonly version?: string;
  readonly bucket?: string;
  readonly policies: readonly ServicePolicy[];
  readonly operationPolicies?: Readonly<Record<string, readonly ServicePolicy[]>>;
  /** Operation properties (e.g. jira.getIssue) resolve lazily to callable NativeOperationHandle functions. */
  readonly [operation: string]: any;
}

export type NativeOperationDispatcher = (
  serviceRef: string,
  serviceLocalId: string,
  operation: string,
  input: Record<string, unknown> | undefined,
  callOpts: NativeOperationCallOptions | undefined,
) => Promise<unknown>;

// Own metadata properties exposed by ServiceRef that must never masquerade as native operations.
export const SERVICE_REF_OWN_KEYS = new Set<string>(["kind", "ref", "version", "bucket", "policies", "operationPolicies"]);

// Reserved JavaScript and Object.prototype keys forbidden as native operation names on ServiceRef proxies.
export const SERVICE_REF_RESERVED_KEYS = new Set<string>([
  "then",
  "toJSON",
  "__defineGetter__",
  "__defineSetter__",
  "__lookupGetter__",
  "__lookupSetter__",
  ...PROTOTYPE_SEGMENTS,
  ...JS_OBJECT_CONTROLS,
]);

// Runtime brand registry preventing forged plain objects or functions from posing as issued NativeOperationRef handles.
const ISSUED_NATIVE_OPS = new WeakSet<object>();

let nativeOperationDispatcher: NativeOperationDispatcher | null = null;

// Wire the host-backed operation dispatcher from @fused/unified-app without introducing circular imports.
export function registerNativeOperationDispatcher(dispatcher: NativeOperationDispatcher): void {
  nativeOperationDispatcher = dispatcher;
}

// Check whether a value is an authentic native operation reference or callable handle produced by wrapServiceRef.
export function isNativeOperationRef(value: unknown): value is NativeOperationRef {
  // Accept both callable operation handles (typeof "function") and plain frozen refs branded by wrapServiceRef.
  return (typeof value === "object" || typeof value === "function") && value !== null && ISSUED_NATIVE_OPS.has(value);
}

// Check whether a value is a valid cache, retry, or timeout policy descriptor.
function isServicePolicy(value: unknown): value is ServicePolicy {
  return isPlainObject(value) && (value.category === "cache" || value.category === "retry" || value.category === "timeout");
}

// Attach per-operation policies during active setup, rejecting within-call duplicates or post-freeze mutations.
function attachOperationPolicies(
  ownerCtx: BuildContextState,
  serviceLocalId: string,
  serviceRef: string,
  operation: string,
  opPoliciesByName: Map<string, Map<string, ServicePolicy>>,
  policies: readonly ServicePolicy[],
  handle: NativeOperationHandle,
): NativeOperationHandle {
  // Reject late .use(...) calls once setup() finishes and the build context is sealed.
  if (ownerCtx.frozen || activeContext !== ownerCtx) {
    throw new Error("operation.use cannot be called after the build context is frozen");
  }
  const callLayer = new Map<string, ServicePolicy>();
  for (const policy of policies) {
    // Reject non-policy values early so malformed arguments never silently drop policies.
    if (!isServicePolicy(policy)) {
      throw new Error(`Invalid policy passed to ${serviceRef}.${operation}.use()`);
    }
    // Enforce at most one policy per category inside this .use(...) call while permitting outer app layers to override factory defaults.
    recordPolicy(callLayer, policy);
    // Claim the policy out of ctx.policyCandidates so operation-scoped policies never leak into global ctx.policies.
    ownerCtx.consumedPolicies.add(policy);
  }
  let opLayer = opPoliciesByName.get(operation);
  // Lazily initialize the per-operation policy map on first .use(...) registration.
  if (!opLayer) {
    opLayer = new Map<string, ServicePolicy>();
    opPoliciesByName.set(operation, opLayer);
    ownerCtx.operationPolicies.set(`${serviceLocalId}:${operation}`, opLayer);
  }
  for (const [category, policy] of callLayer) {
    opLayer.set(category, policy);
  }
  return handle;
}

// Mint one frozen callable NativeOperationHandle exposing NativeOperationRef fields and .use(...policies).
function createNativeOperationHandle(
  ownerCtx: BuildContextState,
  serviceLocalId: string,
  serviceRef: string,
  operation: string,
  opPoliciesByName: Map<string, Map<string, ServicePolicy>>,
): NativeOperationHandle {
  // Invoke the host runtime binding for (serviceRef, operation), failing closed during setup or outside handlers.
  const invoke = async (input?: Record<string, unknown>, callOpts?: NativeOperationCallOptions): Promise<unknown> => {
    // Setup evaluation must remain side-effect-free and never dispatch live provider calls.
    if (activeContext && !activeContext.frozen) {
      throw new Error("Fused service operations cannot be invoked during app() or service() setup");
    }
    // Fail closed when no runtime host dispatcher is wired.
    if (!nativeOperationDispatcher) {
      throw new Error("Fused execution host bridge is unavailable");
    }
    return nativeOperationDispatcher(serviceRef, serviceLocalId, operation, input, callOpts);
  };
  const handle = invoke as unknown as NativeOperationHandle;
  Object.defineProperties(handle, {
    kind: { value: "native_op", enumerable: true },
    service: { value: serviceRef, enumerable: true },
    serviceLocalId: { value: serviceLocalId, enumerable: false },
    operation: { value: operation, enumerable: true },
    policies: {
      // Expose a fresh frozen snapshot of policies attached to this operation handle.
      get: () => Object.freeze([...(opPoliciesByName.get(operation)?.values() ?? [])]),
      enumerable: false,
    },
    use: {
      // Chain per-operation policies onto this service operation during setup().
      value: (...policies: ServicePolicy[]) =>
        attachOperationPolicies(ownerCtx, serviceLocalId, serviceRef, operation, opPoliciesByName, policies, handle),
      enumerable: false,
    },
  });
  Object.freeze(handle);
  ISSUED_NATIVE_OPS.add(handle);
  return handle;
}

// Snapshot a service's per-operation policy map into an immutable plain record keyed by operation name.
function snapshotOperationPolicies(
  opPoliciesByName: Map<string, Map<string, ServicePolicy>>,
): Readonly<Record<string, readonly ServicePolicy[]>> {
  const out: Record<string, readonly ServicePolicy[]> = {};
  for (const [opName, map] of opPoliciesByName.entries()) {
    out[opName] = Object.freeze([...map.values()]);
  }
  return Object.freeze(out);
}

// Wrap a ServiceRef metadata object in a Proxy so dot-access on operation names yields memoized callable handles.
function wrapServiceRef(
  target: ServiceRef,
  ownerCtx: BuildContextState,
  serviceLocalId: string,
  opPoliciesByName: Map<string, Map<string, ServicePolicy>>,
): ServiceRef {
  const memo = new Map<string, NativeOperationHandle>();
  return new Proxy(target, {
    // Serve own metadata directly, block reserved/Object.prototype keys, and mint branded callable native op handles.
    get(obj, prop, receiver) {
      // Leave symbol probes (such as Symbol.toStringTag) on the underlying target.
      if (typeof prop !== "string") {
        return Reflect.get(obj, prop, receiver);
      }
      // Return genuine own ServiceRef metadata properties and non-enumerable operationPolicies snapshots.
      if (SERVICE_REF_OWN_KEYS.has(prop)) {
        // Compute a fresh frozen snapshot when reading operationPolicies; delegate all other own keys directly.
        return prop === "operationPolicies" ? snapshotOperationPolicies(opPoliciesByName) : Reflect.get(obj, prop, receiver);
      }
      // Return undefined for prototype, control, legacy __define*/__lookup*, or non-identifier keys so Object.prototype.* never leaks.
      if (SERVICE_REF_RESERVED_KEYS.has(prop) || !SINGLE_SEGMENT_PATTERN.test(prop)) {
        return undefined;
      }
      let handle = memo.get(prop);
      // Memoize per operation so jira.getIssue.use(...) and exports/execute share the exact same handle identity.
      if (!handle) {
        handle = createNativeOperationHandle(ownerCtx, serviceLocalId, obj.ref, prop, opPoliciesByName);
        memo.set(prop, handle);
      }
      return handle;
    },
  });
}

export interface ServiceSourceHandle {
  readonly kind: "service_source";
  readonly name: string;
  readonly from: Readonly<ServiceSourceFrom>;
  readonly attach?: readonly Readonly<ServiceSourceFrom>[];
  readonly authPolicy?: LoweredAuthPolicy;
  readonly defaultHeaders?: Readonly<Record<string, string>>;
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
  register?: (context: any) => Promise<unknown> | unknown;
  remove?: (context: any) => Promise<unknown> | unknown;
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
  readonly operationPolicies: Map<string, Map<string, ServicePolicy>>;
  readonly sources: Map<string, string>;
  readonly sourceHandles: Map<string, ServiceSourceHandle>;
  readonly services: ServiceRef[];
  readonly registeredFunctions: unknown[];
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
    operationPolicies: new Map(),
    sources: new Map(),
    sourceHandles: new Map(),
    services: [],
    registeredFunctions: [],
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

// Check whether an un-frozen build context is currently executing setup() declarations.
export function isBuildContextActive(): boolean {
  return activeContext !== null && !activeContext.frozen;
}

// Return the active un-frozen build context when inside setup(), or null outside setup().
export function peekBuildContext(): BuildContextState | null {
  // Only expose the build context while setup() is actively collecting declarations.
  return activeContext && !activeContext.frozen ? activeContext : null;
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

// Validate a list of cache invalidation references accepting operation strings or callable NativeOperationRef handles.
export function normalizeClearedByList(values: unknown): readonly string[] {
  // Omitted clearedBy lists normalize to an empty frozen array.
  if (values === undefined) return Object.freeze([]);
  // Reject non-arrays so malformed options cannot be coerced silently.
  if (!Array.isArray(values)) {
    throw new Error("cache.clearedBy must be an array of non-empty strings or operation handles");
  }
  const out: string[] = [];
  for (const item of values) {
    // Extract the operation identifier when a branded useService operation handle (e.g. jira.editIssue) is passed.
    if (isNativeOperationRef(item)) {
      out.push(item.operation);
      continue;
    }
    assertNonEmptyString(item, "cache.clearedBy");
    out.push(item);
  }
  return Object.freeze(out);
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
    // clearedBy accepts operation names or useService handles and tracks invalidation edges only.
    clearedBy: normalizeClearedByList(opts.clearedBy),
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

// Normalize { kind, location }, single-protocol shorthand ({ openapi: "..." }), or multi-surface shorthand
// ({ openapi: "...", a2a: "..." }) into a canonical primary origin plus sorted attachments.
export function normalizeServiceSourceFrom(raw: unknown): NormalizedServiceSourceFrom {
  // Every source origin must be a plain object specifying protocol and location.
  if (!isPlainObject(raw)) {
    throw new Error("defineServiceSource requires a plain from object");
  }
  const hasExplicit = Object.prototype.hasOwnProperty.call(raw, "kind") || Object.prototype.hasOwnProperty.call(raw, "location");
  // Handle canonical { kind, location } form while rejecting unsupported protocol names.
  if (hasExplicit) {
    const kind = assertNonEmptyString(raw.kind, "defineServiceSource from.kind");
    const location = assertNonEmptyString(raw.location, "defineServiceSource from.location");
    // Enforce the closed set of supported source import protocols.
    if (!SUPPORTED_SERVICE_SOURCE_KINDS.has(kind)) {
      throw new Error(`Unsupported defineServiceSource protocol "${kind}"`);
    }
    return { kind: kind as ServiceSourceKind, location };
  }
  const keys = Object.keys(raw);
  // Shorthand keys must all be supported protocols such as { openapi: "./spec.yaml" } or { mcp: "https://..." }.
  if (keys.length === 0 || keys.some((key) => !SUPPORTED_SERVICE_SOURCE_KINDS.has(key))) {
    throw new Error("defineServiceSource from must specify { kind, location } or supported protocol shorthand keys");
  }
  // A single key keeps the original one-surface semantics, including standalone MCP/A2A services.
  if (keys.length === 1) {
    const kind = keys[0] as ServiceSourceKind;
    return { kind, location: assertNonEmptyString(raw[kind], `defineServiceSource from.${kind}`) };
  }
  return normalizeMultiSurfaceFrom(raw, keys);
}

// Split multi-surface shorthand into exactly one endpoint contract plus a2a/mcp attachments.
function normalizeMultiSurfaceFrom(raw: Record<string, unknown>, keys: readonly string[]): NormalizedServiceSourceFrom {
  const primaries = keys.filter((key) => !ATTACHABLE_SERVICE_SOURCE_KINDS.has(key));
  // Attachments need one endpoint-bearing version to land on; two contracts or none would be ambiguous.
  if (primaries.length !== 1) {
    throw new Error(
      "defineServiceSource multi-surface from requires exactly one endpoint contract (openapi, swagger2, graphql, googleDiscovery, postman, or asyncapi) plus a2a and/or mcp attachments",
    );
  }
  const kind = primaries[0] as ServiceSourceKind;
  const location = assertNonEmptyString(raw[kind], `defineServiceSource from.${kind}`);
  // Sort attachments so authoring key order never changes the conflict fingerprint or import sequence.
  const attach = keys
    .filter((key) => ATTACHABLE_SERVICE_SOURCE_KINDS.has(key))
    .sort()
    .map((key) =>
      Object.freeze({ kind: key as ServiceSourceKind, location: assertNonEmptyString(raw[key], `defineServiceSource from.${key}`) }),
    );
  return { kind, location, attach: Object.freeze(attach) };
}

// Build the conflict fingerprint over the primary origin and every attached surface.
function serviceSourceFingerprint(from: NormalizedServiceSourceFrom): string {
  const attached = (from.attach ?? []).map((surface) => `+${surface.kind}:${surface.location}`).join("");
  return `${from.kind}:${from.location}${attached}`;
}

// Return every protocol a normalized source uses (primary first) so feature gates cover attachments too.
export function serviceSourceKinds(from: NormalizedServiceSourceFrom): ServiceSourceKind[] {
  return [from.kind, ...(from.attach ?? []).map((surface) => surface.kind)];
}

// Spread-ready `{ attach }` field that is omitted entirely for single-surface sources to keep metadata canonical.
export function serviceSourceAttachField(from: NormalizedServiceSourceFrom): { attach?: readonly Readonly<ServiceSourceFrom>[] } {
  return from.attach && from.attach.length > 0 ? { attach: from.attach } : {};
}

// Validate optional static headers on defineServiceSource and reject templated or smuggling headers.
function validateServiceSourceHeaders(rawHeaders: Readonly<Record<string, string>> | undefined): Readonly<Record<string, string>> | undefined {
  // Omitted headers impose no default static headers on the imported contract.
  if (rawHeaders === undefined) return undefined;
  // Require a plain key/value string map before running RFC/smuggling validation.
  if (!isPlainObject(rawHeaders) || Object.values(rawHeaders).some((v) => typeof v !== "string")) {
    throw new Error("defineServiceSource headers must be a plain string map");
  }
  const split = splitAndValidateHeaders(rawHeaders as Record<string, string>);
  // Fail on the first invalid, protected, or secret-shaped static header.
  if (split.errors.length > 0) {
    throw new Error(split.errors[0].message);
  }
  // Reject ${bucket.*} and ${resource.*} templates on contract imports because dynamic bindings belong on useService().
  if (Object.keys(split.dynamicHeaders).length > 0) {
    throw new Error("defineServiceSource headers must be static string literals; dynamic templates are only supported on useService()");
  }
  // Omit defaultHeaders when the static header map is empty to keep source handles minimal.
  return Object.keys(split.defaultHeaders).length > 0 ? Object.freeze({ ...split.defaultHeaders }) : undefined;
}

// Record a service source handle into the active build context while rejecting conflicting definitions for the same name.
function recordContextServiceSource(
  ctx: BuildContextState,
  name: string,
  fingerprint: string,
  handle: ServiceSourceHandle,
): void {
  const prior = ctx.sources.get(name);
  // Conflicting shared source definitions under the same name cannot be merged silently.
  if (prior !== undefined && prior !== fingerprint) {
    throw new Error(`Conflicting defineServiceSource definition for ${name}`);
  }
  ctx.sources.set(name, fingerprint);
  ctx.sourceHandles.set(name, handle);
}

// Register an external service source definition at module top level or inside an active app/service setup context.
export function defineServiceSource(name: string, spec: ServiceSourceSpec): ServiceSourceHandle {
  const ctx = peekBuildContext();
  assertNonEmptyString(name, "defineServiceSource name");
  // Every source requires a concrete machine-readable origin object regardless of call site.
  if (!isPlainObject(spec) || !isPlainObject(spec.from)) {
    throw new Error("defineServiceSource requires a plain spec with from");
  }
  const normalized = normalizeServiceSourceFrom(spec.from);
  const { kind, location } = normalized;
  // Enforce environment feature gates (primary and every attachment) only when bound to an active build context.
  if (ctx) {
    serviceSourceKinds(normalized).forEach((sourceKind) => assertFeatureEnabled(sourceKind, 2, ctx));
  }
  // Lower optional auth + security tuples into canonical Registry auth configs when provided.
  const authPolicy = spec.auth !== undefined ? lowerServiceSourceAuth(spec.auth, spec.security) : undefined;
  const defaultHeaders = validateServiceSourceHeaders(spec.headers);
  const handle: ServiceSourceHandle = Object.freeze({
    kind: "service_source",
    name,
    from: Object.freeze({ kind, location }),
    // Attach surfaces, authPolicy, and defaultHeaders only when declared so serialized metadata avoids undefined keys.
    ...serviceSourceAttachField(normalized),
    ...(authPolicy ? { authPolicy } : {}),
    ...(defaultHeaders ? { defaultHeaders } : {}),
  });
  // Record and deduplicate the source only when declared inside an active app() or service() setup context.
  if (ctx) {
    recordContextServiceSource(ctx, name, serviceSourceFingerprint(normalized), handle);
  }
  return handle;
}

// Bind a service dependency reference inside the active app or service setup context.
export function useService(ref: string | ServiceRef, opts: UseServiceOptions = {}): ServiceRef {
  const ctx = requireBuildContext("useService");
  // Accept either a raw ref string ("@atlassian/jira@3") or a parent ServiceRef handle.
  const rawTarget = typeof ref === "string" ? ref : ref?.ref;
  assertNonEmptyString(rawTarget, "useService ref");
  const parsed = resolveServiceRefWith(rawTarget, opts, (_kind, message) => {
    throw new Error(message);
  })!;
  // Validate optional useService auth selector or full auth declaration so runtime setup matches Pass 1 rules.
  if (opts.auth !== undefined) {
    lowerUseServiceAuth(opts.auth);
  }
  // Inherit version and bucket defaults from a parent ServiceRef handle when not overridden by inline or explicit options.
  const version = parsed.version ?? (typeof ref === "object" ? ref?.version : undefined);
  const bucket = opts.bucket ?? (typeof ref === "object" ? ref?.bucket : undefined);
  const policies = validateLayerPolicies(opts.policies, ctx);
  const serviceLocalId = `svc_${ctx.services.length + 1}`;
  const opPoliciesByName = new Map<string, Map<string, ServicePolicy>>();
  const handle: ServiceRef = wrapServiceRef(
    Object.freeze({
      kind: "service_ref",
      ref: parsed.ref,
      version,
      bucket,
      policies,
    }),
    ctx,
    serviceLocalId,
    opPoliciesByName,
  );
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
export function useConnect(serviceRef: string | ServiceRef, handler: (account: any) => unknown): void {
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
  const sources = [...ctx.sourceHandles.values()];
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
