import { createHash } from "node:crypto";
import {
  PROTOTYPE_SEGMENTS,
  RESERVED_EXPORT_CONTROLS,
  UUID_PATTERN,
  compareUtf8,
  hasDottedPrefixCollision,
  isPlainObject,
  validateRecoveryFields,
  validateSearchablePathsWith,
} from "./aliases";

export const MANIFEST_V2_SCHEMA_VERSION = 2;
export const MANIFEST_V2_MAX_BYTES = 1 << 20;
export const MANIFEST_V2_MAX_OPERATIONS = 64;
export const MANIFEST_V2_MAX_SEARCHABLE_PATHS = 32;

const CANONICAL_MAX_DEPTH = 64;
const CANONICAL_MAX_VALUES = 65536;
const CANONICAL_MAX_EXP = 16383;

const HEADER_NAME_PATTERN = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;
const EXPORT_PATH_PATTERN = /^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$/;
const JSON_WS_RE = /[ \t\n\r]*/y;
const JSON_LITERAL_RE = /(?:true|false|null|-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)/y;

const PROTECTED_HEADERS = new Set([
  "authorization", "proxy-authorization", "host", "cookie", "set-cookie", "content-length",
  "connection", "keep-alive", "proxy-authenticate", "te", "trailer", "transfer-encoding", "upgrade",
]);
const ENTRY_KINDS = new Set(["function", "native", "trigger", "lifecycle"]);
const IDEMPOTENCY_MODES = new Set(["on", "off", "required"]);
const TRIGGER_KINDS = new Set(["event", "schedule"]);
const LIFECYCLE_PHASES = new Set(["connect", "webhook_register", "webhook_remove"]);

const TOP_KEYS = new Set(["schemaVersion", "app", "services", "operations", "apps", "entries", "exports", "triggers", "lifecycle", "delivery"]);
const APP_KEYS = new Set(["name", "version", "ownerRef", "sourceSetDigest", "compilerRevision"]);
const SERVICE_KEYS = new Set(["localId", "serviceKey", "serviceId", "serviceVersionId", "contractDigest", "parentServiceRef", "parentLineage", "authPolicy", "defaultHeaders", "dynamicHeaders", "bucketRef", "compiledPolicy"]);
const OP_KEYS = new Set(["id", "serviceLocalId", "service", "operation", "stableKey", "serviceId", "serviceVersionId", "endpointId", "protocol", "protocolMeta", "contractDigest", "selectors", "policy"]);
const APP_DEP_KEYS = new Set(["localId", "name", "targetFamilyId", "versionConstraint", "contractDigest", "calledExports"]);
const RECOVERY_KEYS = new Set(["mode", "maxAttempts", "backoffSeconds"]);
const SPAN_KEYS = new Set(["file", "line", "column"]);
const ENTRY_KEYS = new Set(["id", "kind", "handlerId", "nativeOperationId", "inputSchema", "outputSchema", "description", "searchable", "idempotency", "recovery", "snapshot", "directOperationIds", "transitiveOperationIds", "calledAppExports", "approvedEntryCalls", "sourceSpan", "dataCapabilities"]);
const TRIGGER_KEYS = new Set(["id", "kind", "sourceRef", "eventName", "scope", "handlerEntryId", "operationIds"]);
const LIFECYCLE_KEYS = new Set(["phase", "serviceLocalId", "handlerEntryId", "operationIds"]);
const DELIVERY_KEYS = new Set(["rest", "mcp", "sdk", "publicContractDigest"]);
const MCP_KEYS = new Set(["enabled", "description"]);
const SDK_KEYS = new Set(["languages"]);

export interface ManifestV2AppMetadata {
  name: string;
  version: string;
  ownerRef?: string;
  sourceSetDigest: string;
  compilerRevision: string;
}

export interface ManifestV2ServiceBinding {
  localId: string;
  serviceKey: string;
  serviceId: string;
  serviceVersionId: string;
  contractDigest: string;
  parentServiceRef?: string;
  parentLineage?: string[];
  authPolicy?: Record<string, unknown>;
  defaultHeaders?: Record<string, string>;
  dynamicHeaders?: Record<string, string>;
  bucketRef?: string;
  compiledPolicy?: Record<string, unknown>;
}

export interface ManifestV2OperationPin {
  id: string;
  serviceLocalId: string;
  service: string;
  operation: string;
  stableKey: string;
  serviceId: string;
  serviceVersionId: string;
  endpointId: string;
  protocol: string;
  protocolMeta?: Record<string, unknown>;
  contractDigest: string;
  selectors?: Record<string, unknown>;
  policy?: Record<string, unknown>;
}

export interface ManifestV2AppDependency {
  localId: string;
  name: string;
  targetFamilyId: string;
  versionConstraint: string;
  contractDigest: string;
  calledExports: string[];
}

export interface ManifestV2RecoveryPolicy {
  mode: "manual" | "automatic";
  maxAttempts: number;
  backoffSeconds: number;
}

export interface ManifestV2SourceSpan {
  file: string;
  line: number;
  column: number;
}

export interface ManifestV2EntryDefinition {
  id: string;
  kind: "function" | "native" | "trigger" | "lifecycle";
  handlerId?: string;
  nativeOperationId?: string;
  inputSchema: Record<string, unknown>;
  outputSchema: Record<string, unknown>;
  description?: string;
  searchable?: string[];
  idempotency: "on" | "off" | "required";
  recovery?: ManifestV2RecoveryPolicy;
  snapshot?: boolean;
  directOperationIds: string[];
  transitiveOperationIds: string[];
  calledAppExports: string[];
  approvedEntryCalls: string[];
  sourceSpan: ManifestV2SourceSpan;
  dataCapabilities?: string[];
}

export interface ManifestV2TriggerBinding {
  id: string;
  kind: "event" | "schedule";
  sourceRef: string;
  eventName?: string;
  scope?: string;
  handlerEntryId: string;
  operationIds: string[];
}

export interface ManifestV2LifecycleBinding {
  phase: "connect" | "webhook_register" | "webhook_remove";
  serviceLocalId: string;
  handlerEntryId: string;
  operationIds: string[];
}

export interface ManifestV2MCPDeliveryConfig {
  enabled: boolean;
  description?: string;
}

