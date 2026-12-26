// Reviewed target aliases and Bridge group names share one bounded lowercase identifier contract.
export const ALIAS_PATTERN = /^[a-z][a-z0-9_]{0,63}$/;

// Registry service, version, and endpoint identifiers share standard RFC 4122 UUID syntax.
export const UUID_PATTERN = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;

// Searchable field paths allow 1..4 dot-separated identifier segments rooted in the execution document.
export const SEARCH_PATH_PATTERN = /^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*){0,3}$/;

// Prototype-chain segment names are forbidden across aliases, searchable paths, and export keys.
export const PROTOTYPE_SEGMENTS = new Set(["__proto__", "constructor", "prototype"]);

// JavaScript thenable and Object.prototype control names cannot collide with generated proxies or exports.
export const RESERVED_EXPORT_CONTROLS = new Set(["then", "toString", "valueOf", "hasOwnProperty", "isPrototypeOf", "propertyIsEnumerable", "toLocaleString"]);

// Bounded recovery contract constants shared between v1 builder validation and Manifest v2 validation.
export const RECOVERY_MODES = new Set(["manual", "automatic"]);
export const RECOVERY_MAX_ATTEMPTS = 10;
export const RECOVERY_MAX_BACKOFF_SECONDS = 300;

// Runtime facade member names reserved alongside prototype and JS control names for operation aliases.
const RUNTIME_FACADE_NAMES = ["fetch", "callApp", "callBridge", "db", "forUserRef", "forServiceUserRefs"];

// These names belong to the runtime facade or JavaScript object machinery, never provider aliases.
const RESERVED = new Set([...RUNTIME_FACADE_NAMES, ...PROTOTYPE_SEGMENTS, ...RESERVED_EXPORT_CONTROLS]);

// Accept only non-null, non-array plain objects from either realm so class instances cannot slip through.
export function isPlainObject(value: unknown): value is Record<string, unknown> {
  // Null, primitives, and arrays never satisfy plain JSON object contracts.
  if (value === null || typeof value !== "object" || Array.isArray(value)) return false;
  const prototype = Object.getPrototypeOf(value);
  // A plain object's prototype is the last object before null in either the host or worker realm.
  return prototype === null || Object.getPrototypeOf(prototype) === null;
}

// Detect when one dotted path is an ancestor prefix of another (e.g. "orders" alongside "orders.get").
export function hasDottedPrefixCollision(paths: Iterable<string>): boolean {
  const set = paths instanceof Set ? paths : new Set(paths);
  for (const item of set) {
    // Walk every dot boundary so nesting ambiguity is caught regardless of declaration order.
    let dot = item.indexOf(".");
    while (dot >= 0) {
      // Presence of any ancestor prefix creates ambiguous object-vs-leaf routing or indexing.
      if (set.has(item.slice(0, dot))) return true;
      dot = item.indexOf(".", dot + 1);
    }
  }
  return false;
}

export type RecoveryFieldName = "mode" | "maxAttempts" | "backoffSeconds";
export type RecoveryFieldError = (field: RecoveryFieldName, message: string) => never;

// Check a single recovery integer field against its inclusive contract bounds.
function checkRecoveryInt(value: unknown, max: number, field: "maxAttempts" | "backoffSeconds", onError: RecoveryFieldError): void {
  // Reject floats, NaN, and out-of-range counts so retry budgets stay finite and match Go int decoding.
  if (typeof value !== "number" || !Number.isInteger(value) || value < 1 || value > max) {
    onError(field, `recovery.${field} must be between 1 and ${max}`);
  }
}

// Validate normalized recovery policy fields using caller-supplied error formatting.
export function validateRecoveryFields(policy: Record<string, unknown>, onError: RecoveryFieldError): void {
  // Unknown modes cannot accidentally opt a user into unattended execution.
  if (typeof policy.mode !== "string" || !RECOVERY_MODES.has(policy.mode)) {
    onError("mode", "recovery.mode must be manual or automatic");
  }
  checkRecoveryInt(policy.maxAttempts, RECOVERY_MAX_ATTEMPTS, "maxAttempts", onError);
  checkRecoveryInt(policy.backoffSeconds, RECOVERY_MAX_BACKOFF_SECONDS, "backoffSeconds", onError);
}

