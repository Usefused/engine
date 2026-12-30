import { PROTECTED_HEADERS, isNonEmptyString, isPlainObject, isValidHeaderNameValue } from "./service-helpers";

export interface CanonicalOAuth2Flow {
  authorization_url?: string;
  device_authorization_url?: string;
  token_url?: string;
  refresh_url?: string;
  scopes: Record<string, string>;
}

export interface CanonicalAuthConfig {
  name: string;
  type: "http" | "apiKey" | "oauth2" | "openIdConnect" | "mutualTLS";
  scheme?: "bearer" | "basic";
  basic_password_mode?: "empty";
  location?: "header" | "query" | "cookie";
  key_name?: string;
  token_endpoint_auth_method?: string;
  pkce_required?: boolean;
  scopes_delimiter?: "space" | "comma";
  oauth2_metadata_url?: string;
  oauth2_flows?: Record<string, CanonicalOAuth2Flow>;
  open_id_connect_url?: string;
}

export interface CanonicalSecuritySchemeRef {
  scheme: string;
  scopes: string[];
}

export interface CanonicalSecurityRequirement {
  schemes: CanonicalSecuritySchemeRef[];
}

export interface LoweredAuthPolicy {
  authConfigs: CanonicalAuthConfig[];
  securityRequirements: CanonicalSecurityRequirement[];
}

export type UseServiceAuthMode =
  | "none"
  | "oauth"
  | "oauth2"
  | "bearer"
  | "basic"
  | "apiKey"
  | "api_key"
  | "oidc"
  | "openIdConnect"
  | "mtls"
  | "mutualTLS";

export interface LoweredUseServiceAuthRef {
  ref: string;
}

export interface LoweredUseServiceAuthScheme {
  type: "oauth2" | "oidc" | "bearer" | "basic" | "apiKey" | "mtls" | "http";
  scheme?: "bearer" | "basic" | "digest";
  name?: string;
}

export interface LoweredUseServiceAuthMode {
  mode: UseServiceAuthMode;
  name?: string;
  location?: "header" | "query" | "cookie";
  keyName?: string;
}

export type LoweredUseServiceAuthSelector =
  | LoweredUseServiceAuthRef
  | LoweredUseServiceAuthScheme
  | LoweredUseServiceAuthMode;

export type LoweredServiceAuthPolicy = LoweredAuthPolicy | LoweredUseServiceAuthSelector;

export interface SplitHeadersResult {
  defaultHeaders: Record<string, string>;
  dynamicHeaders: Record<string, string>;
  errors: Array<{ code: string; message: string; header: string }>;
}

const TEMPLATE_TOKEN_RE = /\$\{([^}]+)\}/g;
const ALLOWED_TEMPLATE_RE = /^(?:bucket\.(?:values|secrets)\.[A-Za-z_][A-Za-z0-9_.-]*|resource\.[A-Za-z_][A-Za-z0-9_.-]*)$/;
const SECRET_LITERAL_PATTERNS: RegExp[] = [
  /^\s*(?:bearer|basic)\s+[A-Za-z0-9\-._~+/=]{8,}\s*$/i,
  /\bsk_(?:live|test)_[A-Za-z0-9]{12,}\b/,
  /\bgh[pousr]_[A-Za-z0-9]{20,}\b/,
  /\bAKIA[0-9A-Z]{16}\b/,
  /\bxox[baprs]-[A-Za-z0-9-]{10,}\b/,
];

// Authoring-time header checks extend transport PROTECTED_HEADERS with common API-key smuggling headers
// so service source configs cannot bypass declared auth schemes.
const AUTH_SMUGGLING_HEADERS = new Set<string>([
  ...PROTECTED_HEADERS,
  "x-api-key",
  "x-auth-token",
  "x-access-token",
]);

// Assign a deterministic scheme name when the author omits an explicit auth config name.
function defaultSchemeName(spec: Record<string, unknown>, index: number): string {
  // Prefer explicit author names so security requirements can reference them unambiguously.
  if (isNonEmptyString(spec.name)) {
    return spec.name.trim();
  }
  // Fall back to the scheme type prefix when no explicit name was authored.
  const type = typeof spec.type === "string" ? spec.type : "scheme";
  return `${type}_${index}`;
}

