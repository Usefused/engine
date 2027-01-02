import { $ZodType, parseAsync, toJSONSchema, type $ZodTypeDef, type input, type output } from "zod/v4/core";
import type { FusedCatalog } from "./capability-public";

export type { FusedCatalog } from "./capability-public";

export type CapabilityIdempotencyMode = "on" | "off" | "required";

export interface CatalogCallSelector {
  environment?: string;
  endUserRef?: string;
  authType?: string;
  authName?: string;
  resourceId?: string;
}

export interface CatalogCallOptions {
  selector?: CatalogCallSelector;
  pagination?: { maxPages: number };
  idempotencyKey?: string;
}

export interface CapabilityPiiOptions {
  mcpOnly?: boolean;
}

export interface CapabilityPiiMark {
  path: string;
  mcpOnly: boolean;
}

export interface FusedCatalogEntry {
  input?: Record<string, unknown>;
  output: unknown;
}

type IsEmptyCatalog<Catalog> = [keyof Catalog] extends [never] ? true : false;

type IsOptionalCatalogInput<Entry> = Entry extends { input: infer In }
  ? {} extends Pick<Entry, "input">
    ? true
    : {} extends In
      ? true
      : undefined extends In
        ? true
        : false
  : true;

type CatalogCallArgs<Catalog, Op extends keyof Catalog> = IsOptionalCatalogInput<Catalog[Op]> extends true
  ? [input?: Catalog[Op] extends { input?: infer In } ? In : Record<string, unknown>, options?: CatalogCallOptions]
  : [input: Catalog[Op] extends { input: infer In } ? In : Record<string, unknown>, options?: CatalogCallOptions];

type CatalogCallOutput<Catalog, Op extends keyof Catalog> = Catalog[Op] extends { output: infer Out } ? Out : unknown;

type CatalogOperationArg<Catalog, Op extends string> = IsEmptyCatalog<Catalog> extends true
  ? Op
  : Op extends Extract<keyof Catalog, string>
    ? Op
    : Extract<keyof Catalog, string>;

export interface FusedFunctionClient<Catalog = FusedCatalog> {
  // Infer Op as a string literal before validating membership in Catalog so an unknown operation
  // against a 1-entry catalog reports TS2345 on the operation string instead of collapsing to that
  // single entry's required input signature (TS2554).
  call<Op extends string>(
    operation: CatalogOperationArg<Catalog, Op>,
    ...args: IsEmptyCatalog<Catalog> extends true
      ? [input?: Record<string, unknown>, options?: CatalogCallOptions]
      : Op extends keyof Catalog
        ? CatalogCallArgs<Catalog, Op>
        : [input?: Record<string, unknown>, options?: CatalogCallOptions]
  ): Promise<IsEmptyCatalog<Catalog> extends true ? any : Op extends keyof Catalog ? CatalogCallOutput<Catalog, Op> : unknown>;
}

export interface CapabilityExecutionContext<Catalog = FusedCatalog> {
  readonly fused: FusedFunctionClient<Catalog>;
}

export interface CapabilityFunctionConfig<
  Input extends $ZodType,
  Output extends $ZodType,
  Catalog = FusedCatalog,
> {
  readonly description?: string;
  readonly input: Input;
  readonly output: Output;
  readonly idempotency?: CapabilityIdempotencyMode;
  readonly execute: (
    input: output<Input>,
    context: CapabilityExecutionContext<Catalog>,
  ) => Promise<input<Output>> | input<Output>;
}

export interface CapabilityFunction<
  Input extends $ZodType = $ZodType,
  Output extends $ZodType = $ZodType,
> {
  readonly kind: "capability_function";
  readonly description?: string;
  readonly input: Input;
  readonly output: Output;
  readonly idempotency: CapabilityIdempotencyMode;
  readonly execute: (
    input: output<Input>,
    context: CapabilityExecutionContext,
  ) => Promise<input<Output>> | input<Output>;
}

export type CapabilityEntries = Record<string, CapabilityFunction<any, any>>;

export interface CapabilityAppOptions {
  readonly version: string;
  readonly ownerTeam?: string;
}

export interface CapabilityApp<Entries extends CapabilityEntries = CapabilityEntries> {
  readonly kind: "capability_app";
  readonly name: string;
  readonly version: string;
  readonly ownerTeam?: string;
  readonly entries: Readonly<Entries>;
}

export interface CapabilityEntryManifest {
  readonly description?: string;
  readonly idempotency: CapabilityIdempotencyMode;
  readonly inputSchema: Record<string, unknown>;
  readonly outputSchema: Record<string, unknown>;
  readonly operations: readonly string[];
}

export interface CapabilityAppManifest {
  readonly schemaVersion: 1;
  readonly kind: "capability_app";
  readonly app: {
    readonly name: string;
    readonly version: string;
    readonly ownerTeam?: string;
  };
  readonly entries: Readonly<Record<string, CapabilityEntryManifest>>;
}

interface InternalCapabilityFunction {
  readonly description?: string;
  readonly input: $ZodType;
  readonly output: $ZodType;
  readonly idempotency: CapabilityIdempotencyMode;
  readonly execute: CapabilityFunction["execute"];
}

interface InternalCapabilityApp {
  readonly name: string;
  readonly version: string;
  readonly ownerTeam?: string;
  readonly entryNames: readonly string[];
  readonly entries: ReadonlyMap<string, InternalCapabilityFunction>;
}

interface CapabilityPiiWrapper {
  readonly [CAPABILITY_PII_MARKER]: true;
  readonly value: unknown;
  readonly mcpOnly: boolean;
}

interface CapabilityHostBridge {
  fetch(requestJson: string): Promise<string>;
}

interface CapabilityGlobalHost {
  __fusedHost?: CapabilityHostBridge;
  __fusedExecutionPhase?: string;
  __fusedExecutionPhaseTiming?: (phase: string) => void;
  __fusedRawOutput?: string;
}

// Capture critical JavaScript primordials at module initialization before any authored code runs.
const objectFreeze = Object.freeze;
const objectCreate = Object.create;
const objectDefineProperty = Object.defineProperty;
const objectGetPrototypeOf = Object.getPrototypeOf;
const objectGetOwnPropertyDescriptor = Object.getOwnPropertyDescriptor;
const objectGetOwnPropertyDescriptors = Object.getOwnPropertyDescriptors;
const objectGetOwnPropertyNames = Object.getOwnPropertyNames;
const objectGetOwnPropertySymbols = Object.getOwnPropertySymbols;
const objectHasOwn = Object.prototype.hasOwnProperty;
const arrayIsArray = Array.isArray;
const jsonStringify = JSON.stringify;
const jsonParse = JSON.parse;
const numberIsFinite = Number.isFinite;
const numberIsSafeInteger = Number.isSafeInteger;
const weakMapGet = WeakMap.prototype.get;
const weakMapSet = WeakMap.prototype.set;
const mapGet = Map.prototype.get;
const mapHas = Map.prototype.has;
const mapSet = Map.prototype.set;

const APP_SLUG_PATTERN = /^[a-z](?:[a-z0-9-]{0,62}[a-z0-9])?$/;
const OWNER_TEAM_PATTERN = /^[a-z0-9][a-z0-9._-]{0,127}$/;
const SEMVER_PATTERN = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$/;
const ENTRY_NAME_PATTERN = /^[A-Za-z][A-Za-z0-9_]{0,63}$/;
const PLAIN_CATALOG_TARGET_PATTERN = /^[a-z](?:[a-z0-9-]{0,62}[a-z0-9])?$/;
const SCOPED_CATALOG_TARGET_PATTERN = /^@[a-z0-9](?:[a-z0-9_-]{0,61}[a-z0-9])?\/[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$/;
const CATALOG_VERSION_PIN_PATTERN = /^(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*))?$/;
const CATALOG_OP_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_.-]*(?:\/[A-Za-z0-9_][A-Za-z0-9_.-]*)*$/;
const MAX_CATALOG_TARGET_SLUG_CHARS = 128;
const MAX_CATALOG_VERSION_PIN_CHARS = 64;
const MAX_CATALOG_OP_CHARS = 128;
const MAX_CATALOG_OP_TOTAL_CHARS = MAX_CATALOG_TARGET_SLUG_CHARS + 1 + MAX_CATALOG_VERSION_PIN_CHARS + 1 + MAX_CATALOG_OP_CHARS;
const CONTROL_CHAR_PATTERN = /[\x00-\x1f\x7f]/;
const WHITESPACE_PATTERN = /\s/;
const ARRAY_INDEX_PATTERN = /^(0|[1-9]\d*)$/;

