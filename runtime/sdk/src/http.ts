import type { ExecutionRequest, OperationOptions, Selector, Transport } from './types.js';
import {
  CONTROL_CHAR_PATTERN,
  MAX_HTTP_SELECTOR_BYTES,
  MAX_INPUT_BYTES,
  utf8ByteLength,
  validateIdempotencyKey,
  validateOperation,
  validateOptionalUuid,
  validatePaginationMaxPages,
  validateSelectorValue,
  validateToken,
} from './validation.js';

const MAX_FAMILY_ID_BYTES = 256;

/** Lifecycle states reported by Engine's v2 execution receipt envelope. */
export type AppExecutionStatus = 'queued' | 'running' | 'succeeded' | 'failed' | 'indeterminate';

/** Execution provenance mode recorded by Engine for each attempt. */
export type AppExecutionMode = 'live' | 'replay' | 'rerun';

/** Tuneable client-side Idempotency-Key allocation policy for an operation call. */
export type AppIdempotencyMode = 'on' | 'off' | 'required';

/** Bounded error body returned inside Engine execution and HTTP error envelopes. */
export interface AppExecutionErrorBody {
  code: string;
  message: string;
  details?: unknown;
}

/** Static bearer token or lazy provider invoked per request so rotating tokens stay fresh. */
export type AppHttpTokenProvider = string | (() => string | Promise<string>);

/** Non-secret routing selectors accepted by the Engine REST execution endpoint. */
export interface HttpSelector extends Selector {
  environment?: string;
}

/** Minimal fetch response surface required by the universal HTTP transport. */
export interface FetchResponseLike {
  ok: boolean;
  status: number;
  json(): Promise<unknown>;
}

/** Minimal fetch signature compatible with Web fetch and lightweight test stubs. */
export interface FetchLike {
  (input: string, init: { method: string; headers: Record<string, string>; body: string; signal?: AbortSignal }): Promise<FetchResponseLike>;
}

/** Full v2 execution receipt returned by Engine's POST /v1/apps/{familyId}/executions route. */
export interface AppExecutionReceipt<TOutput = unknown> {
  operation: string;
  appFamilyId: string;
  version: string;
  executionId: string;
  status: AppExecutionStatus;
  mode: AppExecutionMode;
  output?: TOutput;
  error?: AppExecutionErrorBody;
  runId?: string;
  attempt?: number;
  readHandle?: string;
  createdAt: string;
  completedAt?: string;
  idempotencyKey?: string;
  sourceExecutionId?: string;
  sourceScheduleId?: string;
  sourceWebhookEventId?: string;
  bucketId?: string;
}

/** Configuration for constructing an edge-pure Fused HTTP execution client. */
export interface AppHttpClientOptions {
  engineUrl: string;
  familyId: string;
  token: AppHttpTokenProvider;
  expectedAppId?: string;
  bucketId?: string;
  selector?: HttpSelector;
  pagination?: { maxPages: number };
  fetch?: FetchLike;
}

/** Per-invocation overrides accepted by invoke and invokeWithReceipt. */
export interface AppHttpCallOptions extends Omit<OperationOptions, 'selector'> {
  expectedAppId?: string;
  selector?: HttpSelector;
  signal?: AbortSignal;
  /** Caller opt-out for automatic Idempotency-Key generation; rejected without an explicit key when mode is "required". */
  idempotency?: boolean;
  /** Per-operation key allocation policy ("on" | "off" | "required"); defaults to "on" when omitted. */
  idempotencyMode?: AppIdempotencyMode;
}

/** Metadata carried by AppHttpError for structured error handling without raw body leaks. */
export interface AppHttpErrorInit {
  status: number;
  code: string;
  message: string;
  executionId?: string;
  appFamilyId?: string;
  version?: string;
  idempotencyKey?: string;
  envelope?: AppExecutionReceipt<unknown>;
  details?: unknown;
  cause?: unknown;
}