export interface ManifestV2SDKDeliveryConfig {
  languages: string[];
}

export interface ManifestV2DeliveryConfig {
  rest: boolean;
  mcp?: ManifestV2MCPDeliveryConfig;
  sdk?: ManifestV2SDKDeliveryConfig;
  publicContractDigest: string;
}

export interface ManifestV2 {
  schemaVersion: 2;
  app: ManifestV2AppMetadata;
  services: ManifestV2ServiceBinding[];
  operations: ManifestV2OperationPin[];
  apps: ManifestV2AppDependency[];
  entries: ManifestV2EntryDefinition[];
  exports: Record<string, string>;
  triggers: ManifestV2TriggerBinding[];
  lifecycle: ManifestV2LifecycleBinding[];
  delivery: ManifestV2DeliveryConfig;
}

// Structured rejection carrying the stable contract error code shared with Go and fixture manifests.
export class ManifestV2ValidationError extends Error {
  readonly code: string;
  readonly field: string;

  constructor(code: string, field: string, message: string) {
    // Include field location when available so callers can diagnose invalid manifests directly.
    super(field ? `${code} (${field}): ${message}` : `${code}: ${message}`);
    this.name = "ManifestV2ValidationError";
    this.code = code;
    this.field = field;
  }
}

// Reject invalid values with the shared typed error class.
function fail(code: string, field: string, message: string): never {
  throw new ManifestV2ValidationError(code, field, message);
}

// Check that a value is a non-empty, non-whitespace string.
function isNonEmpty(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0;
}

// Return whether an own property is explicitly present on an object (even when its value is undefined).
function hasOwn(obj: Record<string, unknown>, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(obj, key);
}

// Reject explicit undefined own properties so in-memory JS callers match JSON wire semantics.
function assertDefinedKeys(obj: Record<string, unknown>, field: string): void {
  for (const key of Object.keys(obj)) {
    // Explicit undefined values disappear in JSON.stringify and blur omitted vs present optional fields.
    if (obj[key] === undefined) {
      fail("invalid_field", field ? `${field}.${key}` : key, "explicit undefined is not allowed");
    }
  }
}

// Reject unknown keys on closed manifest objects so contract drift fails loudly.
function assertAllowedKeys(obj: Record<string, unknown>, allowed: Set<string>, field: string): void {
  for (const key of Object.keys(obj)) {
    // Unknown keys cannot be silently ignored without weakening versioned compatibility.
    if (!allowed.has(key)) fail("unknown_field", field ? `${field}.${key}` : key, `unknown field ${key}`);
  }
  assertDefinedKeys(obj, field);
}

// Require a plain object whose own keys are restricted to the allowed schema set.
function requireObject(value: unknown, allowed: Set<string> | null, field: string): Record<string, unknown> {
  // Non-object values fail before key inspection.
  if (!isPlainObject(value)) fail("invalid_field", field, "expected a JSON object");
  // Closed schema objects validate allowed keys; free-form maps still reject explicit undefined entries.
  if (allowed) assertAllowedKeys(value, allowed, field);
  else assertDefinedKeys(value, field);
  return value;
}

// Require a JSON array value before iterating its elements.
function requireArray(value: unknown, field: string): unknown[] {
  // Missing or non-array sections cannot be defaulted silently.
  if (!Array.isArray(value)) fail("invalid_field", field, "expected an array");
  return value;
}

// Require a non-empty trimmed string identifier.
function requireNonEmpty(value: unknown, field: string): string {
  // Blank identifiers break canonical linking across sections.
  if (!isNonEmpty(value)) fail("invalid_field", field, "expected a non-empty string");
  return value;
}

// Require a UUID string matching immutable Registry identifiers.
function requireUuid(value: unknown, field: string): string {
  // Reject malformed UUIDs before they reach Engine or Registry lookups.
  if (typeof value !== "string" || !UUID_PATTERN.test(value)) fail("invalid_field", field, "expected a valid UUID");
  return value;
}

// Require an optional field to be either absent or a non-empty string.
function checkOptionalString(obj: Record<string, unknown>, key: string, field: string): void {
  // Omitted fields are valid; present fields (including explicit null/undefined/whitespace) must be non-empty strings.
  if (hasOwn(obj, key) && !isNonEmpty(obj[key])) fail("invalid_field", field, "expected a non-empty string");
}

// Require an optional prose field to be either absent or any string (empty string allowed by schema).
function checkOptionalAnyString(obj: Record<string, unknown>, key: string, field: string): void {
  // Descriptions have no minLength in manifest-v2.schema.json, so only non-string values are rejected.
  if (hasOwn(obj, key) && typeof obj[key] !== "string") fail("invalid_field", field, "expected a string");
}

// Require an optional free-form JSON object field to be absent or a plain object (rejecting null).
function checkOptionalObject(obj: Record<string, unknown>, key: string, field: string): void {
  // Explicit null or non-object values violate object-typed optional schema members.
  if (hasOwn(obj, key)) requireObject(obj[key], null, field);
}

// Require an array of non-empty strings.
function requireStringArray(value: unknown, field: string): string[] {
  const arr = requireArray(value, field);
  for (let i = 0; i < arr.length; i++) {
    requireNonEmpty(arr[i], `${field}[${i}]`);
  }
  return arr as string[];
}

// Require an optional array of non-empty strings when the key is present on the object.
function checkOptionalStringArray(obj: Record<string, unknown>, key: string, field: string): void {
  // Explicit null or blank entries cannot represent absent lineage or capability lists.
  if (hasOwn(obj, key)) requireStringArray(obj[key], field);
}

// Require an optional map whose values are all strings (empty values allowed per schema stringMap).
function checkOptionalStringMap(obj: Record<string, unknown>, key: string, field: string): void {
  // Absent maps impose no dynamic header bindings.
  if (!hasOwn(obj, key)) return;
  const mapObj = requireObject(obj[key], null, field);
  for (const name of Object.keys(mapObj)) {
    // Header template values must remain strings; null or structured values cannot be interpolated safely.
    if (typeof mapObj[name] !== "string") fail("invalid_field", `${field}.${name}`, "expected a string");
  }
}

