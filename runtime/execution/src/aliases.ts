// Reviewed target aliases and Bridge group names share one bounded lowercase identifier contract.
export const ALIAS_PATTERN = /^[a-z][a-z0-9_]{0,63}$/;

// Registry service, version, and endpoint identifiers share standard RFC 4122 UUID syntax.
export const UUID_PATTERN = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;

// Searchable field paths allow 1..4 dot-separated identifier segments rooted in the execution document.
export const SEARCH_PATH_PATTERN = /^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*){0,3}$/;

// Prototype-chain segment names are forbidden across aliases, searchable paths, and export keys.
export const PROTOTYPE_SEGMENTS = new Set(["__proto__", "constructor", "prototype"]);

// JavaScript thenable and Object.prototype control names cannot collide with generated proxies or exports.
export const JS_OBJECT_CONTROLS = new Set(["then", "toString", "valueOf", "hasOwnProperty", "isPrototypeOf", "propertyIsEnumerable", "toLocaleString"]);

// Cross-language Python, JS, Go, and thin-SDK client reserved words forbidden as public export path segments.
export const RESERVED_EXPORT_CONTROLS = new Set([
  ...JS_OBJECT_CONTROLS,
  "false", "true", "null", "none", "self", "cls", "async", "await", "and", "as", "assert",
  "break", "class", "continue", "def", "del", "elif", "else", "except", "finally", "for",
  "from", "global", "if", "import", "in", "is", "lambda", "nonlocal", "not", "or", "pass",
  "raise", "return", "try", "while", "with", "yield", "new", "close", "transport", "config",
]);

// Single identifier segment allowed for trigger IDs and provider operation lookups on ServiceRef proxies.
export const SINGLE_SEGMENT_PATTERN = /^[A-Za-z_][A-Za-z0-9_]*$/;

// Bounded lowercase-leading identifier grammar required for every public export path segment across plan and apply.
export const EXPORT_SEGMENT_PATTERN = /^[a-z][a-zA-Z0-9_]{0,63}$/;

// Maximum searchable data paths permitted per v2 entry across runtime, discovery, and Manifest v2.
export const MAX_SEARCHABLE_PATHS = 32;

// Closed idempotency mode vocabulary shared across runtime authoring, discovery, and Manifest v2.
export const IDEMPOTENCY_MODES = new Set<string>(["on", "off", "required"]);

// Closed target language vocabulary supported by generated Fused SDKs.
export const SUPPORTED_SDK_LANGUAGES = new Set<string>(["typescript", "python", "go"]);

// RFC 9110 token syntax for HTTP header names shared between Manifest v2 and AST lowering.
export const HEADER_NAME_PATTERN = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;

// Dotted identifier path grammar for public app export keys shared across compiler passes and v2 SDK emitters.
export const EXPORT_PATH_PATTERN = /^[a-z][a-zA-Z0-9_]{0,63}(\.[a-z][a-zA-Z0-9_]{0,63})*$/;

// Transport and auth-smuggling headers forbidden in static defaultHeaders declarations.
export const PROTECTED_HEADERS = new Set([
  "authorization", "proxy-authorization", "host", "cookie", "set-cookie", "content-length",
  "connection", "keep-alive", "proxy-authenticate", "te", "trailer", "transfer-encoding", "upgrade",
]);

// Bounded recovery contract constants shared between runtime validation and Manifest v2 validation.
export const RECOVERY_MODES = new Set(["manual", "automatic"]);
export const RECOVERY_MAX_ATTEMPTS = 10;
export const RECOVERY_MAX_BACKOFF_SECONDS = 300;
// Default per-step automatic recovery bounds shared across runtime, Pass 1 discovery, and bundle lowering.
export const DEFAULT_RECOVERY_MAX_ATTEMPTS = 3;
export const DEFAULT_RECOVERY_BACKOFF_SECONDS = 5;
export const DEFAULT_STEP_RECOVERY_POLICY = Object.freeze({
  mode: "automatic" as const,
  maxAttempts: DEFAULT_RECOVERY_MAX_ATTEMPTS,
  backoffSeconds: DEFAULT_RECOVERY_BACKOFF_SECONDS,
});