const RESERVED_ENTRY_KEYS = new Set([
  "__proto__",
  "prototype",
  "constructor",
  "toString",
  "valueOf",
  "hasOwnProperty",
  "isPrototypeOf",
  "propertyIsEnumerable",
  "toLocaleString",
  "__defineGetter__",
  "__defineSetter__",
  "__lookupGetter__",
  "__lookupSetter__",
  "then",
  "default",
]);

const ALLOWED_APP_OPTIONS = new Set(["version", "ownerTeam"]);
const ALLOWED_FUNCTION_OPTIONS = new Set(["description", "input", "output", "idempotency", "execute"]);
const ALLOWED_CALL_OPTIONS = new Set(["selector", "pagination", "idempotencyKey"]);
const ALLOWED_SELECTOR_KEYS = new Set(["environment", "endUserRef", "authType", "authName", "resourceId"]);
const ALLOWED_PII_OPTIONS = new Set(["mcpOnly"]);
const ALLOWED_MANIFEST_KEYS = new Set(["schemaVersion", "kind", "app", "entries"]);
const ALLOWED_MANIFEST_APP_KEYS = new Set(["name", "version", "ownerTeam"]);
const ALLOWED_MANIFEST_ENTRY_KEYS = new Set(["description", "idempotency", "inputSchema", "outputSchema", "operations"]);
const VALID_IDEMPOTENCY = new Set<CapabilityIdempotencyMode>(["on", "off", "required"]);

const CAPABILITY_PII_MARKER = Symbol("fused.capability.pii");
const INTERNAL_CAPABILITY_RESULT_KEY = "__fused_capability_result__";

const MAX_ENTRIES = 64;
const MAX_OPERATIONS_PER_ENTRY = 64;
const MAX_DESCRIPTION_CHARS = 2048;
const MAX_SELECTOR_CHARS = 512;
const MAX_IDEMPOTENCY_KEY_CHARS = 256;
const MAX_PAGINATION_PAGES = 0xffffffff;
const MAX_HOST_PAYLOAD_BYTES = 1024 * 1024;

// Store validated definitions in private WeakMaps so runtime dispatch never trusts author-accessible properties.
const capabilityFunctionInternals = new WeakMap<object, InternalCapabilityFunction>();
const capabilityAppInternals = new WeakMap<object, InternalCapabilityApp>();
const capabilityPiiWrappers = new WeakMap<object, CapabilityPiiWrapper>();
let inAppRegistration = false;

// Read an immutable internal capability function record through the captured WeakMap accessor.
function getInternalFunction(candidate: unknown): InternalCapabilityFunction | undefined {
  // Only non-null objects can exist as WeakMap keys.
  if (!candidate || typeof candidate !== "object") {
    return undefined;
  }
  return weakMapGet.call(capabilityFunctionInternals, candidate) as InternalCapabilityFunction | undefined;
}

// Read an immutable internal capability app record through the captured WeakMap accessor.
function getInternalApp(candidate: unknown): InternalCapabilityApp | undefined {
  // Only non-null objects can exist as WeakMap keys.
  if (!candidate || typeof candidate !== "object") {
    return undefined;
  }
  return weakMapGet.call(capabilityAppInternals, candidate) as InternalCapabilityApp | undefined;
}

// Check that a value is a plain object from the current or sandbox realm without admitting arrays or class instances.
function isPlainRecord(value: unknown): value is Record<string, unknown> {
  // Primitives, null, and arrays are never valid named-field option or manifest maps.
  if (value === null || typeof value !== "object" || arrayIsArray(value)) {
    return false;
  }
  const proto = objectGetPrototypeOf(value);
  // Accept null-prototype objects and plain Object literals from either realm.
  return proto === null || objectGetPrototypeOf(proto) === null;
}

// Reject unexpected, symbol, or removed fields so legacy options like bucket/idempotency fail closed.
function assertAllowedKeys(record: Record<string, unknown>, allowed: ReadonlySet<string>, label: string): void {
  // Symbol keys cannot survive JSON manifest serialization and must not smuggle metadata.
  if (objectGetOwnPropertySymbols(record).length > 0) {
    throw new Error(`${label} cannot contain symbol keys`);
  }
  for (const key of objectGetOwnPropertyNames(record)) {
    // Unknown keys indicate either a typo or a retired v0 field that must fail closed.
    if (!allowed.has(key)) {
      throw new Error(`${label} does not allow option "${key}"`);
    }
  }
}

// Reject getters/setters on option maps and read each data property descriptor once.
function readPlainDataDescriptors(record: Record<string, unknown>, label: string): Record<string, PropertyDescriptor> {
  const descriptors = objectGetOwnPropertyDescriptors(record);
  for (const key of objectGetOwnPropertyNames(descriptors)) {
    const desc = descriptors[key];
    // Accessors on option or manifest objects can produce TOCTOU mismatches across checks.
    if (desc.get || desc.set) {
      throw new Error(`${label} cannot contain getter or setter property "${key}"`);
    }
  }
  return descriptors;
}

// Validate a canonical lowercase Fused app slug used in flat-catalog addressing (`<app>:<entry>`).
export function validateAppSlug(name: unknown): string {
  // App slugs must be lowercase ASCII identifiers without consecutive hyphens.
  if (typeof name !== "string" || !APP_SLUG_PATTERN.test(name) || name.includes("--")) {
    throw new Error(`Invalid Fused app slug: ${String(name)}`);
  }
  return name;
}

// Validate a strict SemVer 2.0.0 version string for immutable app publication.
export function validateSemver(version: unknown): string {
  // Bounded strict semver ensures unambiguous major promotion and version pinning.
  if (typeof version !== "string" || version.length > 64 || !SEMVER_PATTERN.test(version)) {
    throw new Error(`Invalid Fused app version: ${String(version)}`);
  }
  return version;
}

// Validate an optional owning team slug or UUID without permitting whitespace, control characters, or traversal.
export function validateOwnerTeam(ownerTeam: unknown): string | undefined {
  // Omitting ownerTeam leaves app ownership unspecified and keeps manifests unchanged.
  if (ownerTeam === undefined) {
    return undefined;
  }
  // Enforce a trimmed lowercase team slug or UUID within Engine's identifier charset and length bounds.
  if (
    typeof ownerTeam !== "string" ||
    ownerTeam.trim() !== ownerTeam ||
    !OWNER_TEAM_PATTERN.test(ownerTeam) ||
    ownerTeam.includes("..")
  ) {
    throw new Error(`Invalid Fused app ownerTeam: ${String(ownerTeam)}`);
  }
  return ownerTeam;
}

// Validate one exported capability entry key so it stays safe in JS and `<app>:<entry>` addressing.
export function validateEntryName(name: unknown): string {
  // Entry names must be plain identifiers and never collide with prototype or module reserved keys.
  if (typeof name !== "string" || !ENTRY_NAME_PATTERN.test(name) || RESERVED_ENTRY_KEYS.has(name)) {
    throw new Error(`Invalid Fused capability entry name: ${String(name)}`);
  }
  return name;
}

// Split a plain (`<slug>[/mcp|/a2a][@ver]`) or scoped (`@<provider>/<slug>[/mcp|/a2a][@ver]`) catalog target
// into its base target (including optional surface) and optional version pin.
function splitCatalogTargetVersion(target: string): { readonly base: string; readonly version?: string } | undefined {
  // Provider-scoped targets start with `@<provider>/<slug>`, so an optional version `@` may appear only after `/`.
  if (target.startsWith("@")) {
    const slashIdx = target.indexOf("/");
    const extraAtBeforeSlash = target.indexOf("@", 1);
    // Reject missing `/`, empty provider segment, or extra `@` before `/` fail-closed.
    if (slashIdx <= 1 || (extraAtBeforeSlash !== -1 && extraAtBeforeSlash < slashIdx)) {
      return undefined;
    }
    const versionAt = target.indexOf("@", slashIdx + 1);
    // Omit version when no `@` suffix follows the scoped slug or surface segment.
    if (versionAt === -1) {
      return { base: target };
    }
    return { base: target.slice(0, versionAt), version: target.slice(versionAt + 1) };
  }
  const versionAt = target.indexOf("@");
  // Plain targets without `@` carry no inline version pin.
  if (versionAt === -1) {
    return { base: target };
  }
  return { base: target.slice(0, versionAt), version: target.slice(versionAt + 1) };
}

