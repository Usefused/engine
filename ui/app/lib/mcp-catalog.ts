import type { SpecImportDiscoveryAuth } from "~/lib/api";

export type McpCatalogKind = "tools" | "prompts" | "resources" | "resource_templates";
export interface McpCatalogItem {
  name: string;
  title?: string;
  description?: string;
  uri?: string;
  uriTemplate?: string;
  mimeType?: string;
  inputSchema?: Record<string, unknown>;
  outputSchema?: Record<string, unknown>;
  arguments?: Array<{ name: string; description?: string; required?: boolean }>;
  [key: string]: unknown;
}
export interface McpCatalog {
  protocol_version: string;
  server: { name: string; version: string; title?: string };
  supported: Record<McpCatalogKind, boolean>;
  tools: McpCatalogItem[];
  prompts: McpCatalogItem[];
  resources: McpCatalogItem[];
  resource_templates: McpCatalogItem[];
}
export interface McpBucketDiscoveryRequest {
  url: string;
  bucket: string;
  secret_name?: string;
  service_id?: string;
  header?: string;
  connection_id?: string;
}
export interface McpDiscoveryInput {
  url: string;
  skip_discovery?: boolean;
  discovery_auth?: SpecImportDiscoveryAuth;
  bucket_sync?: McpBucketDiscoveryRequest;
}
export interface McpCatalogSnapshot {
  id: string;
  url: string;
  bucket_id?: string;
  bucket_name?: string;
  secret_name?: string;
  connection_id?: string;
  end_user_ref?: string;
  created_at: string;
  catalog: McpCatalog;
}
export interface McpSyncedBucketSummary {
  bucket_id: string;
  bucket_name: string;
  tool_count: number;
  created_at: string;
}
export interface McpCatalogResponse {
  catalog: McpCatalogSnapshot | null;
  source?: "bucket" | "registry" | "none";
  synced_buckets?: McpSyncedBucketSummary[];
}
export interface McpCatalogPreview extends McpCatalogSnapshot {
  expires_at: string;
  changes: { added: number; changed: number; removed: number };
}
export interface SynthesizedMcpOperationOption {
  name: string;
  kind: McpCatalogKind;
  itemKey: string;
  description?: string;
}

export type OperationSurface = "" | "mcp" | "a2a";

export const mcpCatalogSections: Array<{ kind: McpCatalogKind; label: string }> = [
  { kind: "tools", label: "Tools" }, { kind: "prompts", label: "Prompts" },
  { kind: "resources", label: "Resources" }, { kind: "resource_templates", label: "Resource templates" },
];