// Resolve whether automatic per-step recovery is enabled from snapshot, explicit stepRecovery, and recovery presence.
export function resolveStepRecoveryFlag(
  snapshot: boolean | undefined,
  stepRecovery: boolean | undefined,
  hasRecovery: boolean,
): boolean {
  // Explicit manual snapshot mode (snapshot: false with a recovery block) opts out of default automatic step recovery.
  const manualSnapshot = snapshot === false && hasRecovery;
  // Honor explicit author overrides before falling back to the manual-snapshot opt-out rule.
  return stepRecovery ?? !manualSnapshot;
}

// Copy normalized stepRecovery, snapshot, and recovery fields onto an emitted Manifest v2 entry record.
export function applyEntryRecoveryFields<R>(
  target: { stepRecovery?: boolean; snapshot?: boolean; recovery?: R },
  source: { stepRecovery?: boolean; snapshot?: boolean; recovery?: R },
): void {
  // Emit stepRecovery explicitly when present so Engine distinguishes defaults from legacy omitted manifests.
  if (source.stepRecovery !== undefined) target.stepRecovery = source.stepRecovery;
  // Preserve explicit snapshot: true when active, or explicit snapshot: false when stepRecovery is disabled.
  if (source.snapshot) target.snapshot = true;
  else if (source.stepRecovery === false) target.snapshot = false;
  // Attach validated recovery policy only when declared or lowered.
  if (source.recovery) target.recovery = source.recovery;
}

// Runtime facade member names reserved alongside prototype and JS control names for operation aliases.
export const RUNTIME_FACADE_NAMES = ["fetch", "callApp", "callBridge", "db", "forUserRef", "forServiceUserRefs"];

// Names reserved in generated SDK namespaces so exported functions cannot shadow runtime members or app metadata.
export const SDK_RESERVED_NAMES = new Set([...RUNTIME_FACADE_NAMES, "snapshot", "entries", "exports"]);

// These names belong to the runtime facade or JavaScript object machinery, never provider aliases.
const RESERVED = new Set([...RUNTIME_FACADE_NAMES, ...PROTOTYPE_SEGMENTS, ...JS_OBJECT_CONTROLS]);

// Check that a value is a non-empty, non-whitespace string without Node-specific helpers.
export function isNonEmptyString(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0;
}

// Validate a non-empty identifier string and throw a clear label-scoped error when blank or non-string.
export function assertNonEmptyString(value: unknown, label: string): string {
  // Blank names break deterministic binding, manifest identity, and export lookup.
  if (!isNonEmptyString(value)) {
    throw new Error(`${label} must be a non-empty string`);
  }
  return value;
}

// Reject invalid RFC 9110 header name tokens and CR/LF header injection in either name or value.
export function isValidHeaderNameValue(name: string, value: string): boolean {
  return HEADER_NAME_PATTERN.test(name) && !/[\r\n]/.test(name) && !/[\r\n]/.test(value);
}

export type ExportSegmentErrorKind = "dots" | "invalid" | "prototype" | "reserved";

// Derive the canonical compiled entry ID for a dotted public export path across runtime and discovery.
export function exportEntryId(fullPath: string): string {
  return `entry_${fullPath.replace(/\./g, "_")}`;
}

// Check whether a single segment satisfies the public export grammar and excludes prototype or reserved SDK names.
export function isValidExportSegment(segment: string): boolean {
  // Prototype keys, reserved cross-language controls, and non-matching identifiers cannot form public export segments.
  return !PROTOTYPE_SEGMENTS.has(segment) && !RESERVED_EXPORT_CONTROLS.has(segment) && EXPORT_SEGMENT_PATTERN.test(segment);
}