// Report whether a trailing surface segment names one of Fused's closed-set secondary surfaces ("mcp" or "a2a").
function isValidCatalogOperationSurface(surface: string): boolean {
  return surface === "mcp" || surface === "a2a";
}

// Validate a provider-scoped target base (`@<provider>/<slug>` with optional `/mcp` or `/a2a` surface).
function isValidScopedCatalogTargetBase(base: string): boolean {
  const firstSlash = base.indexOf("/");
  // Require a non-empty provider before `/` and at least one character after it.
  if (firstSlash <= 1 || firstSlash >= base.length - 1) {
    return false;
  }
  const rest = base.slice(firstSlash + 1);
  const secondSlash = rest.indexOf("/");
  // Without a second `/`, validate the primary `@<provider>/<slug>` target directly.
  if (secondSlash === -1) {
    return SCOPED_CATALOG_TARGET_PATTERN.test(base);
  }
  const slug = rest.slice(0, secondSlash);
  const surface = rest.slice(secondSlash + 1);
  // Secondary surfaces on scoped targets require a non-empty slug and exact closed-set "mcp" or "a2a" suffix.
  if (slug.length === 0 || !isValidCatalogOperationSurface(surface)) {
    return false;
  }
  return SCOPED_CATALOG_TARGET_PATTERN.test(base.slice(0, firstSlash + 1 + slug.length));
}

// Validate a plain target base (`<slug>` with optional `/mcp` or `/a2a` surface).
function isValidPlainCatalogTargetBase(base: string): boolean {
  const slashIdx = base.indexOf("/");
  // Unqualified plain targets validate against the plain slug pattern directly.
  if (slashIdx === -1) {
    return PLAIN_CATALOG_TARGET_PATTERN.test(base);
  }
  const slug = base.slice(0, slashIdx);
  const surface = base.slice(slashIdx + 1);
  // Qualified plain targets admit only `<slug>/mcp` or `<slug>/a2a` (rejecting extra slashes or unknown surfaces).
  return isValidCatalogOperationSurface(surface) && PLAIN_CATALOG_TARGET_PATTERN.test(slug);
}

// Validate the base portion of a catalog target (`<slug>[/mcp|/a2a]` or `@<provider>/<slug>[/mcp|/a2a]`) without version suffixes.
function isValidCatalogTargetBase(base: string): boolean {
  // Bound base target length and forbid consecutive hyphens or path-traversal dot segments.
  if (base.length === 0 || base.length > MAX_CATALOG_TARGET_SLUG_CHARS || base.includes("--") || base.includes("..")) {
    return false;
  }
  // Delegate to scoped or plain surface-aware base target validators.
  return base.startsWith("@")
    ? isValidScopedCatalogTargetBase(base)
    : isValidPlainCatalogTargetBase(base);
}

// Validate an optional inline `@<version>` suffix on a catalog target.
function isValidCatalogTargetVersion(version: string | undefined): boolean {
  // Skip version validation when no inline `@<version>` suffix was supplied.
  if (version === undefined) {
    return true;
  }
  // Require a non-empty bounded major or exact major.minor.patch pin without extra `@` delimiters.
  return version.length > 0 && version.length <= MAX_CATALOG_VERSION_PIN_CHARS && CATALOG_VERSION_PIN_PATTERN.test(version);
}

// Validate a plain (`<slug>[@ver]`) or provider-scoped (`@<provider>/<slug>[@ver]`) catalog target fail-closed.
function isValidCatalogTarget(target: string): boolean {
  const split = splitCatalogTargetVersion(target);
  // Reject missing scoped delimiter or malformed `@` placement before checking base and version patterns.
  if (!split) {
    return false;
  }
  return isValidCatalogTargetBase(split.base) && isValidCatalogTargetVersion(split.version);
}

// Validate a bounded catalog operation key (allowing slash-separated segments like `repos/get` without traversal).
function isValidCatalogOperationKey(opName: string): boolean {
  // Enforce length cap and reject dot-traversal, consecutive slashes, or JS reserved names before regex matching.
  if (
    opName.length === 0 ||
    opName.length > MAX_CATALOG_OP_CHARS ||
    opName.includes("..") ||
    opName.includes("//") ||
    RESERVED_ENTRY_KEYS.has(opName)
  ) {
    return false;
  }
  return CATALOG_OP_PATTERN.test(opName);
}

// Validate a flat-catalog operation identifier (`<service|app|@provider/slug>[@version]:<operation>`).
export function validateCatalogOperation(operation: unknown): string {
  // Operation identifiers must be strings carrying exactly one target/operation delimiter.
  if (typeof operation !== "string") {
    throw new Error("Fused catalog operation must be a string");
  }
  // Bound total length upfront before splitting untrusted strings (matching Engine's maxCatalogOpTotalChars).
  if (operation.length === 0 || operation.length > MAX_CATALOG_OP_TOTAL_CHARS) {
    throw new Error(`Invalid Fused catalog operation: ${operation}`);
  }
  const parts = operation.split(":");
  // Reject URLs, missing colons, and multi-colon ambiguities before reaching Engine.
  if (parts.length !== 2) {
    throw new Error(`Invalid Fused catalog operation: ${operation}`);
  }
  const [target, opName] = parts;
  // Target slug and optional version pin must satisfy canonical plain or scoped `@<provider>/<slug>` grammar.
  if (!isValidCatalogTarget(target)) {
    throw new Error(`Invalid Fused catalog target in operation: ${operation}`);
  }
  // Operation key must be a bounded identifier without traversal segments, malformed slashes, or prototype names.
  if (!isValidCatalogOperationKey(opName)) {
    throw new Error(`Invalid Fused catalog operation key: ${operation}`);
  }
  return operation;
}

// Validate an authoring idempotency policy while defaulting omitted modes to "on".
function validateIdempotencyMode(mode: unknown): CapabilityIdempotencyMode {
  // Omitted idempotency opts into Engine's safe default behavior during authoring.
  if (mode === undefined) {
    return "on";
  }
  return requireExplicitIdempotencyMode(mode);
}

// Require an explicit canonical idempotency mode without silently defaulting missing manifest fields.
function requireExplicitIdempotencyMode(mode: unknown): CapabilityIdempotencyMode {
  // Reject missing or arbitrary strings so serialized manifests never silently change policy.
  if (typeof mode !== "string" || !VALID_IDEMPOTENCY.has(mode as CapabilityIdempotencyMode)) {
    throw new Error(`Invalid idempotency mode: ${String(mode)}. Expected "on", "off", or "required".`);
  }
  return mode as CapabilityIdempotencyMode;
}

// Validate an optional human-readable capability description for catalog and MCP discovery.
function validateDescription(description: unknown): string | undefined {
  // Omitting description leaves catalog metadata compact.
  if (description === undefined) {
    return undefined;
  }
  // Descriptions must be bounded non-empty text strings.
  if (typeof description !== "string" || description.trim().length === 0 || description.length > MAX_DESCRIPTION_CHARS) {
    throw new Error(`Capability description must be a non-empty string of at most ${MAX_DESCRIPTION_CHARS} characters`);
  }
  return description;
}

// Validate a single selector string field against padding, length, and control-character rules.
function validateSelectorField(key: string, value: unknown): string {
  // Reject empty, padded, overly long, or control-character strings to match `@fused/runtime`.
  if (
    typeof value !== "string" ||
    value.length === 0 ||
    value.length > MAX_SELECTOR_CHARS ||
    value.trim() !== value ||
    CONTROL_CHAR_PATTERN.test(value)
  ) {
    throw new Error(`fused.call selector.${key} must be a non-empty unpadded string without control characters`);
  }
  return value;
}

// Validate optional non-secret selector overrides passed to `fused.call(...)`.
function validateCallSelector(selector: unknown): CatalogCallSelector | undefined {
  // Absence defers selector defaults entirely to the presenting Execution Token.
  if (selector === undefined) {
    return undefined;
  }
  // Selectors must be plain objects containing only reviewed routing fields.
  if (!isPlainRecord(selector)) {
    throw new Error("fused.call selector must be a plain object");
  }
  assertAllowedKeys(selector, ALLOWED_SELECTOR_KEYS, "fused.call selector");
  const descriptors = readPlainDataDescriptors(selector, "fused.call selector");
  const normalized: CatalogCallSelector = {};
  for (const key of objectGetOwnPropertyNames(descriptors)) {
    const value = descriptors[key].value;
    // Skip explicitly undefined fields so JSON serialization stays minimal.
    if (value === undefined) {
      continue;
    }
    normalized[key as keyof CatalogCallSelector] = validateSelectorField(key, value);
  }
  return normalized;
}