/** Structured error thrown for HTTP failures, transport failures, and non-succeeded receipts. */
export class AppHttpError extends Error {
  readonly status: number;
  readonly code: string;
  readonly executionId?: string;
  readonly appFamilyId?: string;
  readonly version?: string;
  readonly idempotencyKey?: string;
  readonly envelope?: AppExecutionReceipt<unknown>;
  readonly details?: unknown;

  /** Preserve bounded Engine error fields and receipt identity for caller recovery logic. */
  constructor(init: AppHttpErrorInit) {
    // Only forward cause when present so runtimes without cause data stay clean.
    super(init.message, init.cause === undefined ? undefined : { cause: init.cause });
    this.name = 'AppHttpError';
    this.status = init.status;
    this.code = init.code;
    this.executionId = init.executionId;
    this.appFamilyId = init.appFamilyId;
    this.version = init.version;
    this.idempotencyKey = init.idempotencyKey;
    this.envelope = init.envelope;
    this.details = init.details;
  }
}

/** Narrow unknown JSON payloads to plain objects before reading contract fields. */
function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

/** Validate and normalize an Engine HTTP(S) base URL without embedded credentials. */
function normalizeEngineUrl(raw: string): string {
  // Reject blank values, surrounding whitespace, or control chars before URL parsing normalizes them.
  if (!raw || raw.trim() !== raw || /[\x00-\x20\\?#]/.test(raw)) {
    throw new Error('Invalid Engine HTTP URL');
  }
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    // Convert parser errors into a consistent configuration error message.
    throw new Error('Invalid Engine HTTP URL');
  }
  // Only HTTP and HTTPS schemes are supported by the REST execution transport.
  if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') {
    throw new Error('Engine HTTP URL must use https or http');
  }
  // Credentials, query strings, and fragments must never travel inside a configured base URL.
  if (parsed.username || parsed.password || parsed.search || parsed.hash) {
    throw new Error('Engine HTTP URL must not contain credentials, query parameters, or fragments');
  }
  const pathname = parsed.pathname.replace(/\/+$/, '');
  return `${parsed.origin}${pathname}`;
}

/** Validate a non-empty app family ID or canonical app name before placing it in the URL path. */
function validateFamilyId(value: string): string {
  // Reject blank, padded, control-character, or oversized path references upfront.
  if (!value || value.trim() !== value || CONTROL_CHAR_PATTERN.test(value) || utf8ByteLength(value) > MAX_FAMILY_ID_BYTES) {
    throw new Error('Invalid Fused app familyId');
  }
  return value;
}

/** Generate a fresh UUID idempotency key via Web Crypto for edge compatibility. */
function generateIdempotencyKey(): string {
  // Fail explicitly if the runtime lacks standard Web Crypto UUID generation.
  if (typeof globalThis.crypto?.randomUUID !== 'function') {
    throw new Error('globalThis.crypto.randomUUID is required when idempotencyKey is omitted');
  }
  return globalThis.crypto.randomUUID();
}

/** Resolve whether to send an explicit, auto-generated, or omitted Idempotency-Key for one logical call. */
function resolveIdempotencyKey(callOptions: AppHttpCallOptions): string | undefined {
  const mode = callOptions.idempotencyMode ?? 'on';
  // Reject unknown policy strings before dispatching any request.
  if (mode !== 'on' && mode !== 'off' && mode !== 'required') {
    throw new Error('Invalid Fused idempotencyMode');
  }
  // Reject non-boolean opt-out values so callers cannot accidentally bypass required idempotency.
  if (callOptions.idempotency !== undefined && typeof callOptions.idempotency !== 'boolean') {
    throw new Error('Invalid Fused idempotency option');
  }
  // An explicit caller-supplied key always takes precedence and is sent across every mode.
  if (callOptions.idempotencyKey !== undefined) {
    return validateIdempotencyKey(callOptions.idempotencyKey);
  }
  // Caller opt-out skips auto-generation on "on"/"off", while failing loudly when the operation requires a key.
  if (callOptions.idempotency === false) {
    if (mode === 'required') {
      throw new Error('Idempotency key is required for this operation');
    }
    return undefined;
  }
  // Operations declared "off" omit Idempotency-Key unless the caller supplied one explicitly.
  if (mode === 'off') {
    return undefined;
  }
  return validateIdempotencyKey(generateIdempotencyKey());
}