// Validate one nested export path segment against dots, prototypes, reserved SDK keywords, and bounded identifier grammar.
export function validateExportSegmentWith(
  segment: string,
  fullPath: string,
  onError: (kind: ExportSegmentErrorKind, message: string) => void,
): boolean {
  // Reject embedded dots so authors cannot smuggle ambiguous dotted keys into nested namespaces.
  if (segment.includes(".")) {
    onError("dots", `Export key "${segment}" cannot contain dots (use nested objects instead)`);
    return false;
  }
  // Check prototype keys before lowercase grammar so "__proto__" preserves its dedicated prototype diagnostic code.
  if (PROTOTYPE_SEGMENTS.has(segment)) {
    onError("prototype", `Prototype export key "${segment}" is forbidden`);
    return false;
  }
  // Reserved JS controls, Python keywords, and thin-SDK client identifiers break generated client bindings.
  if (RESERVED_EXPORT_CONTROLS.has(segment)) {
    onError("reserved", `Reserved control export key "${segment}" is forbidden`);
    return false;
  }
  // Enforce the exact lowercase-leading <=64-char segment grammar required by Registry and v2 SDK emitters.
  if (!EXPORT_SEGMENT_PATTERN.test(segment)) {
    onError("invalid", `Invalid export key "${fullPath}" (segments must match ^[a-z][a-zA-Z0-9_]{0,63}$)`);
    return false;
  }
  return true;
}

export type ExportReserveErrorKind = "invalid" | "duplicate" | "collision";

// Check whether a candidate export path collides with a sibling Python `<op>_sync` companion method.
function hasPythonSyncCollision(fullPath: string, exportsMap: Readonly<Record<string, string>>): boolean {
  // Direct `<path>_sync` sibling collides when `<path>` is registered first.
  if (Object.prototype.hasOwnProperty.call(exportsMap, `${fullPath}_sync`)) return true;
  // Trailing `_sync` collides when its base async path `<base>` was registered first.
  return fullPath.endsWith("_sync") && Object.prototype.hasOwnProperty.call(exportsMap, fullPath.slice(0, -5));
}

// Validate a flattened export path against grammar, duplicates, and SDK name collisions without mutating caller sets.
export function validateExportReservationWith(
  fullPath: string,
  exportsMap: Readonly<Record<string, string>>,
  sdkNames: ReadonlySet<string>,
  onError: (kind: ExportReserveErrorKind, message: string) => void,
): { entryId: string; sdkName: string } | null {
  // Dotted path grammar double-checks the assembled export key matches Manifest v2 and SDK emitter rules.
  if (!EXPORT_PATH_PATTERN.test(fullPath)) {
    onError("invalid", `Invalid export path "${fullPath}"`);
    return null;
  }
  // Duplicate export paths would overwrite an earlier entry silently.
  if (Object.prototype.hasOwnProperty.call(exportsMap, fullPath)) {
    onError("duplicate", `Duplicate export path "${fullPath}"`);
    return null;
  }
  const sdkName = operationIdentifier(fullPath, "op");
  // Colliding normalized SDK names, reserved facade names, or Python _sync companions break client codegen.
  if (SDK_RESERVED_NAMES.has(fullPath) || sdkNames.has(sdkName) || hasPythonSyncCollision(fullPath, exportsMap)) {
    onError("collision", `Export path "${fullPath}" collides with reserved or sibling SDK name "${sdkName}"`);
    return null;
  }
  return { entryId: exportEntryId(fullPath), sdkName };
}

export type SdkLanguageErrorKind = "empty" | "unsupported" | "duplicate";

// Validate SDK target languages against the closed supported set so runtime, discovery, and manifest stay aligned.
export function validateSdkLanguagesWith(
  languages: readonly unknown[],
  onError: (kind: SdkLanguageErrorKind, index: number, value: unknown) => void,
): readonly string[] | null {
  // Opting into SDK delivery requires at least one concrete target language.
  if (languages.length === 0) {
    onError("empty", -1, undefined);
    return null;
  }
  const seen = new Set<string>();
  let valid = true;
  for (let i = 0; i < languages.length; i++) {
    const value = languages[i];
    // Reject non-strings and unknown generators so unsupported target names never enter manifests or builds.
    if (typeof value !== "string" || !SUPPORTED_SDK_LANGUAGES.has(value)) {
      onError("unsupported", i, value);
      valid = false;
      continue;
    }
    // Reject duplicate target languages so delivery metadata remains canonical.
    if (seen.has(value)) {
      onError("duplicate", i, value);
      valid = false;
      continue;
    }
    seen.add(value);
  }
  // Return frozen normalized languages only when every declared target passed validation.
  return valid ? Object.freeze([...seen]) : null;
}