// Require a bounded integer for span coordinates and recovery limits.
function requireBoundedInt(value: unknown, min: number, max: number, field: string): number {
  // Reject floats, NaN, and out-of-range integers to match Go int decoding.
  if (typeof value !== "number" || !Number.isInteger(value) || value < min || value > max) {
    fail("invalid_field", field, `expected integer in [${min}, ${max}]`);
  }
  return value;
}

// Reject lone UTF-16 surrogates so canonical strings always encode valid Unicode scalars.
function assertValidUnicode(text: string): void {
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i);
    // Non-surrogate BMP code units are already complete Unicode scalar values and need no pair check.
    if (code < 0xd800 || code > 0xdfff) continue;
    // A high surrogate must be immediately followed by a low surrogate.
    if (code <= 0xdbff && i + 1 < text.length) {
      const next = text.charCodeAt(i + 1);
      // Advance past the validated low surrogate so it is not re-checked as an orphan unit.
      if (next >= 0xdc00 && next <= 0xdfff) {
        i += 1;
        continue;
      }
    }
    fail("invalid_json", "", "canonical JSON rejects lone surrogate code units");
  }
}

// Escape a string according to fused-canonical-json-v1 including HTML-sensitive and line-separator scalars.
function encodeCanonicalString(text: string): string {
  assertValidUnicode(text);
  return JSON.stringify(text)
    .replace(/</g, "\\u003c")
    .replace(/>/g, "\\u003e")
    .replace(/&/g, "\\u0026")
    .replace(/\u2028/g, "\\u2028")
    .replace(/\u2029/g, "\\u2029");
}

// Split a decimal/scientific number string into mantissa and signed base-10 exponent.
function splitExponent(unsigned: string): [string, number] {
  const match = /[eE]/.exec(unsigned);
  // Plain decimal literals have implicit exponent 0.
  if (!match) return [unsigned, 0];
  const exp = Number.parseInt(unsigned.slice(match.index + 1), 10);
  // Reject exponents outside the shared contract ceiling before adjusting digits.
  if (!Number.isSafeInteger(exp) || Math.abs(exp) > CANONICAL_MAX_EXP) {
    fail("invalid_json", "", "canonical JSON exponent out of bounds");
  }
  return [unsigned.slice(0, match.index), exp];
}

// Normalize a finite JS number to fused-canonical-json-v1 decimal/scientific form.
function normalizeCanonicalNumber(value: number): string {
  // Non-finite numbers have no valid JSON spelling.
  if (!Number.isFinite(value)) fail("invalid_json", "", "canonical JSON rejects non-finite numbers");
  // Collapse every zero spelling (including -0) to "0".
  if (value === 0) return "0";
  const raw = String(value);
  const negative = raw.startsWith("-");
  const [mantissa, rawExp] = splitExponent(negative ? raw.slice(1) : raw);
  const dot = mantissa.indexOf(".");
  const combined = dot < 0 ? mantissa : mantissa.slice(0, dot) + mantissa.slice(dot + 1);
  const fracDigits = dot < 0 ? 0 : mantissa.length - dot - 1;
  const trimmed = combined.replace(/^0+/, "");
  const digits = trimmed.replace(/0+$/, "");
  const trailingZeros = trimmed.length - digits.length;
  const exponent = rawExp + trailingZeros - fracDigits + digits.length - 1;
  // Guard normalized exponents against overflowing the cross-runtime limit.
  if (Math.abs(exponent) > CANONICAL_MAX_EXP) fail("invalid_json", "", "canonical JSON exponent out of bounds");
  const head = digits.length > 1 ? `${digits[0]}.${digits.slice(1)}` : digits[0];
  return `${negative ? "-" : ""}${head}${exponent === 0 ? "" : `e${exponent}`}`;
}

interface CanonicalState {
  values: number;
}

// Serialize any JSON value using fused-canonical-json-v1 rules and shared resource bounds.
function encodeCanonicalValue(value: unknown, depth: number, state: CanonicalState): string {
  state.values += 1;
  // Cap total decoded nodes to prevent DoS during hashing.
  if (state.values > CANONICAL_MAX_VALUES) fail("invalid_json", "", "canonical JSON exceeds max value count");
  // Handle JSON scalar primitives without recursion.
  if (value === null) return "null";
  if (typeof value === "boolean") return value ? "true" : "false";
  if (typeof value === "number") return normalizeCanonicalNumber(value);
  if (typeof value === "string") return encodeCanonicalString(value);
  // Reject non-JSON JS types explicitly instead of dropping them.
  if (typeof value !== "object") fail("invalid_json", "", "value is not JSON-serializable");
  // Cap container nesting depth identically to Registry's canonicaljson package.
  if (depth >= CANONICAL_MAX_DEPTH) fail("invalid_json", "", "canonical JSON exceeds max depth");
  return Array.isArray(value) ? encodeCanonicalArray(value, depth + 1, state) : encodeCanonicalObject(value, depth + 1, state);
}

// Encode a JSON array while preserving element order.
function encodeCanonicalArray(items: unknown[], depth: number, state: CanonicalState): string {
  return `[${items.map((item) => encodeCanonicalValue(item, depth, state)).join(",")}]`;
}

// Encode a plain JSON object with keys sorted in UTF-8 byte order via aliases.compareUtf8.
function encodeCanonicalObject(value: object, depth: number, state: CanonicalState): string {
  // Reject class instances whose serialization could drift across runtimes.
  if (!isPlainObject(value)) fail("invalid_json", "", "canonical JSON requires plain objects");
  const keys = Object.keys(value).sort(compareUtf8);
  const parts = keys.map((key) => `${encodeCanonicalString(key)}:${encodeCanonicalValue(value[key], depth, state)}`);
  return `{${parts.join(",")}}`;
}

// Produce canonical UTF-8 JSON bytes as a string per fused-canonical-json-v1.
export function canonicalJsonV1(value: unknown): string {
  return encodeCanonicalValue(value, 0, { values: 0 });
}

interface JsonCursor {
  text: string;
  pos: number;
  depth: number;
}

// Advance past RFC 8259 JSON whitespace without allocating substrings.
function skipJsonWs(cursor: JsonCursor): void {
  JSON_WS_RE.lastIndex = cursor.pos;
  JSON_WS_RE.exec(cursor.text);
  cursor.pos = JSON_WS_RE.lastIndex;
}