/** Convert camelCase selector fields into Engine's snake_case REST contract. */
function serializeSelector(selector: HttpSelector | undefined): Record<string, string> | undefined {
  // Leave selector omitted when absent so Engine preserves app-configured routing.
  if (selector === undefined) return undefined;
  const mapping: ReadonlyArray<[keyof HttpSelector, string]> = [
    ['environment', 'environment'],
    ['endUserRef', 'end_user_ref'],
    ['authType', 'auth_type'],
    ['authName', 'auth_name'],
    ['resourceId', 'resource_id'],
  ];
  const wire: Record<string, string> = {};
  for (const [key, wireKey] of mapping) {
    const value = selector[key];
    // Absent selector attributes remain unset rather than overriding defaults.
    if (value !== undefined) {
      // Selectors are bounded non-secret identifiers without control characters (REST limit: 256 bytes).
      wire[wireKey] = validateSelectorValue(value, `Invalid Fused selector field: ${key}`, MAX_HTTP_SELECTOR_BYTES);
    }
  }
  // Omit an empty selector object so Engine treats it as unspecified routing.
  return Object.keys(wire).length > 0 ? wire : undefined;
}

/** Validate and serialize optional caller pagination intent to Engine's snake_case shape. */
function serializePagination(pagination: { maxPages: number } | undefined): { max_pages: number } | undefined {
  // Omitting pagination preserves the service's immutable policy limits.
  if (pagination === undefined) return undefined;
  const maxPages = validatePaginationMaxPages(pagination.maxPages);
  return { max_pages: maxPages! };
}

/** Safely serialize the request body while stringifying input once and enforcing the 1 MiB bound. */
function serializeRequestBody(envelopeFields: Record<string, unknown>, input: unknown): string {
  let encodedInput: string | undefined;
  try {
    encodedInput = JSON.stringify(input);
  } catch (error) {
    // Surface circular references or BigInt errors with a stable client message.
    throw new Error('Operation input is not JSON-serializable', { cause: error });
  }
  // Engine requires a concrete JSON input value within its 1 MiB request limit.
  if (encodedInput === undefined || utf8ByteLength(encodedInput) > MAX_INPUT_BYTES) {
    throw new Error('Invalid or oversized operation input');
  }
  // Splice the pre-serialized input fragment directly so large payloads are never serialized twice.
  const serializedFields = JSON.stringify(envelopeFields);
  const prefix = serializedFields.length > 2 ? `${serializedFields.slice(0, -1)},` : '{';
  return `${prefix}"input":${encodedInput}}`;
}

/** Extract an optional string property only when it carries a string value, ignoring mismatched JSON types. */
function readOptionalString(record: Record<string, unknown>, key: string): string | undefined {
  const value = record[key];
  // Treat non-string values as absent rather than coercing numbers, booleans, or objects into IDs.
  return typeof value === 'string' ? value : undefined;
}

/** Extract a bounded error body when a response envelope supplies one, applying caller-provided fallbacks. */
function readErrorBody(
  value: unknown,
  fallbackCode = 'execution_failed',
  fallbackMessage = 'Execution failed',
): AppExecutionErrorBody | undefined {
  // Ignore malformed error fields so callers always receive a predictable shape.
  if (!isRecord(value)) return undefined;
  // Preserve explicit non-empty error code/message fields and substitute context-specific defaults when blank.
  const code = typeof value.code === 'string' && value.code ? value.code : fallbackCode;
  const message = typeof value.message === 'string' && value.message ? value.message : fallbackMessage;
  return value.details === undefined ? { code, message } : { code, message, details: value.details };
}

/** Detect standard Web AbortError rejections so cancellation propagates unwrapped. */
function isAbortError(error: unknown, signal: AbortSignal | undefined): boolean {
  // Treat any rejection observed after caller cancellation as an abort so custom fetch wrappers stay unwrapped.
  if (signal?.aborted) return true;
  return error instanceof Error && error.name === 'AbortError';
}

