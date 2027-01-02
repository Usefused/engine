import { validateAllowOperationList, validateBaseCatalogTarget, validateFlatOperation } from './catalog-target.js';
import type {
  CallOptions,
  CatalogEventDescriptor,
  CatalogOperationDescriptor,
  CatalogResponse,
  ConnectStartRequest,
  ConnectStartResponse,
  ConnectStatusRequest,
  ConnectStatusResponse,
  CreateSubstituteTokenRequest,
  CreateSubstituteTokenResponse,
  ExecutionActionRequired,
  ExecutionErrorDetail,
  ExecutionGetOptions,
  ExecutionReceipt,
  ExecutionRerunOptions,
  FusedAuthProvider,
  FusedCatalog,
  FusedClient,
  FusedRuntimeOptions,
  JsonSchema,
  MintedToken,
  MintTokenRequest,
  NackEventOptions,
  RuntimePaginationOptions,
  RuntimeRequestOptions,
  RuntimeSelector,
  RuntimeTransport,
  StreamDeliverPolicy,
  StreamEvent,
  StreamEventsOptions,
  SubstituteTokenBinding,
} from './runtime-types.js';
import {
  awsWebIdentity,
  bindAuthProvider,
  cliDevAuth,
  custom,
  gcpMetadata,
  githubActions,
  k8sServiceAccount,
  oidc,
  type AuthRuntimeBindings,
  type BoundAuthSession,
} from './oidc.js';

export { awsWebIdentity, cliDevAuth, custom, gcpMetadata, githubActions, k8sServiceAccount, oidc };

export type {
  ActionRequiredExecutionReceipt,
  ActorTokenSource,
  AwsWebIdentityOptions,
  CallOptions,
  CatalogEventDescriptor,
  CatalogOperationDescriptor,
  CatalogResponse,
  CliDevAuthOptions,
  CompletedExecutionReceipt,
  ConnectStartRequest,
  ConnectStartResponse,
  ConnectStatusRequest,
  ConnectStatusResponse,
  CreateSubstituteTokenRequest,
  CreateSubstituteTokenResponse,
  ExchangeTokenBinding,
  ExecutionActionRequired,
  ExecutionErrorDetail,
  ExecutionGetOptions,
  ExecutionReceipt,
  ExecutionReceiptBase,
  ExecutionRerunOptions,
  ExecutionStatus,
  FailedExecutionReceipt,
  FusedAllowOperation,
  FusedAuthClient,
  FusedAuthProvider,
  FusedCallArgs,
  FusedCatalog,
  FusedCatalogEntry,
  FusedClient,
  FusedConnectClient,
  FusedDynamicOperationName,
  FusedExecutionsClient,
  FusedOperationInput,
  FusedOperationName,
  FusedOperationOutput,
  FusedRuntimeOptions,
  FusedTokensClient,
  GcpMetadataOptions,
  GitHubActionsOptions,
  IdempotencyMode,
  IsDynamicFusedCatalog,
  IsOptionalFusedInput,
  JsonSchema,
  K8sServiceAccountOptions,
  MintedToken,
  MintTokenRequest,
  NackEventOptions,
  OidcAssertionContext,
  OidcAssertionProvider,
  OidcNarrowOptions,
  OidcOptions,
  PendingExecutionReceipt,
  RuntimePaginationOptions,
  RuntimeRequestOptions,
  RuntimeSelector,
  RuntimeTransport,
  StreamDeliverPolicy,
  StreamEvent,
  StreamEventsOptions,
  SubstituteTokenBinding,
} from './runtime-types.js';

const DEFAULT_TIMEOUT_MS = 30_000;
const MAX_TIMEOUT_MS = 600_000;
const DEFAULT_MAX_RESPONSE_BYTES = 4 * 1024 * 1024;
const MAX_RESPONSE_BYTES_LIMIT = 64 * 1024 * 1024;
const MAX_INPUT_BYTES = 1024 * 1024;
const MAX_ERROR_BODY_BYTES = 64 * 1024;
const MAX_WAIT_SECONDS = 30;
const MAX_TOKEN_BYTES = 8192;
const MAX_OPERATION_LENGTH = 512;
const MAX_SELECTOR_LENGTH = 512;
const MAX_RETURN_URL_LENGTH = 2048;
const MAX_ERROR_MESSAGE_LENGTH = 512;
const MAX_CONNECT_SCOPES = 128;
const MAX_RESOURCE_INPUT_ENTRIES = 64;
const MAX_IDEMPOTENCY_KEY_LENGTH = 256;
const MAX_EXECUTION_ID_LENGTH = 128;
const MAX_SUBSTITUTE_NAME_LENGTH = 256;
const MAX_TIMESTAMP_LENGTH = 64;
const MAX_GRANT_ENTRIES = 1000;
const MAX_BINDINGS = 256;
const MAX_INT32 = 2_147_483_647;
const MAX_EVENT_CONSUMER_LENGTH = 64;
const MIN_EVENT_ACK_WAIT_MS = 5_000;
const MAX_EVENT_ACK_WAIT_MS = 300_000;
const MAX_EVENT_NACK_DELAY_MS = 300_000;
const MAX_EVENT_ACK_TOKEN_LENGTH = 4096;

const SAFE_ERROR_CODE_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$/;
const SAFE_EXECUTION_ID_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$/;
const SAFE_EVENT_CONSUMER_PATTERN = /^[a-zA-Z0-9_-]{1,64}$/;
const IPV4_LOOPBACK_PATTERN = /^127\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/;
const RFC3339_TIMESTAMP_PATTERN = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;
const ALLOWED_TRANSPORTS: ReadonlySet<string> = new Set<RuntimeTransport>(['runtime', 'mcp', 'webhooks']);

const UTF8_ENCODER = new TextEncoder();

/** Construction arguments for a sanitized Fused runtime error. */
export interface FusedRuntimeErrorOptions {
  readonly code: string;
  readonly status: number;
  readonly retryable: boolean;
  readonly executionId?: string;
  readonly readHandle?: string;
  readonly actionRequired?: ExecutionActionRequired;
}

/**
 * Typed error raised by the Fused HTTP runtime client.
 *
 * Intentionally carries only bounded, sanitized codes, status metadata, and
 * structured remediation actions so bearer tokens, allowlists, and raw upstream
 * provider payloads never leak into caller logs, exceptions, or telemetry.
 */
export class FusedRuntimeError extends Error {
  public readonly code: string;
  public readonly status: number;
  public readonly retryable: boolean;
  public readonly executionId?: string;
  public readonly readHandle?: string;
  public readonly actionRequired?: ExecutionActionRequired;

  /** Create a sanitized runtime error whose message never contains remote diagnostic text. */
  constructor(options: FusedRuntimeErrorOptions) {
    // Keep the error message restricted to the bounded code so upstream diagnostics remain private.
    const safeCode = sanitizeErrorCode(options.code, 'RUNTIME_ERROR');
    super(safeCode);
    this.name = 'FusedRuntimeError';
    this.code = safeCode;
    this.status = options.status;
    this.retryable = options.retryable;
    // Preserve execution lineage only when the identifier matches a bounded safe shape.
    if (options.executionId !== undefined && SAFE_EXECUTION_ID_PATTERN.test(options.executionId)) {
      this.executionId = options.executionId;
    }
    // Preserve caller-held read handles only when bounded printable ASCII so callers can rerun after OAuth completion.
    if (
      typeof options.readHandle === 'string' &&
      options.readHandle.length > 0 &&
      options.readHandle.length <= MAX_IDEMPOTENCY_KEY_LENGTH &&
      !/[^\x21-\x7e]/.test(options.readHandle)
    ) {
      this.readHandle = options.readHandle;
    }
    // Attach structured remediation details (such as an in-band OAuth authorizeUrl) when present on action_required receipts.
    if (options.actionRequired !== undefined) {
      this.actionRequired = options.actionRequired;
    }
  }
}

interface InternalRuntimeConfig {
  readonly origin: string;
  readonly token?: string;
  readonly auth?: BoundAuthSession;
  readonly authProviderRef?: FusedAuthProvider;
  readonly authBindings: AuthRuntimeBindings;
  readonly timeoutMs: number;
  readonly maxResponseBytes: number;
  readonly fetchImpl: typeof fetch;
}

interface JsonRequestSpec {
  readonly method: 'GET' | 'POST';
  readonly path: string;
  readonly body?: string;
  readonly headers?: Readonly<Record<string, string>>;
  readonly requestOptions?: RuntimeRequestOptions;
}

interface JsonResponseEnvelope {
  readonly status: number;
  readonly payload: Record<string, unknown>;
}

/** Verify whether a canonical URL hostname is an explicit IPv4 `127.x.x.x` or IPv6 `::1` loopback IP. */
function isLoopbackIp(hostname: string): boolean {
  // Strip RFC 3986 IPv6 brackets emitted by WHATWG URL.hostname before checking literal loopback forms.
  const host = hostname.replace(/^\[|\]$/g, '');
  // Explicit IPv6 loopback is permitted for local plaintext Engine testing.
  if (host === '::1') {
    return true;
  }
  const match = IPV4_LOOPBACK_PATTERN.exec(host);
  // Any non-matching hostname (including "localhost" or "127.evil.example") fails closed.
  if (!match) {
    return false;
  }
  // Confirm every remaining IPv4 octet falls within 0..255 with canonical decimal representation.
  for (let index = 1; index <= 3; index++) {
    const raw = match[index]!;
    // Reject non-canonical leading zeros to prevent ambiguous host representations.
    if (raw.length > 1 && raw.startsWith('0')) {
      return false;
    }
    const octet = Number(raw);
    // Each dotted-decimal octet must stay strictly inside the 8-bit IPv4 range.
    if (!Number.isInteger(octet) || octet < 0 || octet > 255) {
      return false;
    }
  }
  return true;
}

/**
 * Validate and normalize a Fused Engine HTTP(S) origin using pure Web URL parsing.
 *
 * Enforces HTTPS everywhere except explicit loopback IPs (`127.x.x.x` and `::1`),
 * while rejecting embedded credentials, query parameters, fragments, and non-root paths.
 */
