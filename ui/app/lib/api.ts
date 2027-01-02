import type { HostedEngineState, EngineUpgradeIntent } from "./hosted-engine-upgrade";
import {
  mcpCatalogPath,
  type McpBucketDiscoveryRequest,
  type McpCatalogPreview,
  type McpCatalogResponse,
  type McpCatalogSnapshot,
} from "./mcp-catalog.ts";
import { getCSRFToken, purgeLegacyBrowserCredential } from "./session";
import { credentialedRequestInit, credentialedResponseLoginPath } from "./browser-request";
import type { ServiceAuthOption } from "./service-auth";
import type { RateLimitConfig } from "./rate-limit";
import type { RetryConfig } from "./retry-policy";
import { unwrapGraphQLResponse, type GraphQLResponse } from "./graphql-response";
import { mutableWorkspaceNotificationID } from "./workspace-notification";
import {
  APIRequestError,
  isAuthenticationFailure,
  normalizeAPIErrorPayload,
  type APIErrorPayload,
} from "./authorization-error";

// Track Cloud-targeted import plans and discovery sessions so apply/status/session follow-ups replay X-Fused-Registry-Target: cloud.
const cloudTargetedPlanIDs = new Set<string>();
const cloudTargetedSessionIDs = new Set<string>();

// cloudTargetHeaders returns the explicit Cloud Registry routing header only when Cloud targeting applies.
function cloudTargetHeaders(useCloud: boolean): Record<string, string> | undefined {
  // Leave headers undefined for default Registry calls so existing request options remain unchanged.
  return useCloud ? { "X-Fused-Registry-Target": "cloud" } : undefined;
}

// recordCloudDiscoverySnapshot remembers a Cloud-targeted session and any embedded import plan ID it produces.
function recordCloudDiscoverySnapshot(snapshot: DiscoverySnapshot): DiscoverySnapshot {
  // Record the session ID so subsequent polls, actions, and review summaries stay on Fused Cloud Registry.
  if (snapshot.session_id) cloudTargetedSessionIDs.add(snapshot.session_id);
  const payload = snapshot.payload as { plan?: { plan_id?: string } } | undefined;
  // Record any generated plan ID so applyImport replays the Cloud target automatically.
  if (payload?.plan?.plan_id) cloudTargetedPlanIDs.add(payload.plan.plan_id);
  return snapshot;
}

// When served as an embedded SPA from the engine, BACKEND_URL is set to ""
// (explicitly empty) in root.tsx so all API calls are relative to the engine's
// own origin. BASE is kept for external callers that reference it directly,
// but req() calls getBaseURL() lazily on every request so window.ENV is read
// AFTER React renders and injects the <script>window.ENV = {...}</script> tag.
function getBaseURL(): string {
  if (typeof window !== "undefined") {
    // env.js is loaded by the document shell before Remix starts. Reading its
    // stable value avoids relying on a client-inserted script, which browsers
    // do not execute, and keeps embedded requests on the current Engine origin.
    const runtimeWindow = window as Window & {
      __FUSED_ENV?: { BACKEND_URL?: string };
      ENV?: { BACKEND_URL?: string };
    };
    const envUrl =
      runtimeWindow.__FUSED_ENV?.BACKEND_URL ??
      runtimeWindow.ENV?.BACKEND_URL;
    if (envUrl !== undefined && envUrl !== null) return sameOriginBaseURL(envUrl);
  }
  if (typeof process !== "undefined" && process.env.BACKEND_URL != null) {
    return process.env.BACKEND_URL;
  }
  // Embedded builds are same-origin. Local development can still provide an
  // explicit BACKEND_URL through env.js or the process environment.
  return "";
}

function sameOriginBaseURL(value: string): string {
  if (value === "" || value.startsWith("/")) return value;
  const configured = new URL(value, window.location.origin);
  if (configured.origin !== window.location.origin) {
    // Host-only session and CSRF cookies cannot safely support a split-origin
    // browser UI. Deployments should reverse-proxy the Engine on this origin.
    throw new Error("Fused browser authentication requires a same-origin BACKEND_URL");
  }
  return configured.href.replace(/\/$/, "");
}
/** @deprecated prefer getBaseURL() which reads window.ENV lazily */
export const BASE = getBaseURL();

// discoveryStreamURL resolves runtime environment injection lazily and safely encodes the opaque session ID.
export function discoveryStreamURL(sessionID: string): string {
  return `${getBaseURL()}/integrations/session/${encodeURIComponent(sessionID)}/stream`;
}

/** Sends one credentialed JSON request and normalizes HTTP authentication failures. */
async function req<T>(
  path: string,
  init: RequestInit = {}
): Promise<T> {
  const base = getBaseURL();
  const res = await fetch(`${base}${path}`, credentialedRequestInit(init, getCSRFToken()));

  const data = await res.json().catch(() => ({}));

  const errorPayload = normalizeAPIErrorPayload(data);
  handleAuthenticationFailure(res.status, errorPayload);

  if (!res.ok) throw new APIRequestError(res.status, errorPayload);
  return data as T;
}

// reqWithTimeout bounds interactive mutations so a stalled Engine dependency cannot leave browser state pending forever.
async function reqWithTimeout<T>(
  path: string,
  init: RequestInit,
  timeoutMs: number,
  timeoutMessage: string
): Promise<T> {
  const controller = new AbortController();
  const timeoutID = globalThis.setTimeout(() => controller.abort(), timeoutMs);
  try {
    return await req<T>(path, { ...init, signal: controller.signal });
  } catch (error) {
    // Only this helper's deadline receives the actionable timeout message; ordinary API errors retain their server detail.
    if (controller.signal.aborted) {
      throw new Error(timeoutMessage);
    }
    throw error;
  } finally {
    globalThis.clearTimeout(timeoutID);
  }
}

// handleAuthenticationFailure normalizes JSON API auth failures through the same redirect boundary as streams.
function handleAuthenticationFailure(
  status: number,
  payload: APIErrorPayload
): void {
  if (!isAuthenticationFailure(status, payload)) return;
  purgeLegacyBrowserCredential();
  redirectCredentialedResponse(status);
}

// handleCredentialedResponse gives streaming and non-JSON requests the shared 401 redirect behavior.
export function handleCredentialedResponse(response: Response): void {
  if (response.status !== 401) return;
  purgeLegacyBrowserCredential();
  redirectCredentialedResponse(response.status);
}

// redirectCredentialedResponse performs the browser mutation only after the pure route guard admits it.
function redirectCredentialedResponse(status: number): void {
  if (typeof window === "undefined") return;
  const loginPath = credentialedResponseLoginPath(status, window.location.pathname, window.location.search);
  if (loginPath) window.location.href = loginPath;
}

// ─── Types ────────────────────────────────────────────────────────────────────

export interface Account {
  id: string;
  name: string;
  // provider is the account's public, URL-safe identifier -- the segment
  // used in a service's public URL (/integrations/<provider>/<slug>).
  provider?: string;
  email?: string;
  credit_balance?: number;
  auto_topup_enabled?: boolean;
  auto_topup_threshold?: number;
  auto_topup_bundle_id?: string;
  created_at: string;
  updated_at: string;
}

export interface ConnectBrandingInput {
  display_name: string;
  logo_url: string;
  primary_color: string;
  support_url: string;
  privacy_url: string;
}

export interface ConnectBranding extends ConnectBrandingInput {
  created_at?: string;
  updated_at?: string;
}

// ManagedAuthStatusValue mirrors managedauthclient.Status
// (internal/engine/managedauthclient/service.go), including saved opt-out
// and temporary unavailability while broker authority cannot be renewed.
export type ManagedAuthStatusValue =
  | "disabled"
  | "ready"
  | "enrollment_required"
  | "temporarily_unavailable";

export interface ManagedAuthStatus {
  status: ManagedAuthStatusValue;
  revocation_pending: boolean;
}

export interface CreditBundle {
  id: string;
  name: string;
  credits: number;
  price_usd: number;
}

export interface CreditsPricing {
  bundles: CreditBundle[];
  actions: Record<string, number>;
}

// ─── Account Settings ─────────────────────────────────────────────────────────

// ServiceLifecycle deliberately omits definition payloads and private owner metadata.
export interface ServiceLifecycle { service_id: string; name: string; delete_at: string | null; deleted_at: string | null; }

export interface Service {
  current_service_version?: string;
  service_version_id?: string;
  id: string;
  name: string;
  slug?: string;
  // Provider identity is stable regardless of who is viewing the service;
  // is_owner independently controls management actions and local URL shape.
  provider?: { name: string; handle: string } | null;
  canonical_ref?: string | null;
  description: string;
  icon_url?: string | null;
  base_url: string;
  mcp_catalog?: RegistryMcpCatalog | null;
  agent_card?: ServiceAgentCard | null;
  servers?: {
    url: string;
    description?: string;
    environment?: string;
    is_default?: boolean;
  }[];
  provider_servers?: {
    url: string;
    description?: string;
    environment?: string;
    is_default?: boolean;
  }[];
  source_id?: string;
  source_url?: string;
  import_method?: string;
  import_warnings?: ServiceImportWarning[];
  resources?: { id: string; name: string; endpointCount?: number }[];
  auth_configs: AuthConfig[];
  rate_limit?: RateLimitConfig;
  retry_config?: RetryConfig;
  default_headers?: Record<string, string>;
  is_public: boolean;
  watch_for_drift: boolean;
  is_owner: boolean;
  webhook_count?: number;
  webhooks?: WebhookObject[];
  endpoint_count?: number;
  event_extraction_path?: string;
  incoming_webhook_config?: {
    auth_type?: string;
    auth_location?: string;
    auth_key_name?: string;
    signature_header?: string;
  };
  connect_config?: {
    auth_type?: "oauth" | "oidc";
    resource_input?: {
      fields: Array<{
        name: string;
        type?: "text" | "select";
        label?: string;
        placeholder?: string;
        description?: string;
        required?: boolean;
        pattern?: string;
        options?: Array<{ value: string; label?: string }>;
      }>;
    };
  };
  webhook_slug?: string;
  created_at: string;
  updated_at: string;
}

// serviceHref builds a service's detail-page path, provider-aware: a
// service with no `provider` (the caller's own -- see the field's doc
// comment above) keeps the existing single-segment /integrations/<slug>
// URL; a foreign public service (provider set, e.g. from a searchServices
// result) gets /integrations/<provider>/<slug> instead, since slugs are
// only unique within an account. Every place that links to a service detail
// page from a list/search result should build its href through this, not
// by hand, so the two URL shapes don't drift apart.
export function serviceHref(
  obj: Pick<Service, "id" | "slug" | "provider" | "is_owner">
): string {
  const idOrSlug = obj.slug || obj.id;
  if (obj.provider && obj.is_owner === false) {
    return `/integrations/${obj.provider.handle}/${idOrSlug}`;
  }
  return `/integrations/${idOrSlug}`;
}

export interface ServiceVersion {
  id: string;
  name: string;
  is_public: boolean;
  status?: "public" | "deprecated" | string;
  base_url?: string;
  auth_configs?: AuthConfig[];
  rate_limit?: RateLimitConfig;
  retry_config?: RetryConfig;
  event_extraction_path?: string;
  incoming_webhook_config?: {
    auth_type: string;
    auth_location?: string;
    auth_key_name?: string;
    signature_header?: string;
    verification_headers?: string[];
  };
  default_headers?: Record<string, string>;
  mcp_catalog?: RegistryMcpCatalog | null;
  agent_card?: ServiceAgentCard | null;
  servers?: { url: string; description?: string }[];
  created_at: string;
  updated_at: string;
}

export interface ServiceAgentCardInterface {
  url: string;
  protocolBinding: string;
  protocolVersion: string;
  tenant?: string;
}

export interface ServiceAgentCardSkill {
  id: string;
  name: string;
  description: string;
  tags: string[];
}

export interface ServiceAgentCard {
  source_url?: string;
  source_hash: string;
  name: string;
  description: string;
  version: string;
  supportedInterfaces: ServiceAgentCardInterface[];
  defaultInputModes: string[];
  defaultOutputModes: string[];
  skills: ServiceAgentCardSkill[];
  raw_card?: Record<string, unknown>;
}

export interface RegistryMcpCatalog {
  url: string;
  protocol_version: string;
  server: { name: string; version: string; title?: string };
  supported: Record<"tools" | "prompts" | "resources" | "resource_templates", boolean>;
  tools: Array<Record<string, unknown>>;
  prompts: Array<Record<string, unknown>>;
  resources: Array<Record<string, unknown>>;
  resource_templates: Array<Record<string, unknown>>;
}

export interface ServiceImportWarning {
  id: string;
  endpoint_id?: string;
  method: string;
  path: string;
  operation_id?: string;
  reasons: string[];
  recommendation?: string;
  source?: string;
  created_at?: string;
}

export interface WebhookObject {
  id: string;
  service_id: string;
  name: string;
  description: string;
  method: string;
  request_body?: Schema;
}