/** Build a normalized v2 receipt object from a validated Engine JSON payload. */
function normalizeReceipt<TOutput>(
  payload: Record<string, unknown>,
  fallbackOperation: string,
  fallbackIdempotencyKey?: string,
): AppExecutionReceipt<TOutput> {
  const status = readOptionalString(payload, 'status');
  // A 2xx response without a status cannot be treated as a valid v2 receipt.
  if (!status) {
    throw new Error('Execution receipt missing status field');
  }
  const error = readErrorBody(payload.error);
  // Treat an empty server-echoed key as absent so it never masks the client-resolved fallback key.
  const resolvedIdempotencyKey = readOptionalString(payload, 'idempotencyKey') || fallbackIdempotencyKey;
  const receipt: AppExecutionReceipt<TOutput> = {
    operation: readOptionalString(payload, 'operation') ?? fallbackOperation,
    appFamilyId: readOptionalString(payload, 'appFamilyId') ?? '',
    version: readOptionalString(payload, 'version') ?? '',
    executionId: readOptionalString(payload, 'executionId') ?? '',
    status: status as AppExecutionStatus,
    mode: (readOptionalString(payload, 'mode') ?? 'live') as AppExecutionMode,
    createdAt: readOptionalString(payload, 'createdAt') ?? '',
  };
  // Only populate idempotencyKey when either the server or the client resolved a key for this call.
  if (resolvedIdempotencyKey !== undefined) receipt.idempotencyKey = resolvedIdempotencyKey;
  // Preserve optional receipt fields only when present on the server envelope.
  if ('output' in payload && payload.output !== undefined) receipt.output = payload.output as TOutput;
  if (error !== undefined) receipt.error = error;
  const runId = readOptionalString(payload, 'runId');
  if (runId !== undefined) receipt.runId = runId;
  // Preserve numeric attempt counts when Engine reports retry progress on the receipt.
  if (typeof payload.attempt === 'number') receipt.attempt = payload.attempt;
  const readHandle = readOptionalString(payload, 'readHandle');
  if (readHandle !== undefined) receipt.readHandle = readHandle;
  const completedAt = readOptionalString(payload, 'completedAt');
  if (completedAt !== undefined) receipt.completedAt = completedAt;
  const sourceExecutionId = readOptionalString(payload, 'sourceExecutionId');
  if (sourceExecutionId !== undefined) receipt.sourceExecutionId = sourceExecutionId;
  const sourceScheduleId = readOptionalString(payload, 'sourceScheduleId');
  if (sourceScheduleId !== undefined) receipt.sourceScheduleId = sourceScheduleId;
  const sourceWebhookEventId = readOptionalString(payload, 'sourceWebhookEventId');
  if (sourceWebhookEventId !== undefined) receipt.sourceWebhookEventId = sourceWebhookEventId;
  const bucketId = readOptionalString(payload, 'bucketId');
  if (bucketId !== undefined) receipt.bucketId = bucketId;
  return receipt;
}

/**
 * Edge-pure HTTP transport for Fused's POST /v1/apps/{familyId}/executions route.
 * Uses only Web standard APIs (fetch, URL, AbortSignal, TextEncoder, crypto.randomUUID).
 */
export class AppHttpTransport implements Transport {
  private readonly endpointUrl: string;
  private readonly tokenProvider: AppHttpTokenProvider;
  private readonly defaultExpectedAppId?: string;
  private readonly defaultBucketId?: string;
  private readonly defaultSelector?: HttpSelector;
  private readonly defaultPagination?: { maxPages: number };
  private readonly fetchImpl: FetchLike;