export type AppRefErrorKind = "invalid" | "conflict";

// Parse a versioned "name@version" reference for useApp or useService and reject malformed or conflicting explicit pins.
function resolveVersionedRefWith(
  apiName: "useApp" | "useService",
  rawRef: string,
  explicitVersion: string | undefined,
  onError: (kind: AppRefErrorKind, message: string) => void,
): { name: string; version?: string } | null {
  const parsed = parseAppRef(rawRef);
  // Reject malformed refs with empty names or trailing '@' separators before recording dependencies.
  if (!parsed) {
    onError("invalid", `Invalid ${apiName} ref "${rawRef}"`);
    return null;
  }
  // Conflicting inline "name@version" and explicit { version } pins cannot be merged silently.
  if (parsed.version !== undefined && explicitVersion !== undefined && parsed.version !== explicitVersion) {
    onError("conflict", `Conflicting version pins for ${apiName}("${parsed.name}"): "${parsed.version}" vs "${explicitVersion}"`);
    return null;
  }
  // Prefer the inline "@version" pin when present, otherwise adopt the explicit options version.
  return { name: parsed.name, version: parsed.version ?? explicitVersion };
}

// Parse an app reference and merge optional explicit version/team pins while flagging malformed or conflicting pins.
export function resolveAppRefWith(
  rawName: string,
  opts: { version?: string; team?: string } | undefined,
  onError: (kind: AppRefErrorKind, message: string) => void,
): { name: string; version?: string; team?: string } | null {
  const resolved = resolveVersionedRefWith("useApp", rawName, opts?.version, onError);
  // Propagate null when the shared versioned ref parser reported an invalid ref or pin conflict.
  if (!resolved) return null;
  return { name: resolved.name, version: resolved.version, team: opts?.team };
}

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

// Parse an app reference supporting optional "name@version" shorthand while preserving scoped "@scope/name".
export function parseAppRef(raw: string): { name: string; version?: string } | null {
  const trimmed = raw.trim();
  // Blank references cannot identify a cross-app dependency target.
  if (!trimmed) return null;
  // Search past index 0 so scoped names like "@team/app" keep their leading '@' intact.
  const at = trimmed.lastIndexOf("@");
  // Without a trailing '@' separator, treat the entire string as an unversioned app name.
  if (at <= 0) return { name: trimmed };
  const name = trimmed.slice(0, at).trim();
  const version = trimmed.slice(at + 1).trim();
  // Reject dangling separators such as "employee-directory@" where either side is empty.
  if (!name || !version) return null;
  return { name, version };
}

// Parse a service reference ("@scope/name@version" or "name") and merge optional explicit version pins.
export function resolveServiceRefWith(
  rawRef: string,
  opts: { version?: string } | undefined,
  onError: (kind: AppRefErrorKind, message: string) => void,
): { ref: string; version?: string } | null {
  const resolved = resolveVersionedRefWith("useService", rawRef, opts?.version, onError);
  // Propagate null when the shared versioned ref parser reported an invalid ref or pin conflict.
  if (!resolved) return null;
  return { ref: resolved.name, version: resolved.version };
}