// Validate optional pagination bounds passed to `fused.call(...)`.
function validateCallPagination(pagination: unknown): { maxPages: number } | undefined {
  // Omission uses the target service's compiled pagination policy.
  if (pagination === undefined) {
    return undefined;
  }
  // Pagination bounds must be a plain object with a single bounded positive integer ceiling.
  if (!isPlainRecord(pagination)) {
    throw new Error("fused.call pagination must be a plain object");
  }
  assertAllowedKeys(pagination, new Set(["maxPages"]), "fused.call pagination");
  const descriptors = readPlainDataDescriptors(pagination, "fused.call pagination");
  const maxPages = descriptors.maxPages?.value;
  // Match `@fused/runtime` uint32 ceiling (`1..0xffffffff`) before crossing the host bridge.
  if (!numberIsSafeInteger(maxPages) || (maxPages as number) < 1 || (maxPages as number) > MAX_PAGINATION_PAGES) {
    throw new Error("fused.call pagination.maxPages must be a positive integer within uint32 range");
  }
  return { maxPages: maxPages as number };
}

// Validate an optional explicit idempotency key passed to `fused.call(...)`.
function validateCallIdempotencyKey(key: unknown): string | undefined {
  // Omission allows Engine to derive step-scoped idempotency automatically.
  if (key === undefined) {
    return undefined;
  }
  // Reject control characters and any whitespace so replay hashing matches `@fused/runtime` headers.
  if (
    typeof key !== "string" ||
    key.length === 0 ||
    key.length > MAX_IDEMPOTENCY_KEY_CHARS ||
    WHITESPACE_PATTERN.test(key) ||
    CONTROL_CHAR_PATTERN.test(key)
  ) {
    throw new Error("fused.call idempotencyKey must be a non-empty string without whitespace or control characters");
  }
  return key;
}

// Validate the optional third options bag on `fused.call(operation, input?, options?)`.
function validateCallOptions(options: unknown): CatalogCallOptions | undefined {
  // Callers frequently omit options when using token defaults.
  if (options === undefined) {
    return undefined;
  }
  // Reject non-objects and unknown option keys so caller bugs never silently disappear.
  if (!isPlainRecord(options)) {
    throw new Error("fused.call options must be a plain object");
  }
  assertAllowedKeys(options, ALLOWED_CALL_OPTIONS, "fused.call options");
  const descriptors = readPlainDataDescriptors(options, "fused.call options");
  return {
    selector: validateCallSelector(descriptors.selector?.value),
    pagination: validateCallPagination(descriptors.pagination?.value),
    idempotencyKey: validateCallIdempotencyKey(descriptors.idempotencyKey?.value),
  };
}

// Inspect array own descriptors to reject `toJSON`, accessors, symbols, and sparse or extra properties.
function cloneValidatedJsonArray(arr: unknown[], label: string, ancestors: Set<object>): unknown[] {
  // Symbols on arrays cannot cross JSON boundaries safely.
  if (objectGetOwnPropertySymbols(arr).length > 0) {
    throw new Error(`${label} cannot contain symbol properties`);
  }
  const descriptors = objectGetOwnPropertyDescriptors(arr);
  // Reject `toJSON` (even non-enumerable) so arrays cannot hijack JSON.stringify.
  if (objectHasOwn.call(descriptors, "toJSON")) {
    throw new Error(`${label} cannot define toJSON`);
  }
  for (const key of objectGetOwnPropertyNames(descriptors)) {
    const desc = descriptors[key];
    // Reject getters/setters and non-index properties on arrays to eliminate TOCTOU side effects.
    if (desc.get || desc.set || (key !== "length" && !ARRAY_INDEX_PATTERN.test(key))) {
      throw new Error(`${label} contains an invalid array property "${key}"`);
    }
  }
  ancestors.add(arr);
  const cloned: unknown[] = [];
  for (let index = 0; index < arr.length; index += 1) {
    const elemDesc = descriptors[String(index)];
    // Sparse array holes become `undefined`, which has no faithful JSON representation.
    if (!elemDesc) {
      throw new Error(`${label} cannot contain sparse array holes`);
    }
    cloned.push(cloneValidatedJson(elemDesc.value, label, ancestors));
  }
  ancestors.delete(arr);
  return cloned;
}

// Inspect object own descriptors once, reject accessors/`toJSON`/symbols, and clone into a clean object.
function cloneValidatedJsonObject(obj: Record<string, unknown>, label: string, ancestors: Set<object>): Record<string, unknown> {
  // Symbols cannot survive JSON serialization and must not hide metadata.
  if (objectGetOwnPropertySymbols(obj).length > 0) {
    throw new Error(`${label} cannot contain symbol properties`);
  }
  const descriptors = objectGetOwnPropertyDescriptors(obj);
  // Reject `toJSON` (even non-enumerable) so serialization always matches validated data.
  if (objectHasOwn.call(descriptors, "toJSON")) {
    throw new Error(`${label} cannot define toJSON`);
  }
  ancestors.add(obj);
  const cloned: Record<string, unknown> = {};
  for (const key of objectGetOwnPropertyNames(descriptors)) {
    const desc = descriptors[key];
    // Reject accessors so property reads cannot execute code or mutate values between check and stringify.
    if (desc.get || desc.set) {
      throw new Error(`${label} cannot contain getter or setter properties`);
    }
    // Skip non-enumerable internal properties (toJSON was already rejected above).
    if (!desc.enumerable) {
      continue;
    }
    const clonedValue = cloneValidatedJson(desc.value, label, ancestors);
    // Use defineProperty so even a literal `"__proto__"` key becomes an ordinary own data property.
    objectDefineProperty(cloned, key, { value: clonedValue, enumerable: true, writable: true, configurable: true });
  }
  ancestors.delete(obj);
  return cloned;
}

// Validate and deep-clone a pure JSON value in a single descriptor pass before serialization.
function cloneValidatedJson(value: unknown, label: string, ancestors: Set<object>): unknown {
  // JSON string, boolean, and null scalars serialize without loss.
  if (value === null || typeof value === "string" || typeof value === "boolean") {
    return value;
  }
  // Reject NaN and Infinity because JSON.stringify silently coerces them to null.
  if (typeof value === "number") {
    // Only finite IEEE-754 numbers preserve numeric fidelity across JSON boundaries.
    if (!numberIsFinite(value)) {
      throw new Error(`${label} contains a non-finite number`);
    }
    return value;
  }
  // Undefined, symbols, functions, and bigints have no canonical JSON representation.
  if (typeof value !== "object") {
    throw new Error(`${label} must be JSON-serializable`);
  }
  // Guard against cyclic references before descending into child properties.
  if (ancestors.has(value)) {
    throw new Error(`${label} contains a cycle`);
  }
  // Clone arrays through strict index/descriptor verification.
  if (arrayIsArray(value)) {
    return cloneValidatedJsonArray(value, label, ancestors);
  }
  // Only plain objects cross the QuickJS host bridge cleanly.
  if (!isPlainRecord(value)) {
    throw new Error(`${label} must contain plain JSON objects`);
  }
  return cloneValidatedJsonObject(value, label, ancestors);
}

// Compute exact UTF-8 byte length using primitives guaranteed in QuickJS without Node Buffer.
function utf8ByteLength(text: string): number {
  return encodeURIComponent(text).replace(/%[0-9A-F]{2}/g, "x").length;
}

// Single-pass validate, clone, and serialize a JSON value while enforcing an optional byte limit.
function validateAndEncodeJson(
  value: unknown,
  label: string,
  byteLimit?: number,
): { readonly value: unknown; readonly encoded: string } {
  const cloned = cloneValidatedJson(value, label, new Set<object>());
  const encoded = jsonStringify(cloned);
  // Enforce the payload ceiling inside the sandbox before crossing IPC.
  if (byteLimit !== undefined && utf8ByteLength(encoded) > byteLimit) {
    throw new Error(`${label} exceeds ${byteLimit} bytes`);
  }
  return { value: cloned, encoded };
}

