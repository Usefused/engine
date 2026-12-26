import { PROTECTED_HEADERS, isNonEmptyString, isPlainObject, isValidHeaderNameValue } from "./aliases";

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
// so source configs cannot bypass declared auth schemes; Manifest v2 validation enforces PROTECTED_HEADERS only.
const AUTH_SMUGGLING_HEADERS = new Set([
  ...PROTECTED_HEADERS,
  "x-api-key",
  "x-auth-token",
  "x-access-token",
]);

// Assign a deterministic scheme name when the author omits an explicit auth config name.
function defaultSchemeName(spec: Record<string, unknown>, index: number): string {
  // Prefer explicit author names so security requirements can reference them unambiguously.
  if (isNonEmptyString(spec.name)) return spec.name.trim();
  const type = typeof spec.type === "string" ? spec.type : "scheme";
  return `${type}_${index}`;
}

// Lower one OAuth2 flow object into canonical snake_case fields with a non-nil scopes map.
function lowerOneOAuth2Flow(flowName: string, flowVal: unknown): CanonicalOAuth2Flow {
  // Reject non-object flow entries before reading endpoint URLs.
  if (!isPlainObject(flowVal)) throw new Error(`oauth2 flow "${flowName}" must be an object`);
  // Registry securitycontract requires scopes to be non-nil on every OAuth2 flow.
  const scopes = isPlainObject(flowVal.scopes) ? { ...(flowVal.scopes as Record<string, string>) } : {};
  const entry: CanonicalOAuth2Flow = { scopes };
  // Preserve optional OAuth2 endpoint URLs when authored as literals.
  if (typeof flowVal.authorizationUrl === "string") entry.authorization_url = flowVal.authorizationUrl;
  if (typeof flowVal.deviceAuthorizationUrl === "string") entry.device_authorization_url = flowVal.deviceAuthorizationUrl;
  if (typeof flowVal.tokenUrl === "string") entry.token_url = flowVal.tokenUrl;
  if (typeof flowVal.refreshUrl === "string") entry.refresh_url = flowVal.refreshUrl;
  return entry;
}

// Lower OAuth2 flow metadata into canonical snake_case fields matching Registry/Engine models.AuthConfig.
function lowerOAuth2Flows(rawFlows: unknown): Record<string, CanonicalOAuth2Flow> {
  // Require a plain flows map so malformed declarations fail loudly.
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
  if (spec.emptyPassword === true) cfg.basic_password_mode = "empty";
  return cfg;
}

// Lower an apiKey auth declaration with validated location and key_name matching models.AuthConfig.
function lowerApiKeyAuth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  const loc = spec.in ?? spec.location;
  // Restrict API key transport to standard header, query, or cookie locations.
  if (loc !== "header" && loc !== "query" && loc !== "cookie") {
    throw new Error(`apiKey auth "${name}" requires in: "header" | "query" | "cookie"`);
  }
  const keyName = spec.paramName ?? spec.keyName;
  // Reject blank parameter names that cannot bind credentials to requests.
  if (!isNonEmptyString(keyName)) {
    throw new Error(`apiKey auth "${name}" requires a non-empty paramName`);
  }
  return { name, type: "apiKey", location: loc, key_name: keyName };
}

// Lower an oauth2 auth declaration while preserving token endpoint, metadata URL, and PKCE settings.
function lowerOAuth2Auth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  const cfg: CanonicalAuthConfig = {
    name,
    type: "oauth2",
    oauth2_flows: lowerOAuth2Flows(spec.flows),
  };
  // Preserve optional OAuth2 token endpoint, metadata URL, PKCE, and scope delimiter settings when present.
  if (typeof spec.tokenEndpointAuthMethod === "string") cfg.token_endpoint_auth_method = spec.tokenEndpointAuthMethod;
  if (typeof spec.pkceRequired === "boolean") cfg.pkce_required = spec.pkceRequired;
  if (spec.scopesDelimiter === "space" || spec.scopesDelimiter === "comma") cfg.scopes_delimiter = spec.scopesDelimiter;
  if (isNonEmptyString(spec.oauth2MetadataUrl)) cfg.oauth2_metadata_url = spec.oauth2MetadataUrl;
  return cfg;
}

