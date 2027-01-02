import { validateOwnerTeam } from "./capability-app";
import {
  JS_OBJECT_CONTROLS,
  PROTOTYPE_SEGMENTS,
  SINGLE_SEGMENT_PATTERN,
  assertNonEmptyString,
  isNonEmptyString,
  isPlainObject,
  resolveServiceRefWith,
} from "./service-helpers";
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
  discoveryUrl?: string;
  url?: string;
}

export interface MtlsAuthSpec {
  type?: "mtls";
  name?: string;
}

export type ApiKeyLocation = "header" | "query" | "cookie";

export type BearerAuthOptions = Omit<BearerAuthSpec, "type">;
export type BasicAuthOptions = Omit<BasicAuthSpec, "type">;

// Keep OpenAPI `in` + `paramName` primary while remaining compatible with `location` + `keyName`.
export type ApiKeyAuthOptions = { readonly name?: string } & (
  | { readonly in: ApiKeyLocation; readonly location?: ApiKeyLocation }
  | { readonly in?: ApiKeyLocation; readonly location: ApiKeyLocation }
) & (
  | { readonly paramName: string; readonly keyName?: string }
  | { readonly paramName?: string; readonly keyName: string }
);

export type OAuth2AuthOptions = Omit<OAuth2AuthSpec, "type">;

// Require at least one discovery or issuer URL so IDEs flag incomplete OIDC declarations statically.
export type OidcAuthOptions = { readonly name?: string } & (
  | { readonly openIdConnectUrl: string; readonly issuerUrl?: string; readonly discoveryUrl?: string; readonly url?: string }
  | { readonly openIdConnectUrl?: string; readonly issuerUrl: string; readonly discoveryUrl?: string; readonly url?: string }
  | { readonly openIdConnectUrl?: string; readonly issuerUrl?: string; readonly discoveryUrl: string; readonly url?: string }
  | { readonly openIdConnectUrl?: string; readonly issuerUrl?: string; readonly discoveryUrl?: string; readonly url: string }
);

export type MtlsAuthOptions = Omit<MtlsAuthSpec, "type">;

export type BearerAuthDeclaration = BearerAuthSpec & { readonly type: "bearer" };
export type BasicAuthDeclaration = BasicAuthSpec & { readonly type: "basic" };
export type ApiKeyAuthDeclaration = ApiKeyAuthSpec & { readonly type: "apiKey" };
export type OAuth2AuthDeclaration = OAuth2AuthSpec & { readonly type: "oauth2" };
export type OidcAuthDeclaration = OidcAuthSpec & { readonly type: "oidc" };
export type MtlsAuthDeclaration = MtlsAuthSpec & { readonly type: "mtls" };

export interface AuthBuilders {
  readonly bearer: (options?: BearerAuthOptions) => BearerAuthDeclaration;
  readonly basic: (options?: BasicAuthOptions) => BasicAuthDeclaration;
  readonly apiKey: (options: ApiKeyAuthOptions) => ApiKeyAuthDeclaration;
  readonly oauth2: (options: OAuth2AuthOptions) => OAuth2AuthDeclaration;
  readonly oidc: (options: OidcAuthOptions) => OidcAuthDeclaration;
  readonly mtls: (options?: MtlsAuthOptions) => MtlsAuthDeclaration;
}

export type TaggedAuthDeclaration =
  | BearerAuthDeclaration
  | BasicAuthDeclaration
  | ApiKeyAuthDeclaration
  | OAuth2AuthDeclaration
  | OidcAuthDeclaration
  | MtlsAuthDeclaration;

export interface KeyedAuthDeclaration {
  bearer?: BearerAuthSpec | boolean;
  basic?: BasicAuthSpec | boolean;
  apiKey?: ApiKeyAuthSpec;
  oauth2?: OAuth2AuthSpec;
  oidc?: OidcAuthSpec;
  mtls?: MtlsAuthSpec | boolean;
  [schemeName: string]:
    | TaggedAuthDeclaration
    | BearerAuthSpec
    | BasicAuthSpec
    | ApiKeyAuthSpec
    | OAuth2AuthSpec
    | OidcAuthSpec
    | MtlsAuthSpec
    | boolean
    | undefined;
}

export type AuthDeclaration = TaggedAuthDeclaration | KeyedAuthDeclaration;

export type SecuritySchemeTuple = readonly string[] | Readonly<Record<string, readonly string[]>>;

export type ServiceSourceCacheSpec = boolean | number | string | CachePolicy | Readonly<Record<string, unknown>>;