// Scan one JSON string literal and return its decoded value so duplicate key detection matches Go.
function scanJsonString(cursor: JsonCursor): string {
  const start = cursor.pos;
  // Every JSON string token must open with a double quote.
  if (cursor.text[cursor.pos] !== '"') fail("invalid_json", "", "expected JSON string");
  cursor.pos += 1;
  while (cursor.pos < cursor.text.length) {
    const ch = cursor.text[cursor.pos++];
    // Skip escaped bytes verbatim; JSON.parse below enforces exact RFC 8259 escape validity.
    if (ch === "\\") {
      cursor.pos += 1;
      continue;
    }
    // Stop at the first unescaped quote and decode escapes so "\u0061" collides with "a".
    if (ch === '"') return decodeJsonStringSlice(cursor.text.slice(start, cursor.pos));
    // RFC 8259 forbids unescaped ASCII control characters inside string literals.
    if (ch.charCodeAt(0) < 0x20) fail("invalid_json", "", "control character in JSON string");
  }
  fail("invalid_json", "", "unterminated JSON string");
}

// Decode a single scanned JSON string token while mapping syntax failures to invalid_json.
function decodeJsonStringSlice(slice: string): string {
  try {
    return JSON.parse(slice) as string;
  } catch {
    fail("invalid_json", "", "invalid escape sequence in JSON string");
  }
}

// Scan one object member, enforcing duplicate-key rejection and capturing root schemaVersion raw text.
function scanJsonMember(cursor: JsonCursor, seen: Set<string>, isRoot: boolean): string | undefined {
  const key = scanJsonString(cursor);
  // Duplicate decoded keys cause parser disagreement across languages and are forbidden.
  if (seen.has(key)) fail("invalid_json", "", `duplicate JSON object key ${key}`);
  seen.add(key);
  skipJsonWs(cursor);
  // RFC 8259 requires a colon between each object key and its value.
  if (cursor.text[cursor.pos] !== ":") fail("invalid_json", "", "expected colon after object key");
  cursor.pos += 1;
  skipJsonWs(cursor);
  const valStart = cursor.pos;
  scanJsonValue(cursor, false);
  // Retain the exact raw literal text for top-level schemaVersion to reject spellings like 2.0 or 2e0.
  return isRoot && key === "schemaVersion" ? cursor.text.slice(valStart, cursor.pos) : undefined;
}

// Scan one JSON object while enforcing depth limits and unique decoded member names.
function scanJsonObject(cursor: JsonCursor, isRoot: boolean): string | undefined {
  // Match canonicaljson's depth limit before recursing so deeply nested payloads cannot overflow the stack.
  if (cursor.depth >= CANONICAL_MAX_DEPTH) fail("invalid_json", "", "canonical JSON exceeds max depth");
  cursor.depth += 1;
  cursor.pos += 1;
  skipJsonWs(cursor);
  let rawVersion: string | undefined;
  // Empty objects close immediately without expecting a key token.
  if (cursor.text[cursor.pos] === "}") {
    cursor.pos += 1;
    cursor.depth -= 1;
    return rawVersion;
  }
  const seen = new Set<string>();
  while (cursor.pos < cursor.text.length) {
    const memberVersion = scanJsonMember(cursor, seen, isRoot);
    // Preserve the raw schemaVersion literal once encountered on the root object.
    if (memberVersion !== undefined) rawVersion = memberVersion;
    skipJsonWs(cursor);
    const sep = cursor.text[cursor.pos++];
    // Closing brace finishes the object cleanly.
    if (sep === "}") {
      cursor.depth -= 1;
      return rawVersion;
    }
    // Any separator other than comma violates JSON object grammar.
    if (sep !== ",") fail("invalid_json", "", "expected comma or closing brace in JSON object");
    skipJsonWs(cursor);
  }
  fail("invalid_json", "", "unterminated JSON object");
}

// Scan one JSON array while enforcing canonical nesting depth.
function scanJsonArray(cursor: JsonCursor): void {
  // Match canonicaljson's depth ceiling before entering nested arrays.
  if (cursor.depth >= CANONICAL_MAX_DEPTH) fail("invalid_json", "", "canonical JSON exceeds max depth");
  cursor.depth += 1;
  cursor.pos += 1;
  skipJsonWs(cursor);
  // Empty arrays terminate immediately without expecting an element value.
  if (cursor.text[cursor.pos] === "]") {
    cursor.pos += 1;
    cursor.depth -= 1;
    return;
  }
  while (cursor.pos < cursor.text.length) {
    scanJsonValue(cursor, false);
    skipJsonWs(cursor);
    const sep = cursor.text[cursor.pos++];
    // Closing bracket finishes the array cleanly.
    if (sep === "]") {
      cursor.depth -= 1;
      return;
    }
    // Any separator other than comma violates JSON array grammar.
    if (sep !== ",") fail("invalid_json", "", "expected comma or closing bracket in JSON array");
    skipJsonWs(cursor);
  }
  fail("invalid_json", "", "unterminated JSON array");
}

// Scan one JSON value token (object, array, string, or literal) and return root schemaVersion raw text.
function scanJsonValue(cursor: JsonCursor, isRoot: boolean): string | undefined {
  const ch = cursor.text[cursor.pos];
  // Dispatch composite and string delimiters to specialized scanners.
  if (ch === "{") return scanJsonObject(cursor, isRoot);
  if (ch === "[") {
    scanJsonArray(cursor);
    return undefined;
  }
  if (ch === '"') {
    scanJsonString(cursor);
    return undefined;
  }
  JSON_LITERAL_RE.lastIndex = cursor.pos;
  const match = JSON_LITERAL_RE.exec(cursor.text);
  // Reject unrecognized tokens or invalid number spellings immediately.
  if (!match) fail("invalid_json", "", "unexpected JSON token");
  cursor.pos = JSON_LITERAL_RE.lastIndex;
  return undefined;
}