// Lower one OAuth2 flow object into canonical snake_case fields with a non-nil scopes map.
function lowerOneOAuth2Flow(flowName: string, flowVal: unknown): CanonicalOAuth2Flow {
  // Reject non-object flow entries before reading endpoint URLs.
  if (!isPlainObject(flowVal)) {
    throw new Error(`oauth2 flow "${flowName}" must be an object`);
  }
  // Registry security contracts require scopes to be non-nil on every OAuth2 flow.
  const scopes = isPlainObject(flowVal.scopes) ? { ...(flowVal.scopes as Record<string, string>) } : {};
  const entry: CanonicalOAuth2Flow = { scopes };
  // Preserve optional authorization endpoint URL when authored as a literal.
  if (typeof flowVal.authorizationUrl === "string") {
    entry.authorization_url = flowVal.authorizationUrl;
  }
  // Preserve optional device authorization endpoint URL when authored as a literal.
  if (typeof flowVal.deviceAuthorizationUrl === "string") {
    entry.device_authorization_url = flowVal.deviceAuthorizationUrl;
  }
  // Preserve optional token endpoint URL when authored as a literal.
  if (typeof flowVal.tokenUrl === "string") {
    entry.token_url = flowVal.tokenUrl;
  }
  // Preserve optional refresh endpoint URL when authored as a literal.
  if (typeof flowVal.refreshUrl === "string") {
    entry.refresh_url = flowVal.refreshUrl;
  }
  return entry;
}

// Lower OAuth2 flow metadata into canonical snake_case fields matching Registry/Engine models.AuthConfig.
function lowerOAuth2Flows(rawFlows: unknown): Record<string, CanonicalOAuth2Flow> {
  // Require a plain non-empty flows map so malformed declarations fail loudly.
  if (!isPlainObject(rawFlows) || Object.keys(rawFlows).length === 0) {
    throw new Error("oauth2 auth requires at least one flow definition");
  }
  const lowered: Record<string, CanonicalOAuth2Flow> = {};
  for (const [flowName, flowVal] of Object.entries(rawFlows)) {
    lowered[flowName] = lowerOneOAuth2Flow(flowName, flowVal);
  }
  return lowered;
}

// Lower an HTTP bearer/basic auth declaration into the canonical models.AuthConfig shape.
function lowerHttpAuth(name: string, type: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  // Bearer maps to HTTP scheme "bearer" matching Registry models.AuthConfig.
  if (type === "bearer") {
    // Reject mismatched explicit scheme hints such as { bearer: { scheme: "basic" } }.
    if (spec.scheme !== undefined && spec.scheme !== "bearer") {
      throw new Error(`bearer auth "${name}" scheme must be "bearer"`);
    }
    return { name, type: "http", scheme: "bearer" };
  }
  // Reject mismatched explicit scheme hints on basic auth declarations.
  if (spec.scheme !== undefined && spec.scheme !== "basic") {
    throw new Error(`basic auth "${name}" scheme must be "basic"`);
  }
  const cfg: CanonicalAuthConfig = { name, type: "http", scheme: "basic" };
  // Preserve explicit empty-password basic auth semantics used by key-as-username providers.
  if (spec.emptyPassword === true) {
    cfg.basic_password_mode = "empty";
  }
  return cfg;
}

// Closed set of API key transport locations shared by full declarations and mode selectors.
const SUPPORTED_API_KEY_LOCATIONS = new Set<string>(["header", "query", "cookie"]);

// Lower an apiKey auth declaration with validated location and key_name matching models.AuthConfig.
function lowerApiKeyAuth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  // Accept standard OpenAPI `in` or Fused `location` alias for API key transport placement.
  const loc = spec.in ?? spec.location;
  // Restrict API key transport to the shared standard header, query, or cookie allowlist.
  if (typeof loc !== "string" || !SUPPORTED_API_KEY_LOCATIONS.has(loc)) {
    throw new Error(`apiKey auth "${name}" requires in: "header" | "query" | "cookie"`);
  }
  // Accept either `paramName` or `keyName` for the header/query/cookie parameter name.
  const keyName = spec.paramName ?? spec.keyName;
  // Reject blank parameter names that cannot bind credentials to requests.
  if (!isNonEmptyString(keyName)) {
    throw new Error(`apiKey auth "${name}" requires a non-empty paramName`);
  }
  return { name, type: "apiKey", location: loc as "header" | "query" | "cookie", key_name: keyName };
}

