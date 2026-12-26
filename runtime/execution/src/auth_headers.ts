import { PROTECTED_HEADERS, isNonEmptyString, isPlainObject, isValidHeaderNameValue } from "./aliases";

export interface CanonicalAuthConfig {
  name: string;
  type: "http" | "apiKey" | "oauth2" | "openIdConnect" | "mutualTLS";
  scheme?: "bearer" | "basic";
  bearer_format?: string;
  basic_password_mode?: "empty";
  in?: "header" | "query" | "cookie";
  param_name?: string;
  token_endpoint_auth_method?: string;
  pkce_required?: boolean;
  scopes_delimiter?: "space" | "comma";
  oauth2_flows?: Record<string, {
    authorization_url?: string;
    token_url?: string;
    refresh_url?: string;
    scopes?: Record<string, string>;
  }>;
  openid_connect_url?: string;
  issuer_url?: string;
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

// Lower OAuth2 flow metadata into canonical snake_case fields matching Registry/Engine fixtures.
function lowerOAuth2Flows(rawFlows: unknown): CanonicalAuthConfig["oauth2_flows"] {
  // Require a plain flows map so malformed declarations fail loudly.
  if (!isPlainObject(rawFlows) || Object.keys(rawFlows).length === 0) {
    throw new Error("oauth2 auth requires at least one flow definition");
  }
  const lowered: NonNullable<CanonicalAuthConfig["oauth2_flows"]> = {};
  for (const [flowName, flowVal] of Object.entries(rawFlows)) {
    // Reject non-object flow entries before reading endpoint URLs.
    if (!isPlainObject(flowVal)) throw new Error(`oauth2 flow "${flowName}" must be an object`);
    const entry: NonNullable<CanonicalAuthConfig["oauth2_flows"]>[string] = {};
    // Preserve optional OAuth2 endpoint URLs and scope descriptions when authored as literals.
    if (typeof flowVal.authorizationUrl === "string") entry.authorization_url = flowVal.authorizationUrl;
    if (typeof flowVal.tokenUrl === "string") entry.token_url = flowVal.tokenUrl;
    if (typeof flowVal.refreshUrl === "string") entry.refresh_url = flowVal.refreshUrl;
    if (isPlainObject(flowVal.scopes)) entry.scopes = { ...(flowVal.scopes as Record<string, string>) };
    lowered[flowName] = entry;
  }
  return lowered;
}

// Lower an HTTP bearer/basic auth declaration into the canonical AuthConfig shape.
function lowerHttpAuth(name: string, type: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  // Bearer maps to HTTP scheme "bearer" with optional format hint.
  if (type === "bearer") {
    const cfg: CanonicalAuthConfig = { name, type: "http", scheme: "bearer" };
    // Preserve optional bearer format hint (e.g. JWT) for downstream auth configuration.
    if (typeof spec.bearerFormat === "string") cfg.bearer_format = spec.bearerFormat;
    return cfg;
  }
  const cfg: CanonicalAuthConfig = { name, type: "http", scheme: "basic" };
  // Preserve explicit empty-password basic auth semantics used by key-as-username providers.
  if (spec.emptyPassword === true) cfg.basic_password_mode = "empty";
  return cfg;
}

// Lower an apiKey auth declaration with validated location and parameter name.
function lowerApiKeyAuth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  const loc = spec.in;
  // Restrict API key transport to standard header, query, or cookie locations.
  if (loc !== "header" && loc !== "query" && loc !== "cookie") {
    throw new Error(`apiKey auth "${name}" requires in: "header" | "query" | "cookie"`);
  }
  // Reject blank parameter names that cannot bind credentials to requests.
  if (!isNonEmptyString(spec.paramName)) {
    throw new Error(`apiKey auth "${name}" requires a non-empty paramName`);
  }
  return { name, type: "apiKey", in: loc, param_name: spec.paramName };
}

// Lower an oauth2 auth declaration while preserving token endpoint and PKCE settings.
function lowerOAuth2Auth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  const cfg: CanonicalAuthConfig = {
    name,
    type: "oauth2",
    oauth2_flows: lowerOAuth2Flows(spec.flows),
  };
  // Preserve optional OAuth2 token endpoint, PKCE, and scope delimiter settings when present.
  if (typeof spec.tokenEndpointAuthMethod === "string") cfg.token_endpoint_auth_method = spec.tokenEndpointAuthMethod;
  if (typeof spec.pkceRequired === "boolean") cfg.pkce_required = spec.pkceRequired;
  if (spec.scopesDelimiter === "space" || spec.scopesDelimiter === "comma") cfg.scopes_delimiter = spec.scopesDelimiter;
  return cfg;
}

// Lower an OIDC auth declaration preserving optional discovery and issuer URLs.
function lowerOidcAuth(name: string, spec: Record<string, unknown>): CanonicalAuthConfig {
  const cfg: CanonicalAuthConfig = { name, type: "openIdConnect" };
  // Preserve explicit discovery URL when authors provide one.
  if (typeof spec.openIdConnectUrl === "string") cfg.openid_connect_url = spec.openIdConnectUrl;
  // Preserve issuer URL when providers use OIDC issuer discovery.
  if (typeof spec.issuerUrl === "string") cfg.issuer_url = spec.issuerUrl;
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

// Lower authored auth declarations and optional OR-of-AND security tuples into canonical policy form.
export function lowerAuthPolicy(rawAuth: unknown, rawSecurity?: unknown): LoweredAuthPolicy {
  // Accept either a single scheme declaration or an array of schemes.
  const list = Array.isArray(rawAuth) ? rawAuth : [rawAuth];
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