export interface IntegrationObject {
  id: string;
  service_id: string;
  name: string;
  description: string;
  resource: string;
  resource_id?: string;
  version: string;
  method: string;
  path: string;
  normalized_path?: string;
  stable_key?: string;
  provider_protocol?: string;
  operation_kind?: string;
  deprecated?: boolean;
  deprecation_date?: string;
  parameters: Parameter[];
  request_content?: RequestContentContract;
  // Webhook rows share the details sidebar but retain their distinct payload field.
  request_body?: Schema;
  responses?: Record<string, ResponseContract>;
  security_requirements?: unknown[];
  pagination?: unknown;
  graphql_query?: string;
  spec_hash: string;
  created_at: string;
  updated_at: string;
  status: "active" | "drifted" | "updating";
  isWebhook?: boolean;
  // UI-only bookkeeping flag set after lazily fetching full endpoint details
  // (description/schemas) for the details sidebar; never sent by the API.
  _detailsLoaded?: boolean;
}

export interface ServiceGenerationResult {
  serviceVersions?: ServiceVersion[];
  service: Service;
  integrations: IntegrationObject[];
  source_url?: string;
  import_method?: string;
}

export interface Parameter {
  name: string;
  in: string;
  required: boolean;
  type: string;
  description: string;
  path_encoding?: string;
}

export interface DiscoveryOperationSelection {
  method: string;
  path: string;
}

export type DiscoveryState =
  | "resolve_source"
  | "fetch_spec"
  | "crawl_docs"
  | "discover_operations"
  | "awaiting_selection"
  | "extract_contract"
  | "enrich_contract"
  | "awaiting_review"
  | "plan_ready"
  | "error"
  | "cancelled";

export type DiscoveryEventType =
  | "state_changed"
  | "source_candidate"
  | "source_resolved"
  | "crawl_progress"
  | "operations_discovered"
  | "selection_required"
  | "extraction_progress"
  | "draft_ready"
  | "enrichment_proposed"
  | "review_required"
  | "plan_ready"
  | "failed"
  | "cancelled";

export interface DiscoveryDiagnostic {
  severity?: string;
  code: string;
  message: string;
}

export interface DiscoveredOperation extends DiscoveryOperationSelection {
  summary?: string;
  occurrences: number;
}

export interface DiscoveryContractReceipt {
  draft_id: string;
  draft_revision: number;
  review_hash: string;
}

export interface DiscoveryReviewListCounts {
  total: number;
  returned: number;
  omitted: number;
}

export interface DiscoveryReviewServer {
  url: string;
  description?: string;
  environment?: string;
  is_default?: boolean;
}

export interface DiscoveryReviewOAuthFlow {
  type: string;
  authorization_url?: string;
  device_authorization_url?: string;
  token_url?: string;
  refresh_url?: string;
  scopes?: string[];
  scope_counts: DiscoveryReviewListCounts;
}

export interface DiscoveryReviewAuthScheme {
  name: string;
  type: string;
  scheme?: string;
  location?: string;
  key_name?: string;
  open_id_connect_url?: string;
  pkce_required?: boolean;
  token_endpoint_auth_method?: string;
  refresh_token_required?: boolean;
  refresh_token_rotates?: boolean;
  oauth_flows?: DiscoveryReviewOAuthFlow[];
  oauth_flow_counts: DiscoveryReviewListCounts;
}

export interface DiscoveryReviewParameter {
  name: string;
  in: string;
  required: boolean;
  type?: string;
}

export interface DiscoveryReviewResponse {
  status: string;
  media_types?: string[];
  media_type_counts: DiscoveryReviewListCounts;
}

export interface DiscoveryReviewSecurityAlternative {
  anonymous: boolean;
  schemes?: Array<{
    name: string;
    scopes?: string[];
    scope_counts: DiscoveryReviewListCounts;
  }>;
  scheme_counts: DiscoveryReviewListCounts;
}

export interface DiscoveryReviewOperation {
  method: string;
  path: string;
  operation_id: string;
  summary?: string;
  parameters?: DiscoveryReviewParameter[];
  parameter_counts: DiscoveryReviewListCounts;
  request_media_types?: string[];
  request_media_type_counts: DiscoveryReviewListCounts;
  responses?: DiscoveryReviewResponse[];
  response_counts: DiscoveryReviewListCounts;
  security?: DiscoveryReviewSecurityAlternative[];
  security_alternative_counts: DiscoveryReviewListCounts;
}

export interface DiscoveryReviewSummary {
  webhooks?: DiscoveryReviewOperation[];
  webhook_counts?: DiscoveryReviewListCounts;
  schema_version: 1;
  session_id: string;
  draft_id: string;
  draft_revision: number;
  review_hash: string;
  info: { title: string; version: string };
  servers?: DiscoveryReviewServer[];
  server_counts: DiscoveryReviewListCounts;
  auth_schemes?: DiscoveryReviewAuthScheme[];
  auth_scheme_counts: DiscoveryReviewListCounts;
  operations?: DiscoveryReviewOperation[];
  operation_counts: DiscoveryReviewListCounts;
  diagnostic_count: number;
  evidence_count: number;
}

export interface DiscoveryPlanReceipt {
  plan_id: string;
  review_hash: string;
}

export interface DiscoveryEnrichmentProposal {
  id: string;
  extension: string;
  pointer: string;
  scope: string;
  value: unknown;
  dependencies: string[];
  rationale: string;
  evidence: Array<{
    source_id: string;
    content_hash: string;
    source_url: string;
    locator: string;
    fact: string;
  }>;
  confidence: string;
  requires_confirmation: boolean;
}

export interface DiscoveryPayload {
  import_plan?: SpecificationImportPlan;
  effective_workers: number;
  max_pages: number;
  max_depth: number;
  max_selections: number;
  diagnostics?: DiscoveryDiagnostic[];
  operations?: DiscoveredOperation[];
  proposals?: DiscoveryEnrichmentProposal[];
  contract?: DiscoveryContractReceipt;
  plan?: DiscoveryPlanReceipt;
  failure_code?: string;
}

export interface DiscoverySnapshot {
  version: 1;
  session_id: string;
  revision: number;
  draft_revision?: number;
  state: DiscoveryState;
  payload?: DiscoveryPayload;
}

export interface DiscoveryEventEnvelope {
  version: 1;
  session_id: string;
  revision: number;
  state: DiscoveryState;
  type: DiscoveryEventType;
  payload?: DiscoveryPayload;
}

export interface DiscoveryStartRequest {
  target_type?: "endpoints" | "webhooks";
  destination_version?: string;
  expected_target?: SpecificationImportTarget;
  create_only?: boolean;
  is_public?: boolean;
  registry_target?: "local" | "cloud";
  name: string;
  slug: string;
  version?: string;
  source_url: string;
  source_mode: "auto" | "spec" | "docs";
  requested_workers: number;
  crawl: { max_pages: number; max_depth: number };
}

export type DiscoveryActionRequest =
  | {
    version: 1;
    session_id: string;
    expected_revision: number;
    action: "select_operations";
    payload: { operations: DiscoveryOperationSelection[] };
  }
  | {
    version: 1;
    session_id: string;
    expected_revision: number;
    draft_revision: number;
    action: "accept_enrichment" | "reject_enrichment";
    payload: { proposal_ids: string[] };
  }
  | {
    version: 1;
    session_id: string;
    expected_revision: number;
    draft_revision: number;
    action: "update_overlay";
    payload: { overlay: Record<string, unknown> };
  }
  | {
    version: 1;
    session_id: string;
    expected_revision: number;
    draft_revision: number;
    action: "request_plan";
  }
  | {
    version: 1;
    session_id: string;
    expected_revision: number;
    draft_revision?: number;
    action: "cancel";
  };

export interface WebhookIdentifier {
  name: string;
  method: string;
}

export interface SpecificationImportDiagnostic {
  severity: string;
  code: string;
  message: string;
  pointer?: string;
  disposition?: string;
  correction?: { rule: string; version: string; before_hash: string; after_hash: string };
}

export type ImportRepairMode = "safe" | "report_only";

export interface SpecificationImportPreviewItem {
  kind: string;
  name: string;
  detail?: string;
  description?: string;
  tags?: string[];
}

export interface SpecificationImportPreview {
  title?: string;
  description?: string;
  endpoint_url?: string;
  protocol?: string;
  input_modes?: string[];
  output_modes?: string[];
  counts?: Record<string, number>;
  items?: SpecificationImportPreviewItem[];
  total_items: number;
}

export interface SpecificationImportPlan {
  repair_mode?: ImportRepairMode;
  plan_id: string;
  source_hash: string;
  review_hash: string;
  service_id?: string;
  slug?: string;
  name: string;
  is_new_service: boolean;
  target_version: string;
  action: "create_service" | "update_version" | "create_version";
  target_type?: string;
  destination_version?: string;
  webhook_draft?: { source_content: string };
  expected_target?: SpecificationImportTarget;
  usage?: { workspaces: unknown[] };
  diagnostics?: SpecificationImportDiagnostic[];
  preview?: SpecificationImportPreview;
  diff: {
    added: number;
    changed: number;
    removed: number;
    changed_names?: string[];
    removed_names?: string[];
    settings_changed?: boolean;
  };
}

export interface SpecificationImportTarget {
  service_id: string;
  service_version_id: string;
  revision: number;
}

export interface SpecImportDiscoveryAuth {
  bucket?: string;
  secret: string;
  service_id?: string;
  header?: string;
}

export interface ServiceWebhookEditorSource extends SpecificationImportTarget {
  source_content: string;
}

export interface SpecificationImportStatus {
  status: string;
  operation_id: string;
  phase: string;
  commit_state: string;
  service_id?: string;
  service_version_id?: string;
  version?: string;
  revision?: number;
  code?: string;
  recovery?: string;
  guidance?: string;
}

export interface SpecificationImportApplyResult {
  status: "applied";
  plan_id: string;
  service_id: string;
  service_version_id: string;
  slug?: string;
  is_new_service: boolean;
  action: SpecificationImportPlan["action"];
  version: string;
  revision: number;
}

export interface Schema {
  type: string;
  properties?: Record<string, Schema>;
  required?: string[];
  example?: unknown;
  format?: string;
}

export interface SchemaContract {
  raw?: Schema;
  projection?: Schema;
}

export interface RequestContentContract {
  default_media_type?: string;
  representations?: Array<{
    media_type?: string;
    serialization?: string;
    schema?: SchemaContract;
    item_schema?: SchemaContract;
  }>;
}

export interface ResponseContract {
  description?: string;
  representations?: Array<{
    media_type?: string;
    schema?: SchemaContract;
    item_schema?: SchemaContract;
    sse?: unknown;
  }>;
}

export interface AuthConfig {
  name?: string;
  type: string;
  scheme?: string;
  basic_password_mode?: string;
  location?: string;
  key_name?: string;
  open_id_connect_url?: string;
  oauth2_metadata_url?: string;
  deprecated?: boolean;
  oauth2_flows?: Partial<Record<OAuth2FlowName, OAuth2FlowContract>>;
  pkce_required?: boolean;
  scopes_delimiter?: string;
  token_endpoint_auth_method?: 'client_secret_basic' | 'client_secret_post';
  oauth_token_placement?: { location: 'header'; name: string; format: 'raw' | 'bearer' };
  token_request_media_type?: string;
  extra_auth_params?: Record<string, string>;
  extra_token_params?: Record<string, string>;
  refresh_token_rotates?: boolean;
  strategy?: Record<string, unknown>;
  policy_provenance?: Record<string, unknown>;
}

export type OAuth2FlowName =
  | "implicit"
  | "password"
  | "clientCredentials"
  | "authorizationCode"
  | "deviceAuthorization";

export interface OAuth2FlowContract {
  authorization_url?: string;
  device_authorization_url?: string;
  token_url?: string;
  refresh_url?: string;
  scopes: Record<string, string>;
}

export interface DriftSnapshot {
  id: string;
  source_id: string;
  integration_object_id: string;
  previous_hash: string;
  current_hash: string;
  diff: DriftChange[];
  detected_at: string;
  status: "pending" | "applied" | "dismissed";
}

export interface DriftChange {
  field: string;
  old_value: unknown;
  new_value: unknown;
  severity: "breaking" | "non-breaking";
  description: string;
}

// WorkspaceNotification is one item from the Engine's workspaceNotifications
// GraphQL query (internal/engine/api/connect_graphql.go's
// workspaceNotificationGraphQLType) -- the merged inbox of Engine-local
// workspace_*/registry_* notifications (source: "engine") and live provider
// drift snapshots (source: "registry"). See the fused-notifications CLI
// skill and plans/plan-service-changelog.md's "## Phase 3"/"## Phase 4" for
// the full type/severity/dedupe semantics this mirrors.
export interface WorkspaceNotification {
  id: string;
  source: "engine" | "registry";
  type: string;
  severity: "breaking" | "non-breaking";
  status: "pending" | "acknowledged" | "dismissed";
  service_id?: string;
  version?: string;
  config_key?: string;
  message: string;
  integration_object_id?: string;
  webhook_object_id?: string;
  detected_at?: string;
  diff?: DriftChange[];
}

export interface WorkspaceNotificationInbox {
  items: WorkspaceNotification[];
  warnings: string[];
  // total_count/pending_count are always populated (paginated or not) --
  // see the backend's workspaceNotificationInbox doc comment. total_count
  // reflects whatever filter is active (all unresolved, or pending-only
  // when unreadOnly is passed), so it's the right number to drive a
  // numbered-page control off of.
  total_count: number;
  pending_count: number;
}

// NotificationServiceRef is the minimal shape notification rows need to
// render a real title and a working link instead of a raw service_id UUID
// -- resolved through the Registry's existing batched service lookup rather
// than adding a second backend query just for notification labels.
export interface NotificationServiceRef {
  id: string;
  name: string;
  slug?: string;
}