// Lower an oauth2 auth declaration while preserving token endpoint, metadata URL, and PKCE settings.
function lowerOAuth2Auth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  const cfg: CanonicalAuthConfig = {
    name,
    type: "oauth2",
    oauth2_flows: lowerOAuth2Flows(spec.flows),
  };
  // Preserve optional token endpoint authentication method when declared.
  if (typeof spec.tokenEndpointAuthMethod === "string") {
    cfg.token_endpoint_auth_method = spec.tokenEndpointAuthMethod;
  }
  // Preserve explicit PKCE requirement flag when declared.
  if (typeof spec.pkceRequired === "boolean") {
    cfg.pkce_required = spec.pkceRequired;
  }
  // Preserve explicit scope delimiter only when matching supported wire values.
  if (spec.scopesDelimiter === "space" || spec.scopesDelimiter === "comma") {
    cfg.scopes_delimiter = spec.scopesDelimiter;
  }
  // Preserve explicit OAuth2 metadata discovery URL when non-empty.
  if (isNonEmptyString(spec.oauth2MetadataUrl)) {
    cfg.oauth2_metadata_url = spec.oauth2MetadataUrl;
  }
  return cfg;
}

// Return the first trimmed non-empty string from candidates, or undefined when none are populated.
function firstNonEmptyString(values: readonly unknown[]): string | undefined {
  for (const candidate of values) {
    // Prefer the earliest populated alias in caller priority order.
    if (isNonEmptyString(candidate)) {
      return candidate.trim();
    }
  }
  return undefined;
}

// Lower an OIDC auth declaration into models.AuthConfig open_id_connect_url form.
function lowerOidcAuth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  const cfg: CanonicalAuthConfig = { name, type: "openIdConnect" };
  const discoveryUrl = firstNonEmptyString([spec.openIdConnectUrl, spec.discoveryUrl, spec.url]);
  // Prefer an explicit discovery document URL; otherwise derive standard OIDC discovery from issuerUrl.
  if (discoveryUrl !== undefined) {
    cfg.open_id_connect_url = discoveryUrl;
  } else if (isNonEmptyString(spec.issuerUrl)) {
    cfg.open_id_connect_url = `${spec.issuerUrl.trim().replace(/\/+$/, "")}/.well-known/openid-configuration`;
  }
  return cfg;
}

const AUTH_LOWERERS: Readonly<Record<string, (name: string, spec: Record<string, unknown>) => CanonicalAuthConfig>> = {
  // HTTP bearer maps to canonical http/bearer.
  bearer: (name, spec) => lowerHttpAuth(name, "bearer", spec),
  // HTTP basic maps to canonical http/basic.
  basic: (name, spec) => lowerHttpAuth(name, "basic", spec),
  apiKey: lowerApiKeyAuth,
  oauth2: lowerOAuth2Auth,
  oidc: lowerOidcAuth,
  // Mutual TLS carries no token fields beyond its declared scheme name.
  mtls: (name) => ({ name, type: "mutualTLS" }),
};

// Lower one authored auth object into canonical AuthConfig matching Engine security contracts.
function lowerOneAuth(raw: unknown, index: number): CanonicalAuthConfig {
  // Every auth scheme must be a plain object with a supported type discriminator.
  if (!isPlainObject(raw) || typeof raw.type !== "string") {
    throw new Error("auth declaration must be an object with a literal type");
  }
  // Guard own-property lookup so prototype keys like toString cannot match an auth lowerer.
  const lowerer = Object.prototype.hasOwnProperty.call(AUTH_LOWERERS, raw.type) ? AUTH_LOWERERS[raw.type] : undefined;
  // Reject unknown scheme types loudly before emitting canonical service auth policy objects.
  if (!lowerer) {
    throw new Error(`Unsupported auth type "${raw.type}"`);
  }
  return lowerer(defaultSchemeName(raw, index), raw);
}