const VALID_CATALOG_ACTIVITY_RE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;
const PLAIN_SERVICE_SLUG_RE = /^[a-z0-9](?:[a-z0-9._-]{0,126}[a-z0-9])?$/;
const SCOPED_SERVICE_SLUG_RE = /^@[a-z0-9](?:[a-z0-9_-]{0,61}[a-z0-9])?\/[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$/;

/** Reports whether a string names one of Fused's closed-set secondary surfaces ("mcp" or "a2a"). */
export function isOperationSurface(value: string): value is Exclude<OperationSurface, ""> {
  return value === "mcp" || value === "a2a";
}

/** Splits an optional trailing `/mcp` or `/a2a` surface qualifier from a plain or `@provider/slug` prefix. */
export function stripOperationSurfaceSuffix(raw: string): { baseTarget: string; surface: OperationSurface } {
  const lower = raw.trim().toLowerCase();
  // Strip closed-set `/mcp` or `/a2a` suffixes while keeping plain and `@provider/slug` prefixes intact.
  for (const surf of ["mcp", "a2a"] as const) {
    const suffix = `/${surf}`;
    if (lower.endsWith(suffix) && lower.length > suffix.length) {
      const base = lower.slice(0, -suffix.length);
      // Require a concrete slug after `@provider/` so `@acme/mcp` (a service literally named `mcp`) is never misparsed.
      if (!base.startsWith("@") || base.slice(1).includes("/")) {
        return { baseTarget: base, surface: surf };
      }
    }
  }
  return { baseTarget: lower, surface: "" };
}

/** Normalizes a plain or provider-scoped service slug and strips any redundant trailing `/mcp` or `/a2a` suffix. */
export function normalizeSurfaceServiceSlug(serviceSlug: string): string {
  return stripOperationSurfaceSuffix(serviceSlug).baseTarget;
}

/**
 * Splits `<slug>`, `<slug>/mcp`, `<slug>/a2a`, `@<provider>/<slug>`, `@<provider>/<slug>/mcp`, or
 * `@<provider>/<slug>/a2a` into its lowercase base target and optional closed-set surface.
 */
export function splitOperationTarget(rawTarget: string): { baseTarget: string; surface: OperationSurface } | null {
  const { baseTarget, surface } = stripOperationSurfaceSuffix(rawTarget);
  // Reject empty targets and path-traversal segments before checking plain or scoped slug grammar.
  if (!baseTarget || baseTarget.includes("..")) return null;
  // Plain and scoped regexes admit only canonical slugs, failing closed on inline `@version`, extra slashes, or unknown surfaces.
  const validBase = baseTarget.startsWith("@")
    ? SCOPED_SERVICE_SLUG_RE.test(baseTarget)
    : PLAIN_SERVICE_SLUG_RE.test(baseTarget);
  return validBase ? { baseTarget, surface } : null;
}

/** Formats `<slug>:<op>`, `<slug>/mcp:<op>`, or `<slug>/a2a:<action>` using canonical lowercase service targets. */
export function formatSurfaceOperationCallId(serviceSlug: string, surface: OperationSurface, opName: string): string {
  const canonicalSlug = normalizeSurfaceServiceSlug(serviceSlug);
  const trimmedOp = opName.trim();
  // Return bare operation name only if no service slug is available defensively.
  if (!canonicalSlug) return trimmedOp;
  // Secondary MCP and A2A surfaces qualify the target with `/mcp` or `/a2a`.
  return surface ? `${canonicalSlug}/${surface}:${trimmedOp}` : `${canonicalSlug}:${trimmedOp}`;
}

/** Formats a canonical surface-qualified MCP operation identifier (`<slug>/mcp:<op>`). */
export function formatMcpOperationCallId(serviceSlug: string, opName: string): string {
  return formatSurfaceOperationCallId(serviceSlug, "mcp", opName);
}

/** Formats a canonical surface-qualified A2A action identifier (`<slug>/a2a:<action>`). */
export function formatA2aOperationCallId(serviceSlug: string, actionName: string): string {
  return formatSurfaceOperationCallId(serviceSlug, "a2a", actionName);
}

const A2A_HTTP_ACTION_PATHS: Record<string, string> = {
  sendMessage: "/message:send",
  getTask: "/tasks/{id}",
  cancelTask: "/tasks/{id}:cancel",
};

/** Classifies a surface strictly from explicit protocol, resource, or stable-key metadata. */
function surfaceFromMetadata(
  proto: string,
  resource: string,
  stableKey: string,
): OperationSurface {
  // Prefer explicit provider_protocol and canonical synthetic resource names.
  if (isOperationSurface(proto)) return proto;
  if (isOperationSurface(resource)) return resource;
  // Recognize canonical stable operation key prefixes emitted by Registry and Engine.
  if (stableKey.startsWith("mcp:")) return "mcp";
  if (stableKey.startsWith("a2a:")) return "a2a";
  return "";
}

/** Classifies a surface from synthetic route paths when explicit protocol metadata was omitted. */
function surfaceFromRoutePath(path: string, name: string): OperationSurface {
  // Recognize synthetic MCP and A2A route prefixes first.
  if (path.startsWith("/mcp/")) return "mcp";
  if (path.startsWith("/a2a/")) return "a2a";
  // Recognize canonical A2A HTTP+JSON action paths when protocol and resource fields are absent.
  return name && A2A_HTTP_ACTION_PATHS[name] === path ? "a2a" : "";
}

/** Classifies an operation row's canonical surface ("mcp", "a2a", or "" for primary contracts). */
export function detectEndpointOperationSurface(endpoint: {
  provider_protocol?: string | null;
  resource_name?: string | null;
  resource?: string | null;
  path?: string | null;
  name?: string | null;
  stable_key?: string | null;
}): OperationSurface {
  const fromMeta = surfaceFromMetadata(
    (endpoint.provider_protocol ?? "").trim().toLowerCase(),
    (endpoint.resource_name ?? endpoint.resource ?? "").trim().toLowerCase(),
    (endpoint.stable_key ?? "").trim().toLowerCase(),
  );
  // Return immediately when explicit protocol, resource, or stable-key metadata resolved the surface.
  return fromMeta || surfaceFromRoutePath((endpoint.path ?? "").trim(), (endpoint.name ?? "").trim());
}

export interface ParsedGrantAllowEntry {
  target: string;
  baseTarget: string;
  surface: OperationSurface;
  operation: string;
  isWildcard: boolean;
  canonical: string;
}

/** Parses one Grant `allow` entry (`<slug>[/mcp|/a2a]:<op|*>`, `@<provider>/<slug>[/mcp|/a2a]:<op|*>`) fail-closed. */
export function parseAllowOperationEntry(rawEntry: string): ParsedGrantAllowEntry | null {
  const trimmed = rawEntry.trim();
  const colonIndex = trimmed.indexOf(":");
  // Require explicit `<target>:<operation>` delimiter with non-empty segments on both sides.
  if (colonIndex <= 0 || colonIndex >= trimmed.length - 1) return null;
  const rawTarget = trimmed.slice(0, colonIndex);
  const operation = trimmed.slice(colonIndex + 1).trim();
  // Reject blank operations or nested colons inside the activity segment.
  if (!operation || operation.includes(":")) return null;
  const split = splitOperationTarget(rawTarget);
  // Reject unknown surfaces, inline version pins, or malformed slugs fail-closed.
  if (!split) return null;
  const target = split.surface ? `${split.baseTarget}/${split.surface}` : split.baseTarget;
  return {
    target,
    baseTarget: split.baseTarget,
    surface: split.surface,
    operation,
    isWildcard: operation === "*",
    canonical: `${target}:${operation}`,
  };
}

/** Extracts an optional explicit secondary surface prefix (`mcp:`, `/mcp:`, `a2a:`, `/a2a:`) from raw picker/manual input. */
function parseGrantSurfacePrefix(raw: string): { surface: OperationSurface; op: string } {
  const normalized = raw.startsWith("/") ? raw.slice(1) : raw;
  const colonIdx = normalized.indexOf(":");
  // Split `<surface>:<op>` only when the token before `:` is an admitted secondary surface.
  if (colonIdx > 0) {
    const candidate = normalized.slice(0, colonIdx).toLowerCase();
    if (isOperationSurface(candidate)) {
      return { surface: candidate, op: normalized.slice(colonIdx + 1).trim() };
    }
  }
  // Strip the internal `:` sentinel used by primary picker rows so primary ops format as `<slug>:<op>`.
  const op = raw.startsWith(":") ? raw.slice(1).trim() : raw;
  return { surface: "", op };
}

/**
 * Formats a Grant allowlist chip from a base target slug and either a structured picker value
 * (`*`, `mcp:*`, `a2a:*`, `:<op>`, `mcp:<op>`, `a2a:<op>`) or manual user input (`get_me`, `mcp:get_me`, `/a2a:sendMessage`).
 */
export function formatGrantOperationEntry(
  targetSlug: string,
  choiceValue: string,
  manualInput?: string,
): string | null {
  const base = normalizeSurfaceServiceSlug(targetSlug);
  const raw = (manualInput !== undefined ? manualInput : choiceValue).trim();
  // Ignore blank targets, blank selections, or blank manual entries cleanly.
  if (!base || !raw) return null;
  const { surface, op } = parseGrantSurfacePrefix(raw);
  // Reject surface prefixes with an empty trailing operation or wildcard segment.
  if (!op) return null;
  return formatSurfaceOperationCallId(base, surface, op);
}

/** Uses provider identity rather than a display title to keep resource rows distinct. */
export function mcpItemKey(kind: McpCatalogKind, item: McpCatalogItem): string {
  // Resource identity belongs to its URI, including parameterized templates.
  if (kind === "resources") return item.uri ?? item.name;
  // Parameterized resource templates use their RFC 6570 URI template identity.
  if (kind === "resource_templates") return item.uriTemplate ?? item.name;
  return item.name;
}

/** Searches only human-readable catalog metadata; schema internals stay in the detail view. */
export function filterMcpItems(items: McpCatalogItem[], query: string): McpCatalogItem[] {
  const term = query.trim().toLocaleLowerCase();
  return items.filter((item) => [item.name, item.title, item.description, item.uri, item.uriTemplate].join(" ").toLocaleLowerCase().includes(term));
}

/** Builds one exact version-scoped URL for catalog reads and bucket-scoped sync actions. */
export function mcpCatalogPath(serviceID: string, versionID: string, bucket?: string): string {
  const base = `/workspace/services/${encodeURIComponent(serviceID)}/versions/${encodeURIComponent(versionID)}/mcp-catalog`;
  const trimmedBucket = bucket?.trim() ?? "";
  // Append the optional bucket selector query parameter only when explicitly inspecting a bucket scope.
  if (!trimmedBucket) return base;
  return `${base}?bucket=${encodeURIComponent(trimmedBucket)}`;
}

/** Sanitizes an arbitrary MCP resource label or URI into a flat-catalog-safe identifier token. */
function sanitizeMcpOperationToken(name: string | undefined, fallback: string): string {
  const clean = (raw: string) => raw.trim().replace(/[^A-Za-z0-9.-]+/g, "_").replace(/^[_.-]+|[_.-]+$/g, "");
  // Fall back to sanitized URI or placeholder when the display name carries no ASCII identifier bytes.
  return clean(name ?? "") || clean(fallback) || "res_resource";
}

/** Allocates a collision-free operation name strictly within the `/mcp` surface (never cross-surface `mcp_` prefixing). */
function disambiguateMcpOperationName(baseName: string, collisionPrefix: string, usedNames: Set<string>): string {
  const cleanBase = VALID_CATALOG_ACTIVITY_RE.test(baseName)
    ? baseName
    : sanitizeMcpOperationToken(baseName, `${collisionPrefix || "op_"}op`);
  let candidate = cleanBase;
  // Prefix prompts/resources only when an earlier MCP tool or prompt already claimed the exact name.
  if (usedNames.has(candidate) && collisionPrefix) {
    candidate = `${collisionPrefix}${cleanBase}`;
  }
  // Append an ascending numeric counter if the base or kind-prefixed identifier still collides within `/mcp`.
  for (let suffix = 2; usedNames.has(candidate); suffix += 1) {
    candidate = collisionPrefix ? `${collisionPrefix}${suffix}_${cleanBase}` : `${cleanBase}_${suffix}`;
  }
  usedNames.add(candidate);
  return candidate;
}

/** Synthesizes sorted named MCP items (tools or prompts) into surface-isolated operation options. */
function synthesizeNamedMcpItems(
  items: McpCatalogItem[] | undefined,
  kind: "tools" | "prompts",
  collisionPrefix: string,
  usedNames: Set<string>,
): SynthesizedMcpOperationOption[] {
  const sorted = [...(items ?? [])]
    .filter((item) => Boolean(item?.name?.trim()))
    .sort((a, b) => a.name.localeCompare(b.name));
  return sorted.map((item) => ({
    name: disambiguateMcpOperationName(item.name.trim(), collisionPrefix, usedNames),
    kind,
    itemKey: mcpItemKey(kind, item),
    description: item.description?.trim() || item.title?.trim(),
  }));
}

/** Synthesizes sorted MCP resources or resource templates into surface-isolated operation options. */
function synthesizeResourceMcpItems(
  items: McpCatalogItem[] | undefined,
  kind: "resources" | "resource_templates",
  usedNames: Set<string>,
): SynthesizedMcpOperationOption[] {
  const getUri = (item: McpCatalogItem) => (kind === "resources" ? item.uri : item.uriTemplate) ?? "";
  const sorted = [...(items ?? [])]
    .filter((item) => Boolean(getUri(item).trim()))
    .sort((a, b) => getUri(a).localeCompare(getUri(b)));
  return sorted.map((item) => {
    const uri = getUri(item);
    const safe = sanitizeMcpOperationToken(item.name, uri);
    return {
      name: disambiguateMcpOperationName(safe, "resource_", usedNames),
      kind,
      itemKey: mcpItemKey(kind, item),
      description: item.description?.trim() || item.title?.trim() || uri,
    };
  });
}

/**
 * Projects callable operation names within the isolated `/mcp` surface from an MCP catalog snapshot.
 * MCP tools keep their exact raw names with zero cross-surface `mcp_` prefixing; prompts and resources
 * disambiguate only against earlier `/mcp` entries via `prompt_` / `resource_`.
 */
export function synthesizeMcpCatalogOperationNames(
  catalog?: McpCatalog | null,
): SynthesizedMcpOperationOption[] {
  // Return an empty list when no catalog snapshot or deferred placeholder is active.
  if (!catalog || catalog.protocol_version === "deferred") return [];
  const usedNames = new Set<string>();
  return [
    ...synthesizeNamedMcpItems(catalog.tools, "tools", "", usedNames),
    ...synthesizeNamedMcpItems(catalog.prompts, "prompts", "prompt_", usedNames),
    ...synthesizeResourceMcpItems(catalog.resources, "resources", usedNames),
    ...synthesizeResourceMcpItems(catalog.resource_templates, "resource_templates", usedNames),
  ];
}

/** Builds a lookup map from `${kind}:${itemKey}` to each MCP capability's synthesized operation name and `<slug>/mcp:<op>` call ID. */
export function synthesizeMcpCatalogCallIdMap(
  serviceSlug: string | undefined,
  catalog?: McpCatalog | null,
): Map<string, { operationName: string; callId: string }> {
  const map = new Map<string, { operationName: string; callId: string }>();
  const slug = serviceSlug?.trim() ?? "";
  // Skip call-ID map construction when no catalog or service slug is available.
  if (!slug || !catalog || catalog.protocol_version === "deferred") return map;
  for (const op of synthesizeMcpCatalogOperationNames(catalog)) {
    map.set(`${op.kind}:${op.itemKey}`, {
      operationName: op.name,
      callId: formatMcpOperationCallId(slug, op.name),
    });
  }
  return map;
}
