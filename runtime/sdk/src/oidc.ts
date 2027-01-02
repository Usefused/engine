import { validateAllowOperationList, validateBaseCatalogTarget } from './catalog-target.js';
import type {
  ActorTokenSource,
  AwsWebIdentityOptions,
  CliDevAuthOptions,
  ExchangeTokenBinding,
  FusedAuthProvider,
  FusedCatalog,
  GcpMetadataOptions,
  GitHubActionsOptions,
  K8sServiceAccountOptions,
  MintedToken,
  MintTokenRequest,
  OidcAssertionContext,
  OidcAssertionProvider,
  OidcNarrowOptions,
  OidcOptions,
  RuntimeRequestOptions,
  RuntimeTransport,
} from './runtime-types.js';

const DEFAULT_K8S_TOKEN_PATH = '/var/run/secrets/tokens/fused-oidc';
const FALLBACK_K8S_TOKEN_PATH = '/var/run/secrets/kubernetes.io/serviceaccount/token';
const GCP_METADATA_IDENTITY_URL =
  'http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity';

const MAX_ASSERTION_BYTES = 8192;
const MAX_TOKEN_FILE_READ_BYTES = MAX_ASSERTION_BYTES + 64;
const MAX_ADAPTER_RESPONSE_BYTES = 32 * 1024;
const DEFAULT_ADAPTER_TIMEOUT_MS = 10_000;
const AUTO_DETECT_GCP_TIMEOUT_MS = 250;
const MAX_GRANT_LENGTH = 256;
const MAX_AUDIENCE_LENGTH = 512;
const MAX_REFRESH_LEAD_MS = 60_000;
const MAX_HARD_FLOOR_MS = 10_000;
const MAX_NAME_LENGTH = 256;
const MAX_OPERATION_LENGTH = 512;
const MAX_SELECTOR_LENGTH = 512;
const MAX_GRANT_ENTRIES = 1000;
const MAX_BINDINGS = 256;
const MAX_INT32 = 2_147_483_647;

const ALLOWED_TRANSPORTS: ReadonlySet<string> = new Set<RuntimeTransport>(['runtime', 'mcp', 'webhooks']);
const IPV4_LOOPBACK_PATTERN = /^127\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/;
const UTF8_ENCODER = new TextEncoder();

// Private symbols keep internal auth binders and direct-mint handlers hidden from public inspection and JSON.stringify.
const AUTH_BINDER_SYMBOL = Symbol('fused.auth.binder');
const CLI_DEV_ADAPTER_SYMBOL = Symbol('fused.auth.cliDevAdapter');

/** Minimal runtime transport hooks provided by `createFused` when binding a dynamic auth provider. */
export interface AuthRuntimeBindings {
  readonly origin: string;
  readonly timeoutMs: number;
  readonly maxResponseBytes: number;
  readonly fetchImpl: typeof fetch;
  readonly createError: (code: string, status: number, retryable: boolean) => Error;
  readonly sendUnauthenticatedJson: (
    path: string,
    body: string,
    requestOptions?: RuntimeRequestOptions,
  ) => Promise<{ status: number; payload: Record<string, unknown> }>;
}

/** Bound token manager consumed internally by `createFused` and `streamEvents`. */
export interface BoundAuthSession {
  getToken(requestOptions?: RuntimeRequestOptions): Promise<string>;
  invalidate(failedToken: string): void;
  mint(request?: MintTokenRequest<unknown>, requestOptions?: RuntimeRequestOptions): Promise<MintedToken>;
}

interface InternalAuthProvider extends FusedAuthProvider {
  readonly [AUTH_BINDER_SYMBOL]: (bindings: AuthRuntimeBindings) => BoundAuthSession;
}

interface CliDevDirectHandler {
  readonly grant?: string;
  readonly binaryPath: string;
}

interface InternalCliDevProvider extends InternalAuthProvider, OidcAssertionProvider {
  readonly [CLI_DEV_ADAPTER_SYMBOL]: CliDevDirectHandler;
}

interface CachedMintedToken {
  readonly token: string;
  readonly expiresAtMonoMs: number;
  readonly refreshLeadMs: number;
  readonly hardFloorMs: number;
}

interface SingleflightRefresh {
  readonly generation: number;
  readonly background: boolean;
  readonly controller: AbortController;
  readonly promise: Promise<string>;
  waiters: number;
}

interface NodeFsPromisesLike {
  open(path: string, flags: string): Promise<{
    read(buffer: Uint8Array, offset: number, length: number, position: number): Promise<{ bytesRead: number }>;
    close(): Promise<void>;
  }>;
  access(path: string): Promise<void>;
}

interface NodeChildProcessLike {
  execFile(
    file: string,
    args: readonly string[],
    options: {
      timeout?: number;
      maxBuffer?: number;
      signal?: AbortSignal;
      windowsHide?: boolean;
      encoding?: 'utf8';
    },
    callback: (error: Error | null, stdout: string, stderr: string) => void,
  ): void;
}

/** Read a monotonic timestamp in milliseconds for clock-skew-proof token expiry tracking. */
function monotonicNowMs(): number {
  // Prefer Web Performance monotonic clock so wall-clock jumps never skew proactive refresh thresholds.
  if (typeof globalThis.performance?.now === 'function') {
    return globalThis.performance.now();
  }
  return Date.now();
}

/** Safely read an environment variable without referencing Node-only globals in universal builds. */
function readEnvVar(name: string): string | undefined {
  const proc = (globalThis as Record<string, unknown>)['process'] as
    | { env?: Record<string, string | undefined> }
    | undefined;
  // Return undefined cleanly in browser and Edge runtimes that expose no process environment.
  if (!proc || typeof proc !== 'object' || !proc.env || typeof proc.env !== 'object') {
    return undefined;
  }
  const value = proc.env[name];
  // Only return defined string environment values.
  return typeof value === 'string' ? value : undefined;
}

/** Dynamically load a Node built-in module without embedding static `node:*` imports in universal bundles. */
async function loadNodeBuiltin<T>(moduleName: string): Promise<T> {
  const specifier = ['node', moduleName].join(':');
  // Resolve Node built-ins lazily so browser and Edge consumers never fail module initialization.
  return (await import(specifier)) as T;
}