// Convert one OR-branch tuple into a canonical AND-list of scheme/scope references.
function lowerSecurityTuple(tuple: unknown, knownSchemes: Set<string>): CanonicalSecurityRequirement {
  // Array form expresses AND over scheme names with empty scope lists.
  if (Array.isArray(tuple)) {
    const schemes = tuple.map((entry) => {
      // Every tuple entry must reference a declared scheme name.
      if (typeof entry !== "string" || !knownSchemes.has(entry)) {
        throw new Error(`security requirement references unknown auth scheme "${String(entry)}"`);
      }
      return { scheme: entry, scopes: [] };
    });
    return { schemes };
  }
  // Object form maps scheme names to required scope arrays.
  if (isPlainObject(tuple)) {
    const schemes = Object.entries(tuple).map(([scheme, scopes]) => {
      // Reject dangling scheme references before lowering into canonical security policies.
      if (!knownSchemes.has(scheme)) {
        throw new Error(`security requirement references unknown auth scheme "${scheme}"`);
      }
      // Scopes must remain a string array so downstream policy checks stay typed.
      if (!Array.isArray(scopes) || scopes.some((s) => typeof s !== "string")) {
        throw new Error(`security scopes for "${scheme}" must be string arrays`);
      }
      return { scheme, scopes: [...scopes] };
    });
    return { schemes };
  }
  throw new Error("security requirement tuple must be an array or object");
}

// Expand one entry from an ergonomic keyed auth map such as { bearer: { scheme: "bearer" } }.
function expandKeyedAuthEntry(key: string, val: unknown): Record<string, unknown> {
  const isKnownKind = Object.prototype.hasOwnProperty.call(AUTH_LOWERERS, key);
  // Support boolean shorthand `{ bearer: true }` or `{ mtls: true }` for parameterless schemes.
  if (isKnownKind && val === true) {
    return { type: key, name: key };
  }
  // Support object shorthand `{ bearer: { scheme: "bearer" } }` or `{ apiKey: { in: "header", paramName: "X-Key" } }`.
  if (isKnownKind && isPlainObject(val)) {
    // Allow explicit type/name overrides while defaulting to the map key.
    const type = typeof val.type === "string" ? val.type : key;
    const name = isNonEmptyString(val.name) ? val.name : key;
    return { ...val, type, name };
  }
  // Support named scheme maps `{ primaryAuth: { type: "bearer" } }` where the key supplies the default scheme name.
  if (isPlainObject(val) && typeof val.type === "string") {
    const name = isNonEmptyString(val.name) ? val.name : key;
    return { ...val, name };
  }
  throw new Error(`Unsupported auth declaration entry "${key}"`);
}

// Normalize tagged objects, arrays, or ergonomic keyed maps into an ordered list of tagged auth objects.
function normalizeAuthDeclarations(rawAuth: unknown): unknown[] {
  // Arrays already list explicit auth scheme declarations in author order.
  if (Array.isArray(rawAuth)) {
    return rawAuth;
  }
  // Plain objects without a top-level `type` string represent ergonomic keyed auth maps (e.g. { bearer: { ... } }).
  if (isPlainObject(rawAuth) && typeof rawAuth.type !== "string") {
    const entries = Object.entries(rawAuth);
    // Empty auth objects declare zero schemes and must fail loudly rather than leaving operations anonymous.
    if (entries.length === 0) {
      throw new Error("auth declaration cannot be empty");
    }
    return entries.map(([key, val]) => expandKeyedAuthEntry(key, val));
  }
  return [rawAuth];
}

// Lower authored auth declarations and optional OR-of-AND security tuples into canonical policy form.
export function lowerAuthPolicy(rawAuth: unknown, rawSecurity?: unknown): LoweredAuthPolicy {
  const list = normalizeAuthDeclarations(rawAuth);
  // Empty auth arrays leave authentication undefined and are rejected explicitly.
  if (list.length === 0) {
    throw new Error("auth declaration requires at least one scheme");
  }
  const authConfigs: CanonicalAuthConfig[] = [];
  const knownSchemes = new Set<string>();
  for (let i = 0; i < list.length; i++) {
    const cfg = lowerOneAuth(list[i], i);
    // Duplicate scheme names make security requirement tuples ambiguous.
    if (knownSchemes.has(cfg.name)) {
      throw new Error(`Duplicate auth scheme name "${cfg.name}"`);
    }
    knownSchemes.add(cfg.name);
    authConfigs.push(cfg);
  }
  // Default to OR across all declared schemes when no explicit security matrix is given.
  if (rawSecurity === undefined) {
    return {
      authConfigs,
      securityRequirements: authConfigs.map((cfg) => ({ schemes: [{ scheme: cfg.name, scopes: [] }] })),
    };
  }
  // Explicit security matrices must be an array of OR alternatives.
  if (!Array.isArray(rawSecurity)) {
    throw new Error("security must be an array of requirement tuples");
  }
  const securityRequirements = rawSecurity.map((tuple) => lowerSecurityTuple(tuple, knownSchemes));
  return { authConfigs, securityRequirements };
}