// Lower an OIDC auth declaration into models.AuthConfig open_id_connect_url form.
function lowerOidcAuth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  const cfg: CanonicalAuthConfig = { name, type: "openIdConnect" };
  // Prefer an explicit discovery document URL; otherwise derive standard OIDC discovery from issuerUrl.
  if (isNonEmptyString(spec.openIdConnectUrl)) {
    cfg.open_id_connect_url = spec.openIdConnectUrl;
  } else if (isNonEmptyString(spec.issuerUrl)) {
    cfg.open_id_connect_url = `${spec.issuerUrl.replace(/\/+$/, "")}/.well-known/openid-configuration`;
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

// Lower one authored auth object into canonical AuthConfig matching contract-fixtures/security.
function lowerOneAuth(raw: unknown, index: number): CanonicalAuthConfig {
  // Every auth scheme must be a plain object with a supported type discriminator.
  if (!isPlainObject(raw) || typeof raw.type !== "string") {
    throw new Error("auth declaration must be an object with a literal type");
  }
  // Guard own-property lookup so prototype keys like toString cannot match an auth lowerer.
  const lowerer = Object.prototype.hasOwnProperty.call(AUTH_LOWERERS, raw.type) ? AUTH_LOWERERS[raw.type] : undefined;
  // Reject unknown scheme types loudly before emitting Manifest v2 policy objects.
  if (!lowerer) throw new Error(`Unsupported auth type "${raw.type}"`);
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
      // Reject dangling scheme references before lowering into Manifest v2.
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
  if (isKnownKind && val === true) return { type: key, name: key };
  // Support object shorthand `{ bearer: { scheme: "bearer" } }` or `{ apiKey: { in: "header", paramName: "X-Key" } }`.
  if (isKnownKind && isPlainObject(val)) {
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
  if (Array.isArray(rawAuth)) return rawAuth;
  // Plain objects without a top-level `type` string represent ergonomic keyed auth maps (e.g. { bearer: { ... } }).
  if (isPlainObject(rawAuth) && typeof rawAuth.type !== "string") {
    const entries = Object.entries(rawAuth);
    // Empty auth objects declare zero schemes and must fail loudly rather than leaving operations anonymous.
    if (entries.length === 0) throw new Error("auth declaration cannot be empty");
    return entries.map(([key, val]) => expandKeyedAuthEntry(key, val));
  }
  return [rawAuth];
}

// Lower authored auth declarations and optional OR-of-AND security tuples into canonical policy form.
export function lowerAuthPolicy(rawAuth: unknown, rawSecurity?: unknown): LoweredAuthPolicy {
  const list = normalizeAuthDeclarations(rawAuth);
  // Empty auth arrays leave authentication undefined and are rejected explicitly.
  if (list.length === 0) throw new Error("auth declaration requires at least one scheme");
  const authConfigs: CanonicalAuthConfig[] = [];
  const knownSchemes = new Set<string>();
  for (let i = 0; i < list.length; i++) {
    const cfg = lowerOneAuth(list[i], i);
    // Duplicate scheme names make security requirement tuples ambiguous.
    if (knownSchemes.has(cfg.name)) throw new Error(`Duplicate auth scheme name "${cfg.name}"`);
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
  if (!Array.isArray(rawSecurity)) throw new Error("security must be an array of requirement tuples");
  const securityRequirements = rawSecurity.map((tuple) => lowerSecurityTuple(tuple, knownSchemes));
  return { authConfigs, securityRequirements };
}

// Deterministically lower ergonomic TypeScript defineServiceSource auth + security into canonical Registry ImportOverlay v2 metadata.
export function lowerServiceSourceAuth(rawAuth: unknown, rawSecurity?: unknown): LoweredAuthPolicy {
  return lowerAuthPolicy(rawAuth, rawSecurity);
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
      if (err) errors.push({ code: "invalid_header_template", message: err, header: name });
      else dynamicHeaders[name] = value;
      continue;
    }
    // Reject inline secret-shaped literals in static headers so credentials stay in buckets.
    if (looksLikeSecretLiteral(value)) {
      errors.push({ code: "inline_secret_header", message: `Header "${name}" appears to contain an inline secret literal; use auth or bucket templates`, header: name });
      continue;
    }
    defaultHeaders[name] = value;
  }
  return { defaultHeaders, dynamicHeaders, errors };
}