export type SearchablePathErrorKind = "too_many" | "invalid" | "duplicate" | "prefix_collision";

export interface SearchablePathOptions {
  maxPaths: number;
  rejectPrefixCollisions: boolean;
  onError: (kind: SearchablePathErrorKind, detail: string) => never;
}

// Validate searchable field paths under caller-supplied limits, collision policy, and error reporter.
export function validateSearchablePathsWith(paths: readonly unknown[], options: SearchablePathOptions): readonly string[] {
  // Bounding path count keeps indexes and queries predictable for every app version.
  if (paths.length > options.maxPaths) {
    options.onError("too_many", String(options.maxPaths));
  }
  const seen = new Set<string>();
  for (const item of paths) {
    // Restrict paths to safe dotted identifier chains and exclude prototype traversal segments.
    if (typeof item !== "string" || !SEARCH_PATH_PATTERN.test(item) || item.split(".").some((part) => PROTOTYPE_SEGMENTS.has(part))) {
      options.onError("invalid", String(item));
    }
    // Duplicate paths would make manifest and search policy ambiguous.
    if (seen.has(item)) {
      options.onError("duplicate", item);
    }
    seen.add(item);
  }
  // Reject ancestor prefix collisions when the caller's contract forbids nested shadowing.
  if (options.rejectPrefixCollisions && hasDottedPrefixCollision(seen)) {
    options.onError("prefix_collision", "searchable paths cannot collide by prefix");
  }
  return Object.freeze([...seen]);
}

// Reject non-string, malformed, or routing-like names before resolving a reviewed alias.
export function isValidAlias(value: unknown): value is string {
  return typeof value === "string" && ALIAS_PATTERN.test(value);
}

// Normalize only presentation names; the generated method retains the exact dispatch identity.
export function operationIdentifier(value: string, prefix: string): string {
  const words = value.match(/[A-Za-z0-9]+/g) ?? [];
  // Names without ASCII identifier characters still need an explicit, callable alias.
  if (words.length === 0) return prefix;
  // Preserve provider casing within words while choosing lower camel case at word boundaries.
  const name = words.map((word, index) => index === 0 ? word[0].toLowerCase() + word.slice(1) : word[0].toUpperCase() + word.slice(1)).join("");
  // A digit cannot start a dot-accessible TypeScript identifier.
  return /^[0-9]/.test(name) ? prefix + name : name;
}

// Match Buffer.from UTF-8 replacement semantics for lone surrogates without Node globals.
function utf8Scalar(codePoint: number): number {
  // Map the UTF-16 surrogate block to U+FFFD so code-point comparisons preserve UTF-8 byte order.
  return codePoint >= 0xd800 && codePoint <= 0xdfff ? 0xfffd : codePoint;
}

// Compare strings in UTF-8 byte order using pure ES2020 primitives so runtime code stays Node-free.
export function compareUtf8(left: string, right: string): number {
  let i = 0;
  let j = 0;
  while (i < left.length && j < right.length) {
    const rawLeft = left.codePointAt(i)!;
    const rawRight = right.codePointAt(j)!;
    const diff = utf8Scalar(rawLeft) - utf8Scalar(rawRight);
    // Stop at the first differing scalar value because UTF-8 preserves code-point order.
    if (diff !== 0) return diff;
    // Step past both units of a surrogate pair so supplementary characters compare whole.
    i += rawLeft > 0xffff ? 2 : 1;
    j += rawRight > 0xffff ? 2 : 1;
  }
  return (left.length - i) - (right.length - j);
}

// Assign collision-safe names independently of discovery order, matching Registry's advertised call map.
export function operationAliases(values: readonly string[], service: boolean): Map<string, string> {
  const aliases = new Map<string, string>();
  const used = new Set(RESERVED);
  const ordered = [...new Set(values)].sort(compareUtf8);
  for (const value of ordered) {
    // Qualified service names display their slug; exact provider identity stays in the binding.
    const display = service ? value.slice(value.lastIndexOf("/") + 1) : value;
    const base = operationIdentifier(display, service ? "service" : "operation");
    let alias = base;
    let suffix = 2;
    // Reserved or colliding names receive deterministic suffixes without overwriting a sibling.
    while (used.has(alias)) alias = `${base}_${suffix++}`;
    used.add(alias);
    aliases.set(value, alias);
  }
  return aliases;
}