// Decode raw string or UTF-8 byte input while enforcing MANIFEST_V2_MAX_BYTES and strict UTF-8.
function toManifestUtf8(raw: string | Uint8Array): string {
  // Handle JS strings directly while rejecting lone surrogates before UTF-8 byte accounting.
  if (typeof raw === "string") {
    assertValidUnicode(raw);
    // Count encoded UTF-8 bytes rather than UTF-16 code units to match the Go byte ceiling.
    if (Buffer.byteLength(raw, "utf8") > MANIFEST_V2_MAX_BYTES) {
      fail("manifest_too_large", "", `manifest exceeds ${MANIFEST_V2_MAX_BYTES} bytes`);
    }
    return raw;
  }
  // Reject oversized byte slices before allocating a decoded string copy.
  if (raw.byteLength > MANIFEST_V2_MAX_BYTES) {
    fail("manifest_too_large", "", `manifest exceeds ${MANIFEST_V2_MAX_BYTES} bytes`);
  }
  try {
    return new TextDecoder("utf-8", { fatal: true }).decode(raw);
  } catch {
    fail("invalid_json", "", "manifest bytes are not valid UTF-8");
  }
}

// Parse and validate raw Manifest v2 JSON text/bytes with byte-cap, trailing-token, duplicate-key, and literal schemaVersion checks.
export function parseManifestV2Json(raw: string | Uint8Array): ManifestV2 {
  const text = toManifestUtf8(raw);
  const cursor: JsonCursor = { text, pos: 0, depth: 0 };
  skipJsonWs(cursor);
  const rootIsObject = cursor.text[cursor.pos] === "{";
  const rawVersion = scanJsonValue(cursor, true);
  skipJsonWs(cursor);
  // Reject concatenated JSON values or trailing garbage after the root document.
  if (cursor.pos !== cursor.text.length) fail("invalid_json", "", "unexpected trailing JSON token");
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    fail("invalid_json", "", "invalid JSON syntax");
  }
  // Canonicalize before schemaVersion checks so depth, value count, exponent, and non-finite guards match Go ordering.
  canonicalJsonV1(parsed);
  // Non-object roots fail with invalid_json before schemaVersion inspection.
  if (!rootIsObject) fail("invalid_json", "", "manifest root must be a JSON object");
  // Missing schemaVersion cannot default to v2 under strict versioned ingestion.
  if (rawVersion === undefined) fail("unsupported_schema_version", "schemaVersion", "schemaVersion is required and must be 2");
  // Require literal integer token "2" so spellings like 2.0, 2e0, or "2" fail with unsupported_schema_version.
  if (rawVersion !== "2") fail("unsupported_schema_version", "schemaVersion", "schemaVersion must be integer 2");
  return validateManifestV2(parsed);
}

// Validate a raw Manifest v2 value and return its canonical lowercase sha256 digest.
export function manifestV2Digest(raw: unknown): string {
  const manifest = validateManifestV2(raw);
  const canonical = canonicalJsonV1(manifest);
  const hex = createHash("sha256").update(canonical, "utf8").digest("hex");
  return `sha256:${hex}`;
}

// Validate top-level app metadata fields.
function validateAppMetadata(raw: unknown): void {
  const app = requireObject(raw, APP_KEYS, "app");
  requireNonEmpty(app.name, "app.name");
  requireNonEmpty(app.version, "app.version");
  checkOptionalString(app, "ownerRef", "app.ownerRef");
  requireNonEmpty(app.sourceSetDigest, "app.sourceSetDigest");
  requireNonEmpty(app.compilerRevision, "app.compilerRevision");
}

// Validate defaultHeaders against RFC token syntax, CRLF injection, and protected transport headers.
function validateDefaultHeaders(raw: unknown, field: string): void {
  const headers = requireObject(raw, null, field);
  for (const name of Object.keys(headers)) {
    const val = headers[name];
    // Reject non-string values (including null) as invalid_field before header policy/syntax checks, matching Go.
    if (typeof val !== "string") {
      fail("invalid_field", `${field}.${name}`, "expected a string");
    }
    // Reject protected headers with a dedicated stable error code.
    if (PROTECTED_HEADERS.has(name.trim().toLowerCase())) {
      fail("protected_default_header", `${field}.${name}`, "protected transport header is not allowed");
    }
    // Validate RFC header name grammar and absence of CRLF characters.
    if (!HEADER_NAME_PATTERN.test(name) || /[\r\n]/.test(name) || /[\r\n]/.test(val)) {
      fail("invalid_default_header", `${field}.${name}`, "invalid header name or value");
    }
  }
}

// Validate service bindings and collect unique localIds for reference checks.
function validateServices(raw: unknown): Set<string> {
  const items = requireArray(raw, "services");
  const ids = new Set<string>();
  for (let i = 0; i < items.length; i++) {
    const field = `services[${i}]`;
    const svc = requireObject(items[i], SERVICE_KEYS, field);
    const localId = requireNonEmpty(svc.localId, `${field}.localId`);
    requireNonEmpty(svc.serviceKey, `${field}.serviceKey`);
    requireUuid(svc.serviceId, `${field}.serviceId`);
    requireUuid(svc.serviceVersionId, `${field}.serviceVersionId`);
    requireNonEmpty(svc.contractDigest, `${field}.contractDigest`);
    // Duplicate aliases make operation serviceLocalId resolution ambiguous.
    if (ids.has(localId)) fail("duplicate_service_local_id", `${field}.localId`, "duplicate service localId");
    ids.add(localId);
    checkOptionalString(svc, "parentServiceRef", `${field}.parentServiceRef`);
    checkOptionalStringArray(svc, "parentLineage", `${field}.parentLineage`);
    checkOptionalObject(svc, "authPolicy", `${field}.authPolicy`);
    // Only validate static header syntax/restrictions when defaultHeaders is explicitly present.
    if (hasOwn(svc, "defaultHeaders")) validateDefaultHeaders(svc.defaultHeaders, `${field}.defaultHeaders`);
    checkOptionalStringMap(svc, "dynamicHeaders", `${field}.dynamicHeaders`);
    checkOptionalString(svc, "bucketRef", `${field}.bucketRef`);
    checkOptionalObject(svc, "compiledPolicy", `${field}.compiledPolicy`);
  }
  return ids;
}