export function validateEngineOrigin(value: string): string {
  // Reject non-string values, whitespace, control chars, backslashes, queries, fragments, and `@` credential markers before parsing.
  if (typeof value !== 'string' || !value || value.trim() !== value || /[\x00-\x20\x7f\\?#@]/.test(value)) {
    throw new Error('Invalid Fused Engine origin');
  }
  const schemeSep = value.indexOf('://');
  // Require an explicit scheme authority separator so path checks run on the unnormalized raw input.
  if (schemeSep === -1) {
    throw new Error('Invalid Fused Engine origin');
  }
  const afterScheme = value.slice(schemeSep + 3);
  const firstSlash = afterScheme.indexOf('/');
  // Reject any path segment (including `/foo/..`, `/./`, or `//`) before URL normalization can collapse it to `/`.
  if (firstSlash !== -1 && firstSlash !== afterScheme.length - 1) {
    throw new Error('Invalid Fused Engine origin');
  }
  let parsed: URL;
  // Normalize parse errors to a fixed message so malformed inputs never echo accidental secrets.
  try {
    parsed = new URL(value);
  } catch {
    throw new Error('Invalid Fused Engine origin');
  }
  // Only credential-free root origins can identify a Fused Engine HTTP endpoint.
  if (parsed.username || parsed.password || parsed.search || parsed.hash || (parsed.pathname !== '' && parsed.pathname !== '/')) {
    throw new Error('Invalid Fused Engine origin');
  }
  const isHttps = parsed.protocol === 'https:';
  const isHttp = parsed.protocol === 'http:';
  // Restrict the HTTP client strictly to http: and https: schemes.
  if (!isHttps && !isHttp) {
    throw new Error('Invalid Fused Engine origin');
  }
  // Plaintext HTTP is confined to explicit loopback IP literals so bearer tokens never traverse remote links unencrypted.
  if (!isHttps && !isLoopbackIp(parsed.hostname)) {
    throw new Error('Fused Engine requires HTTPS; plaintext HTTP is restricted to loopback IPs');
  }
  // Fail closed if the URL API produces an opaque or missing origin.
  if (!parsed.origin || parsed.origin === 'null') {
    throw new Error('Invalid Fused Engine origin');
  }
  return parsed.origin;
}

/** Validate that a bearer Execution Token is bounded printable ASCII suitable for an HTTP header. */
function validateToken(token: string): string {
  // Reject empty, oversized, or header-breaking tokens without echoing the token value.
  if (typeof token !== 'string' || !token || token.length > MAX_TOKEN_BYTES || /[^\x21-\x7e]/.test(token)) {
    throw new Error('A valid Fused execution token is required');
  }
  return token;
}

/** Validate a request timeout in milliseconds against safe positive bounds. */
function validateTimeoutMs(timeoutMs: number | undefined, fallback: number): number {
  // Preserve the configured default when a per-request override is omitted.
  if (timeoutMs === undefined) {
    return fallback;
  }
  // Prevent zero, negative, NaN, or unbounded deadlines from disabling timeout protection.
  if (!Number.isSafeInteger(timeoutMs) || timeoutMs < 1 || timeoutMs > MAX_TIMEOUT_MS) {
    throw new Error('Invalid Fused timeout');
  }
  return timeoutMs;
}

/** Validate the maximum response payload size bound in bytes. */
function validateMaxResponseBytes(limit: number | undefined): number {
  // Apply the conservative default ceiling when the caller does not override it.
  if (limit === undefined) {
    return DEFAULT_MAX_RESPONSE_BYTES;
  }
  // Reject non-positive or excessive memory bounds before allocating stream buffers.
  if (!Number.isSafeInteger(limit) || limit < 1 || limit > MAX_RESPONSE_BYTES_LIMIT) {
    throw new Error('Invalid Fused response limit');
  }
  return limit;
}

/** Validate a non-empty printable-ASCII HTTP header token (rejecting whitespace, control chars, and non-ASCII). */
function validateHeaderToken(value: unknown, maxLength: number, label: string): string {
  // Reject non-ASCII or control characters locally so Fetch never raises a ByteString TypeError.
  if (typeof value !== 'string' || !value || value.length > maxLength || /[^\x21-\x7e]/.test(value)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Validate a non-empty bounded string identifier, rejecting control characters and optional whitespace. */
function validateBoundedString(value: unknown, maxLength: number, label: string, forbidWhitespace: boolean): string {
  // Require a non-empty string within the declared ceiling.
  if (typeof value !== 'string' || !value || value.length > maxLength) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const forbidden = forbidWhitespace ? /[\x00-\x20\x7f]/ : /[\x00-\x1f\x7f]/;
  // Control characters (and spaces for strict identifiers) cannot safely cross wire or header boundaries.
  if (forbidden.test(value)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  // Disallow whitespace-only labels even when inner spaces are permitted.
  if (!forbidWhitespace && value.trim().length === 0) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Validate a positive 32-bit integer control such as TTL seconds or rate/concurrency ceilings. */
function validatePositiveInt32(value: number, label: string): number {
  // Reject zero, negative, fractional, or out-of-range integers before hitting Engine.
  if (!Number.isSafeInteger(value) || value < 1 || value > MAX_INT32) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Resolve and validate the `Idempotency-Key` header value for an execution or rerun call. */
function resolveIdempotencyKey(options?: { idempotency?: boolean; idempotencyKey?: string }): string | undefined {
  // Explicit opt-out omits the header, while a simultaneous explicit key is rejected as contradictory.
  if (options?.idempotency === false) {
    // Reject callers that disable idempotency yet also pass an idempotencyKey so intent never silently drops.
    if (options.idempotencyKey !== undefined) {
      throw new Error('Cannot specify idempotencyKey when idempotency is disabled');
    }
    return undefined;
  }
  // Caller-supplied keys must be bounded printable ASCII suitable for the Idempotency-Key HTTP header.
  if (options?.idempotencyKey !== undefined) {
    return validateHeaderToken(options.idempotencyKey, MAX_IDEMPOTENCY_KEY_LENGTH, 'idempotency key');
  }
  // Auto-generate a unique key per invocation using the standard Web Crypto API.
  if (typeof globalThis.crypto?.randomUUID !== 'function') {
    throw new Error('Web Crypto randomUUID is unavailable; provide an explicit idempotencyKey');
  }
  return globalThis.crypto.randomUUID();
}

/** Build the RFC 7240 `Prefer` header when async execution or a bounded wait budget is requested. */
function buildPreferHeader(options?: { async?: boolean; waitSeconds?: number }): string | undefined {
  const parts: string[] = [];
  // Request an asynchronous durable receipt when the caller opts into non-blocking dispatch.
  if (options?.async === true) {
    parts.push('respond-async');
  }
  // Enforce Engine's 0..30 second bounded wait window locally before transmitting the request.
  if (options?.waitSeconds !== undefined) {
    // Reject negative, fractional, or out-of-range wait budgets before hitting Engine.
    if (!Number.isSafeInteger(options.waitSeconds) || options.waitSeconds < 0 || options.waitSeconds > MAX_WAIT_SECONDS) {
      throw new Error('Invalid Fused waitSeconds');
    }
    parts.push(`wait=${options.waitSeconds}`);
  }
  // Omit the header entirely when standard synchronous behavior is desired.
  return parts.length > 0 ? parts.join(', ') : undefined;
}

/** Convert caller camelCase selectors into Engine's bounded snake_case selector wire object. */
function serializeSelector(selector: RuntimeSelector | undefined): Record<string, string> | undefined {
  // Omit the selector object when the caller leaves Engine routing defaults intact.
  if (selector === undefined) {
    return undefined;
  }
  // Reject null, primitives, and arrays cleanly instead of raising a runtime TypeError.
  if (!selector || typeof selector !== 'object' || Array.isArray(selector)) {
    throw new Error('Invalid Fused selector');
  }
  const mapping: ReadonlyArray<readonly [keyof RuntimeSelector, string, number]> = [
    ['endUserRef', 'end_user_ref', MAX_SELECTOR_LENGTH],
    ['authType', 'auth_type', MAX_SELECTOR_LENGTH],
    ['authName', 'auth_name', MAX_SELECTOR_LENGTH],
    ['resourceId', 'resource_id', MAX_SELECTOR_LENGTH],
    ['environment', 'environment', MAX_SELECTOR_LENGTH],
    ['returnUrl', 'return_url', MAX_RETURN_URL_LENGTH],
  ];
  const wire: Record<string, string> = {};
  for (const [camelKey, wireKey, maxLength] of mapping) {
    const value = selector[camelKey];
    // Validate each present selector field while ignoring undefined keys.
    if (value !== undefined) {
      wire[wireKey] = validateBoundedString(value, maxLength, 'selector', false);
    }
  }
  // Omit empty selector objects so Engine treats the call as using default token bindings.
  return Object.keys(wire).length > 0 ? wire : undefined;
}

/** Convert caller pagination options into Engine's bounded snake_case pagination object. */
function serializePagination(pagination: RuntimePaginationOptions | undefined): { max_pages: number } | undefined {
  // Omit pagination when unspecified so Engine applies the service's compiled defaults.
  if (pagination === undefined) {
    return undefined;
  }
  // Reject null, primitives, and arrays cleanly instead of raising a runtime TypeError.
  if (!pagination || typeof pagination !== 'object' || Array.isArray(pagination)) {
    throw new Error('Invalid Fused pagination bound');
  }
  const pages = pagination.maxPages;
  // Keep pagination bounds within a positive 32-bit unsigned integer matching Engine limits.
  if (!Number.isSafeInteger(pages) || pages < 1 || pages > 0xffffffff) {
    throw new Error('Invalid Fused pagination bound');
  }
  return { max_pages: pages };
}

/** Validate and serialize the `POST /v1/execute` JSON body, enforcing operation syntax and input size bounds. */
function serializeExecuteBody(operation: string, input: unknown, options?: CallOptions): string {
  // Concrete runtime calls admit primary, `/mcp`, and `/a2a` operations while rejecting wildcards and unknown surfaces.
  const validOperation = validateFlatOperation(operation, 'operation', { allowWildcard: false });
  // Default omitted inputs to an empty object so parameterless operations send valid JSON.
  const normalizedInput = input === undefined ? {} : input;
  let encodedInput: string;
  // Catch circular structures or non-serializable BigInt payloads before hitting the wire.
  try {
    const serialized = JSON.stringify(normalizedInput);
    // Reject values such as symbols or functions that JSON.stringify drops to undefined.
    if (serialized === undefined) {
      throw new Error('Invalid Fused operation input');
    }
    encodedInput = serialized;
  } catch {
    throw new Error('Invalid Fused operation input');
  }
  // Bound serialized UTF-8 payload size using Web TextEncoder for universal runtime compatibility.
  if (UTF8_ENCODER.encode(encodedInput).byteLength > MAX_INPUT_BYTES) {
    throw new Error('Oversized Fused operation input');
  }
  const body: Record<string, unknown> = {
    operation: validOperation,
    input: JSON.parse(encodedInput),
  };
  const selector = serializeSelector(options?.selector);
  // Include selector only when at least one explicit selector field was provided.
  if (selector !== undefined) {
    body.selector = selector;
  }
  const pagination = serializePagination(options?.pagination);
  // Include pagination only when explicitly requested by the caller.
  if (pagination !== undefined) {
    body.pagination = pagination;
  }
  return JSON.stringify(body);
}

/** Validate and encode a single substitute-token connection binding to snake_case wire JSON. */
function serializeSubstituteBinding(binding: SubstituteTokenBinding): Record<string, string> {
  // Guard against malformed array entries in untyped callers.
  if (!binding || typeof binding !== 'object') {
    throw new Error('Invalid Fused substitute token binding');
  }
  const wire: Record<string, string> = {
    // Fixed connection bindings always target the owning base service slug (never `/mcp` or `/a2a`).
    service: validateBaseCatalogTarget(binding.service, 'binding service'),
  };
  let hasTarget = false;
  // Map optional authName to wire `auth_name`.
  if (binding.authName !== undefined) {
    wire.auth_name = validateBoundedString(binding.authName, MAX_SELECTOR_LENGTH, 'binding authName', false);
    hasTarget = true;
  }
  // Map optional endUserRef to wire `end_user_ref`.
  if (binding.endUserRef !== undefined) {
    wire.end_user_ref = validateBoundedString(binding.endUserRef, MAX_SELECTOR_LENGTH, 'binding endUserRef', false);
    hasTarget = true;
  }
  // Map optional resourceId to wire `resource_id`.
  if (binding.resourceId !== undefined) {
    wire.resource_id = validateBoundedString(binding.resourceId, MAX_SELECTOR_LENGTH, 'binding resourceId', false);
    hasTarget = true;
  }
  // A binding without any authName, endUserRef, or resourceId cannot narrow a connection and fails closed.
  if (!hasTarget) {
    throw new Error('Invalid Fused substitute token binding');
  }
  return wire;
}

/** Validate a bounded list of event grant identifiers. */
function validateGrantList(values: readonly string[], label: string): string[] {
  // Reject non-arrays or excessively large grant lists before network dispatch.
  if (!Array.isArray(values) || values.length > MAX_GRANT_ENTRIES) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const validated: string[] = [];
  for (const entry of values) {
    validated.push(validateBoundedString(entry, MAX_OPERATION_LENGTH, label, true));
  }
  return validated;
}

/** Type guard confirming a value is one of Fused's three supported runtime transport planes. */
function isRuntimeTransport(value: unknown): value is RuntimeTransport {
  // Accept only the explicit runtime, mcp, or webhooks literals.
  return typeof value === 'string' && ALLOWED_TRANSPORTS.has(value);
}

/** Validate an optional list of runtime transports against the three supported planes. */
function validateTransports(transports: readonly RuntimeTransport[]): RuntimeTransport[] {
  // Reject empty or non-array transport lists so tokens never silently disable all transports.
  if (!Array.isArray(transports) || transports.length === 0) {
    throw new Error('Invalid Fused transports');
  }
  const validated: RuntimeTransport[] = [];
  for (const transport of transports) {
    // Reject unrecognized transport names before contacting Engine.
    if (!isRuntimeTransport(transport)) {
      throw new Error('Invalid Fused transport');
    }
    validated.push(transport);
  }
  return validated;
}

/** Validate and encode a map of per-target version pins (`{ target: version }`) to wire JSON. */
function serializeVersionPins(pins: Readonly<Record<string, string>>): Record<string, string> {
  // Reject null, primitives, or arrays before iterating map entries.
  if (!pins || typeof pins !== 'object' || Array.isArray(pins)) {
    throw new Error('Invalid Fused versionPins');
  }
  const entries = Object.entries(pins);
  // Keep version pin maps bounded locally to match binding ceilings.
  if (entries.length > MAX_BINDINGS) {
    throw new Error('Invalid Fused versionPins');
  }
  const wire: Record<string, string> = {};
  for (const [target, version] of entries) {
    // Version pins remain keyed strictly on base targets without `/mcp` or `/a2a` surface qualifiers.
    const validTarget = validateBaseCatalogTarget(target, 'versionPins target');
    const validVersion = validateBoundedString(version, MAX_OPERATION_LENGTH, 'versionPins version', true);
    wire[validTarget] = validVersion;
  }
  return wire;
}

/** Validate an absolute RFC 3339 timestamp string for `expires_at`. */
function validateExpiresAt(value: unknown): string {
  const valid = validateBoundedString(value, MAX_TIMESTAMP_LENGTH, 'expiresAt', true);
  // Require strict RFC 3339 syntax and a parseable instant so malformed dates fail locally.
  if (!RFC3339_TIMESTAMP_PATTERN.test(valid) || Number.isNaN(Date.parse(valid))) {
    throw new Error('Invalid Fused expiresAt');
  }
  return valid;
}

/** Validate and serialize `CreateSubstituteTokenRequest` into Engine's §3.1 snake_case wire JSON. */
function serializeSubstituteRequest(request: CreateSubstituteTokenRequest<unknown>): string {
  // Reject missing or non-object delegation requests before accessing fields.
  if (!request || typeof request !== 'object') {
    throw new Error('Invalid Fused substitute token request');
  }
  // Reject ambiguous expiry controls when callers supply both relative TTL and absolute timestamp.
  if (request.expiresIn !== undefined && request.expiresAt !== undefined) {
    throw new Error('Cannot specify both expiresIn and expiresAt');
  }
  const wire: Record<string, unknown> = {
    name: validateBoundedString(request.name, MAX_SUBSTITUTE_NAME_LENGTH, 'substitute token name', false),
  };
  let grantCount = 0;
  // Validate operation allowlist while preserving explicit empty arrays if provided.
  if (request.allow !== undefined) {
    const allow = validateAllowOperationList(request.allow, 'allow operation', MAX_GRANT_ENTRIES);
    wire.allow = allow;
    grantCount += allow.length;
  }
  // Validate optional per-target version pins map (`version_pins`) when supplied.
  if (request.versionPins !== undefined) {
    wire.version_pins = serializeVersionPins(request.versionPins);
  }
  // Validate webhook event allowlist while preserving explicit `events: []` opt-out.
  if (request.events !== undefined) {
    const events = validateGrantList(request.events, 'event grant');
    wire.events = events;
    grantCount += events.length;
  }
  // Match Engine's non-empty grant invariant so dead tokens fail immediately on the client.
  if (grantCount === 0) {
    throw new Error('Substitute token requires at least one allowed operation or event');
  }
  // Validate transports strictly against the three supported runtime planes.
  if (request.transports !== undefined) {
    wire.transports = validateTransports(request.transports);
  }
  // Validate and map fixed end-user connection bindings when supplied.
  if (request.bindings !== undefined) {
    // Bound binding lists locally so malformed or oversized arrays fail before dispatch.
    if (!Array.isArray(request.bindings) || request.bindings.length > MAX_BINDINGS) {
      throw new Error('Invalid Fused substitute token bindings');
    }
    wire.bindings = request.bindings.map(serializeSubstituteBinding);
  }
  // Map optional absolute RFC 3339 expiry timestamp to wire `expires_at`.
  if (request.expiresAt !== undefined) {
    wire.expires_at = validateExpiresAt(request.expiresAt);
  }
  // Map optional numeric limits and TTL to Engine's snake_case wire fields.
  assignOptionalPositiveInt32(wire, 'expires_in', request.expiresIn, 'expiresIn');
  assignOptionalPositiveInt32(wire, 'rate_limit_rpm', request.rateLimitRpm, 'rateLimitRpm');
  assignOptionalPositiveInt32(wire, 'concurrency_limit', request.concurrencyLimit, 'concurrencyLimit');
  return JSON.stringify(wire);
}

/** Attach a validated positive int32 field to a wire payload when defined. */
function assignOptionalPositiveInt32(
  target: Record<string, unknown>,
  wireKey: string,
  value: number | undefined,
  label: string,
): void {
  // Omit unspecified limits so Engine inherits parent or policy defaults.
  if (value !== undefined) {
    target[wireKey] = validatePositiveInt32(value, label);
  }
}

/** Combine a bounded request timeout with an optional caller AbortSignal without leaking timers or listeners. */
function createRequestSignal(
  timeoutMs: number,
  callerSignal?: AbortSignal,
): { signal: AbortSignal; didTimeout: () => boolean; cleanup: () => void } {
  const controller = new AbortController();
  let timedOut = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let onCallerAbort: (() => void) | undefined;

  // Short-circuit immediately when the caller already cancelled before starting the request.
  if (callerSignal?.aborted) {
    controller.abort(callerSignal.reason);
  } else {
    // Propagate external cancellation to the in-flight fetch and response body stream.
    if (callerSignal) {
      onCallerAbort = () => controller.abort(callerSignal.reason);
      callerSignal.addEventListener('abort', onCallerAbort, { once: true });
    }
    // Enforce the end-to-end request deadline across connection, headers, and body transfer.
    timer = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, timeoutMs);
  }

  return {
    signal: controller.signal,
    didTimeout: () => timedOut,
    cleanup: () => {
      // Clear pending timers so completed requests never keep the event loop alive.
      if (timer !== undefined) {
        clearTimeout(timer);
      }
      // Detach caller listeners so long-lived AbortSignals never retain request closures.
      if (callerSignal && onCallerAbort) {
        callerSignal.removeEventListener('abort', onCallerAbort);
      }
    },
  };
}

/** Sanitize a remote or local error code to a bounded identifier, falling back if unsafe. */
function sanitizeErrorCode(raw: unknown, fallback: string): string {
  // Accept only bounded identifier tokens so arbitrary error strings or secrets cannot leak as codes.
  if (typeof raw === 'string' && SAFE_ERROR_CODE_PATTERN.test(raw)) {
    return raw;
  }
  return fallback;
}

/** Determine default retryability from an HTTP status code when Engine omits an explicit flag. */
function defaultRetryableForStatus(status: number): boolean {
  // Request timeout, rate-limit, and upstream gateway failures are transient; auth/validation errors are not.
  return status === 408 || status === 429 || status === 502 || status === 503 || status === 504;
}

/** Verify that a successful HTTP response declares a JSON-compatible media type when Content-Type is present. */
function assertJsonContentType(response: Response): void {
  const header = response.headers.get('content-type');
  // Absent Content-Type is tolerated until JSON parsing validates the actual body bytes.
  if (!header) {
    return;
  }
  const mediaType = header.split(';', 1)[0]!.trim().toLowerCase();
  // Restrict structured-syntax JSON suffixes to the `application/*+json` tree with a non-empty subtype.
  const isApplicationStructuredJson =
    mediaType.startsWith('application/') &&
    mediaType.endsWith('+json') &&
    mediaType.length > 'application/+json'.length;
  // Reject non-JSON payloads (such as HTML proxy pages or SSE streams) before buffering them.
  if (mediaType !== 'application/json' && !isApplicationStructuredJson) {
    void response.body?.cancel().catch(() => {});
    throw new FusedRuntimeError({
      code: 'RUNTIME_RESPONSE_NOT_JSON',
      status: response.status,
      retryable: false,
    });
  }
}

/** Read a Web ReadableStream up to `maxBytes`, cancelling early if the stream exceeds the ceiling. */
async function readStreamBounded(
  body: ReadableStream<Uint8Array>,
  maxBytes: number,
  status: number,
): Promise<Uint8Array> {
  const reader = body.getReader();
  const chunks: Uint8Array[] = [];
  let totalBytes = 0;

  try {
    // Stream chunk-by-chunk so oversized payloads terminate before exhausting memory.
    while (true) {
      const { done, value } = await reader.read();
      // Exit once the upstream finishes closing the stream.
      if (done) {
        break;
      }
      // Ignore empty chunks emitted by some stream implementations.
      if (!value || value.byteLength === 0) {
        continue;
      }
      totalBytes += value.byteLength;
      // Abort stream consumption immediately once aggregate bytes exceed the configured cap.
      if (totalBytes > maxBytes) {
        await reader.cancel().catch(() => {});
        throw new FusedRuntimeError({
          code: 'RUNTIME_RESPONSE_TOO_LARGE',
          status,
          retryable: false,
        });
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }

  const combined = new Uint8Array(totalBytes);
  let offset = 0;
  for (const chunk of chunks) {
    combined.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return combined;
}

/** Read and UTF-8 decode a Fetch Response strictly within `maxBytes`. */
async function readBoundedResponseText(response: Response, maxBytes: number): Promise<string> {
  const contentLengthHeader = response.headers.get('content-length');
  // Fail fast before reading any bytes when a valid Content-Length already exceeds the ceiling.
  if (contentLengthHeader !== null && /^\d+$/.test(contentLengthHeader.trim())) {
    const declaredBytes = Number(contentLengthHeader.trim());
    // Cancel the stream immediately when the server already declares an oversized payload.
    if (declaredBytes > maxBytes) {
      void response.body?.cancel().catch(() => {});
      throw new FusedRuntimeError({
        code: 'RUNTIME_RESPONSE_TOO_LARGE',
        status: response.status,
        retryable: false,
      });
    }
  }

  let bytes: Uint8Array;
  // Prefer streaming reads when the Fetch implementation exposes a Web ReadableStream body.
  if (response.body) {
    bytes = await readStreamBounded(response.body, maxBytes, response.status);
  } else {
    const buffer = await response.arrayBuffer();
    // Enforce the same byte cap when custom fetch mocks supply a non-streaming response body.
    if (buffer.byteLength > maxBytes) {
      throw new FusedRuntimeError({
        code: 'RUNTIME_RESPONSE_TOO_LARGE',
        status: response.status,
        retryable: false,
      });
    }
    bytes = new Uint8Array(buffer);
  }

  // Decode strictly as UTF-8 so corrupted binary responses fail closed as invalid payloads.
  try {
    return new TextDecoder('utf-8', { fatal: true }).decode(bytes);
  } catch {
    throw new FusedRuntimeError({
      code: 'RUNTIME_RESPONSE_INVALID',
      status: response.status,
      retryable: false,
    });
  }
}

/** Parse a JSON text body and guarantee it is a plain non-array JSON object. */
function parseJsonObject(raw: string, status: number): Record<string, unknown> {
  let parsed: unknown;
  // Reject empty or malformed JSON bodies with a stable runtime error code.
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new FusedRuntimeError({
      code: 'RUNTIME_RESPONSE_INVALID',
      status,
      retryable: false,
    });
  }
  // Engine runtime envelopes are always JSON objects, never primitives, null, or arrays.
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new FusedRuntimeError({
      code: 'RUNTIME_RESPONSE_INVALID',
      status,
      retryable: false,
    });
  }
  return parsed as Record<string, unknown>;
}

/** Extract bounded sanitized code, retryability, and executionId from a JSON error body. */
function extractErrorMetadata(
  text: string,
  fallbackCode: string,
  defaultRetryable: boolean,
): { code: string; retryable: boolean; executionId?: string } {
  // Skip parsing when the error body is empty or whitespace-only.
  if (text.trim().length === 0) {
    return { code: fallbackCode, retryable: defaultRetryable };
  }
  const parsed = JSON.parse(text) as unknown;
  // Ignore non-object JSON payloads rather than inspecting arbitrary values.
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return { code: fallbackCode, retryable: defaultRetryable };
  }
  const root = parsed as Record<string, unknown>;
  // Prefer Engine's nested `{ error: { ... } }` envelope while falling back to top-level fields if unnested.
  const nested =
    root.error && typeof root.error === 'object' && !Array.isArray(root.error)
      ? (root.error as Record<string, unknown>)
      : undefined;
  // Fall back from nested `error.code` to top-level `code` before applying the status-derived fallback.
  const code = sanitizeErrorCode(nested?.code ?? root.code, fallbackCode);
  // Honor an explicit boolean retryability decision from nested `error.retryable`, then top-level `retryable`, else HTTP status default.
  const retryable =
    typeof nested?.retryable === 'boolean'
      ? nested.retryable
      : typeof root.retryable === 'boolean'
        ? root.retryable
        : defaultRetryable;
  // Accept camelCase or snake_case execution lineage from either the nested error object or top-level envelope.
  const rawExecutionId = nested?.executionId ?? nested?.execution_id ?? root.executionId ?? root.execution_id;
  // Preserve execution ID lineage only when it matches a bounded safe identifier shape.
  const executionId =
    typeof rawExecutionId === 'string' && SAFE_EXECUTION_ID_PATTERN.test(rawExecutionId)
      ? rawExecutionId
      : undefined;
  return { code, retryable, executionId };
}

/** Translate a non-2xx HTTP response into a sanitized `FusedRuntimeError` without leaking raw payloads. */
async function parseHttpError(response: Response, maxBytes: number): Promise<FusedRuntimeError> {
  const fallbackCode = `HTTP_${response.status}`;
  const defaultRetryable = defaultRetryableForStatus(response.status);
  // Bound error-body reads even lower than data responses so rogue error pages cannot waste memory.
  const errorCap = Math.min(maxBytes, MAX_ERROR_BODY_BYTES);
  try {
    const text = await readBoundedResponseText(response, errorCap);
    const metadata = extractErrorMetadata(text, fallbackCode, defaultRetryable);
    return new FusedRuntimeError({ ...metadata, status: response.status });
  } catch {
    // Discard unreadable, non-JSON, or oversized error bodies and fall back to status-based metadata.
    return new FusedRuntimeError({
      code: fallbackCode,
      status: response.status,
      retryable: defaultRetryable,
    });
  }
}

/** Read an optional string property supporting camelCase or snake_case Engine keys. */
function readOptionalString(
  source: Record<string, unknown>,
  camelKey: string,
  snakeKey?: string,
): string | undefined {
  // Prefer camelCase keys while falling back to Engine's snake_case wire names when absent.
  const value = source[camelKey] !== undefined ? source[camelKey] : snakeKey ? source[snakeKey] : undefined;
  // Ignore absent fields and non-string values rather than coercing arbitrary objects to strings.
  return typeof value === 'string' ? value : undefined;
}

/** Read an optional numeric property supporting camelCase or snake_case Engine keys. */
function readOptionalNumber(
  source: Record<string, unknown>,
  camelKey: string,
  snakeKey?: string,
): number | undefined {
  // Prefer camelCase keys while falling back to Engine's snake_case wire names when absent.
  const value = source[camelKey] !== undefined ? source[camelKey] : snakeKey ? source[snakeKey] : undefined;
  // Accept only finite numbers for metadata such as status codes, attempts, and ceilings.
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined;
}

/** Read an optional boolean property supporting camelCase or snake_case Engine keys. */
function readOptionalBoolean(
  source: Record<string, unknown>,
  camelKey: string,
  snakeKey?: string,
): boolean | undefined {
  // Prefer camelCase keys while falling back to Engine's snake_case wire names when absent.
  const value = source[camelKey] !== undefined ? source[camelKey] : snakeKey ? source[snakeKey] : undefined;
  // Return strictly boolean values without truthy coercion.
  return typeof value === 'boolean' ? value : undefined;
}

/** Read an optional string array property, rejecting non-string elements when present. */
function readOptionalStringArray(source: Record<string, unknown>, key: string, status: number): string[] | undefined {
  const value = source[key];
  // Absent optional arrays remain undefined.
  if (value === undefined) {
    return undefined;
  }
  // Fail closed when a declared string array contains malformed entries.
  if (!Array.isArray(value) || !value.every(item => typeof item === 'string')) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  return [...value];
}

/** Read an optional plain JSON Schema object from a catalog descriptor. */
function readOptionalSchema(
  source: Record<string, unknown>,
  camelKey: string,
  snakeKey: string,
): JsonSchema | undefined {
  // Prefer camelCase schema keys while accepting Engine's snake_case catalog keys.
  const value = source[camelKey] !== undefined ? source[camelKey] : source[snakeKey];
  // Accept only plain objects as JSON Schema payloads.
  if (value && typeof value === 'object' && !Array.isArray(value)) {
    return value as JsonSchema;
  }
  return undefined;
}

/** Attach a property to a normalized response record only when its value is defined. */
function assignIfDefined<T extends Record<string, unknown>>(
  target: T,
  key: string,
  value: unknown,
): void {
  // Keep absent optional fields omitted rather than polluting receipts with explicit undefined keys.
  if (value !== undefined) {
    (target as Record<string, unknown>)[key] = value;
  }
}

/** Parse and validate an embedded receipt error object while keeping codes bounded and control-char free. */
function parseReceiptErrorDetail(
  rawError: unknown,
  status: number,
  executionId: string,
): ExecutionErrorDetail | undefined {
  // Absent or null error fields indicate no embedded failure detail.
  if (rawError === undefined || rawError === null) {
    return undefined;
  }
  // Reject non-object error fields so malformed envelopes fail closed.
  if (typeof rawError !== 'object' || Array.isArray(rawError)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false, executionId });
  }
  const errorObj = rawError as Record<string, unknown>;
  const detail: { code: string; message?: string; retryable?: boolean } = {
    code: sanitizeErrorCode(errorObj.code, 'EXECUTION_FAILED'),
  };
  // Preserve bounded sanitized human-readable explanation on receipts without copying it onto FusedRuntimeError.message.
  if (typeof errorObj.message === 'string') {
    const cleanMessage = errorObj.message.replace(/[\x00-\x1f\x7f]/g, ' ').trim();
    if (cleanMessage.length > 0) {
      detail.message = cleanMessage.slice(0, MAX_ERROR_MESSAGE_LENGTH);
    }
  }
  // Preserve explicit boolean retryability when supplied by Engine.
  if (typeof errorObj.retryable === 'boolean') {
    detail.retryable = errorObj.retryable;
  }
  return detail;
}

/** Validate that a remote authorizeUrl is a well-formed http: or https: URL (rejecting javascript: or data: URLs). */
function isSafeHttpUrl(value: string): boolean {
  // Fail closed when the candidate URL is oversized or cannot be parsed by the Web URL parser.
  if (value.length === 0 || value.length > MAX_RETURN_URL_LENGTH * 2) {
    return false;
  }
  try {
    const parsed = new URL(value);
    // Restrict browser authorization links strictly to http: and https: protocols.
    return parsed.protocol === 'https:' || parsed.protocol === 'http:';
  } catch {
    return false;
  }
}

/** Parse and validate an `action_required` block attached to an execution receipt. */
function parseActionRequired(
  rawAction: unknown,
  status: number,
  executionId: string,
): ExecutionActionRequired | undefined {
  // Absent or null action_required fields mean no end-user remediation is needed.
  if (rawAction === undefined || rawAction === null) {
    return undefined;
  }
  // Reject non-object remediation payloads fail-closed.
  if (typeof rawAction !== 'object' || Array.isArray(rawAction)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false, executionId });
  }
  const obj = rawAction as Record<string, unknown>;
  const type = readOptionalString(obj, 'type');
  const reason = readOptionalString(obj, 'reason');
  const service = readOptionalString(obj, 'service');
  const authorizeUrl = readOptionalString(obj, 'authorizeUrl', 'authorize_url');
  const expiresAt = readOptionalString(obj, 'expiresAt', 'expires_at');
  // Every action_required payload must carry type, reason, service, a safe HTTP(S) authorizeUrl, and expiresAt.
  if (!type || !reason || !service || !authorizeUrl || !expiresAt || !isSafeHttpUrl(authorizeUrl)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false, executionId });
  }
  const parsed: Record<string, unknown> = {
    type,
    reason,
    service,
    authorizeUrl,
    expiresAt,
  };
  assignIfDefined(parsed, 'authName', readOptionalString(obj, 'authName', 'auth_name'));
  return parsed as unknown as ExecutionActionRequired;
}