// Deterministically lower ergonomic TypeScript defineServiceSource auth + security into canonical Registry metadata.
export function lowerServiceSourceAuth(rawAuth: unknown, rawSecurity?: unknown): LoweredAuthPolicy {
  return lowerAuthPolicy(rawAuth, rawSecurity);
}

// Closed set of auth mode shorthands accepted by Engine's service auth selector parser (excluding "none" and unschemed "http").
const SUPPORTED_USE_SERVICE_MODES = new Set<string>([
  "oauth",
  "oauth2",
  "bearer",
  "basic",
  "apiKey",
  "api_key",
  "oidc",
  "openIdConnect",
  "mtls",
  "mutualTLS",
]);

// Closed set of scheme types accepted by useService({ auth: { type, ... } }) selectors.
const SUPPORTED_USE_SERVICE_SELECTOR_TYPES = new Set<string>([
  "oauth2",
  "oidc",
  "bearer",
  "basic",
  "apiKey",
  "mtls",
  "http",
  "none",
]);

// Closed set of HTTP auth schemes accepted alongside type: "http".
const SUPPORTED_HTTP_AUTH_SCHEMES = new Set<string>(["bearer", "basic", "digest"]);

// Definition-only properties that identify a full service-source auth declaration rather than a useService scheme selector.
const DEFINITION_ONLY_AUTH_KEYS = new Set<string>([
  "flows",
  "in",
  "location",
  "paramName",
  "keyName",
  "openIdConnectUrl",
  "discoveryUrl",
  "url",
  "issuerUrl",
  "oauth2MetadataUrl",
  "tokenEndpointAuthMethod",
  "pkceRequired",
  "scopesDelimiter",
  "bearerFormat",
  "emptyPassword",
]);

// Keys allowed on a pure `{ type, name?, scheme? }` useService auth selector.
const USE_SERVICE_TYPE_SELECTOR_KEYS = new Set<string>(["type", "name", "scheme"]);
const MODE_NAME_KEYS = new Set<string>(["name", "authName", "ref"]);
const MODE_LOCATION_KEYS = new Set<string>(["location", "in"]);
const MODE_KEY_NAME_KEYS = new Set<string>(["key_name", "keyName", "paramName"]);

// Reject an explicit security matrix when paired with a single-scheme useService selector.
function assertNoSelectorSecurity(rawSecurity: unknown): void {
  // Single-scheme selectors cannot express OR-of-AND security matrices.
  if (rawSecurity !== undefined) {
    throw new Error("useService auth selector cannot be combined with security");
  }
}

// Merge one optional string alias alongside a mode selector, rejecting blanks and conflicting alias values.
function mergeModeAlias(current: string | undefined, rawVal: unknown, key: string, groupLabel: string): string {
  // Reject nil, non-string, or blank optional selector values fail-closed.
  if (!isNonEmptyString(rawVal)) {
    throw new Error(`useService auth "${key}" must be a non-empty string`);
  }
  const trimmed = rawVal.trim();
  // Reject contradictory values when multiple aliases for the same field are supplied.
  if (current !== undefined && current !== trimmed) {
    throw new Error(`useService auth contains conflicting ${groupLabel} fields`);
  }
  return trimmed;
}

// Apply one optional selector field onto a mode accumulator, rejecting unknown or conflicting keys fail-closed.
function applyModeOptionField(
  acc: { name?: string; location?: "header" | "query" | "cookie"; keyName?: string },
  key: string,
  val: unknown,
): void {
  // Route auth name aliases ("name", "authName", "ref") into one conflict-checked field.
  if (MODE_NAME_KEYS.has(key)) {
    acc.name = mergeModeAlias(acc.name, val, key, "auth name");
    return;
  }
  // Route API key location aliases ("location", "in") and enforce standard transport locations.
  if (MODE_LOCATION_KEYS.has(key)) {
    const loc = mergeModeAlias(acc.location, val, key, "location");
    // Restrict location values to header, query, or cookie matching apiKey auth contracts.
    if (!SUPPORTED_API_KEY_LOCATIONS.has(loc)) {
      throw new Error(`useService auth "${key}" must be "header" | "query" | "cookie"`);
    }
    acc.location = loc as "header" | "query" | "cookie";
    return;
  }
  // Route API key parameter name aliases ("key_name", "keyName", "paramName") into one conflict-checked field.
  if (MODE_KEY_NAME_KEYS.has(key)) {
    acc.keyName = mergeModeAlias(acc.keyName, val, key, "key name");
    return;
  }
  throw new Error(`Unsupported useService auth field "${key}" alongside mode`);
}