// Validate one pinned operation and register its id and (service, operation) key.
function validateOperation(raw: unknown, field: string, serviceIds: Set<string>, ids: Set<string>, pairs: Set<string>): void {
  const op = requireObject(raw, OP_KEYS, field);
  const id = requireNonEmpty(op.id, `${field}.id`);
  const serviceLocalId = requireNonEmpty(op.serviceLocalId, `${field}.serviceLocalId`);
  const service = requireNonEmpty(op.service, `${field}.service`);
  const operation = requireNonEmpty(op.operation, `${field}.operation`);
  requireNonEmpty(op.stableKey, `${field}.stableKey`);
  requireUuid(op.serviceId, `${field}.serviceId`);
  requireUuid(op.serviceVersionId, `${field}.serviceVersionId`);
  requireUuid(op.endpointId, `${field}.endpointId`);
  requireNonEmpty(op.protocol, `${field}.protocol`);
  requireNonEmpty(op.contractDigest, `${field}.contractDigest`);
  checkOptionalObject(op, "protocolMeta", `${field}.protocolMeta`);
  checkOptionalObject(op, "selectors", `${field}.selectors`);
  checkOptionalObject(op, "policy", `${field}.policy`);
  // Every operation must belong to a declared service binding.
  if (!serviceIds.has(serviceLocalId)) fail("dangling_service_local_id", `${field}.serviceLocalId`, "unknown serviceLocalId");
  // Duplicate IDs make entry references ambiguous.
  if (ids.has(id)) fail("duplicate_operation_id", `${field}.id`, "duplicate operation id");
  const pair = `${service}\u0000${operation}`;
  // Duplicate (service, operation) pins violate exact-operation deduplication.
  if (pairs.has(pair)) fail("duplicate_operation", field, "duplicate (service, operation) pin");
  ids.add(id);
  pairs.add(pair);
}

// Validate all operations and enforce the 64-operation ceiling.
function validateOperations(raw: unknown, serviceIds: Set<string>): Set<string> {
  const items = requireArray(raw, "operations");
  // Engine caps each immutable app version at 64 pinned operations.
  if (items.length > MANIFEST_V2_MAX_OPERATIONS) fail("too_many_operations", "operations", `exceeds max ${MANIFEST_V2_MAX_OPERATIONS}`);
  const ids = new Set<string>();
  const pairs = new Set<string>();
  for (let i = 0; i < items.length; i++) {
    validateOperation(items[i], `operations[${i}]`, serviceIds, ids, pairs);
  }
  return ids;
}

// Validate cross-app dependencies and return the set of allowed "<localId>.<export>" strings.
function validateApps(raw: unknown): Set<string> {
  const items = requireArray(raw, "apps");
  const seen = new Set<string>();
  const exports = new Set<string>();
  for (let i = 0; i < items.length; i++) {
    const field = `apps[${i}]`;
    const dep = requireObject(items[i], APP_DEP_KEYS, field);
    const localId = requireNonEmpty(dep.localId, `${field}.localId`);
    requireNonEmpty(dep.name, `${field}.name`);
    requireUuid(dep.targetFamilyId, `${field}.targetFamilyId`);
    requireNonEmpty(dep.versionConstraint, `${field}.versionConstraint`);
    requireNonEmpty(dep.contractDigest, `${field}.contractDigest`);
    // Duplicate dependency aliases obscure cross-app call targets.
    if (seen.has(localId)) fail("duplicate_app_local_id", `${field}.localId`, "duplicate app localId");
    seen.add(localId);
    for (const exp of requireStringArray(dep.calledExports, `${field}.calledExports`)) {
      exports.add(`${localId}.${exp}`);
    }
  }
  return exports;
}

// Validate recovery bounds and enforce snapshot: true requires recovery policy.
function validateRecoveryAndSnapshot(entry: Record<string, unknown>, field: string): void {
  // Reject non-boolean snapshot flags (including explicit null) before checking recovery coupling.
  if (hasOwn(entry, "snapshot") && typeof entry.snapshot !== "boolean") fail("invalid_field", `${field}.snapshot`, "expected boolean");
  // Snapshots cannot safely replay without an explicit recovery policy.
  if (entry.snapshot === true && !hasOwn(entry, "recovery")) fail("snapshot_without_recovery", `${field}.snapshot`, "snapshot requires recovery");
  // Omitted recovery is allowed when snapshot is false or absent.
  if (!hasOwn(entry, "recovery")) return;
  const recovery = requireObject(entry.recovery, RECOVERY_KEYS, `${field}.recovery`);
  // Reuse the shared Node-free recovery bounds validator to stay aligned with v1 runtime validation.
  validateRecoveryFields(recovery, (prop, message) => fail("invalid_field", `${field}.recovery.${prop}`, message));
}

// Validate Manifest v2 searchable paths (<= 32, safe segments, unique, no prefix collisions).
function validateSearchablePathsV2(entry: Record<string, unknown>, field: string): void {
  // Omitted searchable defaults to Engine metadata only.
  if (!hasOwn(entry, "searchable")) return;
  const paths = requireArray(entry.searchable, field);
  validateSearchablePathsWith(paths, {
    maxPaths: MANIFEST_V2_MAX_SEARCHABLE_PATHS,
    // Prefix collisions such as "order" and "order.id" make index extraction ambiguous in v2.
    rejectPrefixCollisions: true,
    onError: (kind, detail) => {
      // Map every shared validator failure to the stable Manifest v2 error code.
      if (kind === "too_many") fail("invalid_searchable_path", field, `exceeds max ${detail}`);
      if (kind === "duplicate") fail("invalid_searchable_path", field, `duplicate searchable path ${detail}`);
      if (kind === "prefix_collision") fail("invalid_searchable_path", field, detail);
      fail("invalid_searchable_path", field, `invalid searchable path ${detail}`);
    },
  });
}

// Verify every referenced operation ID exists in the pinned operations table.
function assertOperationRefs(refs: string[], opIds: Set<string>, field: string): void {
  for (const ref of refs) {
    // Every declared operation reference must resolve to an immutable pin in operations[].
    if (!opIds.has(ref)) fail("dangling_operation_id", field, `unknown operationId ${ref}`);
  }
}