// Reject custom Zod refinements that cannot be faithfully represented in published JSON Schema.
function rejectCustomZodChecks(value: unknown, seen: Set<object>): void {
  // Only nested Zod schema objects can contain runtime check definitions.
  if (!value || typeof value !== "object" || seen.has(value)) {
    return;
  }
  seen.add(value);
  // Inspect Zod schema definitions for unrepresentable custom checks before schema export.
  if (value instanceof $ZodType) {
    const def = value._zod.def as $ZodTypeDef & { checks?: Array<{ _zod: { def: { check: string } } }> };
    // Reject custom refinements so public JSON Schema never weakens worker validation.
    if (def.checks?.some((check) => check._zod.def.check === "custom")) {
      throw new Error("Fused capability schemas cannot use custom Zod refinements");
    }
    rejectCustomZodChecks(def, seen);
    return;
  }
  // Walk all enumerable nested schema containers because child refinements can hide inside shapes or unions.
  for (const child of Object.values(value)) {
    rejectCustomZodChecks(child, seen);
  }
}

// Convert a capability entry's Zod schema into a strict public JSON Schema object.
export function toCapabilityPublicSchema(schema: $ZodType): Record<string, unknown> {
  rejectCustomZodChecks(schema, new Set<object>());
  const converted = toJSONSchema(schema, { unrepresentable: "throw" });
  // Capability inputs and outputs are always named-field JSON objects.
  if (!converted || converted.type !== "object") {
    throw new Error("Fused capability input and output schemas must be JSON objects");
  }
  return cloneValidatedJson(converted, "Capability schema", new Set<object>()) as Record<string, unknown>;
}

// Access the Engine-installed host bridge while failing closed outside an admitted execution.
function capabilityHost(): CapabilityHostBridge {
  const host = (globalThis as CapabilityGlobalHost).__fusedHost;
  // Registration or local evaluation outside Engine never possesses host call authority.
  if (!host || typeof host.fetch !== "function") {
    throw new Error("Fused execution host bridge is unavailable");
  }
  return host;
}

// Build the exact `catalog_call` JSON payload expected by Engine's flat-catalog host bridge.
function buildCatalogCallPayload(
  operation: unknown,
  rawInput: unknown,
  rawOptions: unknown,
): Record<string, unknown> {
  const validOperation = validateCatalogOperation(operation);
  // Default omitted inputs to an empty object so zero-argument operations pass a valid JSON object.
  const normalizedInput = rawInput === undefined ? {} : rawInput;
  // Flat-catalog calls always pass a named JSON object at the Engine boundary.
  if (!isPlainRecord(normalizedInput)) {
    throw new Error("fused.call input must be a plain JSON object");
  }
  const options = validateCallOptions(rawOptions);
  const payload: Record<string, unknown> = {
    kind: "catalog_call",
    operation: validOperation,
    input: normalizedInput,
  };
  // Attach optional fields only when supplied so serialized bridge messages stay canonical.
  if (options?.selector !== undefined) {
    payload.selector = options.selector;
  }
  // Preserve explicit pagination ceiling when provided by the capability author.
  if (options?.pagination !== undefined) {
    payload.pagination = options.pagination;
  }
  // Preserve explicit step idempotency key when provided by the capability author.
  if (options?.idempotencyKey !== undefined) {
    payload.idempotencyKey = options.idempotencyKey;
  }
  return payload;
}

// Construct a frozen host-backed flat-catalog client injected into `useFunction` handlers.
export function createCapabilityClient<Catalog = FusedCatalog>(): FusedFunctionClient<Catalog> {
  const client: FusedFunctionClient<Catalog> = {
    // Route every flat-catalog call over Engine's QuickJS host bridge with zero HTTP or token state.
    async call(operation: string, rawInput?: unknown, rawOptions?: CatalogCallOptions): Promise<any> {
      // Host effects are strictly forbidden during synchronous module registration.
      if (inAppRegistration) {
        throw new Error("fused.call cannot execute during app() registration");
      }
      const payload = buildCatalogCallPayload(operation, rawInput, rawOptions);
      const { encoded } = validateAndEncodeJson(payload, "fused.call request", MAX_HOST_PAYLOAD_BYTES);
      const response = await capabilityHost().fetch(encoded);
      return jsonParse(response);
    },
  };
  return objectFreeze(client);
}

// Declare one pure composed capability function validated at both input and output boundaries.
export function useFunction<
  Input extends $ZodType,
  Output extends $ZodType,
  Catalog = FusedCatalog,
>(config: CapabilityFunctionConfig<Input, Output, Catalog>): CapabilityFunction<Input, Output> {
  // Reject non-object configurations before reading fields.
  if (!isPlainRecord(config)) {
    throw new Error("useFunction requires a configuration object");
  }
  assertAllowedKeys(config, ALLOWED_FUNCTION_OPTIONS, "useFunction");
  const descriptors = readPlainDataDescriptors(config, "useFunction");
  const inputSchema = descriptors.input?.value;
  const outputSchema = descriptors.output?.value;
  const executeFn = descriptors.execute?.value;
  // Every capability must declare runtime Zod contracts and an executable handler.
  if (!(inputSchema instanceof $ZodType) || !(outputSchema instanceof $ZodType) || typeof executeFn !== "function") {
    throw new Error("useFunction requires Zod input/output schemas and execute()");
  }
  const description = validateDescription(descriptors.description?.value);
  const idempotency = validateIdempotencyMode(descriptors.idempotency?.value);
  // Omit description key when undefined so serialized records stay compact and canonical.
  const descriptionField = description !== undefined ? { description } : {};
  const internal: InternalCapabilityFunction = objectFreeze({
    ...descriptionField,
    input: inputSchema,
    output: outputSchema,
    idempotency,
    execute: executeFn as CapabilityFunction["execute"],
  });
  const entry: CapabilityFunction<Input, Output> = objectFreeze({
    kind: "capability_function",
    ...descriptionField,
    input: inputSchema as Input,
    output: outputSchema as Output,
    idempotency,
    execute: executeFn as CapabilityFunction<Input, Output>["execute"],
  });
  weakMapSet.call(capabilityFunctionInternals, entry, internal);
  return entry;
}

// Verify one own property of the map returned by `app(..., setup)` is a genuine `useFunction` export.
function validateEntryDescriptor(
  raw: Record<string, unknown>,
  key: string,
): { readonly publicEntry: CapabilityFunction; readonly internalEntry: InternalCapabilityFunction } {
  validateEntryName(key);
  const descriptor = objectGetOwnPropertyDescriptor(raw, key);
  // Reject getters/setters so manifest inspection cannot trigger side-effecting property accessors.
  if (!descriptor || descriptor.get || descriptor.set) {
    throw new Error(`Capability entry "${key}" cannot use a getter or setter`);
  }
  const internalEntry = getInternalFunction(descriptor.value);
  // Only definitions created via useFunction() may be exported; raw functions and pass-throughs are rejected.
  if (!internalEntry) {
    throw new Error(`Capability entry "${key}" must be created with useFunction()`);
  }
  return { publicEntry: descriptor.value as CapabilityFunction, internalEntry };
}

// Reject Promise instances and objects carrying a `then` descriptor without invoking user getters.
function rejectThenableSetupResult(raw: unknown): void {
  // Reject native Promise instances immediately before inspecting descriptors.
  if (raw instanceof Promise) {
    throw new Error("app() setup function must be synchronous and return a plain object");
  }
  // Non-objects cannot be thenables; plain-object check handles them next.
  if (raw === null || (typeof raw !== "object" && typeof raw !== "function")) {
    return;
  }
  const thenDesc = objectGetOwnPropertyDescriptor(raw, "then");
  // Reject own accessor or callable `then` properties without triggering a getter.
  if (thenDesc && (thenDesc.get || thenDesc.set || typeof thenDesc.value === "function")) {
    throw new Error("app() setup function must be synchronous and return a plain object");
  }
}