/** Parse and validate an Engine `ExecutionReceipt<T>` discriminated union envelope fail-closed. */
function parseExecutionReceipt<T>(payload: Record<string, unknown>, status: number): ExecutionReceipt<T> {
  const executionId = readOptionalString(payload, 'executionId', 'execution_id');
  const receiptStatus = readOptionalString(payload, 'status');
  // Every valid Engine receipt must identify the execution with a safe bounded ID and lifecycle status.
  if (!executionId || !SAFE_EXECUTION_ID_PATTERN.test(executionId) || !receiptStatus) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }

  const rawActionRequired = payload.actionRequired !== undefined ? payload.actionRequired : payload.action_required;
  const actionRequired = parseActionRequired(rawActionRequired, status, executionId);
  const errorDetail = parseReceiptErrorDetail(payload.error, status, executionId);
  const statusCode = readOptionalNumber(payload, 'statusCode', 'status_code');
  const readHandle = readOptionalString(payload, 'readHandle', 'read_handle');

  // Enforce discriminated union invariants per lifecycle status so callers can safely narrow on `receipt.status`.
  let normalizedError = errorDetail;
  if (receiptStatus === 'completed' || receiptStatus === 'succeeded') {
    // Reject contradictory receipts that report success while also carrying an error payload.
    if (errorDetail !== undefined) {
      throw new FusedRuntimeError({
        code: errorDetail.code,
        status: statusCode ?? (status >= 400 ? status : 500),
        retryable: errorDetail.retryable ?? false,
        executionId,
        readHandle,
      });
    }
  } else if (receiptStatus === 'action_required') {
    // Action-required receipts must include validated remediation metadata (such as an HTTP(S) authorizeUrl).
    if (actionRequired === undefined) {
      throw new FusedRuntimeError({
        code: 'RUNTIME_RESPONSE_INVALID',
        status,
        retryable: false,
        executionId,
      });
    }
  } else if (receiptStatus === 'queued' || receiptStatus === 'pending' || receiptStatus === 'running') {
    // Non-terminal receipts must not simultaneously carry a terminal error payload.
    if (errorDetail !== undefined) {
      throw new FusedRuntimeError({
        code: errorDetail.code,
        status: statusCode ?? (status >= 400 ? status : 500),
        retryable: errorDetail.retryable ?? false,
        executionId,
        readHandle,
      });
    }
  } else if (receiptStatus === 'failed' || receiptStatus === 'cancelled' || receiptStatus === 'indeterminate') {
    // Guarantee terminal unsuccessful receipts always carry a bounded error object for narrowing.
    if (normalizedError === undefined) {
      const defaultCode =
        receiptStatus === 'cancelled'
          ? 'EXECUTION_CANCELLED'
          : receiptStatus === 'indeterminate'
            ? 'EXECUTION_INDETERMINATE'
            : 'EXECUTION_FAILED';
      normalizedError = { code: defaultCode, retryable: false };
    }
  } else {
    // Fail closed on unrecognized lifecycle states rather than returning an un-narrowable receipt.
    throw new FusedRuntimeError({
      code: 'RUNTIME_RESPONSE_INVALID',
      status,
      retryable: false,
      executionId,
    });
  }

  const receipt: Record<string, unknown> = { executionId, status: receiptStatus };
  assignIfDefined(receipt, 'operation', readOptionalString(payload, 'operation'));
  assignIfDefined(receipt, 'kind', readOptionalString(payload, 'kind'));
  assignIfDefined(receipt, 'statusCode', statusCode);
  // Preserve falsy or null JSON output values whenever Engine explicitly includes the `output` key.
  if ('output' in payload) {
    receipt.output = payload.output as T;
  }
  assignIfDefined(receipt, 'actionRequired', actionRequired);
  assignIfDefined(receipt, 'error', normalizedError);
  assignIfDefined(receipt, 'readHandle', readHandle);
  assignIfDefined(receipt, 'bucketId', readOptionalString(payload, 'bucketId', 'bucket_id'));
  assignIfDefined(receipt, 'tokenId', readOptionalString(payload, 'tokenId', 'token_id'));
  // Prefer camelCase `parentTokenId` while accepting Engine's snake_case `parent_token_id` wire key.
  const rawParentTokenId = payload.parentTokenId !== undefined ? payload.parentTokenId : payload.parent_token_id;
  // Preserve explicit null parentTokenId for root tokens while accepting string UUIDs for substitute tokens.
  if (rawParentTokenId === null || typeof rawParentTokenId === 'string') {
    receipt.parentTokenId = rawParentTokenId;
  }
  assignIfDefined(receipt, 'authConnectionId', readOptionalString(payload, 'authConnectionId', 'auth_connection_id'));
  assignIfDefined(receipt, 'idempotencyKey', readOptionalString(payload, 'idempotencyKey', 'idempotency_key'));
  assignIfDefined(receipt, 'replayed', readOptionalBoolean(payload, 'replayed'));
  assignIfDefined(receipt, 'attempt', readOptionalNumber(payload, 'attempt'));
  assignIfDefined(receipt, 'createdAt', readOptionalString(payload, 'createdAt', 'created_at'));
  assignIfDefined(receipt, 'completedAt', readOptionalString(payload, 'completedAt', 'completed_at'));
  return receipt as unknown as ExecutionReceipt<T>;
}

