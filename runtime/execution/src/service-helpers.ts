// Prototype-chain segment names are forbidden on service handles and operation lookups.
export const PROTOTYPE_SEGMENTS = new Set<string>(["__proto__", "constructor", "prototype"]);

// JavaScript thenable and Object.prototype control names cannot collide with generated service proxies.
export const JS_OBJECT_CONTROLS = new Set<string>([
  "then",
  "toString",
  "valueOf",
  "hasOwnProperty",
  "isPrototypeOf",
  "propertyIsEnumerable",
  "toLocaleString",
]);

// Single identifier segment allowed for provider operation lookups on ServiceRef proxies.
export const SINGLE_SEGMENT_PATTERN = /^[A-Za-z_][A-Za-z0-9_]*$/;

// RFC 9110 token syntax for HTTP header names enforced across service authoring and runtime policies.
export const HEADER_NAME_PATTERN = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;

// Transport and auth-smuggling headers forbidden in static or dynamic default header declarations.
export const PROTECTED_HEADERS = new Set<string>([
  "authorization",
  "proxy-authorization",
  "host",
  "cookie",
  "set-cookie",
  "content-length",
  "connection",
  "keep-alive",
  "proxy-authenticate",
  "te",
  "trailer",
  "transfer-encoding",
  "upgrade",
]);

// Check that a value is a non-empty, non-whitespace string without relying on Node globals.
export function isNonEmptyString(value: unknown): value is string {
  // Reject non-strings and whitespace-only values so identifiers stay meaningful.
  return typeof value === "string" && value.trim().length > 0;
}

// Validate a non-empty identifier string and throw a clear label-scoped error when blank or non-string.
export function assertNonEmptyString(value: unknown, label: string): string {
  // Blank names break deterministic service identity, header bindings, and policy lookup.
  if (!isNonEmptyString(value)) {
    throw new Error(`${label} must be a non-empty string`);
  }
  return value;
}

// Accept only non-null, non-array plain objects from either realm so class instances cannot slip through.
export function isPlainObject(value: unknown): value is Record<string, unknown> {
  // Null, primitives, and arrays never satisfy plain JSON object contracts.
  if (value === null || typeof value !== "object" || Array.isArray(value)) {
    return false;
  }
  const prototype = Object.getPrototypeOf(value);
  // A plain object's prototype is null or terminates one step before null in either realm.
  return prototype === null || Object.getPrototypeOf(prototype) === null;
}

// Reject invalid RFC 9110 header name tokens and CR/LF header injection in either name or value.
export function isValidHeaderNameValue(name: string, value: string): boolean {
  // Header names must satisfy RFC 9110 tokens and neither name nor value may carry CR/LF bytes.
  return HEADER_NAME_PATTERN.test(name) && !/[\r\n]/.test(name) && !/[\r\n]/.test(value);
}

// Parse a service reference supporting optional "name@version" shorthand while preserving scoped "@scope/name".
export function parseVersionedRef(raw: string): { name: string; version?: string } | null {
  const trimmed = raw.trim();
  // Blank references cannot identify a service target.
  if (!trimmed) {
    return null;
  }
  // Search past index 0 so scoped names like "@acme/billing" keep their leading '@' intact.
  const at = trimmed.lastIndexOf("@");
  // Without a trailing '@' separator, treat the entire string as an unversioned reference.
  if (at <= 0) {
    return { name: trimmed };
  }
  const name = trimmed.slice(0, at).trim();
  const version = trimmed.slice(at + 1).trim();
  // Reject dangling separators such as "acme-billing@" where either side is empty.
  if (!name || !version) {
    return null;
  }
  return { name, version };
}

export type ServiceRefErrorKind = "invalid" | "conflict";

// Parse a service reference ("@scope/name@version" or "name") and merge optional explicit version pins.
export function resolveServiceRefWith(
  rawRef: string,
  opts: { version?: string } | undefined,
  onError: (kind: ServiceRefErrorKind, message: string) => void,
): { ref: string; version?: string } | null {
  const parsed = parseVersionedRef(rawRef);
  // Reject malformed refs with empty names or trailing '@' separators before recording dependencies.
  if (!parsed) {
    onError("invalid", `Invalid useService ref "${rawRef}"`);
    return null;
  }
  const explicitVersion = opts?.version;
  // Conflicting inline "name@version" and explicit { version } pins cannot be merged silently.
  if (parsed.version !== undefined && explicitVersion !== undefined && parsed.version !== explicitVersion) {
    onError("conflict", `Conflicting version pins for useService("${parsed.name}"): "${parsed.version}" vs "${explicitVersion}"`);
    return null;
  }
  // Prefer the inline "@version" pin when present, otherwise adopt the explicit options version.
  return { ref: parsed.name, version: parsed.version ?? explicitVersion };
}