// Validate one entry's identity, enum contracts, schemas, optional metadata, and source span.
function validateEntryCore(entry: Record<string, unknown>, field: string, entryIds: Set<string>): void {
  const id = requireNonEmpty(entry.id, `${field}.id`);
  // Entry IDs serve as graph nodes and export targets, so duplicates make routing ambiguous.
  if (entryIds.has(id)) fail("duplicate_entry_id", `${field}.id`, "duplicate entry id");
  entryIds.add(id);
  // Restrict entry kind to the closed contract vocabulary recognized by the runtime.
  if (typeof entry.kind !== "string" || !ENTRY_KINDS.has(entry.kind)) fail("invalid_field", `${field}.kind`, "invalid entry kind");
  // Restrict idempotency mode to supported replay semantics.
  if (typeof entry.idempotency !== "string" || !IDEMPOTENCY_MODES.has(entry.idempotency)) fail("invalid_field", `${field}.idempotency`, "invalid idempotency");
  checkOptionalString(entry, "handlerId", `${field}.handlerId`);
  checkOptionalAnyString(entry, "description", `${field}.description`);
  checkOptionalStringArray(entry, "dataCapabilities", `${field}.dataCapabilities`);
  requireObject(entry.inputSchema, null, `${field}.inputSchema`);
  requireObject(entry.outputSchema, null, `${field}.outputSchema`);
  const span = requireObject(entry.sourceSpan, SPAN_KEYS, `${field}.sourceSpan`);
  requireNonEmpty(span.file, `${field}.sourceSpan.file`);
  requireBoundedInt(span.line, 1, Number.MAX_SAFE_INTEGER, `${field}.sourceSpan.line`);
  requireBoundedInt(span.column, 1, Number.MAX_SAFE_INTEGER, `${field}.sourceSpan.column`);
}

// Validate one entry's own fields, schemas, sourceSpan, recovery, searchable paths, and external refs.
function validateEntry(raw: unknown, field: string, entryIds: Set<string>, opIds: Set<string>, appExports: Set<string>): Record<string, unknown> {
  const entry = requireObject(raw, ENTRY_KEYS, field);
  validateEntryCore(entry, field, entryIds);
  validateRecoveryAndSnapshot(entry, field);
  validateSearchablePathsV2(entry, `${field}.searchable`);
  // Validate nativeOperationId syntax before lookup so empty/null values emit invalid_field, matching Go.
  if (hasOwn(entry, "nativeOperationId") && !opIds.has(requireNonEmpty(entry.nativeOperationId, `${field}.nativeOperationId`))) {
    fail("dangling_operation_id", `${field}.nativeOperationId`, "unknown nativeOperationId");
  }
  assertOperationRefs(requireStringArray(entry.directOperationIds, `${field}.directOperationIds`), opIds, `${field}.directOperationIds`);
  assertOperationRefs(requireStringArray(entry.transitiveOperationIds, `${field}.transitiveOperationIds`), opIds, `${field}.transitiveOperationIds`);
  for (const call of requireStringArray(entry.calledAppExports, `${field}.calledAppExports`)) {
    // Entries may only call cross-app exports explicitly declared in apps[].calledExports.
    if (!appExports.has(call)) fail("dangling_app_export", `${field}.calledAppExports`, `undeclared app export ${call}`);
  }
  return entry;
}

// Detect cycles in entry approvedEntryCalls using three-color DFS.
function hasEntryCycle(node: string, adj: Map<string, string[]>, state: Map<string, number>): boolean {
  // Mark node active (1) while traversing descendants to distinguish back edges from shared DAG nodes.
  state.set(node, 1);
  for (const next of adj.get(node) ?? []) {
    const color = state.get(next) ?? 0;
    // Reaching an in-progress ancestor confirms a cycle.
    if (color === 1) return true;
    // Recurse only into unvisited nodes (0) so completed subgraphs (2) are not re-walked.
    if (color === 0 && hasEntryCycle(next, adj, state)) return true;
  }
  // Mark node fully explored (2) once all reachable descendants are verified acyclic.
  state.set(node, 2);
  return false;
}

// Validate all entries and confirm approvedEntryCalls form an acyclic graph.
function validateEntries(raw: unknown, opIds: Set<string>, appExports: Set<string>): Set<string> {
  const items = requireArray(raw, "entries");
  const entryIds = new Set<string>();
  const validated: Record<string, unknown>[] = [];
  for (let i = 0; i < items.length; i++) {
    validated.push(validateEntry(items[i], `entries[${i}]`, entryIds, opIds, appExports));
  }
  const adj = new Map<string, string[]>();
  for (let i = 0; i < validated.length; i++) {
    const calls = requireStringArray(validated[i].approvedEntryCalls, `entries[${i}].approvedEntryCalls`);
    for (const target of calls) {
      // Every approved internal edge must reference a declared entry in the same manifest.
      if (!entryIds.has(target)) fail("dangling_entry_id", `entries[${i}].approvedEntryCalls`, `unknown entry ${target}`);
    }
    adj.set(validated[i].id as string, calls);
  }
  const state = new Map<string, number>();
  for (const id of entryIds) {
    // Launch DFS from each unvisited component root so disconnected cycles cannot escape detection.
    if ((state.get(id) ?? 0) === 0 && hasEntryCycle(id, adj, state)) {
      fail("entry_call_cycle", "entries.approvedEntryCalls", "approvedEntryCalls contains a cycle");
    }
  }
  return entryIds;
}

// Validate one public export path key against syntax, prototype names, and reserved controls.
function validateExportKey(key: string): void {
  // Require identifier-safe dotted segments so generated SDK/MCP surfaces stay portable and injection-free.
  if (!EXPORT_PATH_PATTERN.test(key)) fail("invalid_export_key", `exports.${key}`, "invalid export path");
  for (const seg of key.split(".")) {
    // Prototype segments enable pollution when mapped onto JS objects or proxies.
    if (PROTOTYPE_SEGMENTS.has(seg)) fail("prototype_export_key", `exports.${key}`, "prototype export key rejected");
    // Reserved JS control names break Promise resolution and Object introspection on generated clients.
    if (RESERVED_EXPORT_CONTROLS.has(seg)) fail("invalid_export_key", `exports.${key}`, "reserved control export key rejected");
  }
}