export interface ServiceSourceSpec {
  readonly from: ServiceSourceFromInput;
  readonly auth?: AuthDeclaration | readonly TaggedAuthDeclaration[];
  readonly security?: readonly SecuritySchemeTuple[];
  readonly headers?: Readonly<Record<string, string>>;
  readonly ownerTeam?: string;
  readonly public?: boolean;
  readonly after?: readonly unknown[];
  readonly cache?: ServiceSourceCacheSpec;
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

export interface ServiceAfterHookConfig {
  readonly kind: "pii";
  readonly mcpOnly?: boolean;
  readonly mcp_only?: boolean;
  readonly fields?: Readonly<Record<string, boolean>>;
  readonly service?: string;
  readonly onFailure?: "block" | "passthrough";
  readonly on_failure?: "block" | "passthrough";
}

export interface ServiceWebhookVerifyConfig {
  readonly authType?: string;
  readonly auth_type?: string;
  readonly authLocation?: string;
  readonly auth_location?: string;
  readonly authKeyName?: string;
  readonly auth_key_name?: string;
  readonly signatureHeader?: string;
  readonly signature_header?: string;
  readonly verificationHeaders?: readonly string[];
  readonly verification_headers?: readonly string[];
  readonly signaturePolicy?: Readonly<Record<string, unknown>>;
  readonly signature_policy?: Readonly<Record<string, unknown>>;
  readonly lifecycle?: Readonly<Record<string, unknown>>;
}

export interface ExecutionPolicyConfig {
  readonly public?: boolean;
  readonly rateLimit?: Readonly<Record<string, unknown>>;
  readonly rate_limit?: Readonly<Record<string, unknown>>;
  readonly retry?: Readonly<Record<string, unknown>>;
  readonly retryConfig?: Readonly<Record<string, unknown>>;
  readonly retry_config?: Readonly<Record<string, unknown>>;
  readonly timeoutMs?: number;
  readonly timeout_ms?: number;
  readonly pagination?: Readonly<Record<string, unknown>>;
  readonly baseUrl?: string;
  readonly baseURL?: string;
  readonly base_url?: string;
  readonly serverVariables?: Readonly<Record<string, string>>;
  readonly server_variables?: Readonly<Record<string, string>>;
  readonly eventExtractionPath?: string;
  readonly event_extraction_path?: string;
  readonly incomingWebhookConfig?: ServiceWebhookVerifyConfig;
  readonly incoming_webhook_config?: ServiceWebhookVerifyConfig;
  readonly afterHooks?: readonly ServiceAfterHookConfig[];
  readonly after_hooks?: readonly ServiceAfterHookConfig[];
  readonly reset?: boolean;
}

export interface ConnectionProfileConfig {
  readonly authType?: string;
  readonly auth_type?: string;
  readonly authName?: string;
  readonly auth_name?: string;
  readonly profileId?: string;
  readonly profile_id?: string;
  readonly public?: boolean;
  readonly reset?: boolean;
  readonly profile?: Readonly<Record<string, unknown>>;
  readonly [key: string]: unknown;
}

export interface ServiceVersionConfig {
  readonly version: string;
  readonly serviceVersionId?: string;
  readonly service_version_id?: string;
  readonly public?: boolean;
  readonly executionPolicy?: ExecutionPolicyConfig;
  readonly execution_policy?: ExecutionPolicyConfig;
  readonly connectionProfiles?: readonly ConnectionProfileConfig[];
  readonly connection_profiles?: readonly ConnectionProfileConfig[];
}

export type ServiceVersionEntry = string | ServiceVersionConfig;

export interface ServiceDeprecationConfig {
  readonly serviceId?: string;
  readonly service_id?: string;
  readonly version?: string;
  readonly deletionDate?: string;
  readonly deletion_date?: string;
  readonly effectiveAt?: string;
  readonly effective_at?: string;
  readonly reason?: string;
  readonly replacement?: string;
}

export interface ServiceEngineFrom {
  readonly engine: string;
  readonly kind?: never;
  readonly location?: never;
}

export type ServiceFromInput = ServiceSourceFromInput | ServiceEngineFrom;

export interface ServiceOptions {
  readonly serviceId?: string;
  readonly version?: string;
  readonly versions?: readonly ServiceVersionEntry[];
  readonly from?: ServiceFromInput;
  readonly auth?: AuthDeclaration | readonly TaggedAuthDeclaration[];
  readonly security?: readonly SecuritySchemeTuple[];
  readonly headers?: Readonly<Record<string, string>>;
  readonly cache?: ServiceSourceCacheSpec;
  readonly executionPolicy?: ExecutionPolicyConfig;
  readonly connectionProfiles?: readonly ConnectionProfileConfig[];
  readonly deprecations?: readonly ServiceDeprecationConfig[];
  readonly after?: () => void;
  readonly ownerTeam?: string;
  readonly team?: string;
  readonly public?: boolean;
  readonly description?: string;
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
  readonly version?: string;
  readonly auth?: UseServiceAuthSelector | AuthDeclaration | readonly TaggedAuthDeclaration[];
  readonly headers?: Readonly<Record<string, string>>;
  readonly policies?: readonly ServicePolicy[];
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
  readonly authPolicy?: LoweredServiceAuthPolicy;
  readonly defaultHeaders?: Readonly<Record<string, string>>;
  readonly dynamicHeaders?: Readonly<Record<string, string>>;
  readonly policies: readonly ServicePolicy[];
  readonly operationPolicies?: Readonly<Record<string, readonly ServicePolicy[]>>;
  /** Operation properties (e.g. billing.getInvoice) resolve lazily to callable NativeOperationHandle functions. */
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
export const SERVICE_REF_OWN_KEYS = new Set<string>([
  "kind",
  "ref",
  "version",
  "authPolicy",
  "defaultHeaders",
  "dynamicHeaders",
  "policies",
  "operationPolicies",
]);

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

// Supported API key transport placements enforced by auth.apiKey() fail-closed validation.
const AUTH_API_KEY_LOCATIONS = new Set<string>(["header", "query", "cookie"]);

// Validate optional or required builder options and reject non-plain values or conflicting explicit type overrides.
function validateAuthBuilderOptions(
  schemeType: TaggedAuthDeclaration["type"],
  options: unknown,
  requireOptions: boolean,
): Record<string, unknown> {
  // Parameterless schemes (bearer, basic, mtls) normalize omitted options to an empty object while required schemes fail closed.
  if (options === undefined) {
    // Reject omitted options on schemes that require transport, flow, or discovery configuration.
    if (requireOptions) {
      throw new Error(`auth.${schemeType}() requires an options object`);
    }
    return {};
  }
  // Reject null, primitives, arrays, and class instances so builders only accept declarative plain objects.
  if (!isPlainObject(options)) {
    throw new Error(`auth.${schemeType}() options must be a plain object`);
  }
  // Reject explicit type overrides that contradict the builder's fixed scheme discriminator.
  if (Object.prototype.hasOwnProperty.call(options, "type") && options.type !== undefined && options.type !== schemeType) {
    throw new Error(`auth.${schemeType}() cannot override type with "${String(options.type)}"`);
  }
  return options;
}

// Validate optional HTTP scheme hints on bearer/basic builders so contradictory schemes fail immediately.
function assertMatchingHttpScheme(schemeType: "bearer" | "basic", options: Record<string, unknown>): void {
  // Reject explicit scheme values that do not match the builder's HTTP auth scheme.
  if (options.scheme !== undefined && options.scheme !== schemeType) {
    throw new Error(`auth.${schemeType}() scheme must be "${schemeType}"`);
  }
}

// Check whether an OIDC options object supplies at least one non-empty discovery or issuer URL.
function hasOidcEndpointUrl(options: Record<string, unknown>): boolean {
  const candidates = [options.openIdConnectUrl, options.issuerUrl, options.discoveryUrl, options.url];
  return candidates.some((candidate) => isNonEmptyString(candidate));
}

// Build a frozen HTTP Bearer auth declaration with optional scheme name and bearerFormat metadata.
function buildBearerAuth(options?: BearerAuthOptions): BearerAuthDeclaration {
  const validated = validateAuthBuilderOptions("bearer", options, false);
  assertMatchingHttpScheme("bearer", validated);
  return Object.freeze({ ...validated, type: "bearer" }) as BearerAuthDeclaration;
}

// Build a frozen HTTP Basic auth declaration with optional scheme name and emptyPassword semantics.
function buildBasicAuth(options?: BasicAuthOptions): BasicAuthDeclaration {
  const validated = validateAuthBuilderOptions("basic", options, false);
  assertMatchingHttpScheme("basic", validated);
  return Object.freeze({ ...validated, type: "basic" }) as BasicAuthDeclaration;
}

// Build a frozen API key auth declaration, enforcing standard transport location and non-empty parameter name.
function buildApiKeyAuth(options: ApiKeyAuthOptions): ApiKeyAuthDeclaration {
  const validated = validateAuthBuilderOptions("apiKey", options, true);
  // Prefer OpenAPI `in` while remaining compatible with Fused's `location` alias.
  const loc = validated.in ?? validated.location;
  // Restrict API key transport strictly to header, query, or cookie placements.
  if (typeof loc !== "string" || !AUTH_API_KEY_LOCATIONS.has(loc)) {
    throw new Error('auth.apiKey() requires in: "header" | "query" | "cookie"');
  }
  // Prefer `paramName` while remaining compatible with `keyName`.
  const paramName = validated.paramName ?? validated.keyName;
  // Reject missing or blank parameter names that cannot bind credentials to requests.
  if (!isNonEmptyString(paramName)) {
    throw new Error("auth.apiKey() requires a non-empty paramName");
  }
  return Object.freeze({ ...validated, type: "apiKey" }) as ApiKeyAuthDeclaration;
}

// Build a frozen OAuth 2.0 auth declaration, requiring at least one declared grant flow.
function buildOAuth2Auth(options: OAuth2AuthOptions): OAuth2AuthDeclaration {
  const validated = validateAuthBuilderOptions("oauth2", options, true);
  // Reject omitted or empty flows maps so OAuth 2.0 declarations stay actionable.
  if (!isPlainObject(validated.flows) || Object.keys(validated.flows).length === 0) {
    throw new Error("auth.oauth2() requires at least one flow definition");
  }
  return Object.freeze({ ...validated, type: "oauth2" }) as OAuth2AuthDeclaration;
}

// Build a frozen OpenID Connect auth declaration, requiring at least one discovery or issuer URL.
function buildOidcAuth(options: OidcAuthOptions): OidcAuthDeclaration {
  const validated = validateAuthBuilderOptions("oidc", options, true);
  // Require at least one discovery or issuer URL so OIDC metadata resolution never silently produces an empty URL.
  if (!hasOidcEndpointUrl(validated)) {
    throw new Error("auth.oidc() requires one of openIdConnectUrl, issuerUrl, discoveryUrl, or url");
  }
  return Object.freeze({ ...validated, type: "oidc" }) as OidcAuthDeclaration;
}

// Build a frozen Mutual TLS (mTLS) auth declaration with optional scheme name.
function buildMtlsAuth(options?: MtlsAuthOptions): MtlsAuthDeclaration {
  const validated = validateAuthBuilderOptions("mtls", options, false);
  return Object.freeze({ ...validated, type: "mtls" }) as MtlsAuthDeclaration;
}

// Strongly-typed declarative auth scheme builders producing canonical TaggedAuthDeclaration descriptors.
export const auth: AuthBuilders = Object.freeze({
  bearer: buildBearerAuth,
  basic: buildBasicAuth,
  apiKey: buildApiKeyAuth,
  oauth2: buildOAuth2Auth,
  oidc: buildOidcAuth,
  mtls: buildMtlsAuth,
});

// Wire an optional host-backed operation dispatcher without introducing circular imports.
export function registerNativeOperationDispatcher(dispatcher: NativeOperationDispatcher | null): void {
  nativeOperationDispatcher = dispatcher;
}

// Check whether a value is an authentic native operation reference or callable handle produced by wrapServiceRef.
export function isNativeOperationRef(value: unknown): value is NativeOperationRef {
  // Accept both callable operation handles (typeof "function") and plain frozen refs branded by wrapServiceRef.
  return (typeof value === "object" || typeof value === "function") && value !== null && ISSUED_NATIVE_OPS.has(value);
}

// Check whether a value is a valid cache, retry, or timeout policy descriptor.
function isServicePolicy(value: unknown): value is ServicePolicy {
  // Reject non-objects and unsupported policy categories fail-closed.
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
    // Enforce at most one policy per category inside this .use(...) call while permitting outer layers to override defaults.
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
      throw new Error("Fused service operations cannot be invoked during service() setup");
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
      // Memoize per operation so billing.getInvoice.use(...) and clearedBy references share the exact same handle identity.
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
  readonly ownerTeam?: string;
  readonly public?: boolean;
  readonly afterHooks?: readonly unknown[];
  readonly cache?: ServiceSourceCacheSpec;
}

export interface ServiceDefinition<T> {
  readonly kind: "service";
  readonly name: string;
  readonly serviceId?: string;
  readonly version?: string;
  readonly versions?: readonly ServiceVersionEntry[];
  readonly ownerTeam?: string;
  readonly team?: string;
  readonly public?: boolean;
  readonly description?: string;
  readonly executionPolicy?: ExecutionPolicyConfig;
  readonly connectionProfiles?: readonly ConnectionProfileConfig[];
  readonly deprecations?: readonly ServiceDeprecationConfig[];
  readonly exports: T;
  readonly sources: readonly ServiceSourceHandle[];
  readonly services: readonly ServiceRef[];
  readonly policies: readonly ServicePolicy[];
}

export interface BuildContextState {
  readonly kind: "service";
  frozen: boolean;
  readonly disabledFeatures: ReadonlySet<string>;
  readonly policies: Map<string, ServicePolicy>;
  readonly policyCandidates: ServicePolicy[];
  readonly consumedPolicies: WeakSet<ServicePolicy>;
  readonly operationPolicies: Map<string, Map<string, ServicePolicy>>;
  readonly sources: Map<string, string>;
  readonly sourceHandles: Map<string, ServiceSourceHandle>;
  readonly services: ServiceRef[];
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

// Start a synchronous per-build registration context before running service() setup declarations.
export function beginBuildContext(
  kind: "service" = "service",
  disabledFeatures: readonly string[] = [],
): BuildContextState {
  // Overlapping build contexts would allow registrations from one service file to leak into another.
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

// Check whether an un-frozen build context is currently executing service() setup declarations.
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
    throw new Error(`${apiName} must be called inside service() setup`);
  }
  // Once sealed, late registrations could expand authority after planning.
  if (activeContext.frozen) {
    throw new Error(`${apiName} cannot be called after the build context is frozen`);
  }
  return activeContext;
}

// Reject phased authoring primitives when the caller or environment disables that feature gate.
export function assertFeatureEnabled(feature: string, phase: number, ctx: BuildContextState): void {
  // Explicit feature gates prevent disabled primitives from silently succeeding during planning.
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

// Enforce at most one policy per category inside a single service declaration layer.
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
  if (values === undefined) {
    return Object.freeze([]);
  }
  // Reject non-arrays so malformed options cannot be coerced silently.
  if (!Array.isArray(values)) {
    throw new Error("cache.clearedBy must be an array of non-empty strings or operation handles");
  }
  const out: string[] = [];
  for (const item of values) {
    // Extract the operation identifier when a branded useService operation handle (e.g. billing.createRefund) is passed.
    if (isNativeOperationRef(item)) {
      out.push(item.operation);
      continue;
    }
    assertNonEmptyString(item, "cache.clearedBy");
    out.push(item);
  }
  return Object.freeze(out);
}

// Restrict cache partitioning to documented isolation scopes across authoring and runtime validation.
export function validateCacheScope(scope: unknown): "global" | "user" | "tenant" {
  // Unknown or non-string scopes cannot safely partition cached provider responses.
  if (scope !== "global" && scope !== "user" && scope !== "tenant") {
    throw new Error("cache scope must be global, user, or tenant");
  }
  return scope;
}

// Enforce finite, bounded retry attempt counts across authoring and runtime validation.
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

// Promote policies not claimed by any useService or operation layer into the service-level policy map.
export function materializeGlobalPolicies(ctx: BuildContextState): void {
  // Drain candidates so repeated materialization calls stay idempotent without reporting phantom duplicates.
  const pending = ctx.policyCandidates.splice(0);
  for (const policy of pending) {
    // Skip policies already attached to at least one useService or operation layer.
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
    // Reject non-policy elements early so malformed arrays never silently drop policies.
    if (!isServicePolicy(policy)) {
      throw new Error("Invalid policy passed to useService policies");
    }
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
  const hasExplicit =
    Object.prototype.hasOwnProperty.call(raw, "kind") || Object.prototype.hasOwnProperty.call(raw, "location");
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
      Object.freeze({
        kind: key as ServiceSourceKind,
        location: assertNonEmptyString(raw[key], `defineServiceSource from.${key}`),
      }),
    );
  return { kind, location, attach: Object.freeze(attach) };
}

// Build a canonical conflict fingerprint over the primary origin, attachments, and metadata options.
function serviceSourceFingerprint(handle: ServiceSourceHandle): string {
  const attached = (handle.attach ?? []).map((surface) => `+${surface.kind}:${surface.location}`).join("");
  const meta = JSON.stringify({
    ownerTeam: handle.ownerTeam ?? null,
    public: handle.public ?? null,
    defaultHeaders: handle.defaultHeaders ?? null,
    authPolicy: handle.authPolicy ?? null,
    afterHooks: handle.afterHooks ?? null,
    cache: handle.cache ?? null,
  });
  return `${handle.from.kind}:${handle.from.location}${attached}|${meta}`;
}

// Return every protocol a normalized source uses (primary first) so feature gates cover attachments too.
export function serviceSourceKinds(from: NormalizedServiceSourceFrom): ServiceSourceKind[] {
  return [from.kind, ...(from.attach ?? []).map((surface) => surface.kind)];
}

// Spread-ready `{ attach }` field that is omitted entirely for single-surface sources to keep metadata canonical.
export function serviceSourceAttachField(
  from: NormalizedServiceSourceFrom,
): { attach?: readonly Readonly<ServiceSourceFrom>[] } {
  // Emit attach only when multi-surface attachments are present.
  return from.attach && from.attach.length > 0 ? { attach: from.attach } : {};
}

// Validate an optional boolean visibility flag without admitting truthy or string coercions.
function validateOptionalBoolean(value: unknown, label: string): boolean | undefined {
  // Omitted flags leave default Registry/workspace visibility semantics intact.
  if (value === undefined) {
    return undefined;
  }
  // Reject non-boolean values fail-closed so typos never toggle public visibility silently.
  if (typeof value !== "boolean") {
    throw new Error(`${label} must be a boolean`);
  }
  return value;
}

// Validate optional post-call after hook descriptors on defineServiceSource without pulling Manifest v2 hooks.
function validateServiceSourceAfterHooks(rawAfter: unknown): readonly unknown[] | undefined {
  // Omitted after lists attach no post-call hooks.
  if (rawAfter === undefined) {
    return undefined;
  }
  // Require a static array of plain hook descriptors (such as usePii(...) metadata objects).
  if (!Array.isArray(rawAfter)) {
    throw new Error("defineServiceSource after must be an array of hook descriptors");
  }
  for (const item of rawAfter) {
    // Reject primitives, null, or functions so after hooks remain declarative metadata.
    if (!isPlainObject(item)) {
      throw new Error("defineServiceSource after entries must be plain hook descriptor objects");
    }
  }
  // Omit afterHooks when empty so source handles remain canonical.
  return rawAfter.length > 0 ? Object.freeze([...rawAfter]) : undefined;
}

// Validate an optional static cache descriptor on defineServiceSource matching CLI literal rules.
function validateServiceSourceCache(rawCache: unknown): ServiceSourceCacheSpec | undefined {
  // Omitted cache leaves service caching disabled by default.
  if (rawCache === undefined) {
    return undefined;
  }
  // Accept explicit boolean toggles directly.
  if (typeof rawCache === "boolean") {
    return rawCache;
  }
  // Validate numeric and string duration shorthand against the shared cache TTL ceiling.
  if (typeof rawCache === "number" || typeof rawCache === "string") {
    parseDurationMs(rawCache, MAX_CACHE_TTL_MS, "defineServiceSource cache");
    return rawCache;
  }
  // Accept non-empty plain objects (such as CachePolicy or operation cache maps) while rejecting empty {}.
  if (isPlainObject(rawCache) && Object.keys(rawCache).length > 0) {
    return Object.freeze({ ...rawCache });
  }
  throw new Error("defineServiceSource cache must be a boolean, valid duration, or non-empty config object");
}

// Validate optional static headers on defineServiceSource and reject templated or smuggling headers.
function validateServiceSourceHeaders(
  rawHeaders: Readonly<Record<string, string>> | undefined,
): Readonly<Record<string, string>> | undefined {
  // Omitted headers impose no default static headers on the imported contract.
  if (rawHeaders === undefined) {
    return undefined;
  }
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

// Validate optional static and templated headers on useService(), partitioning them deterministically.
function validateUseServiceHeaders(rawHeaders: Readonly<Record<string, string>> | undefined): {
  defaultHeaders?: Readonly<Record<string, string>>;
  dynamicHeaders?: Readonly<Record<string, string>>;
} {
  // Omitted headers impose no extra static or dynamic headers on the service binding.
  if (rawHeaders === undefined) {
    return {};
  }
  // Require a plain string-valued header map before applying RFC and smuggling checks.
  if (!isPlainObject(rawHeaders) || Object.values(rawHeaders).some((v) => typeof v !== "string")) {
    throw new Error("useService headers must be a plain string map");
  }
  const split = splitAndValidateHeaders(rawHeaders as Record<string, string>);
  // Fail closed on the first invalid, protected, disallowed-template, or secret-literal header.
  if (split.errors.length > 0) {
    throw new Error(split.errors[0].message);
  }
  const out: { defaultHeaders?: Readonly<Record<string, string>>; dynamicHeaders?: Readonly<Record<string, string>> } = {};
  // Attach defaultHeaders only when non-empty to keep ServiceRef metadata minimal.
  if (Object.keys(split.defaultHeaders).length > 0) {
    out.defaultHeaders = Object.freeze({ ...split.defaultHeaders });
  }
  // Attach dynamicHeaders only when validated ${bucket.*}/${resource.*} templates are present.
  if (Object.keys(split.dynamicHeaders).length > 0) {
    out.dynamicHeaders = Object.freeze({ ...split.dynamicHeaders });
  }
  return out;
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

// Build a canonical frozen ServiceSourceHandle omitting unset optional fields.
function buildServiceSourceHandle(
  name: string,
  normalized: NormalizedServiceSourceFrom,
  authPolicy: LoweredAuthPolicy | undefined,
  defaultHeaders: Readonly<Record<string, string>> | undefined,
  ownerTeam: string | undefined,
  isPublic: boolean | undefined,
  afterHooks: readonly unknown[] | undefined,
  cacheSpec: ServiceSourceCacheSpec | undefined,
): ServiceSourceHandle {
  const handle: Record<string, unknown> = {
    kind: "service_source",
    name,
    from: Object.freeze({ kind: normalized.kind, location: normalized.location }),
    ...serviceSourceAttachField(normalized),
  };
  // Attach optional properties only when populated so serialized handles stay canonical without undefined keys.
  if (authPolicy !== undefined) handle.authPolicy = authPolicy;
  if (defaultHeaders !== undefined) handle.defaultHeaders = defaultHeaders;
  if (ownerTeam !== undefined) handle.ownerTeam = ownerTeam;
  if (isPublic !== undefined) handle.public = isPublic;
  if (afterHooks !== undefined) handle.afterHooks = afterHooks;
  if (cacheSpec !== undefined) handle.cache = cacheSpec;
  return Object.freeze(handle as unknown as ServiceSourceHandle);
}

// Register an external service source definition at module top level or inside an active service() setup context.
export function defineServiceSource(name: string, spec: ServiceSourceSpec): ServiceSourceHandle {
  const ctx = peekBuildContext();
  assertNonEmptyString(name, "defineServiceSource name");
  // Every source requires a concrete machine-readable origin object regardless of call site.
  if (!isPlainObject(spec) || !isPlainObject(spec.from)) {
    throw new Error("defineServiceSource requires a plain spec with from");
  }
  const normalized = normalizeServiceSourceFrom(spec.from);
  // Enforce environment feature gates (primary and every attachment) only when bound to an active build context.
  if (ctx) {
    serviceSourceKinds(normalized).forEach((sourceKind) => assertFeatureEnabled(sourceKind, 2, ctx));
  }
  // Lower optional auth + security tuples into canonical Registry auth configs when provided.
  const authPolicy = spec.auth !== undefined ? lowerServiceSourceAuth(spec.auth, spec.security) : undefined;
  const defaultHeaders = validateServiceSourceHeaders(spec.headers);
  const ownerTeam = validateOwnerTeam(spec.ownerTeam);
  const isPublic = validateOptionalBoolean(spec.public, "defineServiceSource public");
  const afterHooks = validateServiceSourceAfterHooks(spec.after);
  const cacheSpec = validateServiceSourceCache(spec.cache);
  const handle = buildServiceSourceHandle(name, normalized, authPolicy, defaultHeaders, ownerTeam, isPublic, afterHooks, cacheSpec);
  // Record and deduplicate the source only when declared inside an active service() setup context.
  if (ctx) {
    recordContextServiceSource(ctx, name, serviceSourceFingerprint(handle), handle);
  }
  return handle;
}

// Build a canonical frozen ServiceRef base object omitting unset optional properties.
function buildServiceRefBase(
  ref: string,
  version: string | undefined,
  authPolicy: LoweredServiceAuthPolicy | undefined,
  headers: { defaultHeaders?: Readonly<Record<string, string>>; dynamicHeaders?: Readonly<Record<string, string>> },
  policies: readonly ServicePolicy[],
): ServiceRef {
  const base: Record<string, unknown> = {
    kind: "service_ref",
    ref,
    policies,
  };
  // Include optional version, auth, and header layers only when defined so metadata stays canonical.
  if (version !== undefined) base.version = version;
  if (authPolicy !== undefined) base.authPolicy = authPolicy;
  if (headers.defaultHeaders !== undefined) base.defaultHeaders = headers.defaultHeaders;
  if (headers.dynamicHeaders !== undefined) base.dynamicHeaders = headers.dynamicHeaders;
  return Object.freeze(base as unknown as ServiceRef);
}

// Bind a service dependency reference inside the active service() setup context.
export function useService(ref: string | ServiceRef, opts: UseServiceOptions = {}): ServiceRef {
  const ctx = requireBuildContext("useService");
  // Accept either a raw ref string ("@acme/billing@1.0.0") or a parent ServiceRef handle.
  const rawTarget = typeof ref === "string" ? ref : ref?.ref;
  assertNonEmptyString(rawTarget, "useService ref");
  const parsed = resolveServiceRefWith(rawTarget, opts, (_kind, message) => {
    throw new Error(message);
  })!;
  // Validate optional useService auth selector or full auth declaration fail-closed.
  const authPolicy = opts.auth !== undefined ? lowerUseServiceAuth(opts.auth) : undefined;
  const headers = validateUseServiceHeaders(opts.headers);
  // Inherit version defaults from a parent ServiceRef handle when not overridden by inline or explicit options.
  const version = parsed.version ?? (typeof ref === "object" ? ref?.version : undefined);
  const policies = validateLayerPolicies(opts.policies, ctx);
  const serviceLocalId = `svc_${ctx.services.length + 1}`;
  const opPoliciesByName = new Map<string, Map<string, ServicePolicy>>();
  const handle = wrapServiceRef(
    buildServiceRefBase(parsed.ref, version, authPolicy, headers, policies),
    ctx,
    serviceLocalId,
    opPoliciesByName,
  );
  ctx.services.push(handle);
  return handle;
}

// Resolve and validate optional team ownership fields on service() options, rejecting ownerTeam vs team conflicts.
function resolveServiceOwnerTeam(opts: ServiceOptions): { ownerTeam?: string; team?: string } {
  const ownerTeam = validateOwnerTeam(opts.ownerTeam);
  const team = validateOwnerTeam(opts.team);
  // Reject contradictory team identifiers when both ownerTeam and legacy team options are provided.
  if (ownerTeam !== undefined && team !== undefined && ownerTeam !== team) {
    throw new Error(`service opts.ownerTeam "${ownerTeam}" conflicts with opts.team "${team}"`);
  }
  return { ownerTeam: ownerTeam ?? team, team };
}

// Validate optional string metadata fields on service() options without allowing blank values.
function validateOptionalNonEmptyString(value: unknown, label: string): string | undefined {
  // Omitted optional metadata fields stay undefined on the frozen definition.
  if (value === undefined) {
    return undefined;
  }
  return assertNonEmptyString(value, label);
}

// Attach optional declarative workspace fields onto a ServiceDefinition envelope only when provided.
function attachDeclarativeServiceOptions(def: Record<string, unknown>, opts: ServiceOptions): void {
  // Copy optional declarative workspace fields verbatim onto the frozen definition when authored.
  if (opts.serviceId !== undefined) def.serviceId = opts.serviceId;
  if (opts.version !== undefined) def.version = opts.version;
  if (opts.versions !== undefined) def.versions = Object.freeze([...opts.versions]);
  if (opts.executionPolicy !== undefined) def.executionPolicy = Object.freeze({ ...opts.executionPolicy });
  if (opts.connectionProfiles !== undefined) def.connectionProfiles = Object.freeze([...opts.connectionProfiles]);
  if (opts.deprecations !== undefined) def.deprecations = Object.freeze([...opts.deprecations]);
}

// Validate service() options and assemble the immutable ServiceDefinition envelope.
function buildServiceDefinition<T>(
  name: string,
  opts: ServiceOptions,
  exportsObj: T,
  ctx: BuildContextState,
  owner: { ownerTeam?: string; team?: string },
  isPublic: boolean | undefined,
): ServiceDefinition<T> {
  const def: Record<string, unknown> = {
    kind: "service",
    name,
    exports: exportsObj,
    sources: Object.freeze([...ctx.sourceHandles.values()]),
    services: Object.freeze([...ctx.services]),
    policies: Object.freeze([...ctx.policies.values()]),
  };
  attachDeclarativeServiceOptions(def, opts);
  // Include optional ownership, visibility, and description fields only when authored.
  if (owner.ownerTeam !== undefined) def.ownerTeam = owner.ownerTeam;
  if (owner.team !== undefined) def.team = owner.team;
  if (isPublic !== undefined) def.public = isPublic;
  if (opts.description !== undefined) def.description = opts.description;
  return Object.freeze(def as unknown as ServiceDefinition<T>);
}

// Author a reusable Fused service definition with synchronous context isolation, ownership validation, and freezing.
export function service<T = undefined>(name: string, opts: ServiceOptions = {}, setup?: () => T): ServiceDefinition<T> {
  assertNonEmptyString(name, "service name");
  // Service options must be a plain object literal even when version or from are omitted.
  if (!isPlainObject(opts)) {
    throw new Error("service requires an options object");
  }
  validateOptionalNonEmptyString(opts.version, "service opts.version");
  validateOptionalNonEmptyString(opts.serviceId, "service opts.serviceId");
  const owner = resolveServiceOwnerTeam(opts);
  const isPublic = validateOptionalBoolean(opts.public, "service opts.public");
  // Allow optional setup() matching 2-arg service(slug, opts) declarations while rejecting non-function arguments.
  if (setup !== undefined && typeof setup !== "function") {
    throw new Error("service requires a setup function");
  }
  const ctx = beginBuildContext("service");
  let exportsObj: T = undefined as T;
  try {
    // Execute optional setup callback synchronously while the service build context is active.
    if (setup) {
      exportsObj = setup();
    }
  } finally {
    freezeBuildContext();
  }
  // Materialize after freezing so setup errors are never masked by deferred duplicate top-level policy checks.
  materializeGlobalPolicies(ctx);
  return buildServiceDefinition(name, opts, exportsObj, ctx, owner, isPublic);
}