// Validate and freeze the capability map returned synchronously by `app()`'s setup callback.
function validateEntriesObject(raw: unknown): {
  readonly publicEntries: Record<string, CapabilityFunction>;
  readonly internalEntries: ReadonlyMap<string, InternalCapabilityFunction>;
  readonly entryNames: readonly string[];
} {
  rejectThenableSetupResult(raw);
  // Exported capabilities must be a plain object mapping entry names to useFunction() definitions.
  if (!isPlainRecord(raw)) {
    throw new Error("app() setup function must return a plain object of useFunction() exports");
  }
  // Symbol keys cannot be addressed in the flat catalog and are rejected outright.
  if (objectGetOwnPropertySymbols(raw).length > 0) {
    throw new Error("app() exported capability map cannot contain symbol keys");
  }
  const keys = objectGetOwnPropertyNames(raw);
  // An app must export at least one capability and stay within Engine's entry ceiling.
  if (keys.length === 0 || keys.length > MAX_ENTRIES) {
    throw new Error(`app() must export between 1 and ${MAX_ENTRIES} capability functions`);
  }
  const publicEntries: Record<string, CapabilityFunction> = objectCreate(null);
  const internalEntries = new Map<string, InternalCapabilityFunction>();
  // Validate each exported entry descriptor and store immutable internal records in a private Map.
  for (const key of keys) {
    const validated = validateEntryDescriptor(raw, key);
    publicEntries[key] = validated.publicEntry;
    mapSet.call(internalEntries, key, validated.internalEntry);
  }
  return {
    publicEntries: objectFreeze(publicEntries),
    internalEntries,
    entryNames: objectFreeze([...keys]),
  };
}

// Register a bucket-free, credential-free Fused v1 Capability App exposing only `useFunction` entries.
export function app<Entries extends CapabilityEntries>(
  name: string,
  options: CapabilityAppOptions,
  setup: () => Entries,
): CapabilityApp<Entries> {
  // Prevent nested or re-entrant app() calls during a synchronous registration pass.
  if (inAppRegistration) {
    throw new Error("Nested app() registrations are not permitted");
  }
  const validName = validateAppSlug(name);
  // Options must carry only immutable metadata (`version`, optional `ownerTeam`), never bucket/idempotency/delivery settings.
  if (!isPlainRecord(options)) {
    throw new Error("app() requires an options object with version");
  }
  assertAllowedKeys(options, ALLOWED_APP_OPTIONS, "app()");
  const optDescriptors = readPlainDataDescriptors(options, "app()");
  const validVersion = validateSemver(optDescriptors.version?.value);
  const validOwnerTeam = validateOwnerTeam(optDescriptors.ownerTeam?.value);
  // Reject non-functions and async setup callbacks before entering the frozen registration window.
  if (typeof setup !== "function" || setup.constructor?.name === "AsyncFunction") {
    throw new Error("app() setup must be a synchronous function");
  }
  inAppRegistration = true;
  let rawEntries: unknown;
  try {
    rawEntries = setup();
  } finally {
    inAppRegistration = false;
  }
  const { publicEntries, internalEntries, entryNames } = validateEntriesObject(rawEntries);
  // Omit ownerTeam when undefined so apps without team ownership preserve identical property shapes.
  const ownerTeamField = validOwnerTeam !== undefined ? { ownerTeam: validOwnerTeam } : {};
  const internalApp: InternalCapabilityApp = objectFreeze({
    name: validName,
    version: validVersion,
    ...ownerTeamField,
    entryNames,
    entries: internalEntries,
  });
  const registered: CapabilityApp<Entries> = objectFreeze({
    kind: "capability_app",
    name: validName,
    version: validVersion,
    ...ownerTeamField,
    entries: publicEntries as Readonly<Entries>,
  });
  weakMapSet.call(capabilityAppInternals, registered, internalApp);
  return registered;
}

// Verify a bundled default export matches the statically compiled app identity, optional ownerTeam, and entry names.
export function assertCapabilityApp(
  candidate: unknown,
  expectedName: string,
  expectedVersion: string,
  entryOperations: Readonly<Record<string, readonly string[]>>,
  expectedOwnerTeam?: string,
): CapabilityApp {
  const internal = getInternalApp(candidate);
  // Reject modules whose default export did not come from app().
  if (!internal) {
    throw new Error("Missing default Fused Capability App export created with app()");
  }
  // Runtime metadata must match the AST-verified app identity and optional ownerTeam exactly.
  if (
    internal.name !== expectedName ||
    internal.version !== expectedVersion ||
    internal.ownerTeam !== expectedOwnerTeam
  ) {
    throw new Error("Capability App runtime metadata does not match compiled AST metadata");
  }
  const runtimeKeys = [...internal.entryNames].sort();
  const compiledKeys = objectGetOwnPropertyNames(entryOperations).sort();
  // Runtime entry keys must match AST-inferred entries 1:1 with zero undeclared additions.
  if (runtimeKeys.length !== compiledKeys.length || runtimeKeys.some((key, index) => key !== compiledKeys[index])) {
    throw new Error("Capability App runtime entries do not match compiled AST entries");
  }
  return candidate as CapabilityApp;
}

// Record Engine execution stage telemetry when running inside Engine's QuickJS/Goja host.
function reportExecutionPhase(phase: string): void {
  const hostGlobals = globalThis as CapabilityGlobalHost;
  hostGlobals.__fusedExecutionPhase = phase;
  // Phase timing hooks are injected only by Engine's sandbox host.
  if (typeof hostGlobals.__fusedExecutionPhaseTiming === "function") {
    hostGlobals.__fusedExecutionPhaseTiming(phase);
  }
}

// Capture raw output JSON for Engine diagnostics prior to Zod output validation.
function recordRawExecutionOutput(value: unknown): void {
  const hostGlobals = globalThis as CapabilityGlobalHost;
  try {
    hostGlobals.__fusedRawOutput = jsonStringify(value);
  } catch {
    // Non-serializable output fails immediately afterward during validation/serialization.
    hostGlobals.__fusedRawOutput = undefined;
  }
}

// Resolve one validated internal capability entry from the private WeakMap without reading public properties.
function lookupCapabilityEntry(capabilityApp: CapabilityApp, entryName: unknown): InternalCapabilityFunction {
  const internalApp = getInternalApp(capabilityApp);
  // Reject non-registered app handles before inspecting entry maps.
  if (!internalApp) {
    throw new Error("Invalid Fused Capability App instance");
  }
  // Only registered own entry keys may be invoked; prototype properties are denied.
  if (typeof entryName !== "string" || !mapHas.call(internalApp.entries, entryName)) {
    throw new Error(`Unknown Fused capability entry: ${String(entryName)}`);
  }
  return mapGet.call(internalApp.entries, entryName) as InternalCapabilityFunction;
}

// Read an unforgeable internal PII wrapper through the captured WeakMap accessor.
function getCapabilityPiiWrapper(candidate: unknown): CapabilityPiiWrapper | undefined {
  // Only non-null objects created by usePii() can exist in the private wrapper WeakMap.
  if (!candidate || typeof candidate !== "object") {
    return undefined;
  }
  return weakMapGet.call(capabilityPiiWrappers, candidate) as CapabilityPiiWrapper | undefined;
}

// Validate optional usePii() options fail-closed, defaulting mcpOnly to true when omitted.
function validatePiiOptions(options: unknown): boolean {
  // Omitting options activates MCP-only tokenization by default.
  if (options === undefined) {
    return true;
  }
  // Reject non-objects so malformed options never silently weaken PII protection.
  if (!isPlainRecord(options)) {
    throw new Error("usePii options must be a plain object");
  }
  assertAllowedKeys(options, ALLOWED_PII_OPTIONS, "usePii options");
  const descriptors = readPlainDataDescriptors(options, "usePii options");
  const mcpOnly = descriptors.mcpOnly?.value;
  // Treat an explicitly omitted or undefined mcpOnly field as the safe default true.
  if (mcpOnly === undefined) {
    return true;
  }
  // Require a strict boolean so truthy/falsy values cannot misconfigure transport scope.
  if (typeof mcpOnly !== "boolean") {
    throw new Error("usePii options.mcpOnly must be a boolean");
  }
  return mcpOnly;
}

// Mark a returned capability output value for Engine PII tokenization while preserving its Zod output type.
export function usePii<T>(value: T, options?: CapabilityPiiOptions): T {
  const mcpOnly = validatePiiOptions(options);
  const wrapper: CapabilityPiiWrapper = objectFreeze({
    [CAPABILITY_PII_MARKER]: true,
    value,
    mcpOnly,
  });
  weakMapSet.call(capabilityPiiWrappers, wrapper, wrapper);
  return wrapper as unknown as T;
}