  /** Validate immutable client configuration before any request can be issued. */
  constructor(options: AppHttpClientOptions) {
    const baseUrl = normalizeEngineUrl(options.engineUrl);
    const familyId = validateFamilyId(options.familyId);
    // Require either a static token string or a token provider callback.
    if (typeof options.token === 'string') {
      validateToken(options.token, 'A valid Fused execution token is required');
    } else if (typeof options.token !== 'function') {
      throw new Error('A valid Fused execution token is required');
    }
    this.defaultExpectedAppId = validateOptionalUuid(options.expectedAppId, 'Invalid Fused expectedAppId');
    this.defaultBucketId = validateOptionalUuid(options.bucketId, 'Invalid Fused bucketId');
    // Snapshot selector and pagination objects before validating so caller mutation cannot bypass startup checks.
    const defaultSelector = options.selector === undefined ? undefined : { ...options.selector };
    const defaultPagination = options.pagination === undefined ? undefined : { ...options.pagination };
    // Validate default selector and pagination eagerly to catch misconfiguration at startup.
    if (defaultSelector !== undefined) serializeSelector(defaultSelector);
    if (defaultPagination !== undefined) serializePagination(defaultPagination);
    const resolvedFetch = options.fetch ?? (globalThis.fetch as FetchLike | undefined);
    // Refuse to construct a client when no standard fetch implementation exists.
    if (typeof resolvedFetch !== 'function') {
      throw new Error('No fetch implementation is available');
    }
    this.endpointUrl = `${baseUrl}/v1/apps/${encodeURIComponent(familyId)}/executions`;
    this.tokenProvider = options.token;
    this.defaultSelector = defaultSelector;
    this.defaultPagination = defaultPagination;
    this.fetchImpl = resolvedFetch;
  }

  /** Execute an operation via the shared Transport interface and unwrap its output. */
  execute(request: ExecutionRequest): Promise<unknown> {
    return this.invoke(request.endpoint, request.input, request);
  }

  /** Invoke an operation and unwrap envelope.output when execution succeeds. */
  async invoke<TOutput = unknown>(
    operation: string,
    input: unknown,
    callOptions: AppHttpCallOptions = {},
  ): Promise<TOutput> {
    const { httpStatus, receipt } = await this.executeRequest<TOutput>(operation, input, callOptions);
    // Non-succeeded receipts (failed, queued, running, indeterminate) fail loudly on invoke.
    if (receipt.status !== 'succeeded') {
      const code = receipt.error?.code ?? `execution_${receipt.status}`;
      const message = receipt.error?.message ?? `Execution did not succeed (status: ${receipt.status})`;
      throw new AppHttpError({
        status: httpStatus,
        code,
        message,
        executionId: receipt.executionId || undefined,
        appFamilyId: receipt.appFamilyId || undefined,
        version: receipt.version || undefined,
        idempotencyKey: receipt.idempotencyKey || undefined,
        envelope: receipt,
        details: receipt.error?.details,
      });
    }
    return receipt.output as TOutput;
  }

  /** Invoke an operation and return the complete v2 receipt envelope without unwrapping. */
  async invokeWithReceipt<TOutput = unknown>(
    operation: string,
    input: unknown,
    callOptions: AppHttpCallOptions = {},
  ): Promise<AppExecutionReceipt<TOutput>> {
    const { receipt } = await this.executeRequest<TOutput>(operation, input, callOptions);
    return receipt;
  }