export interface PaginatedResponse<T> {
  data: T[];
  total: number;
  page: number;
  limit: number;
  total_pages: number;
}

// ─── API methods ──────────────────────────────────────────────────────────────

// ActivatedService mirrors Engine GraphQL workspaceServices. The singular
// version tuple is the latest enabled version used for service-level display;
// enabled_versions is the authoritative set of exact runnable versions.
export interface ActivatedService {
  id: string;
  service_id: string;
  service_version_id: string;
  /** Latest non-deprecated enabled version, not the service's only version. */
  version: string;
  /** Cached at add-time for offline resilience (Engine can list without Registry). */
  service_name: string;
  service_slug: string;
  /** Bare Registry slug used with provider identity to build a detail URL. */
  registry_slug?: string;
  /** Registry-owned card metadata is optional when the Registry is unavailable. */
  description?: string;
  icon_url?: string | null;
  base_url?: string;
  endpoint_count?: number;
  webhook_count?: number;
  provider?: { name: string; handle: string } | null;
  canonical_ref?: string | null;
  registry_source?: "local" | "cloud" | null;
  is_owner?: boolean | null;
  is_public?: boolean | null;
  enabled_versions?: Array<{
    id?: string;
    service_version_id?: string;
    version: string;
    status?: string;
    created_at?: string;
    enabled_at?: string;
  }>;
  auth_options?: ServiceAuthOption[];
  added_by: string;
  created_at: string;
}

/** Records one consumer (SDK, MCP, Unified App, or relay) that received a webhook event and when. */
export interface WebhookConsumptionEntry {
  consumer_kind: string;
  consumer_name?: string;
  app_family_id?: string;
  app_id?: string;
  app_version?: string;
  receiver_name?: string;
  consumed_at: string;
}

export interface WebhookEventEntry {
  registration_id?: string;
  service_version_id?: string;
  trace_id?: string;
  span_id?: string;
  execution_status?: string;
  failure_category?: string;
  failure_code?: string;
  attempt_count?: number;
  ended_at?: string;
  recorded_at?: string;
  id: string;
  account_id: string;
  service_id: string;
  msg_id: string;
  event_name: string;
  status: string;
  delivery_status: string;
  verification_status: string;
  latency_ms: number;
  retry_count: number;
  credits_consumed: number;
  sdk_record_id?: string;
  error_reason: string;
  payload_size: number;
  created_at: string;
  consumptions?: WebhookConsumptionEntry[];
}

// Private bodies are retrieved only after an explicit, independently authorized reveal.
export interface PrivateWebhookDiagnostics {
  body: string;
  encoding: "utf-8" | "base64";
  content_type: string;
  method: string;
  original_bytes: number;
  captured_bytes: number;
  truncated: boolean;
}

export interface WebhookAnalyticsSummary {
  total_ingested: number;
  total_delivered: number;
  total_rejected: number;
  total_failed: number;
}

// UnifiedExecutionStep describes orchestration outcomes without exposing mapped or provider data.
export interface UnifiedExecutionStep {
  target: string;
  operation?: string;
  kind?: "operation" | "bridge" | "unified_app";
  phase: "forward" | "rollback";
  status: "success" | "error" | "skipped";
  error_code?: string;
}

export interface EngineExecutionEventEntry {
  id: string;
  execution_kind?: "physical" | "unified";
  parent_execution_id?: string;
  unified_target?: string;
  execution_phase?: "forward" | "rollback";
  unified_steps?: UnifiedExecutionStep[];
  trace_id?: string;
  span_id?: string;
  app_family_id?: string;
  app_id?: string;
  app_version?: string;
  app_kind?: "sdk" | "mcp" | "unified_app" | "webhook";
  transport: "sdk" | "mcp" | "rest" | "webhook";
  provider_protocol?: "rest" | "graphql";
  direction: "inbound" | "outbound";
  service_id: string;
  service_version_id: string;
  service_name?: string;
  service_slug?: string;
  service_version?: string;
  operation_id?: string;
  webhook_id?: string;
  operation: string;
  event_name?: string;
  http_method?: string;
  request_path?: string;
  environment: string;
  environment_source?: string;
  provider_host?: string;
  provider_http_status?: number;
  provider_status_class?: string;
  status: "success" | "failed";
  failure_reason?: string;
  failure_category?: string;
  failure_code?: string;
  latency_ms: number;
  provider_latency_ms?: number;
  attempt_count: number;
  auth_scheme_names?: string[];
  auth_scheme_types?: string[];
  auth_scheme_count: number;
  auth_selection_outcome?: string;
  pagination_type?: string;
  pagination_page_count: number;
  pagination_item_count: number;
  pagination_byte_count: number;
  pagination_stop_reason?: string;
  rate_limit_decision?: string;
  rate_limit_policy_count: number;
  rate_limit_scope_kinds?: string[];
  rate_limit_units?: string[];
  // Totals stay strings because GraphQL Int cannot safely represent int64
  // counters without narrowing them to 32 bits.
  rate_limit_unit_totals?: string[];
  rate_limit_retry_outcome?: string;
  rate_limit_header_outcome?: string;
  request_bytes: number;
  response_bytes: number;
  verification_status?: string;
  delivery_status?: string;
  idempotency_replayed: boolean;
  started_at: string;
  ended_at: string;
  timings: Array<{ name: string; duration_ms: number }>;
}

const engineExecutionEventSelection = `
  id
  execution_kind
  parent_execution_id
  unified_target
  execution_phase
  unified_steps { target operation kind phase status error_code }
  trace_id
  span_id
  app_family_id
  app_id
  app_version
  app_kind
  transport
  provider_protocol
  direction
  service_id
  service_version_id
  service_name
  service_slug
  service_version
  operation_id
  webhook_id
  operation
  event_name
  http_method
  request_path
  environment
  environment_source
  provider_host
  provider_http_status
  provider_status_class
  status
  failure_reason
  failure_category
  failure_code
  latency_ms
  provider_latency_ms
  attempt_count
  auth_scheme_names
  auth_scheme_types
  auth_scheme_count
  auth_selection_outcome
  pagination_type
  pagination_page_count
  pagination_item_count
  pagination_byte_count
  pagination_stop_reason
  rate_limit_decision
  rate_limit_policy_count
  rate_limit_scope_kinds
  rate_limit_units
  rate_limit_unit_totals
  rate_limit_retry_outcome
  rate_limit_header_outcome
  request_bytes
  response_bytes
  verification_status
  delivery_status
  idempotency_replayed
  started_at
  ended_at
  timings { name duration_ms }
`;

export interface EngineExecutionAnalyticsSummary {
  total_calls: number;
  successful_calls: number;
  failed_calls: number;
  average_latency_ms: number;
  median_latency_ms: number;
  p95_latency_ms: number;
}

export interface EngineExecutionBreakdown {
  key: string;
  label: string;
  total_calls: number;
  failed_calls: number;
  inbound_calls: number;
  p95_latency_ms: number;
}

export interface AppExecutionAnalytics extends EngineExecutionAnalyticsSummary {
  by_service: EngineExecutionBreakdown[];
}

export interface PublicServiceInsights {
  source: "fused_engines_aggregate";
  generated_at: string;
  data_through?: string;
  partial_data: boolean;
  total_calls: number;
  successful_calls: number;
  failed_calls: number;
  p50_latency_ms: number;
  p95_latency_ms: number;
  time_series: PublicServiceInsightPoint[];
  top_operations: PublicServiceInsightPoint[];
  version_breakdown: PublicServiceInsightPoint[];
  transport_breakdown: PublicServiceInsightPoint[];
}

export interface PublicServiceInsightPoint {
  key: string;
  label: string;
  total_calls: number;
  failed_calls: number;
  p50_latency_ms: number;
  p95_latency_ms: number;
}

export interface ServiceConsumerEntry {
  id: string;
  name: string;
  version?: string;
  kind: "sdk" | "mcp" | "unified_app";
  active: boolean;
  service_version_id: string;
  select_all: boolean;
  operation_count: number;
  webhook_count: number;
  created_at: string;
}