/** Parse one catalog operation descriptor, failing closed if required identity fields are missing. */
function parseCatalogOperation(entry: unknown, status: number): CatalogOperationDescriptor {
  // Reject non-object items in the catalog operations array.
  if (!entry || typeof entry !== 'object' || Array.isArray(entry)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const obj = entry as Record<string, unknown>;
  const operation = readOptionalString(obj, 'operation');
  const kind = readOptionalString(obj, 'kind');
  // Every catalog operation must declare its flat key and target kind.
  if (!operation || !kind) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const descriptor: Record<string, unknown> = { operation, kind };
  assignIfDefined(descriptor, 'target', readOptionalString(obj, 'target'));
  assignIfDefined(descriptor, 'version', readOptionalString(obj, 'version'));
  assignIfDefined(descriptor, 'description', readOptionalString(obj, 'description'));
  assignIfDefined(descriptor, 'idempotency', readOptionalString(obj, 'idempotency'));
  assignIfDefined(descriptor, 'inputSchema', readOptionalSchema(obj, 'inputSchema', 'input_schema'));
  assignIfDefined(descriptor, 'outputSchema', readOptionalSchema(obj, 'outputSchema', 'output_schema'));
  assignIfDefined(descriptor, 'inputOptional', readOptionalBoolean(obj, 'inputOptional', 'input_optional'));
  return descriptor as unknown as CatalogOperationDescriptor;
}

/** Parse one catalog event descriptor, failing closed if the event key is missing. */
function parseCatalogEvent(entry: unknown, status: number): CatalogEventDescriptor {
  // Reject non-object items in the catalog events array.
  if (!entry || typeof entry !== 'object' || Array.isArray(entry)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const obj = entry as Record<string, unknown>;
  const event = readOptionalString(obj, 'event');
  // Every catalog event must declare its flat event identifier.
  if (!event) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const descriptor: Record<string, unknown> = { event };
  assignIfDefined(descriptor, 'service', readOptionalString(obj, 'service'));
  assignIfDefined(descriptor, 'webhookName', readOptionalString(obj, 'webhookName', 'webhook_name'));
  assignIfDefined(descriptor, 'description', readOptionalString(obj, 'description'));
  assignIfDefined(descriptor, 'payloadSchema', readOptionalSchema(obj, 'payloadSchema', 'payload_schema'));
  return descriptor as unknown as CatalogEventDescriptor;
}

/** Parse and validate a `GET /v1/catalog` response payload. */
function parseCatalogResponse(payload: Record<string, unknown>, status: number): CatalogResponse {
  // Require an explicit operations array so non-catalog objects fail closed.
  if (!Array.isArray(payload.operations)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  // Treat omitted events as empty while failing closed if a non-array value is returned.
  if (payload.events !== undefined && !Array.isArray(payload.events)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const transports = readOptionalStringArray(payload, 'transports', status);
  // Reject unknown transport values returned in catalog metadata.
  if (transports && !transports.every(item => ALLOWED_TRANSPORTS.has(item))) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const response: Record<string, unknown> = {
    operations: payload.operations.map(item => parseCatalogOperation(item, status)),
    events: (payload.events ?? []).map(item => parseCatalogEvent(item, status)),
  };
  assignIfDefined(response, 'schemaVersion', readOptionalString(payload, 'schemaVersion', 'schema_version'));
  assignIfDefined(response, 'transports', transports as RuntimeTransport[] | undefined);
  return response as unknown as CatalogResponse;
}

/** Read an optional string-to-string map property supporting camelCase or snake_case Engine keys. */
function readOptionalStringMap(
  source: Record<string, unknown>,
  camelKey: string,
  snakeKey: string,
  status: number,
): Record<string, string> | undefined {
  // Prefer camelCase map keys while falling back to Engine's snake_case wire field.
  const value = source[camelKey] !== undefined ? source[camelKey] : source[snakeKey];
  // Absent optional maps remain undefined.
  if (value === undefined || value === null) {
    return undefined;
  }
  // Fail closed when a declared string map is not a plain object or contains non-string values.
  if (typeof value !== 'object' || Array.isArray(value)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const map: Record<string, string> = {};
  for (const [key, entryValue] of Object.entries(value as Record<string, unknown>)) {
    // Reject non-string values inside version pin maps rather than coercing them.
    if (typeof entryValue !== 'string') {
      throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
    }
    map[key] = entryValue;
  }
  return map;
}

/** Parse and validate a `POST /v1/tokens/substitute` response, enforcing the depth-1 non-delegable invariant. */
function parseSubstituteTokenResponse(
  payload: Record<string, unknown>,
  status: number,
): CreateSubstituteTokenResponse {
  const token = readOptionalString(payload, 'token');
  // Accept explicit tokenId/token_id or fall back to Engine's canonical ExecutionTokenResponse `id` field.
  const tokenId = readOptionalString(payload, 'tokenId', 'token_id') ?? readOptionalString(payload, 'id');
  const parentTokenId = readOptionalString(payload, 'parentTokenId', 'parent_token_id');
  // Every minted substitute token must return its secret, its durable ID, and its parent lineage ID.
  if (!token || !tokenId || !parentTokenId) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  // Inspect the raw value from camelCase or snake_case so non-boolean values cannot bypass the depth-1 check.
  const rawCanDelegate = payload.canDelegate !== undefined ? payload.canDelegate : payload.can_delegate;
  // Depth-1 invariant: fail closed on any defined `canDelegate`/`can_delegate` value other than strictly boolean `false`.
  if (rawCanDelegate !== undefined && rawCanDelegate !== false) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const allow = readOptionalStringArray(payload, 'allow', status);
  const versionPins = readOptionalStringMap(payload, 'versionPins', 'version_pins', status);
  const events = readOptionalStringArray(payload, 'events', status);
  const transports = readOptionalStringArray(payload, 'transports', status);
  // Reject unrecognized transport strings returned by a malformed server.
  if (transports && !transports.every(item => ALLOWED_TRANSPORTS.has(item))) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const result: Record<string, unknown> = {
    token,
    tokenId,
    parentTokenId,
    canDelegate: false,
  };
  assignIfDefined(result, 'name', readOptionalString(payload, 'name'));
  assignIfDefined(result, 'allow', allow);
  assignIfDefined(result, 'versionPins', versionPins);
  assignIfDefined(result, 'events', events);
  assignIfDefined(result, 'transports', transports as RuntimeTransport[] | undefined);
  assignIfDefined(result, 'expiresAt', readOptionalString(payload, 'expiresAt', 'expires_at'));
  assignIfDefined(result, 'rateLimitRpm', readOptionalNumber(payload, 'rateLimitRpm', 'rate_limit_rpm'));
  assignIfDefined(result, 'concurrencyLimit', readOptionalNumber(payload, 'concurrencyLimit', 'concurrency_limit'));
  return result as unknown as CreateSubstituteTokenResponse;
}

/** Execute one bounded JSON HTTP attempt against Engine with an explicit optional bearer token. */
async function sendJsonAttempt(
  origin: string,
  fetchImpl: typeof fetch,
  maxResponseBytes: number,
  spec: JsonRequestSpec,
  bearerToken: string | undefined,
  signal: AbortSignal,
  callerSignal: AbortSignal | undefined,
  didTimeout: () => boolean,
): Promise<JsonResponseEnvelope> {
  const headers: Record<string, string> = {
    Accept: 'application/json',
    ...(spec.headers ?? {}),
  };
  // Attach Authorization only on authenticated runtime endpoints (omitted for POST /v1/tokens/exchange).
  if (bearerToken !== undefined) {
    headers.Authorization = `Bearer ${bearerToken}`;
  }
  // Attach JSON Content-Type only when sending a serialized request body.
  if (spec.body !== undefined) {
    headers['Content-Type'] = 'application/json';
  }

  // Detach fetch from config so `this` is never bound to internal config (preventing Illegal invocation and token exposure).
  const fetchFn = fetchImpl;
  try {
    // Disallow automatic redirects so Authorization headers can never be forwarded to another origin or downgraded.
    const response = await fetchFn(`${origin}${spec.path}`, {
      method: spec.method,
      headers,
      body: spec.body,
      redirect: 'manual',
      signal,
    });

    // Reject explicit, opaque, or custom-fetch-followed redirects instead of treating them as valid JSON responses.
    if (response.redirected === true || response.type === 'opaqueredirect' || (response.status >= 300 && response.status < 400)) {
      void response.body?.cancel().catch(() => {});
      throw new FusedRuntimeError({
        code: 'RUNTIME_REDIRECT_REJECTED',
        status: response.status,
        retryable: false,
      });
    }

    // Translate any non-2xx response into a bounded, sanitized runtime error.
    if (!response.ok) {
      throw await parseHttpError(response, maxResponseBytes);
    }

    assertJsonContentType(response);
    const rawText = await readBoundedResponseText(response, maxResponseBytes);
    return {
      status: response.status,
      payload: parseJsonObject(rawText, response.status),
    };
  } catch (error) {
    // Preserve already-sanitized runtime errors raised during validation or bounded body reading.
    if (error instanceof FusedRuntimeError) {
      throw error;
    }
    // Attribute caller-initiated cancellation deterministically without marking it retryable.
    if (callerSignal?.aborted) {
      throw new FusedRuntimeError({ code: 'RUNTIME_CANCELLED', status: 0, retryable: false });
    }
    // Distinguish local timeout expiration from generic transport failures.
    if (didTimeout()) {
      throw new FusedRuntimeError({ code: 'RUNTIME_TIMEOUT', status: 408, retryable: true });
    }
    // Collapse raw Fetch/network errors to a stable code so hostnames or proxy details never leak.
    throw new FusedRuntimeError({ code: 'RUNTIME_NETWORK_ERROR', status: 0, retryable: true });
  }
}

/** Execute one bounded, unauthenticated JSON POST request (used by `POST /v1/tokens/exchange`). */
async function sendUnauthenticatedJsonRequest(
  origin: string,
  fetchImpl: typeof fetch,
  defaultTimeoutMs: number,
  maxResponseBytes: number,
  path: string,
  body: string,
  requestOptions?: RuntimeRequestOptions,
): Promise<JsonResponseEnvelope> {
  const timeoutMs = validateTimeoutMs(requestOptions?.timeoutMs, defaultTimeoutMs);
  const callerSignal = requestOptions?.signal;
  // Fail fast with a clean cancellation error before opening sockets when already aborted.
  if (callerSignal?.aborted) {
    throw new FusedRuntimeError({ code: 'RUNTIME_CANCELLED', status: 0, retryable: false });
  }
  const { signal, didTimeout, cleanup } = createRequestSignal(timeoutMs, callerSignal);
  try {
    return await sendJsonAttempt(
      origin,
      fetchImpl,
      maxResponseBytes,
      { method: 'POST', path, body, requestOptions },
      undefined,
      signal,
      callerSignal,
      didTimeout,
    );
  } finally {
    cleanup();
  }
}

/**
 * Execute one bounded authenticated JSON HTTP request against Engine.
 *
 * Performs zero retries for static tokens and non-401 failures; when configured with a
 * dynamic `auth` provider, performs a bounded single 401 token invalidation and retry.
 */
async function sendJsonRequest(
  config: InternalRuntimeConfig,
  spec: JsonRequestSpec,
): Promise<JsonResponseEnvelope> {
  const timeoutMs = validateTimeoutMs(spec.requestOptions?.timeoutMs, config.timeoutMs);
  const callerSignal = spec.requestOptions?.signal;
  // Fail fast with a clean cancellation error before allocating request resources when already aborted.
  if (callerSignal?.aborted) {
    throw new FusedRuntimeError({ code: 'RUNTIME_CANCELLED', status: 0, retryable: false });
  }

  const { signal, didTimeout, cleanup } = createRequestSignal(timeoutMs, callerSignal);
  try {
    // Allow at most 2 attempts ONLY for dynamic auth 401 recovery (static tokens execute strictly once).
    const maxAttempts = config.auth !== undefined ? 2 : 1;
    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      let bearerToken: string;
      // Acquire either the static bearer token or a proactively refreshed dynamic token.
      if (config.auth !== undefined) {
        try {
          bearerToken = await config.auth.getToken({ signal, timeoutMs });
        } catch (error) {
          // Translate timeout expiration on cold-start auth acquisition cleanly into RUNTIME_TIMEOUT.
          if (didTimeout() && !callerSignal?.aborted) {
            throw new FusedRuntimeError({ code: 'RUNTIME_TIMEOUT', status: 408, retryable: true });
          }
          throw error;
        }
      } else {
        bearerToken = config.token!;
      }

      try {
        return await sendJsonAttempt(
          config.origin,
          config.fetchImpl,
          config.maxResponseBytes,
          spec,
          bearerToken,
          signal,
          callerSignal,
          didTimeout,
        );
      } catch (error) {
        // Bounded 1x 401 recovery: evict the rejected dynamic token and re-exchange once before failing.
        if (
          config.auth !== undefined &&
          attempt === 0 &&
          error instanceof FusedRuntimeError &&
          error.status === 401
        ) {
          config.auth.invalidate(bearerToken);
          continue;
        }
        throw error;
      }
    }
    // Unreachable defensive fallback preserving exhaustive return typing.
    throw new FusedRuntimeError({ code: 'RUNTIME_ERROR', status: 0, retryable: false });
  } finally {
    cleanup();
  }
}

/** Verify that an accepted `GET /v1/events/stream` response declares `text/event-stream`. */
function assertEventStreamContentType(response: Response): void {
  const header = response.headers.get('content-type');
  // Fail closed when the server omits or serves a non-SSE media type on an event stream.
  if (!header || header.split(';', 1)[0]!.trim().toLowerCase() !== 'text/event-stream') {
    void response.body?.cancel().catch(() => {});
    throw new FusedRuntimeError({
      code: 'RUNTIME_RESPONSE_INVALID',
      status: response.status,
      retryable: false,
    });
  }
}

/** Build the validated `/v1/events/stream` path with optional filter and durability query params. */
function buildEventStreamPath(options?: StreamEventsOptions): string {
  const params = new URLSearchParams();
  const hasLastEventId = options?.lastEventId !== undefined;

  // Validate and attach explicit event filters when the caller narrows the token's allowlist.
  if (options?.events !== undefined) {
    const validated = validateGrantList(options.events, 'event filter');
    // Reject explicit empty event filter lists matching Engine's invalid_event_filter contract.
    if (validated.length === 0) {
      throw new Error('Invalid Fused event filter');
    }
    params.set('events', validated.join(','));
  }

  // Validate optional named durable consumer and reject conflicts with client-side Last-Event-ID replay.
  if (options?.consumer !== undefined) {
    // Enforce Engine's safe ASCII consumer identifier bounds locally before opening an HTTP stream.
    if (
      typeof options.consumer !== 'string' ||
      options.consumer.length > MAX_EVENT_CONSUMER_LENGTH ||
      !SAFE_EVENT_CONSUMER_PATTERN.test(options.consumer)
    ) {
      throw new Error('Invalid Fused event consumer');
    }
    // Server-tracked durable consumers and client-supplied Last-Event-ID cursors are mutually exclusive.
    if (hasLastEventId) {
      throw new Error('Cannot combine Fused event consumer with lastEventId');
    }
    params.set('consumer', options.consumer);
  }

  // Validate optional ack_wait_ms strictly for durable consumers within Engine's [5s, 5m] bounds.
  if (options?.ackWaitMs !== undefined) {
    // Reject ackWaitMs when no durable consumer is selected so intent never silently drops.
    if (options.consumer === undefined) {
      throw new Error('Fused ackWaitMs requires consumer');
    }
    // Enforce Engine's bounded [5000, 300000] ms ack-wait window locally.
    if (
      !Number.isSafeInteger(options.ackWaitMs) ||
      options.ackWaitMs < MIN_EVENT_ACK_WAIT_MS ||
      options.ackWaitMs > MAX_EVENT_ACK_WAIT_MS
    ) {
      throw new Error('Invalid Fused ackWaitMs');
    }
    params.set('ack_wait_ms', String(options.ackWaitMs));
  }

  // Validate optional deliver policy ("new" or "all") and reject conflicts with Last-Event-ID.
  if (options?.deliver !== undefined) {
    // Explicit deliver policy conflicts with resuming from an exact Last-Event-ID sequence.
    if (hasLastEventId) {
      throw new Error('Cannot combine Fused event deliver policy with lastEventId');
    }
    // Restrict deliver policy strictly to the two Engine-supported modes.
    if (options.deliver !== 'new' && options.deliver !== 'all') {
      throw new Error('Invalid Fused event deliver policy');
    }
    params.set('deliver', options.deliver);
  }

  const query = params.toString();
  // Omit the query string completely when using default stream parameters.
  return query ? `/v1/events/stream?${query}` : '/v1/events/stream';
}

/** Validate and serialize the JSON body for `POST /v1/events/ack` and `POST /v1/events/nack`. */
function serializeEventAckBody(ackToken: string, delayMs?: number): string {
  const validToken = validateHeaderToken(ackToken, MAX_EVENT_ACK_TOKEN_LENGTH, 'ackToken');
  const wire: Record<string, unknown> = { ack_token: validToken };
  // Validate optional nack redelivery delay against Engine's [0, 300000] ms window.
  if (delayMs !== undefined) {
    // Reject negative, fractional, or excessively long redelivery delays locally.
    if (!Number.isSafeInteger(delayMs) || delayMs < 0 || delayMs > MAX_EVENT_NACK_DELAY_MS) {
      throw new Error('Invalid Fused nack delayMs');
    }
    wire.delay_ms = delayMs;
  }
  return JSON.stringify(wire);
}

/** Verify that Engine's ack/nack confirmation envelope carries the expected status string. */
function assertEventAckStatus(payload: Record<string, unknown>, status: number, expected: 'acked' | 'nacked'): void {
  // Fail closed if a proxy or unexpected server returns a 2xx JSON body without Engine's confirmation status.
  if (payload.status !== expected) {
    throw new FusedRuntimeError({
      code: 'RUNTIME_RESPONSE_INVALID',
      status,
      retryable: false,
    });
  }
}

/** Parse one completed SSE event block into a `StreamEvent` (returning undefined for comment-only blocks). */
function parseSseBlock(rawBlock: string): StreamEvent | undefined {
  let eventId: string | undefined;
  let eventName: string | undefined;
  const dataLines: string[] = [];

  for (const line of rawBlock.split('\n')) {
    // Ignore empty lines and SSE comment/keepalive lines starting with ':'.
    if (!line || line.startsWith(':')) {
      continue;
    }
    const colonIdx = line.indexOf(':');
    const field = colonIdx === -1 ? line : line.slice(0, colonIdx);
    let value = colonIdx === -1 ? '' : line.slice(colonIdx + 1);
    // Strip a single optional leading space after the SSE field delimiter per the WHATWG EventSource spec.
    if (value.startsWith(' ')) {
      value = value.slice(1);
    }
    // Capture standard id, event, and data fields while ignoring unknown extension fields.
    if (field === 'id') {
      eventId = value;
    } else if (field === 'event') {
      eventName = value;
    } else if (field === 'data') {
      dataLines.push(value);
    }
  }

  // Skip keepalive or metadata-only blocks carrying zero `data:` lines.
  if (dataLines.length === 0) {
    return undefined;
  }
  const parsed: Record<string, unknown> = { data: dataLines.join('\n') };
  assignIfDefined(parsed, 'id', eventId);
  assignIfDefined(parsed, 'event', eventName);
  return parsed as unknown as StreamEvent;
}

/** Open an authenticated SSE connection to `GET /v1/events/stream` with bounded 1x 401 recovery. */
async function connectEventStream(
  config: InternalRuntimeConfig,
  path: string,
  extraHeaders: Readonly<Record<string, string>>,
  activeAuth: BoundAuthSession | undefined,
  staticToken: string | undefined,
  timeoutMs: number,
  callerSignal?: AbortSignal,
): Promise<Response> {
  const { signal, didTimeout, cleanup } = createRequestSignal(timeoutMs, callerSignal);
  const fetchFn = config.fetchImpl;
  try {
    // Allow at most 2 connect attempts ONLY for dynamic auth 401 recovery before 200 SSE begins.
    const maxAttempts = activeAuth !== undefined ? 2 : 1;
    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      let bearerToken: string;
      // Acquire either the dynamic auth token or the static bearer credential.
      if (activeAuth !== undefined) {
        try {
          bearerToken = await activeAuth.getToken({ signal, timeoutMs });
        } catch (error) {
          // Translate initial connect timeout during token acquisition cleanly into RUNTIME_TIMEOUT.
          if (didTimeout() && !callerSignal?.aborted) {
            throw new FusedRuntimeError({ code: 'RUNTIME_TIMEOUT', status: 408, retryable: true });
          }
          throw error;
        }
      } else {
        bearerToken = staticToken!;
      }

      try {
        // Block redirects on SSE connections so bearer tokens are never leaked across origins.
        const response = await fetchFn(`${config.origin}${path}`, {
          method: 'GET',
          headers: {
            Accept: 'text/event-stream',
            Authorization: `Bearer ${bearerToken}`,
            ...extraHeaders,
          },
          redirect: 'manual',
          signal,
        });
        // Reject explicit, opaque, or custom-fetch-followed redirects fail-closed.
        if (response.redirected === true || response.type === 'opaqueredirect' || (response.status >= 300 && response.status < 400)) {
          void response.body?.cancel().catch(() => {});
          throw new FusedRuntimeError({
            code: 'RUNTIME_REDIRECT_REJECTED',
            status: response.status,
            retryable: false,
          });
        }
        // Handle non-2xx initial responses, performing bounded 1x 401 recovery for dynamic auth.
        if (!response.ok) {
          const httpError = await parseHttpError(response, config.maxResponseBytes);
          if (activeAuth !== undefined && attempt === 0 && httpError.status === 401) {
            activeAuth.invalidate(bearerToken);
            continue;
          }
          throw httpError;
        }
        assertEventStreamContentType(response);
        return response;
      } catch (error) {
        // Preserve sanitized runtime errors raised during connect or validation.
        if (error instanceof FusedRuntimeError) {
          throw error;
        }
        // Attribute caller-initiated cancellation deterministically.
        if (callerSignal?.aborted) {
          throw new FusedRuntimeError({ code: 'RUNTIME_CANCELLED', status: 0, retryable: false });
        }
        // Distinguish initial connect timeout from generic transport failures.
        if (didTimeout()) {
          throw new FusedRuntimeError({ code: 'RUNTIME_TIMEOUT', status: 408, retryable: true });
        }
        throw new FusedRuntimeError({ code: 'RUNTIME_NETWORK_ERROR', status: 0, retryable: true });
      }
    }
    throw new FusedRuntimeError({ code: 'RUNTIME_ERROR', status: 0, retryable: false });
  } finally {
    // Clear the initial connect timer once headers arrive so accepted SSE streams outlive connect timeoutMs.
    cleanup();
  }
}

/** Stream bounded SSE event frames from an accepted `text/event-stream` Fetch response. */
async function* iterateSseResponse(
  response: Response,
  maxEventBytes: number,
  callerSignal?: AbortSignal,
): AsyncGenerator<StreamEvent, void, void> {
  // Fail closed if the accepted SSE response carries no readable body stream.
  if (!response.body) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status: response.status, retryable: false });
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder('utf-8', { fatal: true });
  let buffer = '';
  let onAbort: (() => void) | undefined;
  // Cancel the underlying body stream immediately if the caller aborts mid-stream.
  if (callerSignal) {
    onAbort = () => {
      void reader.cancel().catch(() => {});
    };
    callerSignal.addEventListener('abort', onAbort, { once: true });
  }

  try {
    while (true) {
      // Stop reading cleanly when the caller aborted the subscription.
      if (callerSignal?.aborted) {
        return;
      }
      const { done, value } = await reader.read();
      // Exit once the server closes the SSE stream.
      if (done) {
        break;
      }
      // Decode incremental UTF-8 chunks while normalizing CRLF/CR line endings per SSE spec.
      try {
        buffer += decoder.decode(value, { stream: true }).replace(/\r\n/g, '\n').replace(/\r/g, '\n');
      } catch {
        throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status: response.status, retryable: false });
      }
      // Bound buffered event data so an unbounded frame without blank-line terminator cannot exhaust RAM.
      if (UTF8_ENCODER.encode(buffer).byteLength > maxEventBytes) {
        await reader.cancel().catch(() => {});
        throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_TOO_LARGE', status: response.status, retryable: false });
      }

      let delimiterIdx = buffer.indexOf('\n\n');
      while (delimiterIdx !== -1) {
        const block = buffer.slice(0, delimiterIdx);
        buffer = buffer.slice(delimiterIdx + 2);
        const event = parseSseBlock(block);
        // Yield only frames carrying event payload data, skipping keepalive comments.
        if (event !== undefined) {
          yield event;
        }
        delimiterIdx = buffer.indexOf('\n\n');
      }
    }
  } finally {
    // Detach abort listeners and close the stream cleanly on consumer break, return, or error.
    if (callerSignal && onAbort) {
      callerSignal.removeEventListener('abort', onAbort);
    }
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

/** Validate a path-bound execution ID before interpolating it into an execution route. */
function validateExecutionId(executionId: string): string {
  const valid = validateBoundedString(executionId, MAX_EXECUTION_ID_LENGTH, 'executionId', true);
  // Enforce the same bounded safe identifier grammar used by receipt parsing and FusedRuntimeError lineage.
  if (!SAFE_EXECUTION_ID_PATTERN.test(valid)) {
    throw new Error('Invalid Fused executionId');
  }
  return valid;
}

/** Validate and serialize a `POST /v1/connect/sessions` request payload to snake_case wire JSON. */
function serializeConnectStartRequest(request: ConnectStartRequest): string {
  // Reject missing or non-object connect requests before accessing properties.
  if (!request || typeof request !== 'object' || Array.isArray(request)) {
    throw new Error('Invalid Fused connect session request');
  }
  const wire: Record<string, unknown> = {
    // OAuth connect sessions always bind to the base service target without `/mcp` or `/a2a` surface suffixes.
    service: validateBaseCatalogTarget(request.service, 'connect service'),
    end_user_ref: validateBoundedString(request.endUserRef, MAX_SELECTOR_LENGTH, 'connect endUserRef', false),
  };
  // Include optional auth_type selector when supplied by the caller.
  if (request.authType !== undefined) {
    wire.auth_type = validateBoundedString(request.authType, MAX_SELECTOR_LENGTH, 'connect authType', false);
  }
  // Include optional auth_name selector when disambiguating multi-auth services.
  if (request.authName !== undefined) {
    wire.auth_name = validateBoundedString(request.authName, MAX_SELECTOR_LENGTH, 'connect authName', false);
  }
  // Include optional return_url after bounded validation (Engine validates scheme and host).
  if (request.returnUrl !== undefined) {
    wire.return_url = validateBoundedString(request.returnUrl, MAX_RETURN_URL_LENGTH, 'connect returnUrl', false);
  }
  // Validate optional OAuth scopes array against bounded length and control-char rules.
  if (request.scopes !== undefined) {
    // Reject non-arrays or oversized scope lists locally before hitting Engine.
    if (!Array.isArray(request.scopes) || request.scopes.length > MAX_CONNECT_SCOPES) {
      throw new Error('Invalid Fused connect scopes');
    }
    wire.scopes = request.scopes.map(scope => validateBoundedString(scope, MAX_SELECTOR_LENGTH, 'connect scope', false));
  }
  // Validate optional resourceInput key/value map used by hosted resource-input providers (e.g. Shopify shop domain).
  if (request.resourceInput !== undefined) {
    // Reject null, primitives, or arrays for resourceInput maps.
    if (!request.resourceInput || typeof request.resourceInput !== 'object' || Array.isArray(request.resourceInput)) {
      throw new Error('Invalid Fused connect resourceInput');
    }
    const entries = Object.entries(request.resourceInput);
    // Bound resourceInput entry count before serializing onto the wire.
    if (entries.length > MAX_RESOURCE_INPUT_ENTRIES) {
      throw new Error('Invalid Fused connect resourceInput');
    }
    const cleanInput: Record<string, string> = {};
    for (const [key, value] of entries) {
      const validKey = validateBoundedString(key, MAX_SELECTOR_LENGTH, 'connect resourceInput key', false);
      const validVal = validateBoundedString(value, MAX_SELECTOR_LENGTH, 'connect resourceInput value', false);
      cleanInput[validKey] = validVal;
    }
    wire.resource_input = cleanInput;
  }
  return JSON.stringify(wire);
}

/** Parse and validate a `POST /v1/connect/sessions` response payload. */
function parseConnectStartResponse(payload: Record<string, unknown>, status: number): ConnectStartResponse {
  const service = readOptionalString(payload, 'service');
  const authorizeUrl = readOptionalString(payload, 'authorizeUrl', 'authorize_url');
  const expiresAt = readOptionalString(payload, 'expiresAt', 'expires_at');
  // Every valid connect session response must carry service, a safe HTTP(S) authorizeUrl, and expiresAt.
  if (!service || !authorizeUrl || !expiresAt || !isSafeHttpUrl(authorizeUrl)) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const parsed: Record<string, unknown> = { service, authorizeUrl, expiresAt };
  assignIfDefined(parsed, 'authName', readOptionalString(payload, 'authName', 'auth_name'));
  return parsed as unknown as ConnectStartResponse;
}

/** Build the validated query path for `GET /v1/connect/status`. */
function buildConnectStatusPath(request: ConnectStatusRequest): string {
  // Reject missing or non-object status lookup requests before accessing properties.
  if (!request || typeof request !== 'object' || Array.isArray(request)) {
    throw new Error('Invalid Fused connect status request');
  }
  const params = new URLSearchParams();
  // OAuth connection status lookups always target the base service slug without `/mcp` or `/a2a` surface suffixes.
  params.set('service', validateBaseCatalogTarget(request.service, 'connect service'));
  params.set('end_user_ref', validateBoundedString(request.endUserRef, MAX_SELECTOR_LENGTH, 'connect endUserRef', false));
  // Append optional auth_name filter when inspecting a specific named auth scheme.
  if (request.authName !== undefined) {
    params.set('auth_name', validateBoundedString(request.authName, MAX_SELECTOR_LENGTH, 'connect authName', false));
  }
  return `/v1/connect/status?${params.toString()}`;
}

/** Parse and validate a `GET /v1/connect/status` response payload. */
function parseConnectStatusResponse(payload: Record<string, unknown>, status: number): ConnectStatusResponse {
  const service = readOptionalString(payload, 'service');
  const endUserRef = readOptionalString(payload, 'endUserRef', 'end_user_ref');
  const connected = readOptionalBoolean(payload, 'connected');
  const connStatus = readOptionalString(payload, 'status');
  // Every valid connect status response must report service, endUserRef, boolean connected, and status string.
  if (!service || !endUserRef || connected === undefined || !connStatus) {
    throw new FusedRuntimeError({ code: 'RUNTIME_RESPONSE_INVALID', status, retryable: false });
  }
  const parsed: Record<string, unknown> = {
    service,
    endUserRef,
    connected,
    status: connStatus,
  };
  assignIfDefined(parsed, 'authName', readOptionalString(payload, 'authName', 'auth_name'));
  return parsed as unknown as ConnectStatusResponse;
}

/**
 * Create a zero-dependency universal HTTP runtime client for Fused Engine.
 *
 * Works identically in Node 24+, Edge runtimes, and browsers without Node built-ins or gRPC.
 * Never exposes the bearer Execution Token on the returned client object and never silently
 * auto-retries ambiguous network failures.
 */
export function createFused<TCatalog = FusedCatalog>(
  options: FusedRuntimeOptions,
): FusedClient<TCatalog> {
  // Reject missing or non-object client configuration before inspecting fields.
  if (!options || typeof options !== 'object') {
    throw new Error('Fused runtime options are required');
  }
  const candidateFetch = options.fetch ?? globalThis.fetch;
  // Require a usable Web Fetch function so environments without global fetch fail clearly at construction.
  if (typeof candidateFetch !== 'function') {
    throw new Error('A Fetch API implementation is required');
  }
  // Wrap default global fetch so browsers and Edge runtimes invoke it with `globalThis` as receiver rather than throwing Illegal invocation.
  const fetchImpl: typeof fetch =
    options.fetch !== undefined ? options.fetch : (input, init) => globalThis.fetch(input, init);

  const origin = validateEngineOrigin(options.engineUrl);
  const timeoutMs = validateTimeoutMs(options.timeoutMs, DEFAULT_TIMEOUT_MS);
  const maxResponseBytes = validateMaxResponseBytes(options.maxResponseBytes);

  // Enforce strict mutual exclusion between static `token` and dynamic `auth` providers.
  if (options.token !== undefined && options.auth !== undefined) {
    throw new Error('Cannot specify both token and auth');
  }
  if (options.token === undefined && options.auth === undefined) {
    throw new Error('A valid Fused execution token or auth provider is required');
  }

  const authBindings: AuthRuntimeBindings = {
    origin,
    timeoutMs,
    maxResponseBytes,
    fetchImpl,
    createError: (code, status, retryable) => new FusedRuntimeError({ code, status, retryable }),
    sendUnauthenticatedJson: (path, body, requestOptions) =>
      sendUnauthenticatedJsonRequest(origin, fetchImpl, timeoutMs, maxResponseBytes, path, body, requestOptions),
  };

  let staticToken: string | undefined;
  let boundAuth: BoundAuthSession | undefined;
  // Validate static token or bind dynamic OIDC/CLI auth session upfront so misconfigurations fail fast.
  if (options.token !== undefined) {
    staticToken = validateToken(options.token);
  } else {
    boundAuth = bindAuthProvider(options.auth!, authBindings);
  }

  const config: InternalRuntimeConfig = {
    origin,
    token: staticToken,
    auth: boundAuth,
    authProviderRef: options.auth,
    authBindings,
    timeoutMs,
    maxResponseBytes,
    fetchImpl,
  };

  /** Dispatch `POST /v1/execute` and return the validated discriminated `ExecutionReceipt` envelope. */
  async function call(
    operation: string,
    input?: unknown,
    callOptions?: CallOptions,
  ): Promise<ExecutionReceipt<unknown>> {
    const body = serializeExecuteBody(operation, input, callOptions);
    const headers: Record<string, string> = {};
    const idempotencyKey = resolveIdempotencyKey(callOptions);
    // Send Idempotency-Key unless the caller explicitly disabled idempotency for this call.
    if (idempotencyKey !== undefined) {
      headers['Idempotency-Key'] = idempotencyKey;
    }
    const prefer = buildPreferHeader(callOptions);
    // Forward RFC Prefer wait/async headers only when requested.
    if (prefer !== undefined) {
      headers.Prefer = prefer;
    }
    const envelope = await sendJsonRequest(config, {
      method: 'POST',
      path: '/v1/execute',
      body,
      headers,
      requestOptions: callOptions,
    });
    return parseExecutionReceipt<unknown>(envelope.payload, envelope.status);
  }

  /** Fetch the flat-catalog operations and webhook events visible to the presenting Execution Token. */
  async function catalog(requestOptions?: RuntimeRequestOptions): Promise<CatalogResponse> {
    const envelope = await sendJsonRequest(config, {
      method: 'GET',
      path: '/v1/catalog',
      requestOptions,
    });
    return parseCatalogResponse(envelope.payload, envelope.status);
  }

  /** Retrieve an execution receipt by ID, forwarding an optional read handle when provided. */
  async function getExecution<T = unknown>(
    executionId: string,
    getOptions?: ExecutionGetOptions,
  ): Promise<ExecutionReceipt<T>> {
    const validId = validateExecutionId(executionId);
    const headers: Record<string, string> = {};
    // Forward optional execution read handles after enforcing printable-ASCII header safety.
    if (getOptions?.readHandle !== undefined) {
      headers['X-Execution-Read-Handle'] = validateHeaderToken(
        getOptions.readHandle,
        MAX_IDEMPOTENCY_KEY_LENGTH,
        'readHandle',
      );
    }
    const envelope = await sendJsonRequest(config, {
      method: 'GET',
      path: `/v1/executions/${encodeURIComponent(validId)}`,
      headers,
      requestOptions: getOptions,
    });
    return parseExecutionReceipt<T>(envelope.payload, envelope.status);
  }

  /** Re-run a durable execution by ID with optional read handle, idempotency, and async wait headers. */
  async function rerunExecution<T = unknown>(
    executionId: string,
    rerunOptions?: ExecutionRerunOptions,
  ): Promise<ExecutionReceipt<T>> {
    const validId = validateExecutionId(executionId);
    const headers: Record<string, string> = {};
    // Forward optional execution read handles after enforcing printable-ASCII header safety.
    if (rerunOptions?.readHandle !== undefined) {
      headers['X-Execution-Read-Handle'] = validateHeaderToken(
        rerunOptions.readHandle,
        MAX_IDEMPOTENCY_KEY_LENGTH,
        'readHandle',
      );
    }
    const idempotencyKey = resolveIdempotencyKey(rerunOptions);
    // Attach Idempotency-Key unless explicitly disabled so callers can correlate retries cleanly.
    if (idempotencyKey !== undefined) {
      headers['Idempotency-Key'] = idempotencyKey;
    }
    const prefer = buildPreferHeader(rerunOptions);
    // Forward RFC Prefer wait/async headers only when requested.
    if (prefer !== undefined) {
      headers.Prefer = prefer;
    }
    const envelope = await sendJsonRequest(config, {
      method: 'POST',
      path: `/v1/executions/${encodeURIComponent(validId)}/rerun`,
      body: '{}',
      headers,
      requestOptions: rerunOptions,
    });
    return parseExecutionReceipt<T>(envelope.payload, envelope.status);
  }

  /** Mint a depth-1 narrowed substitute token from a delegable root Execution Token. */
  async function createSubstitute(
    request: CreateSubstituteTokenRequest<TCatalog>,
    requestOptions?: RuntimeRequestOptions,
  ): Promise<CreateSubstituteTokenResponse> {
    const body = serializeSubstituteRequest(request);
    const envelope = await sendJsonRequest(config, {
      method: 'POST',
      path: '/v1/tokens/substitute',
      body,
      requestOptions,
    });
    return parseSubstituteTokenResponse(envelope.payload, envelope.status);
  }

  /** Mint a one-off narrowed token using the client's OIDC assertion without mutating the client's cached token. */
  async function mintToken(
    request?: MintTokenRequest<TCatalog>,
    requestOptions?: RuntimeRequestOptions,
  ): Promise<MintedToken> {
    // Reject one-off OIDC minting on clients authenticated solely by a static token string.
    if (config.auth === undefined) {
      throw new FusedRuntimeError({ code: 'AUTH_MINT_UNSUPPORTED', status: 400, retryable: false });
    }
    return config.auth.mint(request as MintTokenRequest<unknown> | undefined, requestOptions);
  }

  /** Subscribe to verified inbound provider webhook events via `GET /v1/events/stream`. */
  function streamEvents(streamOptions?: StreamEventsOptions): AsyncIterable<StreamEvent> {
    // Validate event filters, durability options, headers, timeout, and auth override synchronously before returning.
    const path = buildEventStreamPath(streamOptions);
    const headers: Record<string, string> = {};
    // Forward optional SSE Last-Event-ID resumption cursor after header-token validation.
    if (streamOptions?.lastEventId !== undefined) {
      headers['Last-Event-ID'] = validateHeaderToken(
        streamOptions.lastEventId,
        MAX_IDEMPOTENCY_KEY_LENGTH,
        'lastEventId',
      );
    }
    const streamTimeoutMs = validateTimeoutMs(streamOptions?.timeoutMs, config.timeoutMs);
    let activeAuth = config.auth;
    let activeStaticToken = config.token;
    // Bind an explicit per-stream auth provider override (or reuse client session when the same provider is passed).
    if (streamOptions?.auth !== undefined) {
      activeAuth =
        streamOptions.auth === config.authProviderRef && config.auth !== undefined
          ? config.auth
          : bindAuthProvider(streamOptions.auth, config.authBindings);
      activeStaticToken = undefined;
    }

    return {
      async *[Symbol.asyncIterator](): AsyncIterator<StreamEvent> {
        const callerSignal = streamOptions?.signal;
        // Fail fast when already aborted before opening the SSE connection.
        if (callerSignal?.aborted) {
          throw new FusedRuntimeError({ code: 'RUNTIME_CANCELLED', status: 0, retryable: false });
        }
        const response = await connectEventStream(
          config,
          path,
          headers,
          activeAuth,
          activeStaticToken,
          streamTimeoutMs,
          callerSignal,
        );
        yield* iterateSseResponse(response, config.maxResponseBytes, callerSignal);
      },
    };
  }

  /** Acknowledge a durable webhook event delivery via `POST /v1/events/ack`. */
  async function ackEvent(ackToken: string, requestOptions?: RuntimeRequestOptions): Promise<void> {
    const body = serializeEventAckBody(ackToken);
    const envelope = await sendJsonRequest(config, {
      method: 'POST',
      path: '/v1/events/ack',
      body,
      requestOptions,
    });
    assertEventAckStatus(envelope.payload, envelope.status, 'acked');
  }

  /** Negatively acknowledge a durable webhook event delivery via `POST /v1/events/nack` for redelivery. */
  async function nackEvent(ackToken: string, nackOptions?: NackEventOptions): Promise<void> {
    const body = serializeEventAckBody(ackToken, nackOptions?.delayMs);
    const envelope = await sendJsonRequest(config, {
      method: 'POST',
      path: '/v1/events/nack',
      body,
      requestOptions: nackOptions,
    });
    assertEventAckStatus(envelope.payload, envelope.status, 'nacked');
  }

  /** Start an end-user OAuth connect session via `POST /v1/connect/sessions` scoped to the presenting token. */
  async function startConnectSession(
    request: ConnectStartRequest,
    requestOptions?: RuntimeRequestOptions,
  ): Promise<ConnectStartResponse> {
    const body = serializeConnectStartRequest(request);
    const envelope = await sendJsonRequest(config, {
      method: 'POST',
      path: '/v1/connect/sessions',
      body,
      requestOptions,
    });
    return parseConnectStartResponse(envelope.payload, envelope.status);
  }

  /** Check whether an end-user reference currently has an active OAuth connection via `GET /v1/connect/status`. */
  async function getConnectStatus(
    request: ConnectStatusRequest,
    requestOptions?: RuntimeRequestOptions,
  ): Promise<ConnectStatusResponse> {
    const path = buildConnectStatusPath(request);
    const envelope = await sendJsonRequest(config, {
      method: 'GET',
      path,
      requestOptions,
    });
    return parseConnectStatusResponse(envelope.payload, envelope.status);
  }

  return {
    call: call as FusedClient<TCatalog>['call'],
    catalog,
    streamEvents,
    ackEvent,
    nackEvent,
    executions: {
      get: getExecution,
      rerun: rerunExecution,
    },
    tokens: {
      createSubstitute,
    },
    auth: {
      mint: mintToken,
    },
    connect: {
      start: startConnectSession,
      status: getConnectStatus,
    },
  };
}