  /** Resolve auth, validate inputs, send one POST request, and normalize the response receipt. */
  private async executeRequest<TOutput>(
    operation: string,
    input: unknown,
    callOptions: AppHttpCallOptions,
  ): Promise<{ httpStatus: number; receipt: AppExecutionReceipt<TOutput> }> {
    callOptions.signal?.throwIfAborted();
    const validatedOperation = validateOperation(operation, 'Invalid Fused operation');
    const expectedAppId = validateOptionalUuid(callOptions.expectedAppId ?? this.defaultExpectedAppId, 'Invalid Fused expectedAppId');
    const bucketId = validateOptionalUuid(callOptions.bucketId ?? this.defaultBucketId, 'Invalid Fused bucketId');
    const selector = serializeSelector(callOptions.selector ?? this.defaultSelector);
    const pagination = serializePagination(callOptions.pagination ?? this.defaultPagination);
    const idempotencyKey = resolveIdempotencyKey(callOptions);

    // Omit undefined optional fields because Engine rejects explicit null values.
    const bodyFields: Record<string, unknown> = {
      operation: validatedOperation,
    };
    if (expectedAppId !== undefined) bodyFields.expected_app_id = expectedAppId;
    if (bucketId !== undefined) bodyFields.bucket_id = bucketId;
    if (selector !== undefined) bodyFields.selector = selector;
    if (pagination !== undefined) bodyFields.pagination = pagination;

    const body = serializeRequestBody(bodyFields, input);
    const rawToken = typeof this.tokenProvider === 'function' ? await this.tokenProvider() : this.tokenProvider;
    const token = validateToken(rawToken, 'A valid Fused execution token is required');
    callOptions.signal?.throwIfAborted();

    const headers: Record<string, string> = {
      Authorization: `Bearer ${token}`,
      'Content-Type': 'application/json',
    };
    // Omit Idempotency-Key when policy disables it or the caller explicitly opts out.
    if (idempotencyKey !== undefined) {
      headers['Idempotency-Key'] = idempotencyKey;
    }

    let response: FetchResponseLike;
    try {
      response = await this.fetchImpl(this.endpointUrl, {
        method: 'POST',
        headers,
        body,
        ...(callOptions.signal === undefined ? {} : { signal: callOptions.signal }),
      });
    } catch (error) {
      // Preserve native AbortError semantics while wrapping transport failures cleanly.
      if (isAbortError(error, callOptions.signal)) {
        throw error;
      }
      throw new AppHttpError({
        status: 0,
        code: 'network_error',
        message: error instanceof Error && error.message ? error.message : 'Network request failed',
        idempotencyKey,
        cause: error,
      });
    }

    let payload: unknown;
    try {
      payload = await response.json();
    } catch (error) {
      // Non-JSON responses cannot be safely interpreted as either success or typed failure.
      throw new AppHttpError({
        status: response.status,
        code: 'invalid_response',
        message: 'Engine response was not valid JSON',
        idempotencyKey,
        cause: error,
      });
    }

    // Non-2xx responses carry Engine's bounded error envelope and optional receipt metadata.
    if (!response.ok) {
      const record = isRecord(payload) ? payload : {};
      const fallbackCode = 'request_failed';
      const fallbackMessage = `Engine request failed with HTTP ${response.status}`;
      const errorBody = readErrorBody(record.error, fallbackCode, fallbackMessage);
      // Only build a receipt envelope when the error payload carries a non-empty execution status.
      const envelope =
        typeof record.status === 'string' && record.status
          ? normalizeReceipt<unknown>(record, validatedOperation, idempotencyKey)
          : undefined;
      // Prefer a non-empty server-echoed idempotencyKey before falling back to the client-resolved key.
      const resolvedErrorKey = readOptionalString(record, 'idempotencyKey') || idempotencyKey;
      throw new AppHttpError({
        status: response.status,
        code: errorBody?.code ?? fallbackCode,
        message: errorBody?.message ?? fallbackMessage,
        executionId: readOptionalString(record, 'executionId') || undefined,
        appFamilyId: readOptionalString(record, 'appFamilyId') || undefined,
        version: readOptionalString(record, 'version') || undefined,
        idempotencyKey: resolvedErrorKey,
        envelope,
        details: errorBody?.details,
      });
    }

    // Ensure successful HTTP responses actually contain a JSON object receipt envelope.
    if (!isRecord(payload)) {
      throw new AppHttpError({
        status: response.status,
        code: 'invalid_response',
        message: 'Engine response envelope must be a JSON object',
        idempotencyKey,
      });
    }

    try {
      const receipt = normalizeReceipt<TOutput>(payload, validatedOperation, idempotencyKey);
      return { httpStatus: response.status, receipt };
    } catch (error) {
      // Normalize receipt contract violations as invalid_response so callers handle malformed 2xx bodies uniformly.
      throw new AppHttpError({
        status: response.status,
        code: 'invalid_response',
        message: error instanceof Error ? error.message : 'Engine response envelope was invalid',
        idempotencyKey,
        cause: error,
      });
    }
  }
}

/** Construct a universal HTTP execution client for a single Fused app family. */
export function createAppHttpClient(options: AppHttpClientOptions): AppHttpTransport {
  return new AppHttpTransport(options);
}