export interface Bucket {
  id: string;
  workspace_id?: string;
  name: string;
  is_default: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface BucketSummary extends Bucket {
  secret_count: number;
  value_count: number;
  connected_user_count: number;
}

export interface BucketConnectSummary {
  bucket_id: string;
  application_credential_count: number;
  connected_user_count: number;
}

export interface GraphQLPage<T> {
  items: T[];
  total: number;
}

export interface BucketServiceSummary {
  service_id: string;
  service_name: string;
  service_slug?: string | null;
  secret_count: number;
  value_count: number;
  application_credential_count: number;
  connected_user_count: number;
}

export interface AuthConnection {
  id: string;
  bucket_id: string;
  service_id: string;
  end_user_ref: string;
  auth_type: string;
  auth_name?: string;
  token_type: string;
  scopes: string[];
  scope_source: string;
  issuer?: string;
  subject?: string;
  expires_at?: string;
  refresh_token_expires_at?: string;
  last_used_at?: string;
  refresh_state: string;
  last_failure_code?: string;
  last_failure_at?: string;
  last_failure_trace_id?: string;
  created_at?: string;
  updated_at?: string;
}

export interface ConnectionResource {
  id: string;
  connection_id: string;
  service_id: string;
  provider_resource_id: string;
  resource_type: string;
  display_name: string;
  base_url: string;
  scopes: string[];
  is_default: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface SecretMeta {
  exportable?: boolean;
  service_name?: string | null;
  service_slug?: string | null; id: string;
  workspace_id?: string;
  bucket_id: string;
  service_id: string;
  key_name: string;
  key_names?: string[];
  credential_type: string;
  last_used_at?: string;
  expires_at?: string;
  created_at?: string;
  updated_at?: string;
}

export interface BucketValue {
  id: string;
  workspace_id?: string;
  bucket_id: string;
  service_id: string;
  key_name: string;
  location: string;
  value: string;
  created_at?: string;
  updated_at?: string;
}

/** One OAuth consent belonging to the signed-in person, projected by the Engine. */
export interface OAuthConnectedApp {
  client_id: string;
  client_name: string;
  scope: string[];
  granted_at: string;
}

export const api = {
  mcpCatalog: {
    /** Reads the saved bucket-scoped (or baseline) MCP snapshot and list of synced buckets without contacting upstream. */
    get: (
      serviceID: string,
      versionID: string,
      bucketOrSignal?: string | AbortSignal,
      maybeSignal?: AbortSignal,
    ) => {
      // Support both get(serviceID, versionID, signal) and get(serviceID, versionID, bucket, signal) call shapes.
      const bucket = typeof bucketOrSignal === "string" ? bucketOrSignal : undefined;
      const signal = typeof bucketOrSignal === "string" ? maybeSignal : bucketOrSignal;
      return req<McpCatalogResponse>(mcpCatalogPath(serviceID, versionID, bucket), { signal });
    },
    /** Produces a bounded, server-owned preview for a specific credential bucket using secret or OAuth connection auth. */
    discover: (
      serviceID: string,
      versionID: string,
      input: McpBucketDiscoveryRequest,
      signal?: AbortSignal,
    ) =>
      req<McpCatalogPreview>(`${mcpCatalogPath(serviceID, versionID)}/discover`, {
        method: "POST",
        body: JSON.stringify(input),
        signal,
      }),
    /** Atomically promotes a reviewed bucket-scoped MCP catalog draft for the target bucket. */
    apply: (
      serviceID: string,
      versionID: string,
      bucket: string,
      draftID: string,
      signal?: AbortSignal,
    ) =>
      req<McpCatalogSnapshot>(`${mcpCatalogPath(serviceID, versionID)}/apply`, {
        method: "POST",
        body: JSON.stringify({ bucket, draft_id: draftID }),
        signal,
      }),
  },
  connectedApps: {
    // The authenticated Engine actor determines whose consents are returned.
    list: () => req<{ connected_apps: OAuthConnectedApp[] }>("/oauth/connected-apps"),
    // Disconnect only the selected client through the normal session and CSRF boundary.
    revoke: (clientID: string) => req<void>(`/oauth/connected-apps/${encodeURIComponent(clientID)}`, { method: "DELETE" }),
  },
  auth: {
    session: () => req<{ authenticated: boolean; subject_kind?: string }>("/auth/session"),
    startManaged: () => req<{
      transaction_id: string;
      poll_token: string;
      verification_url: string;
      expires_at: string;
    }>("/auth/managed/start", { method: "POST", body: "{}" }),
    pollManaged: (transactionId: string, pollToken: string, signal?: AbortSignal) =>
      req<{ status: "pending" | "authenticated"; expires_at?: string }>("/auth/managed/poll", {
        method: "POST",
        signal,
        body: JSON.stringify({ transaction_id: transactionId, poll_token: pollToken }),
      }),
    // Any active Engine API credential can establish a short-lived browser
    // session for the same subject; the source credential is never persisted
    // by the browser.
    exchangeAPIKey: (apiKey: string) =>
      req<{ status: "authenticated" }>("/auth/api-key/exchange", {
        method: "POST",
        body: JSON.stringify({ license_key: apiKey }),
      }),
    approveCLI: (transactionId: string, browserToken: string) =>
      req<void>("/auth/cli/approve", {
        method: "POST",
        body: JSON.stringify({ transaction_id: transactionId, token: browserToken }),
      }),
    logout: () => req<{ logout_url?: string }>("/auth/logout", { method: "POST", body: "{}" }),
  },

  hostedEngine: {
    // state reads account-scoped deployment progress with a bounded reconnect deadline.
    state: () => reqWithTimeout<HostedEngineState>("/account/engine", {}, 10000, "Engine is reconnecting."),
    // access returns the serving binary version and local account-management permission.
    access: () => reqWithTimeout<{ can_manage: boolean; running_version: string }>("/account/engine/access", {}, 10000, "Engine is reconnecting."),
    // upgrade retains request identity across an uncertain network response without sending credentials or deployment IDs.
    upgrade: (intent: EngineUpgradeIntent) => reqWithTimeout<HostedEngineState>("/account/engine/upgrade", {
      method: "POST", headers: { "Idempotency-Key": intent.id },
      body: JSON.stringify({ expected_generation: intent.expected_generation, target_image: intent.target_image }),
    }, 20000, "The update response was interrupted. Retry the same update after reconnecting."),
  },

  billing: {
    // state reads canonical Registry state through the authenticated Engine proxy.
    state: () => req<BillingState>("/account/billing"),
    // access uses Engine's existing workspace grant, including while billing recovery is needed.
    access: () => req<{ can_manage: boolean }>("/account/billing/access"),
    // sync asks Registry to verify changes made at the payment provider before refreshing the UI.
    sync: () => req<{ status: string }>("/account/billing/sync", { method: "POST", body: "{}" }),
    // link carries intent only; Engine supplies the account license and Registry resolves the return destination.
    link: (action: "subscribe" | "manage" | "cancel", plan: string | undefined, requestID: string) => req<{ url: string }>("/account/billing/link", {
      method: "POST", headers: { "Idempotency-Key": requestID }, body: JSON.stringify({ action, plan, return_to: "engine" }),
    }),
  },

  // Account
  getAccount: () => req<Account>("/account"),
  updateEmail: (email: string) =>
    req<{ status: string }>("/account", {
      method: "PUT",
      body: JSON.stringify({ email }),
    }),
  regenerateApiKey: () =>
    req<{ account_id: string; api_key: string; message: string }>(
      "/account/regenerate-key",
      { method: "POST" }
    ),
  updateAutoTopup: (enabled: boolean, threshold: number, bundleId: string) =>
    req<{ status: string }>("/account/auto-topup", {
      method: "PUT",
      body: JSON.stringify({ enabled, threshold, bundle_id: bundleId }),
    }),

  connectBranding: {
    // get loads the Engine-owned appearance used by hosted connection pages.
    get: () => req<ConnectBranding>("/workspace/connect-branding"),
    // update sends only editable branding fields and lets Engine authorization enforce workspace.update.
    update: (input: ConnectBrandingInput) =>
      req<ConnectBranding>("/workspace/connect-branding", {
        method: "PUT",
        body: JSON.stringify(input),
      }),
  },

  credits: {
    getPricing: () => req<CreditsPricing>("/credits/pricing"),
  },

  managedAuth: {
    // get reports this installation's current enrollment state with the
    // Fused-hosted managed-auth broker: "ready", "enrollment_required", or
    // "temporarily_unavailable" (internal/engine/managedauthclient).
    get: () => req<ManagedAuthStatus>("/workspace/managed-auth"),
    // enable is the one explicit opt-in action; it blocks for one enrollment
    // round trip rather than returning "pending" and requiring a poll.
    enable: () =>
      req<ManagedAuthStatus>("/workspace/managed-auth", { method: "PUT" }),
    // Disable persists opt-out while the Engine retries any outstanding broker revocation.
    disable: () => req<ManagedAuthStatus>("/workspace/managed-auth", { method: "DELETE" }),
  },

  // GraphQL freshness uses the shared credentialed transport without permitting a different method or body.
  graphql: <T>(query: string, variables?: Record<string, unknown>, options?: Pick<RequestInit, "headers" | "cache" | "signal">) =>
    req<GraphQLResponse<T>>(
      "/graphql",
      {
        ...options,
        method: "POST",
        body: JSON.stringify({ query, variables }),
      }
    ).then(unwrapGraphQLResponse),

  // mcpGraphql hits the Engine's own MCP GraphQL schema (list/deploy/kill/
  // reactivate/delete + analytics -- internal/engine/api/mcp_graphql.go),
  // a separate endpoint from api.graphql above, which is a pure Registry
  // forward-proxy with no MCP-aware resolvers of its own.
  // Optional cancellation lets page navigation and deadlines stop obsolete Engine requests.
  mcpGraphql: <T>(query: string, variables?: Record<string, unknown>, options?: Pick<RequestInit, "signal">) =>
    req<GraphQLResponse<T>>("/engine/graphql", {
      ...options,
      method: "POST",
      body: JSON.stringify({ query, variables }),
    }).then(unwrapGraphQLResponse),

  appConfig: {
    // Read the authoritative serving pointer before offering an explicit traffic switch.
    traffic: (appID: string) => req<{ app_family_id: string; active_app_id: string }>(`/apps/${encodeURIComponent(appID)}/traffic`),
    // Compare against the reviewed pointer so another deployment cannot be silently overwritten.
    promote: (appID: string, expected: string) => req<{ app_family_id: string; active_app_id: string }>(`/apps/${encodeURIComponent(appID)}/promote`, { method: "POST", body: JSON.stringify({ expected_active_app_id: expected }) }),
    // plan validates a strict fused/v1 App config without changing active state.
    plan: <T>(kind: "unified-app", input: {
      config_key?: string;
      config: {
        apiVersion: "fused/v1";
        kind: "unified_app";
        name: string;
        version: string;
        description?: string;
        source?: string;
        owner_team?: string;
      };
    }) => req<T>(`/${kind}-config/plan`, { method: "POST", body: JSON.stringify(input) }),
    // apply activates the exact reviewed plan revision and Engine-computed source hash.
    apply: <T>(kind: "unified-app", input: { plan_id: string; plan_revision: number; source_hash: string }) =>
      req<T>(`/${kind}-config/apply`, { method: "POST", body: JSON.stringify(input) }),
  },

  integrations: {
    // Read fresh deadline authority independently from cached service details.
    lifecycle: (id: string) => req<ServiceLifecycle>(`/integrations/${encodeURIComponent(id)}/lifecycle`),
    // Undefined is an explicit schedule cancellation, never a request to delete now.
    scheduleDeletion: (id: string, deleteAt?: string) => req<void>(`/integrations/${encodeURIComponent(id)}/lifecycle`, { method: deleteAt ? "PUT" : "DELETE", ...(deleteAt ? { body: JSON.stringify({ delete_at: deleteAt }) } : {}) }),
    // Delete every Registry version while keeping workspace removal a separate API.
    deleteFromRegistry: (id: string) => req<void>(`/integrations/${encodeURIComponent(id)}`, { method: "DELETE" }),
    // Owner-only display edits share the CLI endpoint and cannot change service identity.
    updateDetails: (id: string, details: { name: string; description: string }) =>
      req<void>(`/integrations/${encodeURIComponent(id)}/details`, { method: "PATCH", body: JSON.stringify(details) }),
    // Builder and uploaded-source reviews share Registry's authoritative parser and receipt.
    planImport: async (input: {
      repair_mode?: ImportRepairMode;
      name: string;
      slug?: string;
      version?: string;
      is_public?: boolean;
      registry_target?: "local" | "cloud";
      source_url?: string;
      source_content?: string;
      target_type?: "endpoints" | "webhooks" | "mcp" | "agent";
      create_only?: boolean;
      destination_version?: string;
      expected_target?: SpecificationImportTarget;
      include_webhook_draft?: boolean;
      skip_discovery?: boolean;
      discovery_auth?: SpecImportDiscoveryAuth;
    }) => {
      const { registry_target, ...bodyInput } = input;
      // Attach explicit Cloud target header only when the caller opted into publishing to Fused Cloud Registry.
      const headers = cloudTargetHeaders(registry_target === "cloud");
      const plan = await req<SpecificationImportPlan>("/integrations/import/plan", { method: "POST", headers, body: JSON.stringify(bodyInput) });
      // Remember Cloud-targeted plan IDs so applyImport and importStatus replay the Cloud target header.
      if (registry_target === "cloud" && plan.plan_id) cloudTargetedPlanIDs.add(plan.plan_id);
      // An older server must explicitly acknowledge report-only before the UI offers Apply.
      if (input.repair_mode === "report_only" && plan.repair_mode !== "report_only") throw new Error("The Registry did not acknowledge report-only mode. Upgrade the Registry and review again.");
      return plan;
    },

    // Only the reviewed source may cross the existing import mutation boundary.
    applyImport: (planId: string, reviewHash: string) =>
      req<SpecificationImportApplyResult>("/integrations/import/apply", {
        method: "POST",
        headers: cloudTargetHeaders(cloudTargetedPlanIDs.has(planId)),
        body: JSON.stringify({ plan_id: planId, review_hash: reviewHash }),
      }),

    // An interrupted apply is resolved from its durable ledger before offering a retry.
    importStatus: (operationID: string) =>
      req<SpecificationImportStatus>(`/integrations/import/operations/${encodeURIComponent(operationID)}`, {
        headers: cloudTargetHeaders(cloudTargetedPlanIDs.has(operationID)),
      }),

    // startDiscovery creates the authoritative revision-one session snapshot.
    startDiscovery: (input: DiscoveryStartRequest) => {
      const { registry_target, ...bodyInput } = input;
      return req<DiscoverySnapshot>("/integrations/start", {
        method: "POST",
        headers: cloudTargetHeaders(registry_target === "cloud"),
        body: JSON.stringify(bodyInput),
      }).then((snapshot) =>
        // Remember Cloud-targeted discovery sessions so subsequent session polls, actions, and apply replay Cloud routing.
        registry_target === "cloud" ? recordCloudDiscoverySnapshot(snapshot) : snapshot
      );
    },

    // actOnDiscovery submits one strict, optimistic-concurrency-bound session decision.
    actOnDiscovery: async (sessionId: string, input: DiscoveryActionRequest) => {
      const useCloud = cloudTargetedSessionIDs.has(sessionId);
      const snapshot = await req<DiscoverySnapshot>(`/integrations/session/${sessionId}/actions`, {
        method: "POST",
        headers: cloudTargetHeaders(useCloud),
        body: JSON.stringify(input),
      });
      // Capture any plan ID emitted when a Cloud-targeted discovery session reaches review.
      return useCloud ? recordCloudDiscoverySnapshot(snapshot) : snapshot;
    },

    // getActiveDiscoverySessions lists only resumable version-one snapshots.
    getActiveDiscoverySessions: () => req<DiscoverySnapshot[]>("/integrations/sessions/active"),

    // getDiscoverySession reloads the authoritative snapshot after reconnects and conflicts.
    getDiscoverySession: async (sessionId: string) => {
      const useCloud = cloudTargetedSessionIDs.has(sessionId);
      const snapshot = await req<DiscoverySnapshot>(`/integrations/session/${sessionId}`, {
        headers: cloudTargetHeaders(useCloud),
      });
      // Keep Cloud plan IDs synchronized when reloading a Cloud-targeted session snapshot.
      return useCloud ? recordCloudDiscoverySnapshot(snapshot) : snapshot;
    },

    // getDiscoveryReviewSummary reads only the bounded structure bound to the exact public draft receipt.
    getDiscoveryReviewSummary: (sessionId: string, receipt: DiscoveryContractReceipt) => {
      const query = new URLSearchParams({
        draft_id: receipt.draft_id,
        draft_revision: String(receipt.draft_revision),
        review_hash: receipt.review_hash,
      });
      return req<DiscoveryReviewSummary>(`/integrations/session/${encodeURIComponent(sessionId)}/review-summary?${query.toString()}`, {
        headers: cloudTargetHeaders(cloudTargetedSessionIDs.has(sessionId)),
      });
    },

    updateDriftWatch: (id: string, watch: boolean) =>
      req<{ status: string }>(`/integrations/${id}/drift-watch`, {
        method: "PUT",
        body: JSON.stringify({ watch_for_drift: watch }),
      }),
    // rotateWebhookSlug / generateAccountWebhook / updateAccountWebhookSecret
    // were removed: webhooks are Engine-owned now (engine_owned_webhooks_plan.md,
    // Task 7 dropped account_webhooks and these Registry routes entirely).
    // Equivalent read-only visibility lives on Engine GraphQL; secrets are set via the CLI
    // (`fused-cli connect`), which is write-only by design.

    createLead: (lead: {
      name: string;
      email: string;
      role: string;
      language: string;
      reason: string;
    }) =>
      req<{ status: string }>("/leads", {
        method: "POST",
        body: JSON.stringify(lead),
      }),

    updatePublic: (id: string, isPublic: boolean) =>
      req<void>(`/integrations/${id}/public`, {
        method: "PUT",
        body: JSON.stringify({ is_public: isPublic }),
      }),

    // updateVersionPublic is updatePublic's per-version sibling: it sets
    // is_public on just one version, independent of the service's own
    // visibility (owner only, enforced server-side).
    updateVersionPublic: (id: string, version: string, isPublic: boolean) =>
      req<void>(`/integrations/${id}/versions/${encodeURIComponent(version)}/public`, {
        method: "PUT",
        body: JSON.stringify({ is_public: isPublic }),
      }),

    clearImportWarnings: (id: string) =>
      req<void>(`/integrations/${id}/import-warnings`, { method: "DELETE" }),

    dismissDrift: (id: string, driftId: string) =>
      req(`/integrations/${id}/drift/${driftId}/dismiss`, {
        method: "POST",
        body: "{}",
      }),
  },

  sdks: {
    // deactivate permanently stops an immutable Fused App version on Engine.
    deactivate: (appId: string) => req<void>(`/apps/${appId}/`, { method: "DELETE" }),
    // archiveFamily releases a versionless app name while retaining its historical identity.
    archiveFamily: (appFamilyId: string) => req<void>(`/app-families/${appFamilyId}`, { method: "DELETE" }),
  },

  // The hosted Connect runtime API was removed with its obsolete browser
  // routes. Engine-owned app connection configuration is exposed separately.

  // S2: Workspace membership — Engine-local (not proxied to the Registry).
  // The Engine owns which services are in a workspace; the Registry owns the
  // service definitions themselves.
  workspace: {
    // Refresh only the reviewed immutable version through Engine's authenticated contract admission path.
    refreshServiceContract: (serviceId: string, serviceVersionId: string) =>
      reqWithTimeout<{ status: string }>(
        `/workspace/services/${encodeURIComponent(serviceId)}/versions/${encodeURIComponent(serviceVersionId)}/refresh`,
        { method: "POST" },
        60_000,
        "Refreshing the service contract timed out. Review and compile again to check its current state."
      ),
    // addService bounds the complete activation while retaining an exact Registry version when the caller has one.
    addService: (
      serviceId: string,
      serviceName: string,
      versionTag: string,
      serviceVersionId?: string
    ) =>
      reqWithTimeout<{ status: string }>(
        "/workspace/services",
        {
          method: "POST",
          body: JSON.stringify({
            service_id: serviceId,
            service_name: serviceName,
            version_tag: versionTag,
            service_version_id: serviceVersionId,
          }),
        },
        50_000,
        "Adding the service timed out. Check whether it is already in the workspace before retrying."
      ),

    removeService: (serviceId: string) =>
      req<void>(`/workspace/services/${serviceId}`, { method: "DELETE" }),

    // getServices returns service membership plus every exact enabled version.
    getServices: () =>
      api
        .mcpGraphql<{ workspaceServices: ActivatedService[] }>(
          `query {
            workspaceServices {
              id
              service_id
              service_version_id
              version
              service_name
              service_slug
              registry_slug
              description
              icon_url
              base_url
              endpoint_count
              webhook_count
              provider { name handle }
              canonical_ref
              registry_source
              is_owner
              is_public
              added_by
              created_at
              enabled_versions { id service_version_id version status created_at enabled_at }
              auth_options { id label auth_type credential_type key_name key_prefix required_fields supports_connected_users }
            }
          }`
        )
        .then(({ workspaceServices }) => workspaceServices),

    // getServicesPage pages the same exact-version membership projection.
    // Search is separate from exact names so partial text does not alter reference resolution.
    getServicesPage: (limit: number, offset: number, names?: string[], q?: string, hasWebhooks?: boolean) =>
      api
        .mcpGraphql<{ workspaceServicePage: { total: number; page: number; limit: number; data: ActivatedService[] } }>(
          `query WorkspaceServicePage($limit: Int, $offset: Int, $names: [String], $q: String, $hasWebhooks: Boolean) {
            workspaceServicePage(limit: $limit, offset: $offset, names: $names, q: $q, has_webhooks: $hasWebhooks) {
              total page limit data {
                id
                service_id
                service_version_id
                version
                service_name
                service_slug
                registry_slug
                description
                icon_url
                base_url
                endpoint_count
                webhook_count
                provider { name handle }
                canonical_ref
                registry_source
                is_owner
                is_public
                added_by
                created_at
                enabled_versions { id service_version_id version status created_at enabled_at }
                auth_options { id label auth_type credential_type key_name key_prefix required_fields supports_connected_users }
              }
            }
          }`,
          // Only attach the webhook filter variable when explicitly requested so default calls remain unfiltered.
          hasWebhooks ? { limit, offset, names, q, hasWebhooks } : { limit, offset, names, q }
        )
        .then(({ workspaceServicePage }) => workspaceServicePage),

    // Every explicit reveal revalidates the exact scope; private bytes bypass browser and shared caches.
    webhookDiagnostics: (serviceID: string, registrationID: string, eventID: string, signal: AbortSignal) =>
      req<PrivateWebhookDiagnostics>(`/workspace/services/${encodeURIComponent(serviceID)}/webhooks/${encodeURIComponent(registrationID)}/receipts/${encodeURIComponent(eventID)}/diagnostics`, { cache: "no-store", signal }),

    // Webhook receipts and analytics share canonical Engine execution history.
    listWebhookEvents: (params: {
      serviceId: string;
      eventName?: string;
      limit?: number;
      offset?: number;
      startDate?: string;
      endDate?: string;
    }) =>
      api
        .mcpGraphql<{
          webhookEvents: { items: WebhookEventEntry[]; total: number };
        }>(
          `query WebhookEvents($serviceId: String!, $eventName: String, $limit: Int, $offset: Int, $startDate: String, $endDate: String) {
            webhookEvents(service_id: $serviceId, event_name: $eventName, limit: $limit, offset: $offset, start_date: $startDate, end_date: $endDate) {
              total
              items {
                id
                account_id
                service_id
                registration_id service_version_id trace_id span_id execution_status
                failure_category failure_code attempt_count ended_at recorded_at
                msg_id
                event_name
                status
                delivery_status
                verification_status
                latency_ms
                retry_count
                credits_consumed
                sdk_record_id
                error_reason
                payload_size
                created_at
                consumptions {
                  consumer_kind
                  consumer_name
                  app_family_id
                  app_id
                  app_version
                  receiver_name
                  consumed_at
                }
              }
            }
          }`,
          {
            serviceId: params.serviceId,
            eventName: params.eventName || null,
            limit: params.limit ?? null,
            offset: params.offset ?? null,
            startDate: params.startDate || null,
            endDate: params.endDate || null,
          }
        )
        .then(({ webhookEvents }) => webhookEvents),

    getWebhookAnalytics: (params: {
      serviceId: string;
      eventName?: string;
      startDate?: string;
      endDate?: string;
    }) =>
      api
        .mcpGraphql<{ webhookAnalytics: WebhookAnalyticsSummary }>(
          `query WebhookAnalytics($serviceId: String!, $eventName: String, $startDate: String, $endDate: String) {
            webhookAnalytics(service_id: $serviceId, event_name: $eventName, start_date: $startDate, end_date: $endDate) {
              total_ingested
              total_delivered
              total_rejected
              total_failed
            }
          }`,
          {
            serviceId: params.serviceId,
            eventName: params.eventName || null,
            startDate: params.startDate || null,
            endDate: params.endDate || null,
          }
        )
        .then(({ webhookAnalytics }) => webhookAnalytics),

    // listEngineExecutionEvents pages service-wide execution receipts.
    listEngineExecutionEvents: (params: {
      serviceId: string;
      transport?: string;
      direction?: string;
      status?: string;
      limit?: number;
      offset?: number;
      startDate?: string;
      endDate?: string;
    }) =>
      api
        .mcpGraphql<{
          engineExecutionEvents: {
            items: EngineExecutionEventEntry[];
            total: number;
          };
        }>(
          `query EngineExecutionEvents($serviceId: String!, $transport: String, $direction: String, $status: String, $limit: Int, $offset: Int, $startDate: String, $endDate: String) {
            engineExecutionEvents(service_id: $serviceId, transport: $transport, direction: $direction, status: $status, limit: $limit, offset: $offset, start_date: $startDate, end_date: $endDate) {
              total
              items {
                ${engineExecutionEventSelection}
              }
            }
          }`,
          {
            serviceId: params.serviceId,
            transport: params.transport || null,
            direction: params.direction || null,
            status: params.status || null,
            limit: params.limit ?? null,
            offset: params.offset ?? null,
            startDate: params.startDate || null,
            endDate: params.endDate || null,
          }
        )
        .then(({ engineExecutionEvents }) => engineExecutionEvents),

    // listAppExecutionEvents scopes roots or a bounded child page to the same authorized app family.
    listAppExecutionEvents: (params: {
      appId: string;
      parentExecutionId?: string;
      includeAllVersions?: boolean;
      transport?: string;
      direction?: string;
      status?: string;
      limit?: number;
      offset?: number;
      startDate?: string;
      endDate?: string;
    }) =>
      api
        .mcpGraphql<{
          appExecutionEvents: {
            items: EngineExecutionEventEntry[];
            total: number;
          };
        }>(
          `query AppExecutionEvents($appId: String!, $parentExecutionId: String, $includeAllVersions: Boolean, $transport: String, $direction: String, $status: String, $limit: Int, $offset: Int, $startDate: String, $endDate: String) {
            appExecutionEvents(app_id: $appId, parent_execution_id: $parentExecutionId, include_all_versions: $includeAllVersions, transport: $transport, direction: $direction, status: $status, limit: $limit, offset: $offset, start_date: $startDate, end_date: $endDate) {
              total
              items {
                ${engineExecutionEventSelection}
              }
            }
          }`,
          {
            appId: params.appId,
            parentExecutionId: params.parentExecutionId ?? null,
            includeAllVersions: params.includeAllVersions ?? false,
            transport: params.transport || null,
            direction: params.direction || null,
            status: params.status || null,
            limit: params.limit ?? null,
            offset: params.offset ?? null,
            startDate: params.startDate || null,
            endDate: params.endDate || null,
          }
        )
        .then(({ appExecutionEvents }) => appExecutionEvents),

    // getAppExecutionAnalytics summarizes one app version or its whole family.
    getAppExecutionAnalytics: (params: {
      appId: string;
      includeAllVersions?: boolean;
      transport?: string;
      direction?: string;
      status?: string;
      startDate?: string;
      endDate?: string;
    }) =>
      api
        .mcpGraphql<{ appExecutionAnalytics: AppExecutionAnalytics }>(
          `query AppExecutionAnalytics($appId: String!, $includeAllVersions: Boolean, $transport: String, $direction: String, $status: String, $startDate: String, $endDate: String) {
            appExecutionAnalytics(app_id: $appId, include_all_versions: $includeAllVersions, transport: $transport, direction: $direction, status: $status, start_date: $startDate, end_date: $endDate) {
              total_calls
              successful_calls
              failed_calls
              average_latency_ms
              median_latency_ms
              p95_latency_ms
              by_service { key label total_calls failed_calls inbound_calls p95_latency_ms }
            }
          }`,
          {
            appId: params.appId,
            includeAllVersions: params.includeAllVersions ?? false,
            transport: params.transport || null,
            direction: params.direction || null,
            status: params.status || null,
            startDate: params.startDate || null,
            endDate: params.endDate || null,
          }
        )
        .then(({ appExecutionAnalytics }) => appExecutionAnalytics),

    // getEngineExecutionAnalytics summarizes service-wide execution receipts.
    getEngineExecutionAnalytics: (params: {
      serviceId: string;
      transport?: string;
      direction?: string;
      status?: string;
      startDate?: string;
      endDate?: string;
    }) =>
      api
        .mcpGraphql<{
          engineExecutionAnalytics: EngineExecutionAnalyticsSummary;
        }>(
          `query EngineExecutionAnalytics($serviceId: String!, $transport: String, $direction: String, $status: String, $startDate: String, $endDate: String) {
            engineExecutionAnalytics(service_id: $serviceId, transport: $transport, direction: $direction, status: $status, start_date: $startDate, end_date: $endDate) {
              total_calls
              successful_calls
              failed_calls
              average_latency_ms
              median_latency_ms
              p95_latency_ms
            }
          }`,
          {
            serviceId: params.serviceId,
            transport: params.transport || null,
            direction: params.direction || null,
            status: params.status || null,
            startDate: params.startDate || null,
            endDate: params.endDate || null,
          }
        )
        .then(({ engineExecutionAnalytics }) => engineExecutionAnalytics),

    // getPublicServiceInsights forwards every current aggregate scope supported
    // by Engine so callers can choose exact-version or service-wide results.
    getPublicServiceInsights: (params: {
      serviceId: string;
      startDate: string;
      endDate: string;
      granularity?: "hour" | "day";
      serviceVersionId?: string;
      registryObjectKind?: "endpoint" | "webhook";
      registryObjectId?: string;
      transport?: "sdk" | "mcp" | "rest" | "webhook";
    }) =>
      api
        .mcpGraphql<{ publicServiceInsights: PublicServiceInsights }>(
          `query PublicServiceInsights($serviceId: String!, $startDate: String!, $endDate: String!, $granularity: String, $serviceVersionId: String, $registryObjectKind: String, $registryObjectId: String, $transport: String) {
            publicServiceInsights(service_id: $serviceId, start_date: $startDate, end_date: $endDate, granularity: $granularity, service_version_id: $serviceVersionId, registry_object_kind: $registryObjectKind, registry_object_id: $registryObjectId, transport: $transport) {
              source generated_at data_through partial_data total_calls successful_calls failed_calls p50_latency_ms p95_latency_ms
              time_series { key label total_calls failed_calls p50_latency_ms p95_latency_ms }
              top_operations { key label total_calls failed_calls p50_latency_ms p95_latency_ms }
              version_breakdown { key label total_calls failed_calls p50_latency_ms p95_latency_ms }
              transport_breakdown { key label total_calls failed_calls p50_latency_ms p95_latency_ms }
            }
          }`,
          {
            serviceId: params.serviceId,
            startDate: params.startDate,
            endDate: params.endDate,
            granularity: params.granularity || "day",
            serviceVersionId: params.serviceVersionId || null,
            registryObjectKind: params.registryObjectKind || null,
            registryObjectId: params.registryObjectId || null,
            transport: params.transport || null,
          }
        )
        .then(({ publicServiceInsights }) => publicServiceInsights),

    listServiceConsumers: (serviceId: string) =>
      api
        .mcpGraphql<{ serviceConsumers: ServiceConsumerEntry[] }>(
          `query ServiceConsumers($serviceId: String!) {
            serviceConsumers(service_id: $serviceId) {
              id
              name
              version
              kind
              active
              service_version_id
              select_all
              operation_count
              webhook_count
              created_at
            }
          }`,
          { serviceId }
        )
        .then(({ serviceConsumers }) => serviceConsumers),

    createBucket: (name: string) =>
      req<Bucket>("/workspace/buckets", {
        method: "POST",
        body: JSON.stringify({ name }),
      }),

    deleteBucket: (name: string) =>
      req<void>(`/workspace/buckets/${encodeURIComponent(name)}`, {
        method: "DELETE",
      }),

    /** Stores explicit retrieval policy together with an API key. */
    upsertSecret: (payload: {
      bucketId: string;
      serviceId: string;
      keyName: string;
      credentialType: string;
      value: string;
      expiresAt?: string;
      exportable?: boolean;
    }) =>
      req<void>("/workspace/secrets", {
        method: "PUT",
        body: JSON.stringify({
          bucket_id: payload.bucketId,
          service_id: payload.serviceId,
          key_name: payload.keyName,
          credential_type: payload.credentialType,
          value: payload.value,
          expires_at: payload.expiresAt || undefined,
          exportable: payload.exportable === true,
        }),
      }),

    // OAuth/OIDC application pairs are Engine-owned semantic families, not row
    // pairs the caller names itself, so they go through the bulk endpoint's
    // credential_family shape instead of the generic secrets[] rows below.
    upsertCredentialFamily: (payload: {
      bucketId: string;
      serviceId: string;
      credentialType: string;
      authName: string;
      clientId: string;
      clientSecret: string;
      expiresAt?: string;
    }) =>
      req<void>("/workspace/secrets/bulk", {
        method: "PUT",
        body: JSON.stringify({
          bucket_id: payload.bucketId,
          credential_family: {
            service_id: payload.serviceId,
            credential_type: payload.credentialType,
            auth_name: payload.authName,
            values: {
              client_id: payload.clientId,
              client_secret: payload.clientSecret,
            },
            expires_at: payload.expiresAt || undefined,
          },
        }),
      }),

    // A bucket secret has no service_id: it's referenced generically (e.g.
    // ${bucket.secrets.<key>}) rather than resolved through a workspace service.
    upsertBucketSecret: (payload: {
      bucketId: string;
      keyName: string;
      value: string;
      expiresAt?: string;
      exportable?: boolean;
    }) =>
      req<void>(
        `/workspace/buckets/${encodeURIComponent(payload.bucketId)}/secrets`,
        {
          method: "PUT",
          body: JSON.stringify({
            key_name: payload.keyName,
            value: payload.value,
            expires_at: payload.expiresAt || undefined,
            exportable: payload.exportable === true,
          }),
        }
      ),

    /** Retrieves plaintext only on explicit user action; never uses a shared metadata cache. */
    revealBucketSecret: (bucketId: string, secretId: string, signal?: AbortSignal) =>
      req<{ value: string }>(`/workspace/buckets/${encodeURIComponent(bucketId)}/secrets/${encodeURIComponent(secretId)}/reveal`, { method: "POST", cache: "no-store", redirect: "error", signal }),

    /** Updates retrieval policy without reading or replacing credential material. */
    setSecretExportable: (bucketId: string, secretId: string, exportable: boolean) =>
      req<void>(`/workspace/buckets/${encodeURIComponent(bucketId)}/secrets/${encodeURIComponent(secretId)}/exportable`, { method: "PUT", body: JSON.stringify({ exportable }) }),

    /** Bulk writes preserve per-key retrieval consent and leave paired credentials private. */
    upsertSecrets: (payload: {
      bucketId: string;
      secrets: Array<{
        serviceId: string;
        keyName: string;
        credentialType: string;
        exportable?: boolean;
        value: string;
        expiresAt?: string;
      }>;
    }) =>
      api
        .mcpGraphql<{ upsertSecrets: boolean }>(
          `mutation($bucketId: String!, $secrets: [SecretUpsertInput]!) {
          upsertSecrets(bucket_id: $bucketId, secrets: $secrets)
        }`,
          {
            bucketId: payload.bucketId,
            secrets: payload.secrets.map((secret) => ({
              service_id: secret.serviceId,
              key_name: secret.keyName,
              credential_type: secret.credentialType,
              exportable: secret.exportable === true,
              value: secret.value,
              expires_at: secret.expiresAt || undefined,
            })),
          }
        )
        .then(() => undefined),

    deleteSecret: (bucketId: string, serviceId: string, keyName: string) => {
      const q = new URLSearchParams({
        bucket_id: bucketId,
        service_id: serviceId,
        key_name: keyName,
      });
      return req<void>(`/workspace/secrets?${q.toString()}`, {
        method: "DELETE",
      });
    },

    deleteSecrets: (bucketId: string, serviceId: string, keyNames: string[]) =>
      api
        .mcpGraphql<{ deleteSecrets: boolean }>(
          `mutation($bucketId: String!, $serviceId: String!, $keyNames: [String!]!) {
          deleteSecrets(bucket_id: $bucketId, service_id: $serviceId, key_names: $keyNames)
        }`,
          { bucketId, serviceId, keyNames }
        )
        .then(() => undefined),

    // Resource reads stay on Engine GraphQL so connection ownership is checked
    // in the same API boundary that owns connected credentials.
    listConnectionResources: (connectionId: string) =>
      api
        .mcpGraphql<{ connectionResources: ConnectionResource[] }>(
          `query($connectionId: String!) {
            connectionResources(connection_id: $connectionId) {
              id connection_id service_id provider_resource_id resource_type
              display_name base_url scopes is_default created_at updated_at
            }
          }`,
          { connectionId }
        )
        .then(({ connectionResources }) => connectionResources),

    // The server performs the default swap atomically; callers never need to
    // issue an unset followed by a set that could leave routing ambiguous.
    setDefaultConnectionResource: (connectionId: string, resourceId: string) =>
      api
        .mcpGraphql<{
          setDefaultConnectionResource: ConnectionResource;
        }>(
          `mutation($connectionId: String!, $resourceId: String!) {
            setDefaultConnectionResource(connection_id: $connectionId, resource_id: $resourceId) {
              id connection_id service_id provider_resource_id resource_type
              display_name base_url scopes is_default created_at updated_at
            }
          }`,
          { connectionId, resourceId }
        )
        .then(
          ({ setDefaultConnectionResource }) => setDefaultConnectionResource
        ),

    // Rediscovery is an explicit lifecycle action because provider membership
    // can change independently of the OAuth token or local bucket settings.
    rediscoverConnectionResources: (connectionId: string) =>
      api
        .mcpGraphql<{ rediscoverConnectionResources: ConnectionResource[] }>(
          `mutation($connectionId: String!) {
            rediscoverConnectionResources(connection_id: $connectionId) {
              id connection_id service_id provider_resource_id resource_type
              display_name base_url scopes is_default created_at updated_at
            }
          }`,
          { connectionId }
        )
        .then(
          ({ rediscoverConnectionResources }) => rediscoverConnectionResources
        ),

    // listNotifications reads the Engine's merged inbox (Engine-local
    // workspace_*/registry_* rows plus live provider drift) -- the same
    // query `fused-cli plan`/`apply` already prints from, now also readable
    // here for the bell panel / contextual page banners. See
    // plans/plan-service-changelog.md's "## Phase 4".
    listNotifications: () =>
      api
        .mcpGraphql<{ workspaceNotifications: WorkspaceNotificationInbox }>(
          `query {
            workspaceNotifications {
              items {
                id source type severity status service_id version config_key
                message integration_object_id webhook_object_id detected_at
                diff { field old_value new_value severity description }
              }
              warnings
              total_count
              pending_count
            }
          }`
        )
        .then(({ workspaceNotifications }) => workspaceNotifications),

    // listNotificationsPage is listNotifications' paginated sibling for the
    // Activity Notifications tab (offset pagination, numbered
    // pages -- see plans/plan-service-changelog.md's Phase 4 pagination
    // follow-up). Unlike listNotifications, this never includes live
    // registry drift snapshots (backend's workspaceNotificationInbox skips
    // that enrichment once limit>0) -- drift snapshots aren't paginated,
    // Engine-local notifications are. page is 1-indexed.
    listNotificationsPage: (page: number, limit: number, unreadOnly: boolean, readOnly: boolean) =>
      api
        .mcpGraphql<{ workspaceNotifications: WorkspaceNotificationInbox }>(
          `query($page: Int!, $limit: Int!, $unreadOnly: Boolean!, $readOnly: Boolean!) {
            workspaceNotifications(page: $page, limit: $limit, unread_only: $unreadOnly, read_only: $readOnly) {
              items {
                id source type severity status service_id version config_key
                message integration_object_id webhook_object_id detected_at
                diff { field old_value new_value severity description }
              }
              warnings
              total_count
              pending_count
            }
          }`,
          { page, limit, unreadOnly, readOnly }
        )
        .then(({ workspaceNotifications }) => workspaceNotifications),

    // updateNotificationStatus changes only persisted Engine notifications -- "id"
    // must be a store.WorkspaceNotification's own id (source: "engine"),
    // never a "registry:"-prefixed live drift item's composite id; those
    // aren't notifications this mutation can act on (see the backend
    // resolver's own doc comment for why).
    updateNotificationStatus: (id: string, status: "acknowledged" | "dismissed") => {
      const rawId = mutableWorkspaceNotificationID(id);
      return api
        .mcpGraphql<{ updateWorkspaceNotificationStatus: WorkspaceNotification }>(
          `mutation($id: String!, $status: String!) {
            updateWorkspaceNotificationStatus(id: $id, status: $status) {
              id source type severity status service_id version config_key
              message integration_object_id webhook_object_id detected_at
              diff { field old_value new_value severity description }
            }
          }`,
          { id: rawId, status }
        )
        .then(({ updateWorkspaceNotificationStatus }) => updateWorkspaceNotificationStatus);
    },

    // listServiceRefsByIds resolves notification.service_id (a bare UUID)
    // into a real name + slug for display/linking, via the Registry's
    // existing servicesByIds batch lookup (api.graphql, not api.mcpGraphql
    // -- this is a pure Registry field, no Engine resolver involved).
    // Deduplicate ids before calling; an empty list short-circuits without
    // a network call.
    listServiceRefsByIds: (serviceIds: string[]) =>
      serviceIds.length === 0
        ? Promise.resolve([] as NotificationServiceRef[])
        : api
          .graphql<{ servicesByIds: NotificationServiceRef[] }>(
            `query($serviceIds: [String!]!) {
                servicesByIds(serviceIds: $serviceIds) {
                  id name slug
                }
              }`,
            { serviceIds }
          )
          .then(({ servicesByIds }) => servicesByIds),

    // getServiceIds reads local membership only, avoiding Registry metadata work for catalogue activation markers.
    getServiceIds: () =>
      api
        .mcpGraphql<{ workspaceServiceIds: string[] }>(
          `query WorkspaceServiceIds {
            workspaceServiceIds
          }`
        )
        .then(({ workspaceServiceIds }) => workspaceServiceIds),

    upsertBucketValue: (payload: {
      bucketId: string;
      serviceId: string;
      keyName: string;
      location: string;
      value: string;
    }) =>
      req<void>(
        `/workspace/buckets/${encodeURIComponent(payload.bucketId)}/values`,
        {
          method: "PUT",
          body: JSON.stringify({
            service_id: payload.serviceId,
            key_name: payload.keyName,
            location: payload.location,
            value: payload.value,
          }),
        }
      ),

    deleteBucketValue: (
      bucketId: string,
      serviceId: string,
      keyName: string
    ) => {
      const q = new URLSearchParams({
        bucket_id: bucketId,
        service_id: serviceId,
        key_name: keyName,
      });
      return req<void>(
        `/workspace/buckets/${encodeURIComponent(
          bucketId
        )}/values?${q.toString()}`,
        { method: "DELETE" }
      );
    },
  },

  grants: {
    // List Execution Grants visible to the current actor via Engine GraphQL.
    list: (approvalStatus?: ExecutionGrantApprovalStatus) =>
      api
        .mcpGraphql<{ executionGrants: ExecutionGrant[] }>(
          LIST_EXECUTION_GRANTS_QUERY
        )
        .then(({ executionGrants }) => ({
          // Filter client-side when an explicit lifecycle status is requested so the GraphQL contract stays fixed.
          grants: approvalStatus
            ? executionGrants.filter((g) => g.approval_status === approvalStatus)
            : executionGrants,
        })),
    // Load one hydrated Execution Grant (including bindings, approvals, and staged widening) via Engine GraphQL.
    get: (ref: string) =>
      api
        .mcpGraphql<{ executionGrant: ExecutionGrant | null }>(
          GET_EXECUTION_GRANT_QUERY,
          { ref }
        )
        .then(({ executionGrant }) => {
          // Reject null responses cleanly so detail pages render an explicit not-found message.
          if (!executionGrant) throw new Error("Execution Grant not found.");
          return { grant: executionGrant };
        }),
    // Create an Execution Grant via REST; Engine evaluates team-locked service approvals atomically.
    create: (payload: CreateExecutionGrantRequest) =>
      req<{ grant: ExecutionGrant }>("/v1/grants", {
        method: "POST",
        body: JSON.stringify(payload),
      }),
    // Update an Execution Grant via REST (applies pure narrowing immediately or stages widening for team approval).
    update: (id: string, payload: CreateExecutionGrantRequest) =>
      req<ExecutionGrantUpdateResponse>(`/v1/grants/${encodeURIComponent(id)}`, {
        method: "PUT",
        body: JSON.stringify(payload),
      }),
    // Permanently delete an unreferenced Execution Grant and confirm deletion for callers expecting a receipt.
    delete: (id: string) =>
      req<void>(`/v1/grants/${encodeURIComponent(id)}`, { method: "DELETE" }).then(
        () => ({ deleted: true as const })
      ),
    // Revoke an Execution Grant terminally, bumping grant_rev and synchronously invalidating all live sessions.
    revoke: (id: string) =>
      req<{ grant: ExecutionGrant }>(`/v1/grants/${encodeURIComponent(id)}/revoke`, {
        method: "POST",
        body: "{}",
      }),
    // List active, revoked, and expired static Execution Tokens under a Grant via Engine GraphQL.
    listTokens: (grant: string) =>
      api
        .mcpGraphql<{ executionGrantTokens: ExecutionTokenSummary[] }>(
          LIST_EXECUTION_GRANT_TOKENS_QUERY,
          { grant }
        )
        .then(({ executionGrantTokens }) => ({
          tokens: executionGrantTokens,
        })),
    // Mint a one-time break-glass static token under an approved Grant with allow_static_tokens enabled.
    mintStaticToken: (id: string, payload: GrantStaticTokenCreateRequest) =>
      req<ExecutionTokenResponse>(`/v1/grants/${encodeURIComponent(id)}/tokens`, {
        method: "POST",
        body: JSON.stringify(payload),
      }),
    // Revoke a static Execution Token and cascade revocation to any derived substitute tokens.
    revokeToken: (tokenId: string) =>
      req<void>(`/v1/tokens/${encodeURIComponent(tokenId)}`, {
        method: "DELETE",
      }),
    // Attach an OIDC trust binding immediately (201) or stage a zero-downtime team approval request (202).
    addOIDCBinding: (id: string, payload: GrantOIDCBindingCreateRequest) =>
      req<GrantOIDCBindingAddResponse>(
        `/v1/grants/${encodeURIComponent(id)}/oidc-bindings`,
        {
          method: "POST",
          body: JSON.stringify(payload),
        }
      ),
    // Remove an OIDC trust binding (strict narrowing), bumping grant_rev to invalidate older tokens.
    deleteOIDCBinding: (id: string, bindingId: string) =>
      req<void>(
        `/v1/grants/${encodeURIComponent(id)}/oidc-bindings/${encodeURIComponent(bindingId)}`,
        { method: "DELETE" }
      ),
    // Read live per-service/app approval rows and any staged widening change request via Engine GraphQL.
    getApprovals: (grant: string) =>
      api
        .mcpGraphql<{ executionGrantApprovals: GrantApprovalsResponse }>(
          GET_EXECUTION_GRANT_APPROVALS_QUERY,
          { grant }
        )
        .then(({ executionGrantApprovals }) => executionGrantApprovals),
    // Reads aggregate execution analytics for one Grant or across the entire workspace within an optional date window.
    getAnalytics: (
      grantOrParams:
        | string
        | { grant?: string; startDate?: string; endDate?: string } = {}
    ) => {
      // Accept either a bare grant identifier or an options object so Grant and Workspace surfaces share one query.
      const params =
        typeof grantOrParams === "string"
          ? { grant: grantOrParams }
          : grantOrParams;
      return api
        .mcpGraphql<{ grantExecutionAnalytics: GrantExecutionAnalytics }>(
          GET_GRANT_EXECUTION_ANALYTICS_QUERY,
          {
            // Send null for omitted filters so the Engine treats them as unscoped workspace queries.
            grant: params.grant || null,
            startDate: params.startDate || null,
            endDate: params.endDate || null,
          }
        )
        .then(({ grantExecutionAnalytics }) => grantExecutionAnalytics);
    },
    // Lists paginated metadata-only execution logs for one Grant or across the entire workspace via Engine GraphQL.
    listExecutionLogs: (
      params: {
        grant?: string;
        startDate?: string;
        endDate?: string;
        status?: string;
        search?: string;
        limit?: number;
        offset?: number;
      } = {}
    ) =>
      api
        .mcpGraphql<{
          grantExecutionLogs: { items: GrantExecutionLogEntry[]; total: number };
        }>(LIST_GRANT_EXECUTION_LOGS_QUERY, {
          // Omit optional scope and window filters as null so Engine applies only active constraints.
          grant: params.grant || null,
          startDate: params.startDate || null,
          endDate: params.endDate || null,
          status: params.status || "",
          search: params.search || "",
          limit: params.limit ?? 10,
          offset: params.offset ?? 0,
        })
        .then(({ grantExecutionLogs }) => grantExecutionLogs),
    // Reveal raw persisted input/output payloads for one execution on explicit operator click (requires execution.payload.read).
    getExecutionLogPayload: (executionId: string) =>
      api
        .mcpGraphql<{ executionLogPayload: GrantExecutionLogPayload | null }>(
          GET_EXECUTION_LOG_PAYLOAD_QUERY,
          { execution_id: executionId }
        )
        .then(({ executionLogPayload }) => executionLogPayload),
    // Submit an owning-team approval for a Grant or pending staged change request.
    approve: (id: string, payload: GrantApprovalDecisionRequest = {}) =>
      req<GrantApprovalDecisionResponse>(
        `/v1/grants/${encodeURIComponent(id)}/approvals/approve`,
        {
          method: "POST",
          body: JSON.stringify(payload),
        }
      ),
    // Submit an owning-team rejection for a Grant or pending staged change request.
    reject: (id: string, payload: GrantApprovalDecisionRequest = {}) =>
      req<GrantApprovalDecisionResponse>(
        `/v1/grants/${encodeURIComponent(id)}/approvals/reject`,
        {
          method: "POST",
          body: JSON.stringify(payload),
        }
      ),
    // Withdraw an owning-team approval to revoke the Grant and synchronously kill all live tokens and sessions.
    revokeApproval: (id: string, payload: GrantApprovalDecisionRequest = {}) =>
      req<{ grant: ExecutionGrant }>(
        `/v1/grants/${encodeURIComponent(id)}/approvals/revoke`,
        {
          method: "POST",
          body: JSON.stringify(payload),
        }
      ),
  },

  oidcProviders: {
    // List all workspace-trusted external OIDC providers via Engine GraphQL.
    list: () =>
      api
        .mcpGraphql<{ oidcProviders: OIDCProvider[] }>(LIST_OIDC_PROVIDERS_QUERY)
        .then(({ oidcProviders }) => ({ providers: oidcProviders })),
    // Load one workspace-trusted OIDC provider by name or UUID via Engine GraphQL.
    get: (ref: string) =>
      api
        .mcpGraphql<{ oidcProvider: OIDCProvider | null }>(
          GET_OIDC_PROVIDER_QUERY,
          { ref }
        )
        .then(({ oidcProvider }) => {
          // Reject absent providers cleanly rather than returning null.
          if (!oidcProvider) throw new Error("OIDC provider not found.");
          return { provider: oidcProvider };
        }),
    // Register a new trusted external OIDC provider with SSRF-hardened validation via REST.
    create: (payload: CreateOIDCProviderRequest) =>
      req<{ provider: OIDCProvider }>("/v1/oidc-providers", {
        method: "POST",
        body: JSON.stringify(payload),
      }),
    // Delete an OIDC provider when no Execution Grant trust bindings reference it via REST.
    delete: (id: string) =>
      req<void>(`/v1/oidc-providers/${encodeURIComponent(id)}`, {
        method: "DELETE",
      }),
    // Run an SSRF-hardened JWKS/discovery verification dry-run against a configured OIDC provider via REST.
    test: (id: string) =>
      req<OIDCProviderTestResult>(
        `/v1/oidc-providers/${encodeURIComponent(id)}/test`,
        { method: "POST", body: "{}" }
      ),
  },

  health: () => req<{ status: string }>("/health"),
};

export type ExecutionGrantActorMode = "none" | "optional" | "required";
export type ExecutionGrantApprovalStatus =
  | "pending_approval"
  | "approved"
  | "rejected"
  | "revoked";
export type GrantServiceApprovalStatus =
  | "pending"
  | "approved"
  | "rejected"
  | "revoked";
export type GrantChangeRequestStatus =
  | "pending"
  | "applied"
  | "rejected"
  | "superseded";
export type ExecutionTokenBindingMode = "dynamic" | "fixed";
export type OIDCProviderUsage = "workload" | "actor" | "both";
export type OIDCNetworkPolicy =
  | "public_only"
  | "pinned_ca_private"
  | "static_jwks";
export type OIDCClaimRuleOp = "eq" | "in" | "contains" | "prefix" | "exists";
export type OIDCClaimScalar = string | number | boolean;

export interface OIDCClaimRule {
  claim?: string;
  path?: string[];
  op: OIDCClaimRuleOp;
  value?: OIDCClaimScalar;
  values?: OIDCClaimScalar[];
}

export interface GrantFixedBinding {
  grant_id?: string;
  service_id: string;
  auth_name: string;
  auth_connection_id: string;
  resource_id?: string;
  created_at?: string;
}

export interface GrantOIDCBinding {
  id: string;
  grant_id: string;
  oidc_provider_id: string;
  provider_name?: string;
  provider_issuer?: string;
  name: string;
  claim_rules: OIDCClaimRule[];
  actor_provider_id?: string;
  actor_provider_name?: string;
  actor_expected_audience?: string;
  actor_claim_rules?: OIDCClaimRule[];
  actor_end_user_ref_claim: string;
  max_ttl_override_sec?: number;
  enabled: boolean;
  created_by_subject?: string;
  created_at: string;
  updated_at: string;
}

export interface GrantServiceApproval {
  id: string;
  grant_id: string;
  change_request_id?: string;
  service_id?: string;
  service_slug?: string;
  app_family_id?: string;
  app_slug?: string;
  approving_team_id: string;
  approving_team_slug?: string;
  approving_team_name?: string;
  scope_digest: string;
  status: GrantServiceApprovalStatus;
  decided_by_subject?: string;
  decision_reason?: string;
  decided_at?: string;
  created_at: string;
}

export interface ProposedGrantSpec {
  owner_team_id?: string;
  default_bucket_id?: string;
  service_buckets?: Record<string, string>;
  webhook_buckets?: Record<string, string>;
  allowed_operations?: string[];
  version_pins?: Record<string, string>;
  allowed_events?: string[];
  allowed_transports?: string[];
  binding_mode?: ExecutionTokenBindingMode;
  actor_mode?: ExecutionGrantActorMode;
  default_ttl_sec?: number;
  max_ttl_sec?: number;
  cap_ttl_to_subject_exp?: boolean;
  allow_static_tokens?: boolean;
  allow_developer_mint?: boolean;
  can_delegate?: boolean;
  max_child_ttl_sec?: number;
  rate_limit_rpm?: number;
  concurrency_limit?: number;
  add_oidc_binding?: {
    name?: string;
    oidc_provider_id?: string;
    claim_rules?: OIDCClaimRule[];
  };
}

export interface GrantChangeRequest {
  id: string;
  grant_id: string;
  base_grant_rev: number;
  proposed_spec: ProposedGrantSpec;
  proposed_scope_digest: string;
  status: GrantChangeRequestStatus;
  requested_by_subject?: string;
  created_at: string;
  resolved_at?: string;
  approvals: GrantServiceApproval[];
}

export interface ExecutionGrant {
  id: string;
  name: string;
  principal_id: string;
  grant_rev: number;
  owner_subject_id?: string;
  owner_team_id?: string;
  default_bucket_id?: string;
  service_buckets: Record<string, string>;
  webhook_buckets: Record<string, string>;
  allowed_operations: string[];
  version_pins: Record<string, string>;
  allowed_events: string[];
  allowed_transports: string[];
  binding_mode: ExecutionTokenBindingMode;
  actor_mode: ExecutionGrantActorMode;
  default_ttl_sec: number;
  max_ttl_sec: number;
  cap_ttl_to_subject_exp: boolean;
  allow_static_tokens: boolean;
  allow_developer_mint: boolean;
  can_delegate: boolean;
  max_child_ttl_sec?: number;
  rate_limit_rpm?: number;
  concurrency_limit?: number;
  approval_status: ExecutionGrantApprovalStatus;
  scope_digest: string;
  revoked_at?: string;
  revoked_by_subject?: string;
  created_at: string;
  updated_at: string;
  fixed_bindings?: GrantFixedBinding[];
  oidc_bindings: GrantOIDCBinding[];
  approvals: GrantServiceApproval[];
  pending_change_request?: GrantChangeRequest;
}

export interface CreateExecutionGrantRequest {
  name: string;
  owner_team_id?: string;
  default_bucket?: string;
  default_bucket_id?: string;
  service_buckets?: Record<string, string>;
  webhook_buckets?: Record<string, string>;
  allow?: string[];
  events?: string[];
  transports?: string[];
  version_pins?: Record<string, string>;
  binding_mode?: ExecutionTokenBindingMode;
  actor_mode?: ExecutionGrantActorMode;
  default_ttl_sec?: number;
  max_ttl_sec?: number;
  cap_ttl_to_subject_exp?: boolean;
  allow_static_tokens?: boolean;
  allow_developer_mint?: boolean;
  can_delegate?: boolean;
  max_child_ttl_sec?: number;
  rate_limit_rpm?: number;
  concurrency_limit?: number;
}

export interface GrantOIDCBindingCreateRequest {
  name: string;
  oidc_provider_id?: string;
  provider?: string;
  claim_rules: OIDCClaimRule[];
  actor_provider_id?: string;
  actor_provider?: string;
  actor_expected_audience?: string;
  actor_claim_rules?: OIDCClaimRule[];
  actor_end_user_ref_claim?: string;
  max_ttl_override_sec?: number;
  enabled?: boolean;
}

export type GrantOIDCBindingAddResponse =
  | {
      binding: GrantOIDCBinding;
      grant: ExecutionGrant;
      status?: undefined;
      change_request?: undefined;
    }
  | {
      status: "pending_approval";
      staged?: boolean;
      change_request: GrantChangeRequest;
      grant: ExecutionGrant;
      binding?: undefined;
    };

export interface GrantApprovalsResponse {
  grant_id: string;
  grant_name: string;
  grant_rev: number;
  approval_status: ExecutionGrantApprovalStatus;
  scope_digest: string;
  approvals: GrantServiceApproval[];
  pending_change_request?: GrantChangeRequest | null;
}

export interface GrantExecutionBreakdown {
  key: string;
  label: string;
  total_calls: number;
  failed_calls: number;
  action_required_calls: number;
  p95_latency_ms: number;
}

export interface GrantExecutionAnalytics {
  total_calls: number;
  successful_calls: number;
  failed_calls: number;
  action_required_calls: number;
  average_latency_ms: number;
  p95_latency_ms: number;
  by_service: GrantExecutionBreakdown[];
  by_operation: GrantExecutionBreakdown[];
  by_transport: GrantExecutionBreakdown[];
  by_grant: GrantExecutionBreakdown[];
  by_bucket: GrantExecutionBreakdown[];
  most_failed_service?: GrantExecutionBreakdown | null;
}

export interface GrantExecutionLogEntry {
  execution_id: string;
  operation: string;
  kind: string;
  version: string;
  transport: string;
  service_id?: string | null;
  service_slug: string;
  status: string;
  status_code: number;
  attempt: number;
  principal_id: string;
  grant_id?: string | null;
  grant_name?: string | null;
  token_id: string;
  parent_token_id?: string | null;
  bucket_id?: string | null;
  bucket_name?: string | null;
  auth_connection_id?: string | null;
  error_code?: string | null;
  error_message?: string | null;
  error_retryable: boolean;
  action_required_type?: string | null;
  action_required_reason?: string | null;
  action_required_service?: string | null;
  has_input: boolean;
  has_output: boolean;
  created_at: string;
  completed_at?: string | null;
  latency_ms?: number | null;
  provider_latency_ms?: number | null;
  engine_latency_ms?: number | null;
}

export interface GrantExecutionLogPayload {
  execution_id: string;
  input_json?: string | null;
  output_json?: string | null;
  selector_json?: string | null;
  pagination_json?: string | null;
}

export interface GrantApprovalDecisionRequest {
  service?: string;
  app?: string;
  team?: string;
  change_request_id?: string;
  reason?: string;
}

export interface GrantApprovalDecisionResponse {
  grant: ExecutionGrant;
  change_request?: GrantChangeRequest;
}

export interface ExecutionGrantUpdateResponse {
  grant: ExecutionGrant;
  staged: boolean;
  status?: "pending_approval";
  change_request?: GrantChangeRequest;
}

export interface ExecutionTokenBindingResponse {
  service_id: string;
  auth_name: string;
  auth_connection_id: string;
  resource_id?: string;
}

export interface ExecutionTokenSummary {
  id: string;
  name: string;
  policy_id?: string;
  grant_id?: string;
  grant_rev?: number;
  parent_token_id?: string;
  principal_id?: string;
  default_bucket_id?: string;
  service_buckets: Record<string, string>;
  webhook_buckets: Record<string, string>;
  allow?: string[];
  allowed_operations?: string[];
  version_pins: Record<string, string>;
  events?: string[];
  allowed_events?: string[];
  transports?: string[];
  allowed_transports?: string[];
  binding_mode: ExecutionTokenBindingMode;
  bindings?: ExecutionTokenBindingResponse[];
  can_delegate: boolean;
  max_child_ttl_sec?: number;
  rate_limit_rpm?: number;
  concurrency_limit?: number;
  issued_by_subject_id?: string;
  expires_at?: string;
  revoked_at?: string;
  last_used_at?: string;
  created_at: string;
}

export interface ExecutionTokenResponse extends ExecutionTokenSummary {
  token?: string;
}

export interface GrantStaticTokenCreateRequest {
  name: string;
  allow?: string[];
  events?: string[];
  transports?: string[];
  version_pins?: Record<string, string>;
  expires_in?: number;
  rate_limit_rpm?: number;
  concurrency_limit?: number;
  can_delegate?: boolean;
  max_child_ttl_sec?: number;
}

export interface OIDCProvider {
  id: string;
  name: string;
  issuer: string;
  jwks_uri: string;
  discovery_uri?: string;
  usage: OIDCProviderUsage;
  expected_audience: string;
  allowed_algs: string[];
  network_policy: OIDCNetworkPolicy;
  ca_bundle_pem?: string;
  static_jwks?: unknown;
  max_clock_skew_sec: number;
  jwks_cache_ttl_sec: number;
  max_assertion_ttl_sec: number;
  enabled: boolean;
  created_by_subject?: string;
  created_at: string;
  updated_at: string;
}

export interface CreateOIDCProviderRequest {
  name: string;
  issuer: string;
  jwks_uri?: string;
  discovery_uri?: string;
  usage?: OIDCProviderUsage;
  expected_audience?: string;
  allowed_algs?: string[];
  network_policy?: OIDCNetworkPolicy;
  ca_bundle_pem?: string;
  static_jwks?: unknown;
  max_clock_skew_sec?: number;
  jwks_cache_ttl_sec?: number;
  max_assertion_ttl_sec?: number;
  enabled?: boolean;
}

export interface OIDCProviderTestResult {
  ok: boolean;
  key_count?: number;
  kids?: string[];
  issuer?: string;
  jwks_uri?: string;
  error?: string;
}

const GRANT_APPROVAL_GRAPHQL_FIELDS = `
  id grant_id change_request_id service_id service_slug app_family_id app_slug
  approving_team_id approving_team_slug approving_team_name scope_digest status
  decided_by_subject decision_reason decided_at created_at
`;

const GRANT_OIDC_BINDING_GRAPHQL_FIELDS = `
  id grant_id oidc_provider_id provider_name provider_issuer name claim_rules
  actor_provider_id actor_expected_audience actor_claim_rules
  actor_end_user_ref_claim max_ttl_override_sec enabled created_by_subject
  created_at updated_at
`;

const EXECUTION_GRANT_GRAPHQL_FIELDS = `
  id name principal_id grant_rev owner_subject_id owner_team_id
  default_bucket_id service_buckets webhook_buckets allowed_operations
  version_pins allowed_events allowed_transports binding_mode actor_mode
  default_ttl_sec max_ttl_sec cap_ttl_to_subject_exp allow_static_tokens
  allow_developer_mint can_delegate max_child_ttl_sec rate_limit_rpm
  concurrency_limit approval_status scope_digest revoked_at revoked_by_subject
  created_at updated_at
  oidc_bindings { ${GRANT_OIDC_BINDING_GRAPHQL_FIELDS} }
  fixed_bindings { service_id auth_name auth_connection_id resource_id created_at }
  approvals { ${GRANT_APPROVAL_GRAPHQL_FIELDS} }
  pending_change_request {
    id grant_id base_grant_rev proposed_spec proposed_scope_digest status
    requested_by_subject created_at resolved_at
    approvals { ${GRANT_APPROVAL_GRAPHQL_FIELDS} }
  }
`;

const OIDC_PROVIDER_GRAPHQL_FIELDS = `
  id name issuer jwks_uri discovery_uri usage expected_audience allowed_algs
  network_policy ca_bundle_pem static_jwks max_clock_skew_sec jwks_cache_ttl_sec
  max_assertion_ttl_sec enabled created_by_subject created_at updated_at
`;

const LIST_EXECUTION_GRANTS_QUERY = `query ListExecutionGrants {
  executionGrants {
    ${EXECUTION_GRANT_GRAPHQL_FIELDS}
  }
}`;

const GET_EXECUTION_GRANT_QUERY = `query GetExecutionGrant($ref: String!) {
  executionGrant(ref: $ref) {
    ${EXECUTION_GRANT_GRAPHQL_FIELDS}
  }
}`;

const LIST_EXECUTION_GRANT_TOKENS_QUERY = `query ListExecutionGrantTokens($grant: String!) {
  executionGrantTokens(grant: $grant, include_revoked: true, include_expired: true) {
    id name grant_id grant_rev parent_token_id default_bucket_id
    service_buckets webhook_buckets allowed_operations allowed_events
    allowed_transports version_pins binding_mode
    bindings { service_id auth_name auth_connection_id resource_id }
    can_delegate max_child_ttl_sec rate_limit_rpm concurrency_limit
    expires_at created_at last_used_at revoked_at
  }
}`;

const GET_EXECUTION_GRANT_APPROVALS_QUERY = `query GetExecutionGrantApprovals($grant: String!) {
  executionGrantApprovals(grant: $grant) {
    grant_id grant_name grant_rev approval_status scope_digest
    approvals { ${GRANT_APPROVAL_GRAPHQL_FIELDS} }
    pending_change_request {
      id grant_id base_grant_rev proposed_spec proposed_scope_digest status
      requested_by_subject created_at resolved_at
      approvals { ${GRANT_APPROVAL_GRAPHQL_FIELDS} }
    }
  }
}`;

const GET_GRANT_EXECUTION_ANALYTICS_QUERY = `query GetExecutionAnalytics($grant: String, $startDate: String, $endDate: String) {
  grantExecutionAnalytics(grant: $grant, start_date: $startDate, end_date: $endDate) {
    total_calls successful_calls failed_calls action_required_calls
    average_latency_ms p95_latency_ms
    by_service { key label total_calls failed_calls action_required_calls p95_latency_ms }
    by_operation { key label total_calls failed_calls action_required_calls p95_latency_ms }
    by_transport { key label total_calls failed_calls action_required_calls p95_latency_ms }
    by_grant { key label total_calls failed_calls action_required_calls p95_latency_ms }
    by_bucket { key label total_calls failed_calls action_required_calls p95_latency_ms }
    most_failed_service { key label total_calls failed_calls action_required_calls p95_latency_ms }
  }
}`;

const LIST_GRANT_EXECUTION_LOGS_QUERY = `query ListExecutionLogs($grant: String, $startDate: String, $endDate: String, $status: String, $search: String, $limit: Int, $offset: Int) {
  grantExecutionLogs(grant: $grant, start_date: $startDate, end_date: $endDate, status: $status, search: $search, limit: $limit, offset: $offset) {
    total
    items {
      execution_id operation kind version transport service_id service_slug
      status status_code attempt principal_id grant_id grant_name
      token_id parent_token_id bucket_id bucket_name auth_connection_id
      error_code error_message error_retryable
      action_required_type action_required_reason action_required_service
      has_input has_output created_at completed_at latency_ms provider_latency_ms engine_latency_ms
    }
  }
}`;

const GET_EXECUTION_LOG_PAYLOAD_QUERY = `query GetExecutionLogPayload($execution_id: ID!) {
  executionLogPayload(execution_id: $execution_id) {
    execution_id input_json output_json selector_json pagination_json
  }
}`;

const LIST_OIDC_PROVIDERS_QUERY = `query ListOIDCProviders {
  oidcProviders {
    ${OIDC_PROVIDER_GRAPHQL_FIELDS}
  }
}`;

const GET_OIDC_PROVIDER_QUERY = `query GetOIDCProvider($ref: String!) {
  oidcProvider(ref: $ref) {
    ${OIDC_PROVIDER_GRAPHQL_FIELDS}
  }
}`;

export type BillingState = {
  available: boolean;
  hosted_engine?: boolean;
  plan: string;
  status: string;
  access_until: string | null;
  cancel_at_period_end: boolean;
  subscription_plan?: string;
  pending_plan?: string;
  pending_change?: "" | "scheduled" | "awaiting_payment";
  change_at?: string | null;
  plans: Array<{ id: string; name: string; monthly_price_cents: number; currency: string; entitlements?: Record<string, number | boolean | string> }>;
};