// Reject symbols, toJSON, accessors, and non-index properties on arrays during PII extraction.
function assertUnwrappableArray(arr: unknown[], descriptors: Record<string, PropertyDescriptor>): void {
  // Symbols on arrays cannot cross JSON boundaries safely.
  if (objectGetOwnPropertySymbols(arr).length > 0) {
    throw new Error("Capability output cannot contain symbol properties");
  }
  // Reject toJSON hooks before unwrapping so serialization always reflects validated data.
  if (objectHasOwn.call(descriptors, "toJSON")) {
    throw new Error("Capability output cannot define toJSON");
  }
  for (const key of objectGetOwnPropertyNames(descriptors)) {
    const desc = descriptors[key];
    // Reject accessors and non-index properties on arrays to eliminate TOCTOU side effects.
    if (desc.get || desc.set || (key !== "length" && !ARRAY_INDEX_PATTERN.test(key))) {
      throw new Error(`Capability output contains an invalid array property "${key}"`);
    }
  }
}

// Recursively unwrap PII wrappers inside an array using JSONPath index notation (`$[0]`).
function unwrapCapabilityPiiArray(
  arr: unknown[],
  path: string,
  marks: CapabilityPiiMark[],
  ancestors: Set<object>,
): unknown[] {
  const descriptors = objectGetOwnPropertyDescriptors(arr);
  assertUnwrappableArray(arr, descriptors);
  ancestors.add(arr);
  const unwrapped: unknown[] = [];
  try {
    for (let index = 0; index < arr.length; index += 1) {
      const elemDesc = descriptors[String(index)];
      // Sparse array holes have no faithful JSON representation and fail closed.
      if (!elemDesc) {
        throw new Error("Capability output cannot contain sparse array holes");
      }
      unwrapped.push(unwrapCapabilityPiiNode(elemDesc.value, `${path}[${index}]`, marks, ancestors));
    }
  } finally {
    ancestors.delete(arr);
  }
  return unwrapped;
}

// Recursively unwrap PII wrappers inside a plain object using JSONPath dot notation (`$.prop`).
function unwrapCapabilityPiiObject(
  obj: Record<string, unknown>,
  path: string,
  marks: CapabilityPiiMark[],
  ancestors: Set<object>,
): Record<string, unknown> {
  // Reject non-wrapper symbol keys before walking properties so forged symbols fail closed.
  if (objectGetOwnPropertySymbols(obj).length > 0) {
    throw new Error("Capability output cannot contain symbol properties");
  }
  const descriptors = objectGetOwnPropertyDescriptors(obj);
  // Reject toJSON hooks before unwrapping so serialization stays faithful to validated values.
  if (objectHasOwn.call(descriptors, "toJSON")) {
    throw new Error("Capability output cannot define toJSON");
  }
  ancestors.add(obj);
  const unwrapped: Record<string, unknown> = {};
  try {
    for (const key of objectGetOwnPropertyNames(descriptors)) {
      const desc = descriptors[key];
      // Reject accessors so property reads cannot trigger side effects during unwrapping.
      if (desc.get || desc.set) {
        throw new Error("Capability output cannot contain getter or setter properties");
      }
      // Skip non-enumerable internal properties (toJSON was already rejected above).
      if (!desc.enumerable) {
        continue;
      }
      const child = unwrapCapabilityPiiNode(desc.value, `${path}.${key}`, marks, ancestors);
      // Define via descriptor so even literal `"__proto__"` stays an ordinary own property.
      objectDefineProperty(unwrapped, key, { value: child, enumerable: true, writable: true, configurable: true });
    }
  } finally {
    ancestors.delete(obj);
  }
  return unwrapped;
}

// Recursively unwrap any usePii() wrappers in a capability output value and collect their JSONPath marks.
function unwrapCapabilityPiiNode(
  value: unknown,
  path: string,
  marks: CapabilityPiiMark[],
  ancestors: Set<object>,
): unknown {
  // Primitives, null, undefined, and functions cannot be PII wrappers or nested containers.
  if (value === null || typeof value !== "object") {
    return value;
  }
  // Guard against cyclic references before unwrapping wrappers or descending into containers.
  if (ancestors.has(value)) {
    throw new Error("Capability output contains a cycle");
  }
  const wrapper = getCapabilityPiiWrapper(value);
  // Record the mark and recursively unwrap nested wrappers inside the wrapped value at the same path.
  if (wrapper) {
    marks.push({ path, mcpOnly: wrapper.mcpOnly });
    ancestors.add(value);
    try {
      return unwrapCapabilityPiiNode(wrapper.value, path, marks, ancestors);
    } finally {
      ancestors.delete(value);
    }
  }
  // Walk array elements using `[index]` JSONPath segments.
  if (arrayIsArray(value)) {
    return unwrapCapabilityPiiArray(value, path, marks, ancestors);
  }
  // Leave non-plain objects untouched so Zod and validateAndEncodeJson report their standard errors.
  if (!isPlainRecord(value)) {
    return value;
  }
  return unwrapCapabilityPiiObject(value, path, marks, ancestors);
}

// Unwrap all usePii() wrappers from raw capability output and collect their JSONPath PII marks.
function extractCapabilityPiiMarks(
  rawOutput: unknown,
): { readonly value: unknown; readonly piiMarks: CapabilityPiiMark[] } {
  const piiMarks: CapabilityPiiMark[] = [];
  const value = unwrapCapabilityPiiNode(rawOutput, "$", piiMarks, new Set<object>());
  return { value, piiMarks };
}

// Reject top-level objects declaring the reserved internal envelope key so authored outputs cannot forge envelopes.
function assertNoReservedOutputKey(value: unknown): void {
  // Only plain objects can carry a forged top-level internal envelope discriminator.
  if (isPlainRecord(value) && objectHasOwn.call(value, INTERNAL_CAPABILITY_RESULT_KEY)) {
    throw new Error(`Capability output cannot contain reserved top-level key "${INTERNAL_CAPABILITY_RESULT_KEY}"`);
  }
}

// Validate pure JSON output, block forged internal envelope keys, and wrap PII marks only when present.
function encodeCapabilityOutput(
  validatedOutput: unknown,
  piiMarks: readonly CapabilityPiiMark[],
): { readonly output: Record<string, unknown>; readonly outputJson: string } {
  const { value, encoded } = validateAndEncodeJson(validatedOutput, "Capability output", MAX_HOST_PAYLOAD_BYTES);
  assertNoReservedOutputKey(value);
  // Preserve plain JSON wire format with zero overhead when no usePii() marks were emitted.
  if (piiMarks.length === 0) {
    return { output: value as Record<string, unknown>, outputJson: encoded };
  }
  const envelopeJson = jsonStringify({
    [INTERNAL_CAPABILITY_RESULT_KEY]: 1,
    output: jsonParse(encoded),
    piiMarks,
  });
  // Enforce the host IPC payload ceiling on the complete PII-marked envelope before leaving the sandbox.
  if (utf8ByteLength(envelopeJson) > MAX_HOST_PAYLOAD_BYTES) {
    throw new Error(`Capability output exceeds ${MAX_HOST_PAYLOAD_BYTES} bytes`);
  }
  return { output: value as Record<string, unknown>, outputJson: envelopeJson };
}

// Execute a named capability entry once, unwrapping PII marks before Zod validation and encoding output safely.
async function executeCapabilityEntry(
  capabilityApp: CapabilityApp,
  entryName: string,
  rawInput: unknown,
): Promise<{ readonly output: Record<string, unknown>; readonly outputJson: string }> {
  const entry = lookupCapabilityEntry(capabilityApp, entryName);
  reportExecutionPhase("input_validation");
  const validatedInput = await parseAsync(entry.input, rawInput);
  reportExecutionPhase("execute");
  const context: CapabilityExecutionContext = objectFreeze({ fused: createCapabilityClient() });
  const rawOutput = await entry.execute(validatedInput, context);
  reportExecutionPhase("output_validation");
  const { value: unwrappedOutput, piiMarks } = extractCapabilityPiiMarks(rawOutput);
  assertNoReservedOutputKey(unwrappedOutput);
  recordRawExecutionOutput(unwrappedOutput);
  const validatedOutput = await parseAsync(entry.output, unwrappedOutput);
  return encodeCapabilityOutput(validatedOutput, piiMarks);
}

// Execute a named capability entry against raw JS input with full Zod input/output validation.
export async function runCapabilityEntry(
  capabilityApp: CapabilityApp,
  entryName: string,
  rawInput: unknown,
): Promise<Record<string, unknown>> {
  const result = await executeCapabilityEntry(capabilityApp, entryName, rawInput);
  return result.output;
}