// Lower a `{ mode: ... }` useService auth selector into the canonical Engine mode-shorthand wire shape.
function lowerUseServiceAuthMode(rawAuth: Record<string, unknown>): LoweredUseServiceAuthMode {
  // Non-string or blank mode values fail closed rather than silently loosening auth routing.
  if (!isNonEmptyString(rawAuth.mode)) {
    throw new Error("useService auth mode must be a non-empty string");
  }
  const mode = rawAuth.mode.trim();
  const keys = Object.keys(rawAuth);
  // Explicit `mode: "none"` leaves auth unconstrained only when it is the sole declared property.
  if (mode.toLowerCase() === "none") {
    // Reject extra or forged fields alongside `mode: "none"` to match Engine's fail-closed parser.
    if (keys.length > 1) {
      throw new Error('useService auth mode "none" cannot be combined with other fields');
    }
    return { mode: "none" };
  }
  // Enforce Engine's closed mode allowlist so unknown modes and bare "http" fail at compile time.
  if (!SUPPORTED_USE_SERVICE_MODES.has(mode)) {
    throw new Error(`Unsupported useService auth mode "${mode}"`);
  }
  const opts: { name?: string; location?: "header" | "query" | "cookie"; keyName?: string } = {};
  // Validate every additional property against the closed Engine mode-option allowlist.
  for (const key of keys) {
    // Skip the primary mode discriminator already validated above.
    if (key === "mode") {
      continue;
    }
    applyModeOptionField(opts, key, rawAuth[key]);
  }
  return { mode: mode as UseServiceAuthMode, ...opts };
}

// Lower an exact `{ ref: "<scheme>" }` useService auth selector while rejecting blank refs and extra fields.
function lowerUseServiceAuthRef(rawAuth: Record<string, unknown>): LoweredUseServiceAuthRef {
  // Keep `{ ref }` unambiguous by rejecting any extra or forged keys alongside ref.
  if (Object.keys(rawAuth).length !== 1) {
    throw new Error("useService auth ref cannot be combined with other fields");
  }
  // Reject blank or non-string scheme references fail-closed.
  if (!isNonEmptyString(rawAuth.ref)) {
    throw new Error("useService auth ref must be a non-empty string");
  }
  return { ref: rawAuth.ref.trim() };
}

// Validate the required HTTP scheme ("bearer", "basic", or "digest") on a `{ type: "http" }` selector.
function parseHttpAuthScheme(rawScheme: unknown): "bearer" | "basic" | "digest" {
  // Reject missing or non-string HTTP auth schemes before checking the allowlist.
  if (!isNonEmptyString(rawScheme)) {
    throw new Error('useService auth type "http" requires scheme: "bearer" | "basic" | "digest"');
  }
  const scheme = rawScheme.trim().toLowerCase();
  // Allow only HTTP schemes supported by Engine auth routing.
  if (!SUPPORTED_HTTP_AUTH_SCHEMES.has(scheme)) {
    throw new Error('useService auth type "http" requires scheme: "bearer" | "basic" | "digest"');
  }
  return scheme as "bearer" | "basic" | "digest";
}

// Validate the optional scheme field on a useService type selector, enforcing HTTP scheme rules fail-closed.
function validateSelectorScheme(type: string, rawAuth: Record<string, unknown>): "bearer" | "basic" | "digest" | undefined {
  // OpenAPI "http" selectors require an explicit supported HTTP scheme so Engine never sees unschemed "http".
  if (type === "http") {
    return parseHttpAuthScheme(rawAuth.scheme);
  }
  // Omit scheme checks when no scheme property was provided on non-http selectors.
  if (rawAuth.scheme === undefined) {
    return undefined;
  }
  // Allow redundant matching scheme hints only on bearer/basic selectors while rejecting conflicts or non-HTTP schemes.
  if ((type === "bearer" || type === "basic") && rawAuth.scheme === type) {
    return undefined;
  }
  throw new Error(`useService auth type "${type}" does not accept scheme "${String(rawAuth.scheme)}"`);
}