// Normalize an authored app variable or display name into an Engine-compatible lowercase attachment alias.
export function normalizeAppLocalId(raw: string): string {
  // Preserve already-valid lowercase aliases verbatim so existing localId pins never shift.
  if (ALIAS_PATTERN.test(raw)) return raw;
  const slug = raw.slice(raw.lastIndexOf("/") + 1);
  const snake = slug
    .replace(/([a-z0-9])([A-Z])/g, "$1_$2")
    .replace(/[^A-Za-z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "")
    .toLowerCase();
  // Prefix non-alpha or empty normalized slugs so the resulting alias satisfies ^[a-z][a-z0-9_]{0,63}$.
  const prefixed = /^[a-z]/.test(snake) ? snake : `app_${snake || "dep"}`;
  return prefixed.slice(0, 64);
}

// Reject non-string, malformed, or routing-like names before resolving a reviewed alias.
export function isValidAlias(value: unknown): value is string {
  return typeof value === "string" && ALIAS_PATTERN.test(value);
}

// Validate a callApp target supporting either bare "<alias>" or "<alias>:<exportPath>" dispatch syntax.
export function isValidCallAppTarget(value: unknown): value is string {
  // Reject non-strings upfront before splitting optional export selectors.
  if (typeof value !== "string") return false;
  const colon = value.indexOf(":");
  // Bare aliases without an export selector follow the standard lowercase alias grammar.
  if (colon < 0) return ALIAS_PATTERN.test(value);
  const baseAlias = value.slice(0, colon);
  const exportPath = value.slice(colon + 1);
  // Both the attachment alias and target public export path must satisfy their respective grammars.
  if (!ALIAS_PATTERN.test(baseAlias) || !EXPORT_PATH_PATTERN.test(exportPath)) return false;
  return exportPath.split(".").every(isValidExportSegment);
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

const CANONICAL_MAX_DEPTH = 64;
const CANONICAL_MAX_VALUES = 65536;
const CANONICAL_MAX_EXP = 16383;

interface CanonicalState {
  values: number;
}

// Reject lone UTF-16 surrogates so canonical strings always encode valid Unicode scalars.
function assertValidUnicodeWith(text: string, onError: (message: string) => never): void {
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
    onError("canonical JSON rejects lone surrogate code units");
  }
}

// Escape a string according to fused-canonical-json-v1 including HTML-sensitive and line-separator scalars.
function encodeCanonicalStringWith(text: string, onError: (message: string) => never): string {
  assertValidUnicodeWith(text, onError);
  return JSON.stringify(text)
    .replace(/</g, "\\u003c")
    .replace(/>/g, "\\u003e")
    .replace(/&/g, "\\u0026")
    .replace(/\u2028/g, "\\u2028")
    .replace(/\u2029/g, "\\u2029");
}

// Split a decimal/scientific number string into mantissa and signed base-10 exponent.
function splitExponentWith(unsigned: string, onError: (message: string) => never): [string, number] {
  const match = /[eE]/.exec(unsigned);
  // Plain decimal literals have implicit exponent 0.
  if (!match) return [unsigned, 0];
  const exp = Number.parseInt(unsigned.slice(match.index + 1), 10);
  // Reject exponents outside the shared contract ceiling before adjusting digits.
  if (!Number.isSafeInteger(exp) || Math.abs(exp) > CANONICAL_MAX_EXP) {
    onError("canonical JSON exponent out of bounds");
  }
  return [unsigned.slice(0, match.index), exp];
}

// Normalize a finite JS number to fused-canonical-json-v1 decimal/scientific form.
function normalizeCanonicalNumberWith(value: number, onError: (message: string) => never): string {
  // Non-finite numbers have no valid JSON spelling.
  if (!Number.isFinite(value)) onError("canonical JSON rejects non-finite numbers");
  // Collapse every zero spelling (including -0) to "0".
  if (value === 0) return "0";
  const raw = String(value);
  const negative = raw.startsWith("-");
  const [mantissa, rawExp] = splitExponentWith(negative ? raw.slice(1) : raw, onError);
  const dot = mantissa.indexOf(".");
  const combined = dot < 0 ? mantissa : mantissa.slice(0, dot) + mantissa.slice(dot + 1);
  const fracDigits = dot < 0 ? 0 : mantissa.length - dot - 1;
  const trimmed = combined.replace(/^0+/, "");
  const digits = trimmed.replace(/0+$/, "");
  const exponent = rawExp + (trimmed.length - digits.length) - fracDigits + digits.length - 1;
  // Guard normalized exponents against overflowing the cross-runtime limit.
  if (Math.abs(exponent) > CANONICAL_MAX_EXP) onError("canonical JSON exponent out of bounds");
  const head = digits.length > 1 ? `${digits[0]}.${digits.slice(1)}` : digits[0];
  return `${negative ? "-" : ""}${head}${exponent === 0 ? "" : `e${exponent}`}`;
}

// Serialize any JSON value using fused-canonical-json-v1 rules and caller-supplied error handler.
function encodeCanonicalValueWith(value: unknown, depth: number, state: CanonicalState, onError: (message: string) => never): string {
  state.values += 1;
  // Cap total decoded nodes to prevent DoS during hashing.
  if (state.values > CANONICAL_MAX_VALUES) onError("canonical JSON exceeds max value count");
  // Handle JSON scalar primitives without recursion.
  if (value === null) return "null";
  if (typeof value === "boolean") return value ? "true" : "false";
  if (typeof value === "number") return normalizeCanonicalNumberWith(value, onError);
  if (typeof value === "string") return encodeCanonicalStringWith(value, onError);
  // Reject non-JSON JS types explicitly instead of dropping them.
  if (typeof value !== "object") onError("value is not JSON-serializable");
  // Cap container nesting depth identically to Registry's canonicaljson package.
  if (depth >= CANONICAL_MAX_DEPTH) onError("canonical JSON exceeds max depth");
  return Array.isArray(value)
    ? `[${value.map((item) => encodeCanonicalValueWith(item, depth + 1, state, onError)).join(",")}]`
    : encodeCanonicalObjectWith(value, depth + 1, state, onError);
}

// Encode a plain JSON object with keys sorted in UTF-8 byte order via compareUtf8.
function encodeCanonicalObjectWith(value: object, depth: number, state: CanonicalState, onError: (message: string) => never): string {
  // Reject class instances whose serialization could drift across runtimes.
  if (!isPlainObject(value)) onError("canonical JSON requires plain objects");
  const keys = Object.keys(value).sort(compareUtf8);
  const parts = keys.map((key) => `${encodeCanonicalStringWith(key, onError)}:${encodeCanonicalValueWith(value[key], depth, state, onError)}`);
  return `{${parts.join(",")}}`;
}

// Produce canonical UTF-8 JSON per fused-canonical-json-v1 with caller-scoped error conversion.
export function canonicalJsonV1With(value: unknown, onError: (message: string) => never): string {
  return encodeCanonicalValueWith(value, 0, { values: 0 }, onError);
}

// Produce canonical UTF-8 JSON per fused-canonical-json-v1 using pure ES2020 primitives.
export function canonicalJsonV1(value: unknown): string {
  return canonicalJsonV1With(value, (message) => {
    throw new Error(message);
  });
}

// Standard FIPS 180-4 SHA-256 round constants so digest computation works in Node-free worker VMs.
const SHA256_K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

// Encode a validated JS string into UTF-8 bytes without requiring Node Buffer or TextEncoder globals.
function utf8Bytes(text: string): number[] {
  const bytes: number[] = [];
  for (let i = 0; i < text.length; i++) {
    const code = text.codePointAt(i)!;
    // Step over both units of a surrogate pair so supplementary scalars encode as 4 UTF-8 bytes.
    if (code > 0xffff) i += 1;
    // Select 1-, 2-, 3-, or 4-byte UTF-8 sequence per Unicode scalar range.
    if (code <= 0x7f) {
      bytes.push(code);
    } else if (code <= 0x7ff) {
      bytes.push(0xc0 | (code >> 6), 0x80 | (code & 0x3f));
    } else if (code <= 0xffff) {
      bytes.push(0xe0 | (code >> 12), 0x80 | ((code >> 6) & 0x3f), 0x80 | (code & 0x3f));
    } else {
      bytes.push(0xf0 | (code >> 18), 0x80 | ((code >> 12) & 0x3f), 0x80 | ((code >> 6) & 0x3f), 0x80 | (code & 0x3f));
    }
  }
  return bytes;
}

// Perform unsigned 32-bit right rotation required by SHA-256 schedule and compression steps.
function rotr(value: number, bits: number): number {
  return (value >>> bits) | (value << (32 - bits));
}

// Pad raw UTF-8 bytes to a 512-bit multiple with trailing 64-bit big-endian bit length per FIPS 180-4.
function sha256Pad(input: number[]): Uint8Array {
  const bitLen = input.length * 8;
  const paddedLen = Math.ceil((input.length + 9) / 64) * 64;
  const out = new Uint8Array(paddedLen);
  out.set(input);
  out[input.length] = 0x80;
  const view = new DataView(out.buffer);
  view.setUint32(paddedLen - 8, Math.floor(bitLen / 0x100000000), false);
  view.setUint32(paddedLen - 4, bitLen >>> 0, false);
  return out;
}

// Run one 64-round SHA-256 compression block over the pre-allocated schedule and state words.
function sha256Compress(state: Uint32Array, w: Uint32Array): void {
  for (let i = 16; i < 64; i++) {
    const s0 = rotr(w[i - 15], 7) ^ rotr(w[i - 15], 18) ^ (w[i - 15] >>> 3);
    const s1 = rotr(w[i - 2], 17) ^ rotr(w[i - 2], 19) ^ (w[i - 2] >>> 10);
    w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
  }
  let [a, b, c, d, e, f, g, h] = state;
  for (let i = 0; i < 64; i++) {
    const S1 = rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25);
    const ch = (e & f) ^ (~e & g);
    const t1 = (h + S1 + ch + SHA256_K[i] + w[i]) >>> 0;
    const S0 = rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22);
    const maj = (a & b) ^ (a & c) ^ (b & c);
    const t2 = (S0 + maj) >>> 0;
    h = g; g = f; f = e; e = (d + t1) >>> 0;
    d = c; c = b; b = a; a = (t1 + t2) >>> 0;
  }
  const next = [a, b, c, d, e, f, g, h];
  for (let i = 0; i < 8; i++) state[i] = (state[i] + next[i]) >>> 0;
}