// Validate exports map keys, targets, and absence of ambiguous prefix collisions.
function validateExports(raw: unknown, entryIds: Set<string>): void {
  const exportsObj = requireObject(raw, null, "exports");
  const keys = Object.keys(exportsObj);
  for (const key of keys) {
    validateExportKey(key);
    const target = requireNonEmpty(exportsObj[key], `exports.${key}`);
    // Public exports must point to an existing compiled entry.
    if (!entryIds.has(target)) fail("dangling_export_entry", `exports.${key}`, `unknown entry ${target}`);
  }
  // Reject overlapping prefixes such as "orders" and "orders.get" that conflict in nested SDK namespaces.
  if (hasDottedPrefixCollision(keys)) fail("ambiguous_export_path", "exports", "export paths collide by prefix");
}

// Validate trigger bindings and their handler/operation references.
function validateTriggers(raw: unknown, entryIds: Set<string>, opIds: Set<string>): void {
  const items = requireArray(raw, "triggers");
  const seen = new Set<string>();
  for (let i = 0; i < items.length; i++) {
    const field = `triggers[${i}]`;
    const trg = requireObject(items[i], TRIGGER_KEYS, field);
    const id = requireNonEmpty(trg.id, `${field}.id`);
    // Restrict trigger kinds to supported inbound delivery sources.
    if (typeof trg.kind !== "string" || !TRIGGER_KINDS.has(trg.kind)) fail("invalid_field", `${field}.kind`, "invalid trigger kind");
    requireNonEmpty(trg.sourceRef, `${field}.sourceRef`);
    checkOptionalString(trg, "eventName", `${field}.eventName`);
    checkOptionalString(trg, "scope", `${field}.scope`);
    // Duplicate trigger IDs would obscure deduplication and delivery routing.
    if (seen.has(id)) fail("duplicate_trigger_id", `${field}.id`, "duplicate trigger id");
    seen.add(id);
    // Validate handlerEntryId syntax before lookup so blank values emit invalid_field, matching Go.
    if (!entryIds.has(requireNonEmpty(trg.handlerEntryId, `${field}.handlerEntryId`))) fail("dangling_entry_id", `${field}.handlerEntryId`, "unknown entry");
    assertOperationRefs(requireStringArray(trg.operationIds, `${field}.operationIds`), opIds, `${field}.operationIds`);
  }
}

// Validate lifecycle bindings, (phase, serviceLocalId) uniqueness, and references.
function validateLifecycle(raw: unknown, serviceIds: Set<string>, entryIds: Set<string>, opIds: Set<string>): void {
  const items = requireArray(raw, "lifecycle");
  const seen = new Set<string>();
  for (let i = 0; i < items.length; i++) {
    const field = `lifecycle[${i}]`;
    const lc = requireObject(items[i], LIFECYCLE_KEYS, field);
    // Restrict lifecycle hooks to the closed set of Engine-managed phases.
    if (typeof lc.phase !== "string" || !LIFECYCLE_PHASES.has(lc.phase)) fail("invalid_field", `${field}.phase`, "invalid lifecycle phase");
    // Validate serviceLocalId syntax before lookup so blank values emit invalid_field, matching Go.
    const serviceLocalId = requireNonEmpty(lc.serviceLocalId, `${field}.serviceLocalId`);
    // Every lifecycle hook must bind to a declared service alias.
    if (!serviceIds.has(serviceLocalId)) fail("dangling_service_local_id", `${field}.serviceLocalId`, "unknown serviceLocalId");
    const key = `${lc.phase}\u0000${serviceLocalId}`;
    // At most one hook may own a given (phase, serviceLocalId) transition.
    if (seen.has(key)) fail("duplicate_lifecycle_binding", field, "duplicate lifecycle binding");
    seen.add(key);
    // Validate handlerEntryId syntax before lookup so blank values emit invalid_field, matching Go.
    if (!entryIds.has(requireNonEmpty(lc.handlerEntryId, `${field}.handlerEntryId`))) fail("dangling_entry_id", `${field}.handlerEntryId`, "unknown entry");
    assertOperationRefs(requireStringArray(lc.operationIds, `${field}.operationIds`), opIds, `${field}.operationIds`);
  }
}

// Validate delivery adapter configuration and required publicContractDigest.
function validateDelivery(raw: unknown): void {
  const delivery = requireObject(raw, DELIVERY_KEYS, "delivery");
  // REST exposure must be declared explicitly so default reachability never changes silently.
  if (typeof delivery.rest !== "boolean") fail("invalid_field", "delivery.rest", "expected boolean");
  // Validate optional MCP exposure settings whenever the key is present (rejecting explicit null).
  if (hasOwn(delivery, "mcp")) {
    const mcp = requireObject(delivery.mcp, MCP_KEYS, "delivery.mcp");
    // MCP exposure flag must be an explicit boolean.
    if (typeof mcp.enabled !== "boolean") fail("invalid_field", "delivery.mcp.enabled", "expected boolean");
    checkOptionalAnyString(mcp, "description", "delivery.mcp.description");
  }
  // Validate optional SDK target languages whenever the key is present (rejecting explicit null).
  if (hasOwn(delivery, "sdk")) {
    const sdk = requireObject(delivery.sdk, SDK_KEYS, "delivery.sdk");
    requireStringArray(sdk.languages, "delivery.sdk.languages");
  }
  requireNonEmpty(delivery.publicContractDigest, "delivery.publicContractDigest");
}

// Validate a parsed Manifest v2 object against the closed schema and cross-reference invariants.
export function validateManifestV2(raw: unknown): ManifestV2 {
  const root = requireObject(raw, null, "");
  // Check schemaVersion before unknown keys so version mismatch errors stay deterministic.
  if (root.schemaVersion !== MANIFEST_V2_SCHEMA_VERSION) {
    fail("unsupported_schema_version", "schemaVersion", "schemaVersion must be integer 2");
  }
  assertAllowedKeys(root, TOP_KEYS, "");
  validateAppMetadata(root.app);
  const serviceIds = validateServices(root.services);
  const opIds = validateOperations(root.operations, serviceIds);
  const appExports = validateApps(root.apps);
  const entryIds = validateEntries(root.entries, opIds, appExports);
  validateExports(root.exports, entryIds);
  validateTriggers(root.triggers, entryIds, opIds);
  validateLifecycle(root.lifecycle, serviceIds, entryIds, opIds);
  validateDelivery(root.delivery);
  return root as unknown as ManifestV2;
}
