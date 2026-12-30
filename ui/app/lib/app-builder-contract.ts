export type AppKind = "unified-app";
export type AppCreationMode = "unified_app";
export type AppSelectorResourceType = "SERVICE" | "BUCKET";

export interface AppOwningTeam {
  id: string;
  name: string;
  slug: string;
}

export interface AppBuildSelector {
  resource_type: AppSelectorResourceType;
  resource_id: string;
  display_name: string;
  is_default?: boolean;
}

export interface AppOwningTeamPage {
  items: AppOwningTeam[];
  total: number;
}

export interface AppBuildSelectorPage {
  items: AppBuildSelector[];
  total: number;
}

export interface CapabilityAppConfigDoc {
  apiVersion: "fused/v1";
  kind: "unified_app";
  name: string;
  version: string;
  description?: string;
  source?: string;
  owner_team?: string;
}

export interface AppPlanAction {
  type: string;
  target: string;
  summary: string;
}

export interface AppPlanResponse {
  plan_id: string;
  plan_revision: number;
  config_key: string;
  source_hash: string;
  base_generation?: number;
  name?: string;
  version?: string;
  bundle_digest?: string;
  entries?: string[];
  actions?: AppPlanAction[];
  warnings?: string[];
  blockers?: string[];
  credential_readiness?: AppCredentialReadiness | null;
}

export interface AppMissingCredential {
  service_id: string;
  service?: string;
  bucket_id: string;
  bucket_name?: string;
  auth_type: string;
  auth_name: string;
  required_fields: Array<{ name: string; secret_key?: string }>;
}

export interface AppCredentialReadiness {
  buckets: Array<{ id: string; name: string }>;
  missing_credentials: AppMissingCredential[];
}

export type AppPlanReviewer = (plan: AppPlanResponse, recheck: () => Promise<AppPlanResponse>) => Promise<AppPlanResponse | null>;

export interface AppPlanInput {
  config_key?: string;
  config: CapabilityAppConfigDoc;
}

export interface AppApplyInput {
  plan_id: string;
  plan_revision: number;
  source_hash: string;
}

export interface AppBuilderServiceURL {
  base_url?: string | null;
  servers?: Array<{
    url?: string | null;
    is_default?: boolean;
  }> | null;
}

export const APP_BUILDER_OPERATIONS = {
  owningTeams: `
    query AppOwningTeams($search: String, $limit: Int!, $offset: Int!) {
      appOwningTeams(search: $search, limit: $limit, offset: $offset) {
        total
        items { id name slug }
      }
    }
  `,
  selectors: `
    query AppBuildSelectors($ownerTeamId: ID, $resourceType: AppSelectorResourceType!, $search: String, $limit: Int!, $offset: Int!) {
      appBuildSelectors(owner_team_id: $ownerTeamId, resource_type: $resourceType, search: $search, limit: $limit, offset: $offset) {
        total
        items {
          resource_type resource_id display_name is_default
        }
      }
    }
  `,
} as const;

/** Derives the canonical config key for an immutable Fused App plan. */
export function appConfigKey(kind: AppKind, config: Record<string, unknown>): string {
  const name = requiredAppText(config.name, "name").normalize("NFC").toLowerCase();
  // Engine persists Fused Apps under the unified_app config_key prefix.
  const prefix = kind === "unified-app" ? "unified_app" : kind;
  return `${prefix}:${name}:${requiredAppText(config.version, "version")}`;
}

/** Projects only the strict fused/v1 App fields accepted by Engine's DisallowUnknownFields plan decoder. */
export function capabilityAppConfigDoc(
  config: Record<string, unknown>,
  ownerTeamSlug = "",
): CapabilityAppConfigDoc {
  const name = requiredAppText(config.name, "name");
  const version = requiredAppText(config.version, "version");
  const doc: CapabilityAppConfigDoc = {
    apiVersion: "fused/v1",
    kind: "unified_app",
    name,
    version,
  };
  // Include optional string fields only when explicitly populated so strict JSON decoding never sees empty or legacy keys.
  const description = optionalAppText(config.description);
  if (description) doc.description = description;
  const source = typeof config.source === "string" && config.source.trim() ? config.source : "";
  if (source) doc.source = source;
  // Explicit ownerTeamSlug takes precedence over embedded owner_team while keeping legacy owner_team_id excluded.
  const ownerTeam = ownerTeamSlug.trim() || optionalAppText(config.owner_team);
  if (ownerTeam) doc.owner_team = ownerTeam;
  return doc;
}