// Compute a lowercase SHA-256 hex digest using pure ES2020 primitives so bundles stay Node-free.
export function sha256Hex(text: string): string {
  const padded = sha256Pad(utf8Bytes(text));
  const state = new Uint32Array([
    0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
    0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
  ]);
  const w = new Uint32Array(64);
  const view = new DataView(padded.buffer);
  for (let offset = 0; offset < padded.length; offset += 64) {
    for (let i = 0; i < 16; i++) w[i] = view.getUint32(offset + i * 4, false);
    sha256Compress(state, w);
  }
  return Array.from(state, (word) => word.toString(16).padStart(8, "0")).join("");
}

export interface PublicContractEntry {
  id: string;
  kind: string;
  inputSchema: Record<string, unknown>;
  outputSchema: Record<string, unknown>;
  description?: string;
  idempotency: string;
  nativeOperationId?: string;
}

// Compute the canonical SHA-256 digest over public exports and their referenced entry contracts only.
export function computePublicContractDigest(
  exportsMap: Record<string, string>,
  entries: readonly PublicContractEntry[],
): string {
  const exportedIds = new Set(Object.values(exportsMap));
  // Exclude private non-exported entries and delivery config so helper/language edits leave the contract digest stable.
  const publicEntries = entries
    .filter((e) => exportedIds.has(e.id))
    .sort((a, b) => compareUtf8(a.id, b.id))
    .map((e) => ({
      id: e.id,
      kind: e.kind,
      inputSchema: e.inputSchema,
      outputSchema: e.outputSchema,
      description: e.description ?? null,
      idempotency: e.idempotency,
      ...(e.nativeOperationId !== undefined ? { nativeOperationId: e.nativeOperationId } : {}),
    }));
  const canonical = canonicalJsonV1({ exports: exportsMap, entries: publicEntries });
  return `sha256:${sha256Hex(canonical)}`;
}