// Parse an optional scheme name on a useService type selector, rejecting blank or non-string values.
function parseOptionalSelectorName(rawAuth: Record<string, unknown>): string | undefined {
  // Absent name leaves selection constrained by auth type alone.
  if (!Object.prototype.hasOwnProperty.call(rawAuth, "name") || rawAuth.name === undefined) {
    return undefined;
  }
  // Reject blank or non-string scheme names rather than silently degrading to type-only selection.
  if (!isNonEmptyString(rawAuth.name)) {
    throw new Error("useService auth name must be a non-empty string");
  }
  return rawAuth.name.trim();
}

// Build a canonical direct-selector object without emitting explicit undefined properties.
function buildTypeSelectorOutput(
  type: LoweredUseServiceAuthScheme["type"],
  scheme: "bearer" | "basic" | "digest" | undefined,
  name: string | undefined,
): LoweredUseServiceAuthScheme {
  const out: LoweredUseServiceAuthScheme = { type };
  // Attach explicit HTTP scheme only when present (required for type: "http").
  if (scheme !== undefined) {
    out.scheme = scheme;
  }
  // Attach exact scheme name only when authored.
  if (name !== undefined) {
    out.name = name;
  }
  return out;
}

// Lower a `{ type, name?, scheme? }` useService auth selector into the canonical Engine direct-selector wire shape.
function lowerUseServiceAuthTypeSelector(rawAuth: Record<string, unknown>): LoweredUseServiceAuthScheme | LoweredUseServiceAuthMode {
  const keys = Object.keys(rawAuth);
  // Reject unrecognized or forged fields on a type selector fail-closed.
  for (const key of keys) {
    // Only type, name, and scheme belong on a useService type selector.
    if (!USE_SERVICE_TYPE_SELECTOR_KEYS.has(key)) {
      throw new Error(`Unsupported useService auth selector field "${key}"`);
    }
  }
  // Require a non-empty literal type discriminator before matching against the selector allowlist.
  if (!isNonEmptyString(rawAuth.type)) {
    throw new Error("useService auth type must be a non-empty string");
  }
  const type = rawAuth.type.trim();
  // Enforce the closed set of recognized selector auth types so typos fail at compile time.
  if (!SUPPORTED_USE_SERVICE_SELECTOR_TYPES.has(type)) {
    throw new Error(`Unsupported auth type "${type}"`);
  }
  // Lower `{ type: "none" }` to Engine's canonical unconstrained `{ mode: "none" }` wire shape.
  if (type === "none") {
    // Reject extra fields such as name or scheme alongside `{ type: "none" }`.
    if (keys.length > 1) {
      throw new Error('useService auth type "none" cannot be combined with other fields');
    }
    return { mode: "none" };
  }
  return buildTypeSelectorOutput(
    type as LoweredUseServiceAuthScheme["type"],
    validateSelectorScheme(type, rawAuth),
    parseOptionalSelectorName(rawAuth),
  );
}

// Return whether a plain auth object carries any definition-only scheme properties (e.g. flows, in, issuerUrl).
function hasDefinitionOnlyAuthFields(rawAuth: Record<string, unknown>): boolean {
  return Object.keys(rawAuth).some((key) => DEFINITION_ONLY_AUTH_KEYS.has(key));
}

// Try lowering a plain useService auth object as a scheme selector (`mode`, `ref`, or selector-only `type`),
// returning null when the input represents a full auth declaration (e.g. keyed map or definition with flows/in).
function tryLowerUseServiceSelector(rawAuth: Record<string, unknown>, rawSecurity: unknown): LoweredUseServiceAuthSelector | null {
  // Handle canonical mode shorthand (`{ mode: "none" | "oauth" | ... }`) first so mode conflicts cannot be shadowed.
  if (Object.prototype.hasOwnProperty.call(rawAuth, "mode")) {
    assertNoSelectorSecurity(rawSecurity);
    return lowerUseServiceAuthMode(rawAuth);
  }
  // Handle exact scheme ref selection (`{ ref: "acme_oauth" }`).
  if (Object.prototype.hasOwnProperty.call(rawAuth, "ref")) {
    assertNoSelectorSecurity(rawSecurity);
    return lowerUseServiceAuthRef(rawAuth);
  }
  // Handle `{ type, name?, scheme? }` selectors only when no definition-only fields or security matrix are present.
  if (Object.prototype.hasOwnProperty.call(rawAuth, "type") && !hasDefinitionOnlyAuthFields(rawAuth) && rawSecurity === undefined) {
    return lowerUseServiceAuthTypeSelector(rawAuth);
  }
  return null;
}