/** Validate a non-empty printable-ASCII bearer token or OIDC assertion within the 8192-byte ceiling. */
function validatePrintableAsciiToken(value: unknown, label: string): string {
  // Reject non-string, empty, header-breaking, or non-ASCII values without echoing secret material.
  if (typeof value !== 'string' || !value || /[^\x21-\x7e]/.test(value)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  // Enforce the 8192-byte wire token ceiling using UTF-8 byte length.
  if (UTF8_ENCODER.encode(value).byteLength > MAX_ASSERTION_BYTES) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Validate a bounded identifier string, rejecting control characters and optional whitespace. */
function validateBoundedId(value: unknown, maxLength: number, label: string, forbidWhitespace: boolean): string {
  // Require a non-empty string within the declared ceiling.
  if (typeof value !== 'string' || !value || value.length > maxLength) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const forbidden = forbidWhitespace ? /[\x00-\x20\x7f]/ : /[\x00-\x1f\x7f]/;
  // Reject control characters (and spaces for strict identifiers) across wire or CLI boundaries.
  if (forbidden.test(value)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  // Disallow whitespace-only labels even when inner spaces are permitted.
  if (!forbidWhitespace && value.trim().length === 0) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Validate a Grant identifier (non-empty, bounded, no whitespace/control chars). */
function validateGrantName(grant: unknown): string {
  return validateBoundedId(grant, MAX_GRANT_LENGTH, 'grant', true);
}

/** Validate an optional OIDC audience string (non-empty, bounded, no whitespace/control chars). */
function validateAudience(audience: unknown): string {
  return validateBoundedId(audience, MAX_AUDIENCE_LENGTH, 'audience', true);
}

/** Validate a CLI argument identifier so flag injection via leading hyphens is impossible. */
function validateCliArgIdentifier(value: unknown, maxLength: number, label: string): string {
  const valid = validateBoundedId(value, maxLength, label, true);
  // Reject leading hyphens so untrusted identifiers can never be parsed as CLI flags.
  if (valid.startsWith('-')) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return valid;
}

/** Validate a positive 32-bit integer control such as TTL seconds or rate/concurrency limits. */
function validatePositiveInt32(value: unknown, label: string): number {
  // Reject non-integer, zero, negative, or overflowing limits before hitting Engine.
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 1 || value > MAX_INT32) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Validate a bounded local file path for projected OIDC token files. */
function validateTokenFilePath(path: unknown, label: string): string {
  // Reject empty strings, non-strings, or NUL bytes before passing a path to filesystem APIs.
  if (typeof path !== 'string' || !path || path.includes('\0') || path.trim().length === 0) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return path;
}

/** Check whether a normalized origin points to a loopback host (`127.x.x.x`, `::1`, or `localhost`). */
function isLoopbackOrigin(origin: string): boolean {
  let parsed: URL;
  // Fail closed when an origin cannot be parsed cleanly.
  try {
    parsed = new URL(origin);
  } catch {
    return false;
  }
  const host = parsed.hostname.replace(/^\[|\]$/g, '').toLowerCase();
  // Explicitly recognize IPv6 loopback and localhost for local CLI dev auth gating.
  if (host === '::1' || host === 'localhost') {
    return true;
  }
  const match = IPV4_LOOPBACK_PATTERN.exec(host);
  // Reject non-127.x.x.x IPv4 addresses or external domain names.
  if (!match) {
    return false;
  }
  for (let index = 1; index <= 3; index++) {
    const raw = match[index]!;
    // Reject non-canonical leading zeros in dotted-decimal IPv4 octets.
    if (raw.length > 1 && raw.startsWith('0')) {
      return false;
    }
    const octet = Number(raw);
    // Keep every IPv4 octet within 0..255.
    if (!Number.isInteger(octet) || octet < 0 || octet > 255) {
      return false;
    }
  }
  return true;
}

/** Check whether `cliDevAuth` is permitted by explicit dev opt-in env var or loopback Engine origin. */
function isCliDevAuthAllowed(origin: string): boolean {
  // Require either explicit FUSED_ALLOW_CLI_DEV_AUTH=1 or a loopback Engine origin to block accidental production use.
  return readEnvVar('FUSED_ALLOW_CLI_DEV_AUTH') === '1' || isLoopbackOrigin(origin);
}

/** Combine an adapter timeout with an optional caller AbortSignal cleanly without leaking timers. */
function createAdapterSignal(
  timeoutMs: number,
  callerSignal?: AbortSignal,
): { signal: AbortSignal; didTimeout: () => boolean; cleanup: () => void } {
  const controller = new AbortController();
  let timedOut = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let onAbort: (() => void) | undefined;

  // Propagate already-aborted caller signals immediately before opening sockets.
  if (callerSignal?.aborted) {
    controller.abort(callerSignal.reason);
  } else {
    // Link caller cancellation to the adapter's internal AbortController.
    if (callerSignal) {
      onAbort = () => controller.abort(callerSignal.reason);
      callerSignal.addEventListener('abort', onAbort, { once: true });
    }
    // Enforce a hard adapter timeout so stalled metadata or OIDC endpoints never hang indefinitely.
    timer = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, timeoutMs);
  }

  return {
    signal: controller.signal,
    didTimeout: () => timedOut,
    cleanup: () => {
      // Clear pending timeout handles so completed exchanges do not keep the event loop alive.
      if (timer !== undefined) {
        clearTimeout(timer);
      }
      // Remove caller signal listeners to avoid retaining per-exchange closures.
      if (callerSignal && onAbort) {
        callerSignal.removeEventListener('abort', onAbort);
      }
    },
  };
}

/** Read a Fetch response body strictly within `maxBytes` and decode as UTF-8. */
async function readBoundedAdapterText(response: Response, maxBytes: number): Promise<string> {
  const clHeader = response.headers.get('content-length');
  // Fail fast before consuming any body chunks when Content-Length already exceeds maxBytes.
  if (clHeader !== null && /^\d+$/.test(clHeader.trim()) && Number(clHeader.trim()) > maxBytes) {
    void response.body?.cancel().catch(() => {});
    throw new Error('OIDC assertion response exceeded maximum size');
  }

  let bytes: Uint8Array;
  // Prefer incremental ReadableStream reading when available to cap memory usage strictly.
  if (response.body) {
    const reader = response.body.getReader();
    const chunks: Uint8Array[] = [];
    let total = 0;
    try {
      while (true) {
        const { done, value } = await reader.read();
        // Finish once the upstream closes the response stream cleanly.
        if (done) {
          break;
        }
        // Ignore zero-length chunks emitted by stream implementations.
        if (!value || value.byteLength === 0) {
          continue;
        }
        total += value.byteLength;
        // Abort reading immediately once cumulative bytes pass the configured ceiling.
        if (total > maxBytes) {
          await reader.cancel().catch(() => {});
          throw new Error('OIDC assertion response exceeded maximum size');
        }
        chunks.push(value);
      }
    } finally {
      reader.releaseLock();
    }
    bytes = new Uint8Array(total);
    let offset = 0;
    for (const chunk of chunks) {
      bytes.set(chunk, offset);
      offset += chunk.byteLength;
    }
  } else {
    const buf = await response.arrayBuffer();
    // Apply the same size cap when custom fetch implementations return non-streaming responses.
    if (buf.byteLength > maxBytes) {
      throw new Error('OIDC assertion response exceeded maximum size');
    }
    bytes = new Uint8Array(buf);
  }

  // Decode strictly as UTF-8 so corrupted binary responses fail closed.
  try {
    return new TextDecoder('utf-8', { fatal: true }).decode(bytes);
  } catch {
    throw new Error('OIDC assertion response contained invalid UTF-8');
  }
}

/** Read a local projected JWT file fresh up to `MAX_TOKEN_FILE_READ_BYTES` without caching bytes. */
async function readTokenFileFresh(filePath: string): Promise<string> {
  let fsPromises: NodeFsPromisesLike;
  // Fail clearly when filesystem-backed workload adapters are invoked outside Node.
  try {
    fsPromises = await loadNodeBuiltin<NodeFsPromisesLike>('fs/promises');
  } catch {
    throw new Error('Filesystem OIDC token adapters require a Node.js runtime');
  }

  const handle = await fsPromises.open(filePath, 'r');
  try {
    const buf = new Uint8Array(MAX_TOKEN_FILE_READ_BYTES);
    let totalRead = 0;
    // Read bounded chunks until EOF or cap overflow so huge accidental files cannot exhaust RAM.
    while (totalRead < MAX_TOKEN_FILE_READ_BYTES) {
      const { bytesRead } = await handle.read(buf, totalRead, MAX_TOKEN_FILE_READ_BYTES - totalRead, totalRead);
      // Exit cleanly on EOF.
      if (bytesRead === 0) {
        break;
      }
      totalRead += bytesRead;
    }
    const raw = new TextDecoder('utf-8', { fatal: true }).decode(buf.subarray(0, totalRead));
    // Strip only leading/trailing line endings emitted by projected volume writers, preserving inner-space rejection.
    const trimmed = raw.replace(/^[\r\n]+|[\r\n]+$/g, '');
    return validatePrintableAsciiToken(trimmed, 'OIDC assertion');
  } finally {
    await handle.close().catch(() => {});
  }
}

/** Check whether a local file exists and is readable using Node's `fs/promises.access`. */
async function localFileExists(filePath: string): Promise<boolean> {
  try {
    const fsPromises = await loadNodeBuiltin<NodeFsPromisesLike>('fs/promises');
    await fsPromises.access(filePath);
    return true;
  } catch {
    return false;
  }
}

/** Validate and encode a single exchange connection binding into snake_case wire JSON. */
function serializeExchangeBinding(binding: ExchangeTokenBinding): Record<string, string> {
  // Reject non-object array items before reading fields.
  if (!binding || typeof binding !== 'object') {
    throw new Error('Invalid Fused exchange binding');
  }
  const wire: Record<string, string> = {
    // Exchange connection bindings stay keyed strictly on base service targets without `/mcp` or `/a2a`.
    service: validateBaseCatalogTarget(binding.service, 'binding service'),
  };
  let hasTarget = false;
  // Include optional auth_name when explicitly provided.
  if (binding.authName !== undefined) {
    wire.auth_name = validateBoundedId(binding.authName, MAX_SELECTOR_LENGTH, 'binding authName', false);
    hasTarget = true;
  }
  // Include optional end_user_ref when explicitly provided.
  if (binding.endUserRef !== undefined) {
    wire.end_user_ref = validateBoundedId(binding.endUserRef, MAX_SELECTOR_LENGTH, 'binding endUserRef', false);
    hasTarget = true;
  }
  // Include optional resource_id when explicitly provided.
  if (binding.resourceId !== undefined) {
    wire.resource_id = validateBoundedId(binding.resourceId, MAX_SELECTOR_LENGTH, 'binding resourceId', false);
    hasTarget = true;
  }
  // Require at least one narrowing target on every explicit connection binding.
  if (!hasTarget) {
    throw new Error('Invalid Fused exchange binding');
  }
  return wire;
}

/** Validate and serialize optional narrowing fields onto a `POST /v1/tokens/exchange` JSON payload. */
function attachExchangeNarrowing(wire: Record<string, unknown>, narrow?: OidcNarrowOptions<unknown>): void {
  // Omit all narrowing keys when the caller wants the Grant's full approved scope.
  if (narrow === undefined) {
    return;
  }
  // Reject null or non-object narrow configurations upfront.
  if (!narrow || typeof narrow !== 'object' || Array.isArray(narrow)) {
    throw new Error('Invalid Fused narrow options');
  }
  // Validate optional human-readable minted token name.
  if (narrow.name !== undefined) {
    wire.name = validateBoundedId(narrow.name, MAX_NAME_LENGTH, 'token name', false);
  }
  // Validate optional allowed operations list while preserving explicit arrays.
  if (narrow.allow !== undefined) {
    wire.allow = validateAllowOperationList(narrow.allow, 'allow operation', MAX_GRANT_ENTRIES);
  }
  // Validate optional per-target version pins map.
  if (narrow.versionPins !== undefined) {
    if (!narrow.versionPins || typeof narrow.versionPins !== 'object' || Array.isArray(narrow.versionPins)) {
      throw new Error('Invalid Fused versionPins');
    }
    const entries = Object.entries(narrow.versionPins);
    // Keep version pins bounded locally.
    if (entries.length > MAX_BINDINGS) {
      throw new Error('Invalid Fused versionPins');
    }
    const pins: Record<string, string> = {};
    for (const [target, version] of entries) {
      // Version pins remain keyed strictly on base service/app targets without `/mcp` or `/a2a`.
      pins[validateBaseCatalogTarget(target, 'versionPins target')] = validateBoundedId(
        version,
        MAX_OPERATION_LENGTH,
        'versionPins version',
        true,
      );
    }
    wire.version_pins = pins;
  }
  // Validate optional event allowlist while preserving explicit `events: []` opt-out.
  if (narrow.events !== undefined) {
    if (!Array.isArray(narrow.events) || narrow.events.length > MAX_GRANT_ENTRIES) {
      throw new Error('Invalid Fused event grant');
    }
    wire.events = narrow.events.map(ev => validateBoundedId(ev, MAX_OPERATION_LENGTH, 'event grant', true));
  }
  // Validate optional runtime transport planes against Fused's closed set.
  if (narrow.transports !== undefined) {
    if (!Array.isArray(narrow.transports) || narrow.transports.length === 0) {
      throw new Error('Invalid Fused transports');
    }
    const validated: RuntimeTransport[] = [];
    for (const transport of narrow.transports) {
      // Reject unknown transport literals before contacting Engine.
      if (typeof transport !== 'string' || !ALLOWED_TRANSPORTS.has(transport)) {
        throw new Error('Invalid Fused transport');
      }
      validated.push(transport as RuntimeTransport);
    }
    wire.transports = validated;
  }
  // Validate optional connection bindings list.
  if (narrow.bindings !== undefined) {
    if (!Array.isArray(narrow.bindings) || narrow.bindings.length > MAX_BINDINGS) {
      throw new Error('Invalid Fused exchange bindings');
    }
    wire.bindings = narrow.bindings.map(serializeExchangeBinding);
  }
  // Validate optional positive int32 TTL, rate, and concurrency narrowing controls.
  if (narrow.expiresIn !== undefined) {
    wire.expires_in = validatePositiveInt32(narrow.expiresIn, 'expiresIn');
  }
  // Attach optional per-minute rate ceiling only when explicitly narrowed.
  if (narrow.rateLimitRpm !== undefined) {
    wire.rate_limit_rpm = validatePositiveInt32(narrow.rateLimitRpm, 'rateLimitRpm');
  }
  // Attach optional concurrency ceiling only when explicitly narrowed.
  if (narrow.concurrencyLimit !== undefined) {
    wire.concurrency_limit = validatePositiveInt32(narrow.concurrencyLimit, 'concurrencyLimit');
  }
}

/** Validate an actorToken option at construction time without retaining raw secrets in errors. */
function validateActorTokenSource(source: ActorTokenSource | undefined): void {
  // Absent actorToken is valid for service-to-service Grants.
  if (source === undefined) {
    return;
  }
  // Static actorToken strings must satisfy printable-ASCII and byte-size bounds upfront.
  if (typeof source === 'string') {
    validatePrintableAsciiToken(source, 'actorToken');
    return;
  }
  // Dynamic actorToken providers must be callable functions.
  if (typeof source !== 'function') {
    throw new Error('Invalid Fused actorToken');
  }
}

/** Resolve an optional static or dynamic actorToken fresh for a single exchange attempt. */
async function resolveActorToken(
  source: ActorTokenSource | undefined,
  signal?: AbortSignal,
): Promise<string | undefined> {
  // Omit actor_token on the wire when not configured.
  if (source === undefined) {
    return undefined;
  }
  const raw = typeof source === 'function' ? await source({ signal }) : source;
  return validatePrintableAsciiToken(raw, 'actorToken');
}

/** Parse and validate a `POST /v1/tokens/exchange` or `fused-cli grant mint <grant> --json` token payload. */
function parseMintedTokenPayload(
  payload: Record<string, unknown>,
  status: number,
  createError: (code: string, status: number, retryable: boolean) => Error,
  allowLegacyTokenKey: boolean,
): MintedToken {
  const rawAccessToken =
    typeof payload.access_token === 'string'
      ? payload.access_token
      : allowLegacyTokenKey && typeof payload.token === 'string'
        ? payload.token
        : undefined;
  // Require a valid printable-ASCII bearer JWT within the 8192-byte wire cap.
  if (rawAccessToken === undefined) {
    throw createError('RUNTIME_RESPONSE_INVALID', status, false);
  }
  let accessToken: string;
  try {
    accessToken = validatePrintableAsciiToken(rawAccessToken, 'access_token');
  } catch {
    throw createError('RUNTIME_RESPONSE_INVALID', status, false);
  }

  const rawTokenType = typeof payload.token_type === 'string' ? payload.token_type : 'Bearer';
  // Enforce Bearer token semantics per RFC 8693 / RFC 6750.
  if (rawTokenType.toLowerCase() !== 'bearer') {
    throw createError('RUNTIME_RESPONSE_INVALID', status, false);
  }

  const expiresAt = typeof payload.expires_at === 'string' ? payload.expires_at : undefined;
  let expiresIn: number | undefined;
  // Prefer explicit positive numeric expires_in seconds from Engine's exchange envelope.
  if (typeof payload.expires_in === 'number' && Number.isFinite(payload.expires_in) && payload.expires_in > 0) {
    expiresIn = Math.floor(payload.expires_in);
    // Reject sub-second values that floor to zero.
    if (expiresIn < 1) {
      throw createError('RUNTIME_RESPONSE_INVALID', status, false);
    }
  } else if (expiresAt !== undefined) {
    const parsedMs = Date.parse(expiresAt);
    const derivedSec = Math.floor((parsedMs - Date.now()) / 1000);
    // Fall back to deriving positive remaining seconds from expires_at when expires_in is omitted.
    if (Number.isFinite(parsedMs) && derivedSec >= 1) {
      expiresIn = derivedSec;
    }
  }
  // Fail closed when neither a valid positive expires_in nor a future expires_at is present.
  if (expiresIn === undefined) {
    throw createError('RUNTIME_RESPONSE_INVALID', status, false);
  }

  const result: Record<string, unknown> = {
    accessToken,
    tokenType: rawTokenType,
    expiresIn,
  };
  // Preserve optional RFC 8693 issued_token_type metadata when string-typed.
  if (typeof payload.issued_token_type === 'string') {
    result.issuedTokenType = payload.issued_token_type;
  }
  // Preserve optional absolute expiry timestamp when returned by Engine.
  if (expiresAt !== undefined) {
    result.expiresAt = expiresAt;
  }
  // Preserve optional space-delimited RFC 8693 scope summary when present.
  if (typeof payload.scope === 'string') {
    result.scope = payload.scope;
  }
  // Preserve optional minted token identifier when present.
  if (typeof payload.token_id === 'string') {
    result.tokenId = payload.token_id;
  }
  // Preserve optional originating Execution Grant UUID when present.
  if (typeof payload.grant_id === 'string') {
    result.grantId = payload.grant_id;
  }
  // Preserve optional monotonic Grant revision number when safe-integer typed.
  if (typeof payload.grant_rev === 'number' && Number.isSafeInteger(payload.grant_rev)) {
    result.grantRev = payload.grant_rev;
  }
  // Preserve optional durable Grant principal UUID when present.
  if (typeof payload.principal_id === 'string') {
    result.principalId = payload.principal_id;
  }
  // Preserve optional delegation capability flag strictly when boolean-typed.
  if (typeof payload.can_delegate === 'boolean') {
    result.canDelegate = payload.can_delegate;
  }
  return result as unknown as MintedToken;
}

/**
 * Create a Kubernetes projected ServiceAccount JWT assertion adapter.
 *
 * Reads the projected token file fresh on every refresh (defaulting to
 * `/var/run/secrets/tokens/fused-oidc` with fallback to the standard K8s token path).
 */
export function k8sServiceAccount(options?: K8sServiceAccountOptions): OidcAssertionProvider {
  const explicitPath =
    options?.path !== undefined ? validateTokenFilePath(options.path, 'k8sServiceAccount path') : undefined;

  return {
    /** Re-read the projected Kubernetes ServiceAccount JWT file fresh on every call. */
    async getAssertion(context: OidcAssertionContext): Promise<string> {
      // Short-circuit cleanly when the caller already cancelled the exchange.
      if (context.signal?.aborted) {
        throw new Error('OIDC assertion request cancelled');
      }
      // Honor explicit caller paths strictly without falling back to the default SA token.
      if (explicitPath !== undefined) {
        return readTokenFileFresh(explicitPath);
      }
      try {
        return await readTokenFileFresh(DEFAULT_K8S_TOKEN_PATH);
      } catch (primaryErr) {
        // Fall back to the standard Kubernetes ServiceAccount mount only when the dedicated projected file is absent.
        const errCode = (primaryErr as { code?: unknown } | null)?.code;
        if (errCode === 'ENOENT') {
          return readTokenFileFresh(FALLBACK_K8S_TOKEN_PATH);
        }
        throw primaryErr;
      }
    },
  };
}

/**
 * Create a GitHub Actions OIDC assertion adapter.
 *
 * Uses `ACTIONS_ID_TOKEN_REQUEST_URL` and `ACTIONS_ID_TOKEN_REQUEST_TOKEN`,
 * enforcing `https://`, no redirects, a 32 KiB response cap, and a 10-second timeout.
 */
export function githubActions(options?: GitHubActionsOptions): OidcAssertionProvider {
  const audienceOverride =
    options?.audience !== undefined ? validateAudience(options.audience) : undefined;
  const explicitRequestUrl = options?.requestUrl;
  const explicitRequestToken = options?.requestToken;
  const customFetch = options?.fetch;

  return {
    /** Fetch a short-lived GitHub Actions OIDC JWT scoped to the target Fused Engine audience. */
    async getAssertion(context: OidcAssertionContext): Promise<string> {
      const requestUrlRaw = explicitRequestUrl ?? readEnvVar('ACTIONS_ID_TOKEN_REQUEST_URL');
      const requestTokenRaw = explicitRequestToken ?? readEnvVar('ACTIONS_ID_TOKEN_REQUEST_TOKEN');
      // Fail closed when GitHub Actions OIDC environment credentials are missing.
      if (!requestUrlRaw || !requestTokenRaw) {
        throw new Error('GitHub Actions OIDC environment variables are not configured');
      }
      const requestToken = validatePrintableAsciiToken(requestTokenRaw, 'GitHub Actions request token');

      let parsedUrl: URL;
      // Reject malformed URLs without echoing potential query secrets.
      try {
        parsedUrl = new URL(requestUrlRaw);
      } catch {
        throw new Error('Invalid GitHub Actions OIDC request URL');
      }
      // Strictly require HTTPS and forbid embedded credentials on the GitHub Actions token endpoint.
      if (parsedUrl.protocol !== 'https:' || parsedUrl.username || parsedUrl.password) {
        throw new Error('GitHub Actions OIDC request URL must use HTTPS without credentials');
      }
      const targetAudience = audienceOverride ?? validateAudience(context.audience);
      parsedUrl.searchParams.set('audience', targetAudience);

      const fetchFn: typeof fetch =
        customFetch !== undefined ? customFetch : (input, init) => globalThis.fetch(input, init);
      const { signal, didTimeout, cleanup } = createAdapterSignal(DEFAULT_ADAPTER_TIMEOUT_MS, context.signal);
      try {
        // Refuse redirects so ACTIONS_ID_TOKEN_REQUEST_TOKEN can never be forwarded to another origin.
        const response = await fetchFn(parsedUrl.toString(), {
          method: 'GET',
          headers: {
            Accept: 'application/json',
            Authorization: `Bearer ${requestToken}`,
          },
          redirect: 'error',
          signal,
        });
        // Defense-in-depth against custom fetch stubs that ignore `redirect: 'error'`.
        if (response.redirected === true || (response.status >= 300 && response.status < 400)) {
          void response.body?.cancel().catch(() => {});
          throw new Error('GitHub Actions OIDC endpoint attempted redirect');
        }
        // Fail closed on any non-2xx OIDC provider status without echoing upstream diagnostics.
        if (!response.ok) {
          void response.body?.cancel().catch(() => {});
          throw new Error(`GitHub Actions OIDC request failed with status ${response.status}`);
        }
        const text = await readBoundedAdapterText(response, MAX_ADAPTER_RESPONSE_BYTES);
        let parsed: unknown;
        try {
          parsed = JSON.parse(text);
        } catch {
          throw new Error('GitHub Actions OIDC response was not valid JSON');
        }
        // Require a plain JSON object containing a bounded printable-ASCII `value` JWT string.
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
          throw new Error('GitHub Actions OIDC response was malformed');
        }
        return validatePrintableAsciiToken((parsed as Record<string, unknown>).value, 'GitHub Actions OIDC token');
      } catch (error) {
        // Surface timeout distinctly without leaking bearer tokens or URLs.
        if (didTimeout()) {
          throw new Error('GitHub Actions OIDC request timed out');
        }
        throw error;
      } finally {
        cleanup();
      }
    },
  };
}

/** Build a GCP metadata identity adapter with configurable timeout (internal helper for explicit vs auto-detect). */
function createGcpMetadataAdapter(options: GcpMetadataOptions | undefined, timeoutMs: number): OidcAssertionProvider {
  const audienceOverride =
    options?.audience !== undefined ? validateAudience(options.audience) : undefined;
  const customFetch = options?.fetch;

  return {
    /** Fetch a signed identity JWT from the hardcoded GCP instance metadata endpoint. */
    async getAssertion(context: OidcAssertionContext): Promise<string> {
      const targetAudience = audienceOverride ?? validateAudience(context.audience);
      // Use the hardcoded link-local metadata IP/path so callers or env vars can never redirect it (SSRF guard).
      const url = `${GCP_METADATA_IDENTITY_URL}?audience=${encodeURIComponent(targetAudience)}&format=full`;
      const fetchFn: typeof fetch =
        customFetch !== undefined ? customFetch : (input, init) => globalThis.fetch(input, init);
      const { signal, didTimeout, cleanup } = createAdapterSignal(timeoutMs, context.signal);
      try {
        // Require Metadata-Flavor: Google and block redirects fail-closed.
        const response = await fetchFn(url, {
          method: 'GET',
          headers: {
            'Metadata-Flavor': 'Google',
          },
          redirect: 'error',
          signal,
        });
        // Reject any redirected response even if a custom fetch ignores `redirect: 'error'`.
        if (response.redirected === true || (response.status >= 300 && response.status < 400)) {
          void response.body?.cancel().catch(() => {});
          throw new Error('GCP metadata endpoint attempted redirect');
        }
        // Fail closed on non-2xx metadata responses.
        if (!response.ok) {
          void response.body?.cancel().catch(() => {});
          throw new Error(`GCP metadata request failed with status ${response.status}`);
        }
        const raw = await readBoundedAdapterText(response, MAX_ADAPTER_RESPONSE_BYTES);
        const trimmed = raw.replace(/^[\r\n]+|[\r\n]+$/g, '');
        return validatePrintableAsciiToken(trimmed, 'GCP metadata identity token');
      } catch (error) {
        // Surface timeout cleanly without exposing internal transport details.
        if (didTimeout()) {
          throw new Error('GCP metadata identity request timed out');
        }
        throw error;
      } finally {
        cleanup();
      }
    },
  };
}

/**
 * Create a GCP Cloud Run / GKE / GCE metadata identity token assertion adapter.
 *
 * Always requests the hardcoded link-local metadata URL with `Metadata-Flavor: Google`,
 * no redirects, bounded response size, and strict JWT validation.
 */
export function gcpMetadata(options?: GcpMetadataOptions): OidcAssertionProvider {
  return createGcpMetadataAdapter(options, DEFAULT_ADAPTER_TIMEOUT_MS);
}

/**
 * Create an AWS EKS Pod Identity / IRSA web identity token file assertion adapter.
 *
 * Reads `AWS_WEB_IDENTITY_TOKEN_FILE` (or explicit `tokenFile`) fresh on every refresh
 * with zero AWS SDK dependencies.
 */
export function awsWebIdentity(options?: AwsWebIdentityOptions): OidcAssertionProvider {
  const explicitFile =
    options?.tokenFile !== undefined ? validateTokenFilePath(options.tokenFile, 'awsWebIdentity tokenFile') : undefined;

  return {
    /** Re-read the AWS web identity JWT file fresh on every exchange attempt. */
    async getAssertion(context: OidcAssertionContext): Promise<string> {
      // Short-circuit cleanly when the caller already cancelled the exchange.
      if (context.signal?.aborted) {
        throw new Error('OIDC assertion request cancelled');
      }
      const tokenFile = explicitFile ?? readEnvVar('AWS_WEB_IDENTITY_TOKEN_FILE');
      // Fail closed when neither explicit tokenFile nor AWS_WEB_IDENTITY_TOKEN_FILE is configured.
      if (!tokenFile) {
        throw new Error('AWS_WEB_IDENTITY_TOKEN_FILE is not configured');
      }
      return readTokenFileFresh(validateTokenFilePath(tokenFile, 'AWS_WEB_IDENTITY_TOKEN_FILE'));
    },
  };
}

/**
 * Create a custom workload OIDC assertion adapter backed by a caller-supplied callback.
 *
 * Propagates `audience` and `signal` while validating that the returned JWT is bounded
 * printable ASCII (`<= 8192` bytes).
 */
export function custom(
  provider: (context: OidcAssertionContext) => string | Promise<string>,
): OidcAssertionProvider {
  // Reject non-callable custom assertion providers immediately at construction time.
  if (typeof provider !== 'function') {
    throw new Error('Invalid Fused custom assertion provider');
  }
  return {
    /** Invoke the caller's assertion callback and enforce wire token safety checks. */
    async getAssertion(context: OidcAssertionContext): Promise<string> {
      // Short-circuit before invoking user callbacks when already aborted.
      if (context.signal?.aborted) {
        throw new Error('OIDC assertion request cancelled');
      }
      const jwt = await provider({ audience: context.audience, signal: context.signal });
      return validatePrintableAsciiToken(jwt, 'OIDC assertion');
    },
  };
}

/** Validate an optional explicit path to the `fused-cli` binary, rejecting control chars and flag-like values. */
function validateCliBinaryPath(binaryPath: unknown): string {
  // Reject empty strings, control characters, NUL bytes, or leading hyphens before execFile.
  if (
    typeof binaryPath !== 'string' ||
    !binaryPath ||
    binaryPath.trim().length === 0 ||
    /[\x00-\x1f\x7f]/.test(binaryPath) ||
    binaryPath.startsWith('-')
  ) {
    throw new Error('Invalid Fused cliDevAuth binaryPath');
  }
  return binaryPath;
}

/** Invoke `fused-cli grant mint <grant> --json` without a shell and parse its bounded JSON output. */
async function invokeCliDevMint(
  grant: string,
  binaryPath: string,
  origin: string,
  createError: (code: string, status: number, retryable: boolean) => Error,
  signal?: AbortSignal,
): Promise<MintedToken> {
  // Enforce dev-only safety gate at execution time as well as client bind time.
  if (!isCliDevAuthAllowed(origin)) {
    throw createError('CLI_DEV_AUTH_FORBIDDEN', 403, false);
  }
  const validGrant = validateCliArgIdentifier(grant, MAX_GRANT_LENGTH, 'grant');
  const validBinary = validateCliBinaryPath(binaryPath);
  const args: readonly string[] = ['grant', 'mint', validGrant, '--json'];

  let childProcess: NodeChildProcessLike;
  // Fail clearly if local CLI dev auth is invoked in a non-Node runtime.
  try {
    childProcess = await loadNodeBuiltin<NodeChildProcessLike>('child_process');
  } catch {
    throw createError('CLI_DEV_AUTH_UNAVAILABLE', 0, false);
  }

  const stdout = await new Promise<string>((resolve, reject) => {
    // Execute fused-cli directly via execFile (zero shell interpolation) with bounded stdout and 10s timeout.
    childProcess.execFile(
      validBinary,
      args,
      {
        timeout: DEFAULT_ADAPTER_TIMEOUT_MS,
        maxBuffer: MAX_ADAPTER_RESPONSE_BYTES,
        signal,
        windowsHide: true,
        encoding: 'utf8',
      },
      (error, out) => {
        // Collapse process stderr/command details to a sanitized error so CLI diagnostics never leak secrets.
        if (error) {
          reject(createError(signal?.aborted ? 'RUNTIME_CANCELLED' : 'CLI_DEV_AUTH_FAILED', 0, false));
          return;
        }
        resolve(out);
      },
    );
  });

  let parsed: unknown;
  // Parse strictly bounded JSON output emitted by `fused-cli grant mint <grant> --json`.
  try {
    parsed = JSON.parse(stdout);
  } catch {
    throw createError('RUNTIME_RESPONSE_INVALID', 0, false);
  }
  // Require a plain JSON object from `fused-cli grant mint <grant> --json` before extracting token fields.
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw createError('RUNTIME_RESPONSE_INVALID', 0, false);
  }
  return parseMintedTokenPayload(parsed as Record<string, unknown>, 200, createError, true);
}

/**
 * Create a local-development-only authentication provider backed by `fused-cli grant mint`.
 *
 * Permitted ONLY when `FUSED_ALLOW_CLI_DEV_AUTH=1` or `engineUrl` targets loopback
 * (`127.x.x.x`, `localhost`, or `[::1]`). Directly returns the CLI-minted runtime token
 * without performing a redundant `POST /v1/tokens/exchange` hop.
 */
export function cliDevAuth(options?: CliDevAuthOptions): FusedAuthProvider & OidcAssertionProvider {
  const configuredGrant =
    options?.grant !== undefined ? validateCliArgIdentifier(options.grant, MAX_GRANT_LENGTH, 'grant') : undefined;
  const configuredBinary =
    options?.binaryPath !== undefined ? validateCliBinaryPath(options.binaryPath) : 'fused-cli';

  const directHandler: CliDevDirectHandler = {
    grant: configuredGrant,
    binaryPath: configuredBinary,
  };

  const provider: InternalCliDevProvider = {
    kind: 'cli_dev_auth',
    /** Return an explicit error if invoked as a raw OIDC assertion outside `oidc()` or `createFused()`. */
    async getAssertion(): Promise<string> {
      throw new Error('cliDevAuth mints Fused runtime tokens directly and cannot be called as a standalone OIDC assertion');
    },
    [CLI_DEV_ADAPTER_SYMBOL]: directHandler,
    /** Bind `cliDevAuth({ grant })` directly to a client's singleflight proactive-refresh manager. */
    [AUTH_BINDER_SYMBOL](bindings: AuthRuntimeBindings): BoundAuthSession {
      // Require an explicit grant when using cliDevAuth directly as `auth: cliDevAuth({ grant })`.
      if (configuredGrant === undefined) {
        throw new Error('cliDevAuth requires a grant when used directly as an auth provider');
      }
      // Enforce the local-dev-only security gate immediately at client creation time.
      if (!isCliDevAuthAllowed(bindings.origin)) {
        throw new Error(
          'cliDevAuth is disabled for non-loopback Engine origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set',
        );
      }
      return createSingleflightTokenSession(
        bindings,
        async signal =>
          invokeCliDevMint(configuredGrant, configuredBinary, bindings.origin, bindings.createError, signal),
        undefined,
      );
    },
  };
  return provider;
}

/**
 * Create a singleflight + proactive-refresh token manager backed strictly by private closures.
 *
 * Guarantees minted JWTs never appear on client properties, `JSON.stringify`, or errors,
 * coalesces concurrent cold-start / hard-floor refreshes to 1 exchange, and triggers
 * non-blocking background refresh within `min(60s, floor(ttl * 0.20))`.
 */
function createSingleflightTokenSession(
  bindings: AuthRuntimeBindings,
  refreshFn: (signal: AbortSignal) => Promise<MintedToken>,
  mintOneOffFn:
    | ((request?: MintTokenRequest<unknown>, requestOptions?: RuntimeRequestOptions) => Promise<MintedToken>)
    | undefined,
): BoundAuthSession {
  // Keep cached bearer token strictly inside closure scope — never attached to any exported object.
  let cached: CachedMintedToken | undefined;
  let inFlight: SingleflightRefresh | undefined;
  let generation = 0;

  /** Start a coalesced singleflight token refresh bound to the current invalidation generation. */
  function startRefresh(background: boolean): SingleflightRefresh {
    const refreshGen = generation;
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), bindings.timeoutMs);

    let entry!: SingleflightRefresh;
    const promise = (async () => {
      try {
        const minted = await refreshFn(controller.signal);
        const ttlMs = minted.expiresIn * 1000;
        const refreshLeadMs = Math.min(MAX_REFRESH_LEAD_MS, Math.floor(ttlMs * 0.2));
        const hardFloorMs = Math.min(MAX_HARD_FLOOR_MS, Math.floor(ttlMs * 0.05));
        // Only install the refreshed token if no newer 401 invalidation superseded this generation.
        if (generation === refreshGen) {
          cached = {
            token: minted.accessToken,
            expiresAtMonoMs: monotonicNowMs() + ttlMs,
            refreshLeadMs,
            hardFloorMs,
          };
        }
        return minted.accessToken;
      } finally {
        clearTimeout(timer);
        // Clear inFlight only when this refresh is still the active singleflight entry.
        if (inFlight === entry) {
          inFlight = undefined;
        }
      }
    })();

    entry = {
      generation: refreshGen,
      background,
      controller,
      waiters: 0,
      promise,
    };

    // Prevent unhandled rejection crashes when a background proactive refresh fails.
    if (background) {
      entry.promise.catch(() => {});
    }
    inFlight = entry;
    return entry;
  }

  /** Wait on a shared singleflight refresh while honoring per-caller cancellation cleanly. */
  async function awaitSingleflight(entry: SingleflightRefresh, callerSignal?: AbortSignal): Promise<string> {
    entry.waiters += 1;
    let onCallerAbort: (() => void) | undefined;
    try {
      // Fast-path when the caller supplied no AbortSignal.
      if (!callerSignal) {
        return await entry.promise;
      }
      return await new Promise<string>((resolve, reject) => {
        // Reject immediately if the signal aborted between checks.
        if (callerSignal.aborted) {
          reject(bindings.createError('RUNTIME_CANCELLED', 0, false));
          return;
        }
        onCallerAbort = () => {
          reject(bindings.createError('RUNTIME_CANCELLED', 0, false));
        };
        callerSignal.addEventListener('abort', onCallerAbort, { once: true });
        entry.promise.then(resolve, reject);
      });
    } finally {
      entry.waiters -= 1;
      // Remove per-caller abort listener so long-lived AbortSignals never retain singleflight promises.
      if (callerSignal && onCallerAbort) {
        callerSignal.removeEventListener('abort', onCallerAbort);
      }
      // Cancel the shared foreground exchange only if every waiting caller has aborted,
      // and detach inFlight immediately so a newly arriving caller never attaches to the dying refresh.
      if (callerSignal?.aborted && !entry.background && entry.waiters === 0) {
        if (inFlight === entry) {
          inFlight = undefined;
        }
        entry.promise.catch(() => {});
        entry.controller.abort();
      }
    }
  }

  return {
    /** Return a valid cached token, kick off background refresh in lead window, or await singleflight refresh. */
    async getToken(requestOptions?: RuntimeRequestOptions): Promise<string> {
      const callerSignal = requestOptions?.signal;
      // Fail fast with RUNTIME_CANCELLED if the caller already aborted before acquiring a token.
      if (callerSignal?.aborted) {
        throw bindings.createError('RUNTIME_CANCELLED', 0, false);
      }

      // Evaluate cached token freshness strictly against the monotonic clock.
      if (cached !== undefined) {
        const remainingMs = cached.expiresAtMonoMs - monotonicNowMs();
        // Remaining TTL outside the refresh lead window returns immediately with zero network overhead.
        if (remainingMs > cached.refreshLeadMs) {
          return cached.token;
        }
        // Remaining TTL inside the proactive window returns cached token immediately and refreshes in background.
        if (remainingMs > cached.hardFloorMs) {
          if (inFlight === undefined) {
            startRefresh(true);
          }
          return cached.token;
        }
      }

      // Cold start or remaining TTL <= hardFloor: coalesce all concurrent callers onto one refresh.
      const active = inFlight ?? startRefresh(false);
      return awaitSingleflight(active, callerSignal);
    },

    /** Evict a rejected token on HTTP 401 without disturbing a fresher token minted by another caller. */
    invalidate(failedToken: string): void {
      // Only evict and bump generation when the rejected token is still the cached credential.
      if (cached !== undefined && cached.token === failedToken) {
        cached = undefined;
        generation += 1;
        // Detach any older-generation in-flight refresh so the post-401 retry fetches a guaranteed fresh token.
        if (inFlight !== undefined && inFlight.generation < generation) {
          inFlight = undefined;
        }
      }
    },

    /** Mint a one-off narrowed token without mutating the client's cached session token. */
    async mint(request?: MintTokenRequest<unknown>, requestOptions?: RuntimeRequestOptions): Promise<MintedToken> {
      // Fail closed when the client's auth provider does not support OIDC exchange minting.
      if (mintOneOffFn === undefined) {
        throw bindings.createError('AUTH_MINT_UNSUPPORTED', 400, false);
      }
      return mintOneOffFn(request, requestOptions);
    },
  };
}