/** Builds a strict fused/v1 plan envelope without legacy top-level owner_team, source_hash, or retired config fields. */
export function appPlanInput(
  kind: AppKind,
  ownerTeamSlug: string,
  config: Record<string, unknown>,
): AppPlanInput {
  const doc = capabilityAppConfigDoc(config, ownerTeamSlug);
  const input: AppPlanInput = { config: doc };
  // Supply config_key for printable ASCII names where JS toLowerCase matches Go Unicode case folding; omit for non-ASCII so Engine derives it canonically.
  if (/^[\x20-\x7e]+$/.test(doc.name)) {
    input.config_key = appConfigKey(kind, doc as unknown as Record<string, unknown>);
  }
  return input;
}

/** Builds the strict v1 App apply payload pinned to the reviewed plan ID, revision, and Engine source hash. */
export function appApplyInput(plan: AppPlanResponse): AppApplyInput {
  // Engine requires positive plan_revision and exact source_hash parity to fence stale or edited plans fail-closed.
  if (!plan.plan_id?.trim() || !Number.isInteger(plan.plan_revision) || plan.plan_revision <= 0 || !plan.source_hash?.trim()) {
    throw new Error("A valid reviewed plan receipt is required before deploying.");
  }
  return {
    plan_id: plan.plan_id,
    plan_revision: plan.plan_revision,
    source_hash: plan.source_hash,
  };
}

// effectiveAppBuilderServiceURL accepts the Registry's effective base URL and
// retains a server-list fallback for contracts that only declare servers.
export function effectiveAppBuilderServiceURL(service: AppBuilderServiceURL): string {
  const baseURL = service.base_url?.trim();
  if (baseURL) return baseURL;
  const servers = service.servers || [];
  return (servers.find((server) => server.is_default)?.url || servers[0]?.url || "").trim();
}

/** Validates a required trimmed text property on an app configuration document. */
function requiredAppText(value: unknown, field: string): string {
  // Blank or non-string identifiers must fail before constructing a plan envelope.
  if (typeof value !== "string" || !value.trim()) {
    throw new Error(`App ${field} is required.`);
  }
  return value.trim();
}

/** Extracts an optional trimmed string field without coercing non-string values. */
function optionalAppText(value: unknown): string {
  // Non-string values are ignored so malformed optional fields never leak into strict JSON payloads.
  if (typeof value !== "string") return "";
  return value.trim();
}

/** Keeps optional activation controls behind authenticated service-read access and authoritative membership data. */
export function unactivatedBuilderServices(existing: boolean, authenticated: boolean, canRead: boolean, loaded: boolean, selected: string[], enabled: Set<string>): string[] {
  // Existing app scope is preserved; new workflow dependencies activate only through the shared create action.
  if (existing || !authenticated || !canRead || !loaded) return [];
  return selected.filter((id) => !enabled.has(id));
}

/** Preserves a usable choice, otherwise prefers the authorized default or a sole alternative. */
export function preferredAppBucket(buckets: AppBuildSelector[], selected = ""): string {
  // A late selector refresh must not overwrite an explicit choice that is still accessible.
  if (buckets.some((bucket) => bucket.resource_id === selected)) return selected;
  const defaultBucket = buckets.find((bucket) => bucket.is_default);
  // Default metadata comes from the permission-filtered Engine selector, never a guessed name or ID.
  if (defaultBucket) return defaultBucket.resource_id;
  // Multiple alternatives need a deliberate choice when the default cannot be used.
  return buckets.length === 1 ? buckets[0].resource_id : "";
}