// Lower a useService(ref, { auth }) option supporting exact scheme selectors (`{ ref }`, `{ type, name? }`, `{ mode }`)
// as well as full service-source auth declarations, failing closed on blank, unknown, or forged fields.
export function lowerUseServiceAuth(rawAuth: unknown, rawSecurity?: unknown): LoweredServiceAuthPolicy {
  // Arrays of tagged declarations always lower through the strict full-declaration pipeline.
  if (Array.isArray(rawAuth)) {
    return lowerServiceSourceAuth(rawAuth, rawSecurity);
  }
  // Reject primitives, null, and non-plain objects before inspecting selector keys.
  if (!isPlainObject(rawAuth)) {
    throw new Error("useService auth must be a plain selector or auth declaration object");
  }
  // Reject empty objects explicitly rather than treating them as unconstrained auth.
  if (Object.keys(rawAuth).length === 0) {
    throw new Error("auth declaration cannot be empty");
  }
  const selector = tryLowerUseServiceSelector(rawAuth, rawSecurity);
  // Return canonical selector wire shape when matched; otherwise delegate to strict full declaration lowering.
  return selector ?? lowerServiceSourceAuth(rawAuth, rawSecurity);
}

// Check whether a static header value looks like a hardcoded credential literal.
function looksLikeSecretLiteral(value: string): boolean {
  return SECRET_LITERAL_PATTERNS.some((pattern) => pattern.test(value));
}

// Validate template expressions inside a dynamic header value.
function validateHeaderTemplates(header: string, value: string): string | null {
  TEMPLATE_TOKEN_RE.lastIndex = 0;
  let match: RegExpExecArray | null;
  while ((match = TEMPLATE_TOKEN_RE.exec(value)) !== null) {
    const expr = match[1].trim();
    // Only reviewed bucket/resource references are allowed in templated headers.
    if (!ALLOWED_TEMPLATE_RE.test(expr)) {
      return `Header "${header}" contains disallowed template expression "\${${expr}}"`;
    }
  }
  return null;
}

// Validate and partition literal headers into static defaultHeaders vs templated dynamicHeaders.
export function splitAndValidateHeaders(raw: Record<string, string>): SplitHeadersResult {
  const defaultHeaders: Record<string, string> = {};
  const dynamicHeaders: Record<string, string> = {};
  const errors: SplitHeadersResult["errors"] = [];
  for (const [name, value] of Object.entries(raw)) {
    const lower = name.trim().toLowerCase();
    // Reject CR/LF and invalid RFC 9110 header token characters first via shared syntax check.
    if (!isValidHeaderNameValue(name, value)) {
      errors.push({ code: "invalid_header", message: `Invalid header name or value for "${name}"`, header: name });
      continue;
    }
    // Reject protected transport headers and auth-smuggling headers at authoring time so credentials stay in auth/buckets.
    if (AUTH_SMUGGLING_HEADERS.has(lower)) {
      errors.push({ code: "protected_header", message: `Protected or auth-smuggling header "${name}" is forbidden`, header: name });
      continue;
    }
    // Values containing ${...} placeholders are treated as dynamic bindings after expression validation.
    if (value.includes("${")) {
      const err = validateHeaderTemplates(name, value);
      // Disallowed template expressions fail authoring rather than falling back to literal values.
      if (err) {
        errors.push({ code: "invalid_header_template", message: err, header: name });
      } else {
        dynamicHeaders[name] = value;
      }
      continue;
    }
    // Reject inline secret-shaped literals in static headers so credentials stay in buckets.
    if (looksLikeSecretLiteral(value)) {
      errors.push({
        code: "inline_secret_header",
        message: `Header "${name}" appears to contain an inline secret literal; use auth or bucket templates`,
        header: name,
      });
      continue;
    }
    defaultHeaders[name] = value;
  }
  return { defaultHeaders, dynamicHeaders, errors };
}
