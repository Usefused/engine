/** Pattern matching canonical hyphenated UUID strings regardless of hex case. */
export const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** Sentinel all-zero UUID rejected by Engine for immutable app and bucket identities. */
export const ZERO_UUID = '00000000-0000-0000-0000-000000000000';

/** Maximum byte/character length permitted for Engine execution bearer tokens. */
export const MAX_TOKEN_LENGTH = 8192;

/** Matches any character outside printable ASCII, keeping auth metadata header-safe. */
export const TOKEN_INVALID_CHAR_PATTERN = /[^\x21-\x7e]/;

/** Matches ASCII control characters rejected in operations and routing selectors. */
export const CONTROL_CHAR_PATTERN = /[\x00-\x1f]/;

/** Matches ASCII control characters and whitespace rejected in header/queue identifiers. */
export const CONTROL_OR_SPACE_PATTERN = /[\x00-\x20]/;

/** Maximum UTF-8 byte length accepted for operation identifiers across transports. */
export const MAX_OPERATION_BYTES = 512;

/** Maximum UTF-8 byte length accepted for gRPC routing selector values. */
export const MAX_SELECTOR_BYTES = 512;

/** Maximum UTF-8 byte length accepted for REST execution selector values per Engine OpenAPI schema. */
export const MAX_HTTP_SELECTOR_BYTES = 256;

/** Maximum UTF-8 byte length accepted for idempotency keys. */
export const MAX_IDEMPOTENCY_KEY_BYTES = 256;

/** Maximum UTF-8 byte length accepted for serialized operation input payloads (1 MiB). */
export const MAX_INPUT_BYTES = 1024 * 1024;

/** Default maximum gRPC receive message size when callers omit maxResponseBytes (4 MiB). */
export const DEFAULT_MAX_RESPONSE_BYTES = 4 * 1024 * 1024;

/** Upper bound permitted for caller-configured response size limits (64 MiB). */
export const MAX_RESPONSE_BYTES = 64 * 1024 * 1024;

/** Upper bound for unsigned 32-bit wire fields such as pagination max_pages. */
export const MAX_UINT32 = 0xffffffff;

const UTF8_ENCODER = new TextEncoder();

/** Measure UTF-8 byte length via standard Web TextEncoder so edge runtimes need no Node-only globals. */
export function utf8ByteLength(value: string): number {
  return UTF8_ENCODER.encode(value).byteLength;
}

/** Validate a non-empty UTF-8 string bounded in byte length and free of disallowed characters. */
export function validateBoundedString(
  value: string,
  maxBytes: number,
  forbiddenPattern: RegExp,
  errorMessage: string,
): string {
  // Reject non-strings, blank values, disallowed control/whitespace bytes, and oversized strings before wire framing.
  if (typeof value !== 'string' || !value || forbiddenPattern.test(value) || utf8ByteLength(value) > maxBytes) {
    throw new Error(errorMessage);
  }
  return value;
}

/** Validate an Engine execution token so auth headers and gRPC metadata remain bounded and safe. */
export function validateToken(token: string, errorMessage = 'An Engine execution token is required'): string {
  // Enforce printable ASCII and length ceiling to prevent header injection or oversized auth frames.
  if (!token || token.length > MAX_TOKEN_LENGTH || TOKEN_INVALID_CHAR_PATTERN.test(token)) {
    throw new Error(errorMessage);
  }
  return token;
}

/** Validate a required UUID identifier, rejecting the all-zero sentinel by default. */
export function validateUuid(value: string, errorMessage: string, rejectZero = true): string {
  // Enforce canonical UUID syntax and reject the zero sentinel that Engine never assigns.
  if (!UUID_PATTERN.test(value) || (rejectZero && value === ZERO_UUID)) {
    throw new Error(errorMessage);
  }
  return value;
}

/** Validate an optional UUID identifier while preserving undefined to keep Engine defaults intact. */
export function validateOptionalUuid(
  value: string | undefined,
  errorMessage: string,
  rejectZero = true,
): string | undefined {
  // Omitting optional UUIDs lets Engine apply its configured default target or bucket.
  if (value === undefined) return undefined;
  return validateUuid(value, errorMessage, rejectZero);
}

/** Validate an optional gRPC response allocation limit within safe integer bounds. */
export function validateMaxResponseBytes(value: number | undefined): number | undefined {
  // Leave the transport default active when callers do not override the limit.
  if (value === undefined) return undefined;
  // Reject non-positive, fractional, or oversized limits before allocating gRPC buffers.
  if (!Number.isSafeInteger(value) || value < 1 || value > MAX_RESPONSE_BYTES) {
    throw new Error('Invalid response limit');
  }
  return value;
}

/** Validate an operation identifier before placing it into a gRPC or HTTP request. */
export function validateOperation(value: string, errorMessage = 'Invalid operation'): string {
  return validateBoundedString(value, MAX_OPERATION_BYTES, CONTROL_CHAR_PATTERN, errorMessage);
}

/** Validate a non-secret routing selector value with an explicit transport byte limit. */
export function validateSelectorValue(
  value: string,
  errorMessage: string,
  maxBytes = MAX_SELECTOR_BYTES,
): string {
  return validateBoundedString(value, maxBytes, CONTROL_CHAR_PATTERN, errorMessage);
}

/** Validate an explicit or generated idempotency key so header/wire identity stays unambiguous. */
export function validateIdempotencyKey(value: string, errorMessage = 'Invalid idempotency key'): string {
  return validateBoundedString(value, MAX_IDEMPOTENCY_KEY_BYTES, CONTROL_OR_SPACE_PATTERN, errorMessage);
}

/** Validate an optional positive uint32 pagination cap matching Engine's wire contract. */
export function validatePaginationMaxPages(
  maxPages: number | undefined,
  errorMessage = 'Invalid pagination bound',
): number | undefined {
  // Omitting pagination preserves the service's immutable execution policy limits.
  if (maxPages === undefined) return undefined;
  // Require a positive safe integer that fits in a protobuf uint32 field.
  if (!Number.isSafeInteger(maxPages) || maxPages < 1 || maxPages > MAX_UINT32) {
    throw new Error(errorMessage);
  }
  return maxPages;
}