/** Auto-detect the workload identity source: K8s SA -> GitHub Actions -> GCP metadata -> AWS -> CLI dev auth. */
async function resolveAutoDetectedSource(
  grant: string,
  audience: string,
  allowCliDevFallback: boolean,
  bindings: AuthRuntimeBindings,
  signal: AbortSignal,
): Promise<
  | { kind: 'assertion'; provider: OidcAssertionProvider; firstJwt?: string }
  | { kind: 'cli_dev'; firstMinted: MintedToken }
> {
  // 1. Check Kubernetes projected ServiceAccount token files first (local, zero network).
  if ((await localFileExists(DEFAULT_K8S_TOKEN_PATH)) || (await localFileExists(FALLBACK_K8S_TOKEN_PATH))) {
    return { kind: 'assertion', provider: k8sServiceAccount() };
  }
  // 2. Check GitHub Actions OIDC environment variables next (local env presence check).
  if (readEnvVar('ACTIONS_ID_TOKEN_REQUEST_URL') && readEnvVar('ACTIONS_ID_TOKEN_REQUEST_TOKEN')) {
    return { kind: 'assertion', provider: githubActions({ fetch: bindings.fetchImpl }) };
  }
  // 3. Probe GCP instance metadata with a tight timeout so non-GCP hosts fall through quickly.
  try {
    const gcpProbe = createGcpMetadataAdapter({ fetch: bindings.fetchImpl }, AUTO_DETECT_GCP_TIMEOUT_MS);
    const jwt = await gcpProbe.getAssertion({ audience, signal });
    return { kind: 'assertion', provider: gcpMetadata({ fetch: bindings.fetchImpl }), firstJwt: jwt };
  } catch {
    // Non-GCP environments fail or time out the link-local metadata probe and continue down the chain.
  }
  // 4. Check AWS EKS Pod Identity / IRSA web identity token file environment variable.
  if (readEnvVar('AWS_WEB_IDENTITY_TOKEN_FILE')) {
    return { kind: 'assertion', provider: awsWebIdentity() };
  }
  // 5. Fall back to local `fused-cli grant mint` ONLY when allowed in dev and no OIDC-only narrowing is requested.
  if (allowCliDevFallback && isCliDevAuthAllowed(bindings.origin)) {
    const minted = await invokeCliDevMint(grant, 'fused-cli', bindings.origin, bindings.createError, signal);
    return { kind: 'cli_dev', firstMinted: minted };
  }
  throw bindings.createError('OIDC_ASSERTION_UNAVAILABLE', 0, false);
}