// Execute a named capability entry across the JSON string boundary used by QuickJS WASM.
export async function invokeCapabilityEntry(
  capabilityApp: CapabilityApp,
  entryName: string,
  inputJson: string,
): Promise<string> {
  // The sandbox boundary always passes serialized JSON text to prevent host object leakage.
  if (typeof inputJson !== "string") {
    throw new Error("Capability invocation input must be a JSON string");
  }
  const rawInput: unknown = jsonParse(inputJson);
  const result = await executeCapabilityEntry(capabilityApp, entryName, rawInput);
  return result.outputJson;
}

// Build the v1 multi-entry manifest from immutable internal WeakMap records and AST-inferred operations.
export function toCapabilityManifest(
  capabilityApp: CapabilityApp,
  entryOperations: Readonly<Record<string, readonly string[]>>,
): CapabilityAppManifest {
  const internalApp = getInternalApp(capabilityApp);
  // Reject non-registered apps before verifying compiled entry parity.
  if (!internalApp) {
    throw new Error("Missing default Fused Capability App export created with app()");
  }
  assertCapabilityApp(capabilityApp, internalApp.name, internalApp.version, entryOperations, internalApp.ownerTeam);
  const entries: Record<string, CapabilityEntryManifest> = {};
  // Emit each entry manifest in registration order using immutable internal schemas and idempotency.
  for (const entryName of internalApp.entryNames) {
    const entry = mapGet.call(internalApp.entries, entryName) as InternalCapabilityFunction;
    const operations = parseCapabilityOperations(entryName, entryOperations[entryName]);
    // Omit description from the manifest entry when no description was authored.
    const descriptionField = entry.description !== undefined ? { description: entry.description } : {};
    entries[entryName] = objectFreeze({
      ...descriptionField,
      idempotency: entry.idempotency,
      inputSchema: toCapabilityPublicSchema(entry.input),
      outputSchema: toCapabilityPublicSchema(entry.output),
      operations,
    });
  }
  // Omit ownerTeam when undefined so existing manifests without team ownership stay byte-for-byte identical.
  const ownerTeamField = internalApp.ownerTeam !== undefined ? { ownerTeam: internalApp.ownerTeam } : {};
  return objectFreeze({
    schemaVersion: 1,
    kind: "capability_app",
    app: objectFreeze({ name: internalApp.name, version: internalApp.version, ...ownerTeamField }),
    entries: objectFreeze(entries),
  });
}

// Validate and deduplicate an entry's inferred flat-catalog operation list in canonical sorted order.
function parseCapabilityOperations(entryName: string, raw: unknown): readonly string[] {
  // Operations must always be an explicit array bounded by Engine's per-entry limit.
  if (!arrayIsArray(raw) || raw.length > MAX_OPERATIONS_PER_ENTRY) {
    throw new Error(`Capability entry "${entryName}" has an invalid operations list`);
  }
  const seen = new Set<string>();
  // Verify every operation key and reject duplicates so grants remain unambiguous.
  for (const item of raw) {
    const valid = validateCatalogOperation(item);
    // Duplicate entries indicate corrupted or forged manifest input.
    if (seen.has(valid)) {
      throw new Error(`Capability entry "${entryName}" lists duplicate operation "${valid}"`);
    }
    seen.add(valid);
  }
  return objectFreeze([...seen].sort());
}

// Validate one JSON Schema object inside a serialized manifest as pure JSON with an object root.
function parseManifestSchemaObject(raw: unknown, label: string): Record<string, unknown> {
  // Schemas must be plain JSON objects declaring an object root for uniform runtime and MCP contracts.
  if (!isPlainRecord(raw)) {
    throw new Error(`${label} must be a JSON object schema`);
  }
  const cloned = cloneValidatedJson(raw, label, new Set<object>()) as Record<string, unknown>;
  // Both input and output contracts must root at named object fields.
  if (cloned.type !== "object") {
    throw new Error(`${label} must be a JSON object schema`);
  }
  return cloned;
}

// Validate a single entry descriptor inside an inspected v1 capability manifest.
function parseCapabilityEntryManifest(entryName: string, raw: unknown): CapabilityEntryManifest {
  validateEntryName(entryName);
  // Every entry descriptor must be a plain object without extra/legacy fields.
  if (!isPlainRecord(raw)) {
    throw new Error(`Capability manifest entry "${entryName}" must be an object`);
  }
  assertAllowedKeys(raw, ALLOWED_MANIFEST_ENTRY_KEYS, `Capability manifest entry "${entryName}"`);
  const descriptors = readPlainDataDescriptors(raw, `Capability manifest entry "${entryName}"`);
  const description = validateDescription(descriptors.description?.value);
  // Serialized manifests must always state an explicit idempotency policy with no silent default.
  const idempotency = requireExplicitIdempotencyMode(descriptors.idempotency?.value);
  const inputSchema = parseManifestSchemaObject(
    descriptors.inputSchema?.value,
    `Capability manifest entry "${entryName}" inputSchema`,
  );
  const outputSchema = parseManifestSchemaObject(
    descriptors.outputSchema?.value,
    `Capability manifest entry "${entryName}" outputSchema`,
  );
  const operations = parseCapabilityOperations(entryName, descriptors.operations?.value);
  // Omit description on the parsed manifest entry when absent from the serialized input.
  const descriptionField = description !== undefined ? { description } : {};
  return objectFreeze({
    ...descriptionField,
    idempotency,
    inputSchema,
    outputSchema,
    operations,
  });
}

// Validate the `entries` map of a serialized manifest, rejecting symbols, accessors, and out-of-bounds sizes.
function parseCapabilityManifestEntries(rawEntries: unknown): Readonly<Record<string, CapabilityEntryManifest>> {
  // Entries must be a plain object mapping entry names to validated descriptors.
  if (!isPlainRecord(rawEntries)) {
    throw new Error("Capability manifest requires an entries map");
  }
  // Reject symbol keys on the entries map so hidden keys cannot bypass entry inspection.
  if (objectGetOwnPropertySymbols(rawEntries).length > 0) {
    throw new Error("Capability manifest entries cannot contain symbol keys");
  }
  const descriptors = readPlainDataDescriptors(rawEntries, "Capability manifest entries");
  const entryNames = objectGetOwnPropertyNames(descriptors);
  // Reject empty or oversized entry maps before persistence.
  if (entryNames.length === 0 || entryNames.length > MAX_ENTRIES) {
    throw new Error(`Capability manifest must contain between 1 and ${MAX_ENTRIES} entries`);
  }
  const entries: Record<string, CapabilityEntryManifest> = {};
  // Validate every declared capability entry independently.
  for (const entryName of entryNames) {
    entries[entryName] = parseCapabilityEntryManifest(entryName, descriptors[entryName].value);
  }
  return objectFreeze(entries);
}

// Parse and fail-closed validate a v1 capability app manifest emitted by confined inspection.
export function parseCapabilityManifest(raw: unknown): CapabilityAppManifest {
  // Reject non-objects and any legacy fields such as bucket, delivery, or selectedOperations.
  if (!isPlainRecord(raw)) {
    throw new Error("Invalid Fused capability manifest");
  }
  assertAllowedKeys(raw, ALLOWED_MANIFEST_KEYS, "Capability manifest");
  const descriptors = readPlainDataDescriptors(raw, "Capability manifest");
  // Enforce exact schema version and capability_app discriminator with zero v0 fallback.
  if (descriptors.schemaVersion?.value !== 1 || descriptors.kind?.value !== "capability_app") {
    throw new Error("Invalid Fused capability manifest version or kind");
  }
  const rawApp = descriptors.app?.value;
  // App header must identify a valid slug and semver (plus optional ownerTeam) without extra keys.
  if (!isPlainRecord(rawApp)) {
    throw new Error("Capability manifest requires an app metadata object");
  }
  assertAllowedKeys(rawApp, ALLOWED_MANIFEST_APP_KEYS, "Capability manifest app");
  const appDescriptors = readPlainDataDescriptors(rawApp, "Capability manifest app");
  const name = validateAppSlug(appDescriptors.name?.value);
  const version = validateSemver(appDescriptors.version?.value);
  const ownerTeam = validateOwnerTeam(appDescriptors.ownerTeam?.value);
  const entries = parseCapabilityManifestEntries(descriptors.entries?.value);
  // Omit ownerTeam when undefined so existing manifests without team ownership stay byte-for-byte identical.
  const ownerTeamField = ownerTeam !== undefined ? { ownerTeam } : {};
  return objectFreeze({
    schemaVersion: 1,
    kind: "capability_app",
    app: objectFreeze({ name, version, ...ownerTeamField }),
    entries,
  });
}