/**
 * Create an OIDC auto-minting authentication provider for a Fused Execution Grant.
 *
 * Exchanges short-lived workload OIDC assertions (plus optional end-user `actorToken`
 * and monotonic `narrow` controls) at `POST /v1/tokens/exchange`, caches minted JWTs
 * strictly in private closure memory, refreshes proactively, and coalesces concurrent callers.
 */
export function oidc<TCatalog = FusedCatalog>(options: OidcOptions<TCatalog>): FusedAuthProvider {
  // Reject missing or non-object OIDC provider options upfront.
  if (!options || typeof options !== 'object') {
    throw new Error('Fused oidc options are required');
  }
  const grant = validateGrantName(options.grant);
  const audienceOverride =
    options.audience !== undefined ? validateAudience(options.audience) : undefined;
  validateActorTokenSource(options.actorToken);

  // Pre-validate static narrowing options at construction time so invalid configs fail synchronously.
  const prevalidatedNarrow: Record<string, unknown> = {};
  attachExchangeNarrowing(prevalidatedNarrow, options.narrow as OidcNarrowOptions<unknown> | undefined);

  const explicitAssertion = options.assertion;
  // Verify explicit assertion providers implement `getAssertion`.
  if (explicitAssertion !== undefined && typeof explicitAssertion?.getAssertion !== 'function') {
    throw new Error('Invalid Fused OIDC assertion provider');
  }

  // Keep options strictly inside closure scope — returned object exposes only non-secret `kind`.
  const provider: InternalAuthProvider = {
    kind: 'oidc',
    /** Bind this OIDC provider to a client's normalized Engine origin and HTTP transport hooks. */
    [AUTH_BINDER_SYMBOL](bindings: AuthRuntimeBindings): BoundAuthSession {
      const targetAudience = audienceOverride ?? bindings.origin;
      const cliAdapter = (explicitAssertion as Partial<InternalCliDevProvider> | undefined)?.[CLI_DEV_ADAPTER_SYMBOL];

      // Handle `oidc({ grant, assertion: cliDevAuth(...) })` directly without double-exchanging.
      if (cliAdapter !== undefined) {
        // Fail closed when cliDevAuth is combined with narrowing or actorToken rather than silently dropping them.
        if (options.narrow !== undefined || options.actorToken !== undefined) {
          throw new Error('cliDevAuth does not support narrow or actorToken; use an OIDC assertion provider instead');
        }
        // Enforce the local-dev-only security gate immediately at bind time.
        if (!isCliDevAuthAllowed(bindings.origin)) {
          throw new Error(
            'cliDevAuth is disabled for non-loopback Engine origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set',
          );
        }
        return createSingleflightTokenSession(
          bindings,
          async signal =>
            invokeCliDevMint(grant, cliAdapter.binaryPath, bindings.origin, bindings.createError, signal),
          undefined,
        );
      }

      // Memoize auto-detected workload source so subsequent 8-minute refreshes do not re-probe unreachable metadata IPs.
      let detectedAssertion: OidcAssertionProvider | undefined = explicitAssertion;
      let detectedCliDev = false;

      /** Acquire a workload assertion JWT and exchange it via `POST /v1/tokens/exchange` JSON mode. */
      async function exchangeOnce(
        exchangeGrant: string,
        narrowWire: Record<string, unknown>,
        actorSource: ActorTokenSource | undefined,
        requestOptions?: RuntimeRequestOptions,
      ): Promise<MintedToken> {
        const signal = requestOptions?.signal;
        // Short-circuit cleanly when already cancelled before fetching an assertion.
        if (signal?.aborted) {
          throw bindings.createError('RUNTIME_CANCELLED', 0, false);
        }

        let subjectToken: string | undefined;
        // Only permit CLI dev auth auto-fallback when no OIDC-only narrowing or actor_token constraints exist.
        const allowCliDevFallback = Object.keys(narrowWire).length === 0 && actorSource === undefined;
        // Run auto-detection on first exchange when no explicit assertion adapter was provided.
        if (detectedAssertion === undefined && !detectedCliDev) {
          const detected = await resolveAutoDetectedSource(
            exchangeGrant,
            targetAudience,
            allowCliDevFallback,
            bindings,
            signal ?? new AbortController().signal,
          );
          // Use local CLI dev auth directly when auto-detection selected it, avoiding a second exchange hop.
          if (detected.kind === 'cli_dev') {
            detectedCliDev = true;
            return detected.firstMinted;
          }
          detectedAssertion = detected.provider;
          subjectToken = detected.firstJwt;
        }

        // Subsequent refreshes after auto-detecting CLI dev auth continue minting directly via CLI.
        if (detectedCliDev) {
          return invokeCliDevMint(exchangeGrant, 'fused-cli', bindings.origin, bindings.createError, signal);
        }

        // Obtain a fresh workload OIDC JWT unless the auto-detect GCP probe already fetched one for this attempt.
        if (subjectToken === undefined) {
          let rawAssertion: string;
          try {
            rawAssertion = await detectedAssertion!.getAssertion({ audience: targetAudience, signal });
          } catch (err) {
            // Preserve cancellation errors while sanitizing arbitrary adapter errors so secrets never leak.
            if (signal?.aborted) {
              throw bindings.createError('RUNTIME_CANCELLED', 0, false);
            }
            // Preserve already-sanitized FusedRuntimeError instances from nested adapters.
            if (err instanceof Error && err.name === 'FusedRuntimeError') {
              throw err;
            }
            throw bindings.createError('OIDC_ASSERTION_FAILED', 0, false);
          }
          try {
            subjectToken = validatePrintableAsciiToken(rawAssertion, 'OIDC assertion');
          } catch {
            throw bindings.createError('OIDC_ASSERTION_INVALID', 0, false);
          }
        }

        let actorJwt: string | undefined;
        // Resolve optional end-user actor JWT fresh on every exchange attempt.
        try {
          actorJwt = await resolveActorToken(actorSource, signal);
        } catch {
          // Attribute caller abort during dynamic actorToken lookup cleanly to cancellation.
          if (signal?.aborted) {
            throw bindings.createError('RUNTIME_CANCELLED', 0, false);
          }
          throw bindings.createError('OIDC_ACTOR_TOKEN_INVALID', 0, false);
        }

        const wire: Record<string, unknown> = {
          grant: exchangeGrant,
          subject_token: subjectToken,
          ...narrowWire,
        };
        // Omit actor_token on the wire when absent.
        if (actorJwt !== undefined) {
          wire.actor_token = actorJwt;
        }

        const envelope = await bindings.sendUnauthenticatedJson(
          '/v1/tokens/exchange',
          JSON.stringify(wire),
          requestOptions,
        );
        return parseMintedTokenPayload(envelope.payload, envelope.status, bindings.createError, false);
      }

      /** Mint a one-off narrowed token via `POST /v1/tokens/exchange` without touching the client's cached token. */
      async function mintOneOff(
        request?: MintTokenRequest<unknown>,
        requestOptions?: RuntimeRequestOptions,
      ): Promise<MintedToken> {
        // Reject non-object mint requests when provided.
        if (request !== undefined && (!request || typeof request !== 'object' || Array.isArray(request))) {
          throw new Error('Invalid Fused mint request');
        }
        const mintGrant = request?.grant !== undefined ? validateGrantName(request.grant) : grant;
        validateActorTokenSource(request?.actorToken);
        const mintNarrowWire: Record<string, unknown> = {};
        attachExchangeNarrowing(mintNarrowWire, request);
        // Prefer per-call actorToken when supplied; otherwise inherit provider actorToken if configured.
        const effectiveActor = request?.actorToken !== undefined ? request.actorToken : options.actorToken;
        // Refuse silent narrowing drop if local CLI dev auth was auto-selected instead of an OIDC assertion.
        if (detectedCliDev && (Object.keys(mintNarrowWire).length > 0 || effectiveActor !== undefined)) {
          throw bindings.createError('AUTH_MINT_UNSUPPORTED', 400, false);
        }
        return exchangeOnce(mintGrant, mintNarrowWire, effectiveActor, requestOptions);
      }

      return createSingleflightTokenSession(
        bindings,
        signal => exchangeOnce(grant, prevalidatedNarrow, options.actorToken, { signal }),
        mintOneOff,
      );
    },
  };

  return provider;
}

/** Type guard confirming a value is an internal Fused dynamic authentication provider. */
export function isFusedAuthProvider(value: unknown): value is FusedAuthProvider {
  // Check for the private binder symbol so arbitrary plain objects cannot masquerade as auth providers.
  return (
    value !== null &&
    typeof value === 'object' &&
    typeof (value as Partial<InternalAuthProvider>)[AUTH_BINDER_SYMBOL] === 'function'
  );
}

/** Bind a validated `FusedAuthProvider` to a client's Engine origin and HTTP transport callbacks. */
export function bindAuthProvider(provider: FusedAuthProvider, bindings: AuthRuntimeBindings): BoundAuthSession {
  // Reject objects missing the internal binder contract cleanly.
  if (!isFusedAuthProvider(provider)) {
    throw new Error('A valid Fused auth provider is required');
  }
  return (provider as InternalAuthProvider)[AUTH_BINDER_SYMBOL](bindings);
}
