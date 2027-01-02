import { IntegrationDetailHeader } from "~/components/integration-details/IntegrationDetailHeader";
import { ServiceLifecycleEditor, ServiceLifecycleNotice } from "~/components/integration-details/ServiceLifecycleEditor";
import { ServiceDetailsEditor } from "~/components/integration-details/ServiceDetailsEditor";
import { PageBackLink } from "~/components/layout/PageBackLink";
import { AgentServiceImport } from "~/components/integration-details/AgentServiceImport";
import { CopyButton, CopyValue } from "~/components/CopyValue";
import { CreateAppMenu } from "~/components/apps/CreateAppMenu";
import { createContext, useContext, useState, useEffect, useRef } from "react";
import { AuthNameField } from "~/components/AuthNameField";
import {
  useParams,
  useSearchParams,
  useLoaderData,
  useRouteLoaderData,
  useLocation,
  type MetaFunction,
} from "@remix-run/react";

function serviceMetaTitle(service?: Service | null) {
  if (!service?.name) return "Service details - Fused";
  return `${service.name.charAt(0).toUpperCase() + service.name.slice(1)} - Fused`;
}

function serviceMetaDescription(service?: Service | null) {
  if (service?.description) return service.description;
  const name = service?.name
    ? service.name.charAt(0).toUpperCase() + service.name.slice(1)
    : "";
  return `Explore the ${name} API integration on Fused — generate typed SDKs, webhook receivers, and MCP servers.`;
}

function serviceMetaURL(service: Service | null | undefined, provider?: string) {
  const providerSegment = provider ? `${provider}/` : "";
  const serviceSegment = service?.slug ?? service?.id ?? "";
  return `https://usefused.com/integrations/${providerSegment}${serviceSegment}`;
}

export const meta: MetaFunction<typeof clientLoader> = ({
  data,
  matches,
  params,
}) => {
  const service = data?.initialServiceData?.service;
  const title = serviceMetaTitle(service);
  const description = serviceMetaDescription(service);
  // params.provider is only present when this meta function is reused by
  // integrations.$provider.$id.tsx (the cross-account public-browsing route).
  const url = serviceMetaURL(service, params.provider);

  const parentMeta = matches
    .filter((m) => m.id === "root")
    .flatMap((m) => m.meta ?? []);
  const inheritedMeta = parentMeta.filter((m) => {
    const name = "name" in m ? m.name : undefined;
    const property = "property" in m ? m.property : undefined;
    return (
      !("title" in m) &&
      name !== "description" &&
      !String(property ?? "").startsWith("og:") &&
      !String(name ?? "").startsWith("twitter:")
    );
  });

  return [
    ...inheritedMeta,
    { title },
    { name: "description", content: description },
    { property: "og:type", content: "website" },
    { property: "og:site_name", content: "Fused" },
    { property: "og:title", content: title },
    { property: "og:description", content: description },
    { property: "og:url", content: url },
    { name: "twitter:card", content: "summary" },
    { name: "twitter:title", content: title },
    { name: "twitter:description", content: description },
  ];
};
import {
  api,
  type ServiceGenerationResult,
  type DriftSnapshot,
  type IntegrationObject,
  type Service,
  type ServiceVersion,
  type SpecificationImportPlan,
  type WebhookEventEntry,
  type WebhookAnalyticsSummary,
  type EngineExecutionEventEntry,
  type EngineExecutionAnalyticsSummary,
  type ServiceConsumerEntry,
  type AuthConfig,
} from "~/lib/api";
import { canEditWebhook } from "~/lib/webhook-editor-draft";
import { WebhookDefinitionEditor } from "~/components/webhooks/WebhookDefinitionEditor";
import { ServiceEndpointImport } from "~/components/integration-details/ServiceEndpointImport";
import McpCatalogTab from "~/components/mcp/McpCatalogTab";
import ServiceAgentTab from "~/components/agents/ServiceAgentTab";
import EndpointsTab from "~/components/EndpointsTab";
import WebhooksTab from "~/components/WebhooksTab";
import ActivityTab from "~/components/AnalyticsTab";
import EndpointDetailsSidebar from "~/components/EndpointDetailsSidebar";
import { VersionSelector } from "~/components/integration-details/VersionSelector";
import {
  Check,
  Copy,
  Loader2,
  MessageSquare,
  Share2,
  Briefcase,
  ChevronDown,
  Globe2,
  Lock,
  Trash2,
} from "lucide-react";
import {
  ImportWarningPanel,
  ServiceHeaderWarningIcon,
} from "~/components/ImportWarnings";
import { NotificationBanner } from "~/components/notifications/NotificationBanner";
import { useWorkspaceNotifications } from "~/components/notifications/useWorkspaceNotifications";
import { isPending, matchesService } from "~/components/notifications/notificationHelpers";
import { useToast } from "~/components/Toast";
import { formatDuration, formatServiceName } from "~/lib/format";
import { ServiceIcon } from "~/components/ServiceIcon";
import { useEndpointSearch } from "~/hooks/useEndpointSearch";
import { useResourceLoader } from "~/hooks/useResourceLoader";

import { redirect } from "@remix-run/react";
import { APIRequestError } from "~/lib/authorization-error";
import {
  RATE_LIMIT_GRAPHQL_FIELDS,
  rateLimitAlgorithmLabel,
  rateLimitPolicyName,
  rateLimitPolicyQuotaLabel,
  rateLimitSummary,
} from "~/lib/rate-limit";
import { RETRY_GRAPHQL_FIELDS, retrySummary } from "~/lib/retry-policy";
import { oauth2FlowEntries, oauth2ScopeNames } from "~/lib/oauth2-flows";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import {
  hasResourcePermission,
  hasWorkspacePermission,
} from "~/lib/current-actor-access";

function requireRemoteSource(sourceURL?: string): string {
  const value = sourceURL || "";
  if (!value.startsWith("http://") && !value.startsWith("https://")) {
    throw new Error(
      "This source cannot be refreshed from a URL. Import the corrected specification instead."
    );
  }
  return value;
}

function resolveProviderVersion(
  selected: string | null,
  versions: ServiceVersion[]
): string {
  const target =
    selected ||
    versions.find((item) => item.status === "public")?.name ||
    versions[0]?.name;
  if (!target) throw new Error("The provider version could not be resolved.");
  return target;
}

/** Source refreshes expose the same correction review as newly imported services. */
function importPlanConfirmation(plan: SpecificationImportPlan): string {
  // Explain each correction in the text confirmation used by source refreshes.
  const notes = (plan.diagnostics ?? []).map(function describeCorrection(item) {
    // Incomplete schemas remain limitations even when the rest of the import is usable.
    const label = item.disposition === "incomplete" ? "Unspecified" : item.correction ? "Corrected" : "Review note";
    return `${label}: ${item.message}\nSource: ${item.pointer ?? "document"}`;
  });
  return [`${plan.action} ${plan.target_version}: ${plan.diff.added} added, ${plan.diff.changed} changed, ${plan.diff.removed} removed.`, ...notes, "Apply this import?"].join("\n\n");
}

function isUUID(value?: string): boolean {
  return (
    !!value &&
    /^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(
      value
    )
  );
}

function canManageService(
  isAuth: boolean,
  isOwner: boolean | undefined,
  routeId?: string,
  provider?: string
): boolean {
  if (!isAuth) return false;
  if (isOwner !== false) return true;
  // A provider-less slug lookup is scoped to the caller's own account in the
  // Registry resolver, so it is owner-capable even if a stale GraphQL payload
  // reports the historical is_owner column as false.
  return !provider && !!routeId && !isUUID(routeId);
}

type DetailTab = "endpoints" | "webhooks" | "mcp" | "agent" | "analytics";

function resolvedRouteID(loaderID: string | null | undefined, routeID?: string) {
  return loaderID ?? routeID;
}

/** Admits all supported service tabs from the URL, including MCP and Agent views. */
function resolvedDetailTab(value: string | null): DetailTab {
  const tabs: DetailTab[] = ["endpoints", "webhooks", "mcp", "agent", "analytics"];
  // Unknown links retain the ordinary operations landing view.
  return tabs.includes(value as DetailTab) ? (value as DetailTab) : "endpoints";
}

function positivePage(value: string | null): number {
  const page = Number.parseInt(value ?? "1", 10);
  return Number.isNaN(page) || page < 1 ? 1 : page;
}

function serviceNotificationsFor(
  serviceId: string | undefined,
  notifications: ReturnType<typeof useWorkspaceNotifications>["unresolved"]
) {
  if (!serviceId) return [];
  return notifications.filter(
    (item) => isPending(item) && matchesService(item, serviceId)
  );
}

function selectedServiceVersions(
  current: ServiceVersion[] | undefined,
  initial: ServiceVersion[] | undefined
) {
  return current ?? initial ?? [];
}

function selectedVersionName(version: string, fallback?: string) {
  return version || fallback || "";
}

// routeAuthenticated normalizes optional root-loader session state.
function routeAuthenticated(rootData?: { isAuth: boolean }): boolean {
  return Boolean(rootData?.isAuth);
}

// initialDetailService extracts the nullable service returned by the loader.
function initialDetailService(data: InitialServicePayload): Service | null {
  return data?.service || null;
}

// detailServiceVersions chooses refreshed rows before loader bootstrap rows.
function detailServiceVersions(
  result: ServiceGenerationResult | null,
  initialData: InitialServicePayload
): ServiceVersion[] {
  return selectedServiceVersions(
    generatedServiceVersions(result),
    initialData?.serviceVersions
  );
}

// detailSelectedVersion resolves the URL pin against the effective version.
function detailSelectedVersion(
  requested: string,
  result: ServiceGenerationResult | null,
  initialService: Service | null
): string {
  return selectedVersionName(
    requested,
    generatedService(result)?.current_service_version ||
      initialService?.current_service_version
  );
}

// queryValue returns a stable empty string for absent optional URL state.
function queryValue(params: URLSearchParams, key: string): string {
  return params.get(key) || "";
}

// serviceReadAllowed checks the exact service grant only after identity exists.
function serviceReadAllowed(
  access: Parameters<typeof hasResourcePermission>[0],
  serviceId?: string
): boolean {
  return hasResourcePermission(access, "service.read", "SERVICE", serviceId || "");
}

// activityReadAllowed combines service visibility with workspace audit access.
function activityReadAllowed(
  access: Parameters<typeof hasWorkspacePermission>[0],
  canReadService: boolean
): boolean {
  return canReadService && hasWorkspacePermission(access, "audit.read");
}

function endpointTotal(
  searchResults: IntegrationObject[] | null,
  service: Service
): number {
  if (searchResults !== null) return searchResults.length;
  return (
    service.resources?.reduce(
      (sum: number, resource) => sum + (resource.endpointCount || 0),
      0
    ) ?? 0
  );
}

function serviceStatus(integrations: IntegrationObject[]) {
  return integrations.some((integration) => integration.status === "drifted")
    ? "drifted"
    : "active";
}

function serviceStatusColor(status: string) {
  const colors: Record<string, string> = {
    active: "bg-green-50 text-green-700",
    drifted: "bg-yellow-50 text-yellow-700",
    updating: "bg-blue-50 text-blue-700",
  };
  return colors[status] ?? "bg-slate-50 text-slate-700";
}

type InitialServicePayload = {
  service?: Service | null;
  serviceVersions?: ServiceVersion[];
} | null;

function loaderInitialData(loaderData: {
  initialServiceData?: InitialServicePayload;
} | undefined): InitialServicePayload {
  return loaderData ? loaderData.initialServiceData ?? null : null;
}

function loaderResolvedID(
  loaderData: { resolvedId?: string | null } | undefined,
  routeID?: string
) {
  return resolvedRouteID(loaderData ? loaderData.resolvedId : null, routeID);
}

function loaderErrorMessage(loaderData: { error?: string | null } | undefined) {
  return loaderData ? loaderData.error ?? "" : "";
}

function generatedService(result: ServiceGenerationResult | null) {
  return result ? result.service : undefined;
}

function generatedServiceVersions(result: ServiceGenerationResult | null) {
  return result ? result.serviceVersions : undefined;
}

function serviceResources(result: ServiceGenerationResult | null) {
  return result ? result.service.resources : undefined;
}

function webhookRequestParams(input: {
  serviceId: string;
  page: number;
  limit: number;
  eventName: string;
  startDate: string;
  endDate: string;
}): Parameters<typeof api.workspace.listWebhookEvents>[0] {
  const params: Parameters<typeof api.workspace.listWebhookEvents>[0] = {
    serviceId: input.serviceId,
    limit: input.limit,
    offset: (input.page - 1) * input.limit,
  };
  if (input.eventName) params.eventName = input.eventName;
  if (input.startDate) params.startDate = new Date(input.startDate).toISOString();
  if (input.endDate) {
    const end = new Date(input.endDate);
    end.setHours(23, 59, 59, 999);
    params.endDate = end.toISOString();
  }
  return params;
}

function OAuth2FlowDetails({ auth }: { auth: AuthConfig }) {
  const entries = oauth2FlowEntries(auth);
  if (entries.length === 0) return null;

  return (
    <div className="mt-2 space-y-2">
      {entries.map(([name, flow]) => {
        const scopes = oauth2ScopeNames(flow);
        return (
          <div key={name} className="min-w-0 rounded-md border border-slate-200 bg-white p-2">
            <div className="flex justify-between">
              <span className="text-slate-500">Flow</span>
              <span className="font-medium text-slate-900">{name}</span>
            </div>
            {scopes.length > 0 && (
              <div className="mt-2 min-w-0">
                <span className="mb-1 block text-slate-500">Scopes ({scopes.length})</span>
                <ul className="max-h-40 divide-y divide-slate-100 overflow-y-auto overscroll-contain rounded-md border border-slate-200 [scrollbar-gutter:stable]">
                  {scopes.map((scope) => (
                    <li key={scope} className="break-words px-2 py-1.5 font-mono text-[11px] leading-4 text-slate-700">
                      {scope}
                    </li>
                  ))}
                </ul>
              </div>
            )}
          </div>
        );
      })}
    </div>
  );
}

// serviceDetailQuery keeps initial and refreshed service reads on one schema projection.
function serviceDetailQuery(provider?: string): string {
  if (provider) {
    return `
      query($id: String!, $version: String, $provider: String) {
        service(id: $id, version: $version, provider: $provider) {
          id name slug description icon_url base_url current_service_version servers { url description environment is_default }
          is_public watch_for_drift created_at updated_at source_url import_method
          import_warnings { id endpoint_id method path operation_id reasons recommendation source created_at }
          auth_configs {
            name type scheme basic_password_mode location key_name open_id_connect_url oauth2_metadata_url
            deprecated token_endpoint_auth_method token_request_media_type pkce_required scopes_delimiter
            extra_auth_params extra_token_params refresh_token_rotates oauth2_flows strategy policy_provenance
          }
          event_extraction_path
          incoming_webhook_config { auth_type auth_location auth_key_name signature_header }
          rate_limit { ${RATE_LIMIT_GRAPHQL_FIELDS} }
          retry_config { ${RETRY_GRAPHQL_FIELDS} }
          default_headers provider { name handle } canonical_ref is_owner webhook_count endpoint_count
          webhooks { id name description method request_body }
          resources { id name endpointCount }
          mcp_catalog
          agent_card
        }
        serviceVersions(serviceId: $id, provider: $provider) { id name is_public status created_at updated_at mcp_catalog agent_card }
      }
    `;
  }
  return `
    query($id: String!, $version: String) {
      service(id: $id, version: $version) {
        id name slug description icon_url base_url current_service_version servers { url description environment is_default }
        is_public watch_for_drift created_at updated_at source_url import_method
        import_warnings { id endpoint_id method path operation_id reasons recommendation source created_at }
        auth_configs {
          name type scheme basic_password_mode location key_name open_id_connect_url oauth2_metadata_url
          deprecated token_endpoint_auth_method token_request_media_type pkce_required scopes_delimiter
          extra_auth_params extra_token_params refresh_token_rotates oauth2_flows strategy policy_provenance
        }
        event_extraction_path
        incoming_webhook_config { auth_type auth_location auth_key_name signature_header }
        rate_limit { ${RATE_LIMIT_GRAPHQL_FIELDS} }
        retry_config { ${RETRY_GRAPHQL_FIELDS} }
        default_headers provider { name handle } canonical_ref is_owner webhook_count endpoint_count
        webhooks { id name description method request_body }
        resources { id name endpointCount }
        mcp_catalog
        agent_card
      }
      serviceVersions(serviceId: $id) { id name is_public status created_at updated_at mcp_catalog agent_card }
    }
  `;
}

function canonicalServiceRedirect(
  id: string,
  provider: string | undefined,
  service: Service | null | undefined,
  search: string
) {
  if (!isUUID(id) || !service?.slug || service.slug === id) return null;
  const prefix = provider ? `/integrations/${provider}` : "/integrations";
  return redirect(`${prefix}/${service.slug}${search}`);
}

function loaderErrorRedirect(
  error: unknown,
  isAuthenticated: boolean,
  next: string
) {
  if (
    isAuthenticated &&
    error instanceof APIRequestError &&
    error.status === 401
  ) {
    // Session status clears invalid cookies on the login page. A permission
    // denial is intentionally not a logout because the session remains valid.
    throw redirect(`/login?next=${encodeURIComponent(next)}`);
  }
  return error instanceof Error ? error.message : "";
}

export const clientLoader = async ({
  params,
  request,
}: {
  params: { id?: string; provider?: string };
  request: Request;
}) => {
  const id = params.id;
  // provider is only ever present when this loader is reused by
  // integrations.$provider.$id.tsx (the cross-account public-browsing
  // route) -- this file's own single-segment route never has it, so every
  // branch below behaves exactly as before whenever provider is undefined.
  const provider = params.provider;
  if (!id)
    return { resolvedId: null, initialServiceData: null, error: "No ID provided" };

  const session = await api.auth.session().catch(() => ({ authenticated: false }));
  const isAuthenticated = session.authenticated;
  const url = new URL(request.url);
  const version = url.searchParams.get("version");

  let initialServiceData = null;
  let resolvedId = id;
  let error = null;
  try {
    const variables: Record<string, string> = {
      id,
      version: version ?? "",
    };
    if (provider) variables.provider = provider;
    const res = await api.graphql<{
      service: Service | null;
      serviceVersions?: ServiceVersion[];
    }>(serviceDetailQuery(provider), variables);
    initialServiceData = res;

    if (!initialServiceData.service && !isAuthenticated) {
      return redirect(
        `/login?next=${encodeURIComponent(url.pathname + url.search)}`
      );
    }

    // The resolver returns the canonical UUID; use it so client always has the UUID
    if (initialServiceData.service?.id) {
      resolvedId = initialServiceData.service.id;
    }

    // Redirect UUID-based URLs to the canonical slug URL (preserving the
    // provider segment, if this is the cross-account route).
    const canonicalRedirect = canonicalServiceRedirect(
      id,
      provider,
      initialServiceData.service,
      url.search
    );
    if (canonicalRedirect) return canonicalRedirect;
  } catch (err) {
    error = loaderErrorRedirect(
      err,
      isAuthenticated,
      url.pathname + url.search
    );
  }

  return {
    resolvedId,
    initialServiceData,
    error,
  };
};

function Badge({ label, color }: { label: string; color: string }) {
  return (
    <span
      className={`inline-flex items-center px-2 py-0.5 rounded text-xs font-medium ${color}`}
    >
      {label}
    </span>
  );
}

// AddToWorkspaceButton — S2.
// Handles the "Add to Workspace" CTA for authenticated non-owners.
// The button exposes the bounded activation state and transitions to "Added ✓" only after Engine confirmation.
// State is component-local because: (a) the workspace service list is not
// rendered on this page, so no global state needs updating; (b) a page refresh
// naturally re-derives the true state from the Engine if needed.
function AddToWorkspaceButton({
  serviceId,
  serviceName,
  versionTag,
  onAdded,
}: {
  serviceId: string;
  serviceName: string;
  versionTag?: string | null;
  onAdded?: () => void;
}) {
  const [added, setAdded] = useState(false);
  const [adding, setAdding] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const canPinVersion = Boolean(versionTag);

  // handleAdd admits only one version-pinned activation from this detail page at a time.
  const handleAdd = async () => {
    // Duplicate clicks and services without a concrete version cannot start an ambiguous activation.
    if (added || adding || !versionTag) return;
    setAdding(true);
    setError(null);
    try {
      await api.workspace.addService(serviceId, serviceName, versionTag);
      setAdded(true);
      onAdded?.();
    } catch (e) {
      setError(e instanceof Error ? e.message : "Failed to add service");
    } finally {
      setAdding(false);
    }
  };

  // Confirmed membership replaces the mutation control permanently for this page instance.
  if (added) {
    return (
      <span
        className="inline-flex items-center gap-1.5 px-3 py-1.5 text-sm font-medium bg-green-600 text-white rounded-md shadow-sm"
        data-track="add_to_workspace_success"
      >
        <Check className="w-3.5 h-3.5" />
        Added ✓
      </span>
    );
  }

  return (
    <div className="flex flex-col items-end gap-1.5">
      <button
        id="add-to-workspace-btn"
        onClick={handleAdd}
        disabled={adding || !canPinVersion}
        aria-busy={adding}
        className="inline-flex items-center gap-1.5 px-3 py-1.5 text-sm font-medium border border-slate-300 text-slate-700 hover:bg-slate-50 hover:border-slate-400 rounded-md transition-colors shadow-sm disabled:opacity-50 disabled:cursor-wait"
        data-track="add_to_workspace"
        title={`Add ${serviceName} to your workspace`}
      >
        {/* Detail activation uses the same explicit progress language as the catalogue card. */}
        {adding && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
        {adding ? "Adding…" : "Add to workspace"}
      </button>
      {/* Errors remain readable outside the disabled control instead of expanding its click target. */}
      {error && <span className="max-w-sm text-right text-xs text-red-500">{error}</span>}
    </div>
  );
}

// useIntegrationDetailModel owns version-pinned service detail state and actions.
/** Builds the service-detail state while keeping protected activity reads gated. */
function useIntegrationDetailModel() {
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const loaderData = useLoaderData<typeof clientLoader>();
  const { id: paramId, provider } = useParams<{
    id: string;
    provider?: string;
  }>();
  const location = useLocation();
  const id = loaderResolvedID(loaderData, paramId);
  const rootData = useRouteLoaderData<{ isAuth: boolean }>("root");
  const isAuth = routeAuthenticated(rootData);
  const initialServiceData = loaderInitialData(loaderData);
  const initialService = initialDetailService(initialServiceData);

  const [res, setRes] = useState<ServiceGenerationResult | null>(() => {
    if (initialService) {
      return {
        service: initialService,
        integrations: [],
      };
    }
    return null;
  });

  useEffect(() => {
    const service = initialServiceData?.service;
    if (!service) return;
    setRes((prev) => {
      if (!prev)
        return {
          service,
          integrations: [],
        };

      const newService = { ...prev.service, ...service };

      return {
        ...prev,
        service: newService,
      };
    });
  }, [initialServiceData]);

  // Only the loaded service row gives us the Engine/Registry UUID. The route
  // param may be a slug, so UUID-only admin panels must wait for `res`.
  const serviceId = generatedService(res)?.id;
  const canReadService = serviceReadAllowed(access, serviceId);
  const canReadActivity = activityReadAllowed(access, canReadService);

  const [workspaceServiceActive, setWorkspaceServiceActive] = useState<
    boolean | null
  >(null);
  const [removingWorkspaceService, setRemovingWorkspaceService] = useState(false);

  useEffect(() => {
    // Anonymous viewers never have a local workspace action to resolve.
    if (!isAuth) {
      setWorkspaceServiceActive(false);
      return;
    }
    // An unresolved Registry identity cannot be compared safely with local membership.
    if (!serviceId) {
      setWorkspaceServiceActive(null);
      return;
    }
    let cancelled = false;
    setWorkspaceServiceActive(null);
    api.workspace
      .getServiceIds()
      .then((serviceIDs) => {
        // A stale response cannot replace membership for a newly selected service.
        if (!cancelled) {
          setWorkspaceServiceActive(serviceIDs.includes(serviceId));
        }
      })
      .catch(() => {
        // Dependency failure is unknown membership, never proof that an Add action is valid.
        if (!cancelled) setWorkspaceServiceActive(null);
      });
    // Effect cleanup fences the asynchronous membership result after route identity changes.
    return () => {
      cancelled = true;
    };
  }, [isAuth, serviceId]);

  /** Confirms consumer removal; owners manage deletion through Registry lifecycle instead. */
  async function handleRemoveFromWorkspace() {
    // Require resolved non-owner identity so a stale action cannot remove an owner's local membership.
    if (!serviceId || !res || res.service.is_owner !== false || workspaceServiceActive !== true || removingWorkspaceService) return;
    const confirmed = await toast.confirm("Remove this service from the workspace? Apps using it may stop working.");
    // Cancelling leaves membership and the current detail context untouched.
    if (!confirmed) return;
    setRemovingWorkspaceService(true);
    try {
      await api.workspace.removeService(serviceId);
      setWorkspaceServiceActive(false);
      toast.success("Service removed from workspace.");
    } catch (cause) {
      toast.error(cause instanceof Error ? cause.message : "Failed to remove service from workspace");
    } finally {
      setRemovingWorkspaceService(false);
    }
  }

  const [drift, setDrift] = useState<DriftSnapshot[]>([]);
  const [loading, setLoading] = useState(
    !initialService
  );
  const [error, setError] = useState(loaderErrorMessage(loaderData));
  const [driftAction, setDriftAction] = useState<string | null>(null);
  const [showShareMenu, setShowShareMenu] = useState(false);
  const shareMenuRef = useRef<HTMLDivElement>(null);
  const [showVisibilityMenu, setShowVisibilityMenu] = useState(false);
  const visibilityMenuRef = useRef<HTMLDivElement>(null);

  // Close header menus when clicking outside.
  useEffect(() => {
    function handleClickOutside(event: MouseEvent) {
      if (
        shareMenuRef.current &&
        !shareMenuRef.current.contains(event.target as Node)
      ) {
        setShowShareMenu(false);
      }
      if (
        visibilityMenuRef.current &&
        !visibilityMenuRef.current.contains(event.target as Node)
      ) {
        setShowVisibilityMenu(false);
      }
    }
    document.addEventListener("mousedown", handleClickOutside);
    return () => document.removeEventListener("mousedown", handleClickOutside);
  }, []);

  const [savingDrift, setSavingDrift] = useState(false);

  const [selectedEndpoint, setSelectedEndpoint] =
    useState<IntegrationObject | null>(null);

  const [searchParams, setSearchParams] = useSearchParams();
  // The selected provider version is URL-addressable so client-side refreshes
  // preserve the same immutable contract view as the initial loader.
  const version = queryValue(searchParams, "version");
  const serviceVersions = detailServiceVersions(res, initialServiceData);
  const selectedVersion = detailSelectedVersion(version, res, initialService);
  const currentVersionEntry = serviceVersions.find(
    (item) => item.name === selectedVersion
  );

  const {
    resourceVersions,
    setResourceVersions,
    expandedResources,
    integrationsByResource,
    loadingResources,
    hasMoreResources,
    toggleResource,
    loadMoreEndpoints,
  } = useResourceLoader(serviceId, currentVersionEntry?.id);

  const [serviceImport, setServiceImport] = useState<"endpoints" | "webhooks" | null>(null);
  const [mcpImportRequest, setMcpImportRequest] = useState(0);
  const [agentImportRequest, setAgentImportRequest] = useState(0);
  // Changing service or version cannot carry an owner action into another destination.
  useEffect(() => {
    setServiceImport(null);
    setMcpImportRequest(0);
    setAgentImportRequest(0);
  }, [serviceId, version]);
  const activeTab = resolvedDetailTab(searchParams.get("tab"));
  const urlWPage = positivePage(searchParams.get("wPage"));
  const urlWStartDate = queryValue(searchParams, "wStartDate");
  const urlWEndDate = queryValue(searchParams, "wEndDate");
  const [isClientFetchingTab, setIsClientFetchingTab] = useState(false);

  // Preserve the selected service version while navigating supported detail tabs.
  const handleTabChange = (tab: DetailTab) => {
    // Tab navigation closes an unfinished import entry point before switching context.
    setServiceImport(null);
    setSearchParams(
      (prev) => {
        prev.set("tab", tab);
        return prev;
      },
      { replace: true, preventScrollReset: true }
    );
  };

  useEffect(() => {
    if (workspaceServiceActive === false && activeTab === "analytics") {
      handleTabChange("endpoints");
    }
  }, [workspaceServiceActive, activeTab]);

  // Routes an owner surface-import action from the header menu to the right drawer or protocol tab.
  const openSurfaceImport = (kind: "endpoints" | "webhooks" | "mcp" | "agent") => {
    // OpenAPI/GraphQL endpoints and webhooks mount their slide-over editors directly on the current view.
    if (kind === "endpoints" || kind === "webhooks") {
      setServiceImport(kind);
      return;
    }
    // MCP and A2A Agent Card imports switch to their protocol tab and immediately open its import drawer.
    handleTabChange(kind);
    if (kind === "mcp") {
      setMcpImportRequest((n) => n + 1);
    } else {
      setAgentImportRequest((n) => n + 1);
    }
  };

  const syncWebhookParams = (params: {
    page?: number;
    startDate?: string;
    endDate?: string;
  }) => {
    setSearchParams(
      (prev) => {
        if (params.page !== undefined) {
          if (params.page <= 1) prev.delete("wPage");
          else prev.set("wPage", String(params.page));
        }
        if (params.startDate !== undefined) {
          if (!params.startDate) prev.delete("wStartDate");
          else prev.set("wStartDate", params.startDate);
        }
        if (params.endDate !== undefined) {
          if (!params.endDate) prev.delete("wEndDate");
          else prev.set("wEndDate", params.endDate);
        }
        return prev;
      },
      { replace: true, preventScrollReset: true }
    );
  };

  const [webhookEvents, setWebhookEvents] = useState<WebhookEventEntry[]>([]);
  const [webhookPage, setWebhookPage] = useState(urlWPage);
  const [webhookTotal, setWebhookTotal] = useState(0);
  const webhookLimit = 10;
  const [webhookFilterEvent, setWebhookFilterEvent] = useState<string>("");
  const [webhookStartDate, setWebhookStartDate] =
    useState<string>(urlWStartDate);
  const [webhookEndDate, setWebhookEndDate] = useState<string>(urlWEndDate);
  const [webhookAnalytics, setWebhookAnalytics] = useState<WebhookAnalyticsSummary | null>(null);
  const [executionEvents, setExecutionEvents] = useState<EngineExecutionEventEntry[]>([]);
  const [executionTotal, setExecutionTotal] = useState(0);
  const [executionPage, setExecutionPage] = useState(1);
  const executionLimit = 10;
  const [executionTransport, setExecutionTransport] = useState("");
  const [executionStatus, setExecutionStatus] = useState("");
  const [executionAnalytics, setExecutionAnalytics] = useState<EngineExecutionAnalyticsSummary | null>(null);
  const [dependentSDKs, setDependentSDKs] = useState<ServiceConsumerEntry[]>([]);
  const [dependentMCPs, setDependentMCPs] = useState<ServiceConsumerEntry[]>([]);
  const {
    searchQuery,
    setSearchQuery,
    isSearching,
    searchResults,
    hasMoreSearch,
    handleSearch,
    loadMoreSearchResults,
    handleClearSearch,
  } = useEndpointSearch(
    serviceId,
    selectedVersion,
    res,
    integrationsByResource
  );

  // Contextual notification banner: filtered to just this service, via the
  // same matchesService rule the SDK/MCP-page banner mirrors with
  // matchesConfig. Complements (doesn't replace) the general bell in the
  // shared layout -- see plans/plan-service-changelog.md's Phase 4.
  const {
    unresolved: allNotifications,
    serviceRefs: notificationServiceRefs,
    markRead: markNotificationRead,
    dismiss: dismissNotification,
    canUpdate: canUpdateNotifications,
  } = useWorkspaceNotifications(isAuth);
  // Detail banners are action-oriented. Acknowledged items remain available
  // in the bell and full notifications page, but should not interrupt a
  // service view after the user has already marked them read.
  const serviceNotifications = serviceNotificationsFor(
    serviceId,
    allNotifications
  );

  useEffect(() => {
    if (selectedEndpoint?.status === "drifted") {
      const queryStr = `
        query($serviceId: String!) {
          driftSnapshots(serviceId: $serviceId) {
            id
            integration_object_id
            detected_at
            status
            diff {
              field
              old_value
              new_value
              severity
              description
            }
          }
        }
      `;
      // We pass the service ID since the backend driftSnapshots takes serviceId
      // and returns all pending drift snapshots for that service.
      if (id) {
        api
          .graphql<{ driftSnapshots: DriftSnapshot[] }>(queryStr, { serviceId })
          .then((res) => setDrift(res.driftSnapshots))
          .catch(console.error);
      }
    } else {
      setDrift([]);
    }
  }, [selectedEndpoint, id]);

  useEffect(() => {
    // Fetch full endpoint details when sidebar opens, only if not already loaded.
    if (
      selectedEndpoint &&
      !selectedEndpoint.isWebhook &&
      !selectedEndpoint._detailsLoaded &&
      currentVersionEntry?.id
    ) {
      api
        .graphql<{ integration: IntegrationObject }>(
          `
        query($id: String!, $serviceId: String!, $serviceVersionId: String!) {
          integration(id: $id, serviceId: $serviceId, service_version_id: $serviceVersionId) {
            id
            description
            stable_key
            normalized_path
            provider_protocol
            operation_kind
            parameters {
              name
              in
              required
              type
              description
              path_encoding
            }
            request_content
            responses
            security_requirements { schemes { scheme scopes } server_selection }
            pagination { version limits { max_pages max_items max_bytes max_duration_ms } }
            graphql_query
          }
        }
      `,
          {
            id: selectedEndpoint.id,
            serviceId: selectedEndpoint.service_id,
            serviceVersionId: currentVersionEntry?.id,
          }
        )
        .then((data) => {
          // Merge fetched detail fields onto the existing list item object.
          if (data.integration) {
            setSelectedEndpoint((prev) =>
              prev && prev.id === data.integration.id
                ? { ...prev, ...data.integration, _detailsLoaded: true }
                : prev
            );
          } else {
            // Integration not found — mark as loaded to prevent infinite retries.
            setSelectedEndpoint((prev) =>
              prev && prev.id === selectedEndpoint.id
                ? { ...prev, _detailsLoaded: true }
                : prev
            );
          }
        })
        .catch((err) => {
          // On error, mark loaded anyway so the sidebar still renders whatever it has.
          console.error(err);
          setSelectedEndpoint((prev) =>
            prev && prev.id === selectedEndpoint.id
              ? { ...prev, _detailsLoaded: true }
              : prev
          );
        });
    }
  }, [selectedEndpoint, currentVersionEntry?.id]);

  /** Loads webhook receipts and aggregates for authorized service auditors. */
  async function loadWebhookData() {
    if (!canReadActivity) return;
    if (!isUUID(id)) return;
    if (!isAuth || workspaceServiceActive !== true) return;
    if (!serviceId) return;
    setIsClientFetchingTab(true);
    try {
      // Webhook analytics/events are Engine-owned data and are fetched
      // directly from the Engine (BACKEND_URL) via api.workspace.* -- this
      // deliberately does NOT go through api.graphql (Registry). See
      // internal/engine/api/webhook_analytics_handlers.go.
      const params = webhookRequestParams({
        serviceId,
        page: webhookPage,
        limit: webhookLimit,
        eventName: webhookFilterEvent,
        startDate: webhookStartDate,
        endDate: webhookEndDate,
      });
      const [events, analytics] = await Promise.all([
        api.workspace.listWebhookEvents(params),
        api.workspace.getWebhookAnalytics(params),
      ]);
      setWebhookEvents(events.items || []);
      setWebhookTotal(events.total || 0);
      setWebhookAnalytics(analytics);
    } catch (e) {
      console.error(e);
    } finally {
      setIsClientFetchingTab(false);
    }
  }

  /** Loads outbound execution receipts for authorized service auditors. */
  async function loadExecutionData() {
    if (!canReadActivity) return;
    if (!isAuth || workspaceServiceActive !== true || !serviceId) return;
    setIsClientFetchingTab(true);
    try {
      const params: Parameters<typeof api.workspace.listEngineExecutionEvents>[0] = {
        serviceId,
        limit: executionLimit,
        offset: (executionPage - 1) * executionLimit,
      };
      if (executionTransport) params.transport = executionTransport;
      if (executionStatus) params.status = executionStatus;
      const [events, analytics] = await Promise.all([
        api.workspace.listEngineExecutionEvents(params),
        api.workspace.getEngineExecutionAnalytics(params),
      ]);
      setExecutionEvents(events.items || []);
      setExecutionTotal(events.total || 0);
      setExecutionAnalytics(analytics);
    } catch (e) {
      console.error(e);
    } finally {
      setIsClientFetchingTab(false);
    }
  }

  useEffect(() => {
    if (activeTab === "webhooks" || activeTab === "analytics") {
      loadWebhookData();
    }
  }, [
    id,
    webhookFilterEvent,
    webhookStartDate,
    webhookEndDate,
    webhookPage,
    activeTab,
    workspaceServiceActive,
    canReadActivity,
  ]);

  useEffect(() => {
    if (activeTab === "analytics") loadExecutionData();
  }, [
    activeTab,
    serviceId,
    executionPage,
    executionTransport,
    executionStatus,
    workspaceServiceActive,
    canReadActivity,
  ]);

  /** Loads service consumers used to label authorized activity rows. */
  async function loadAnalyticsData() {
    if (!canReadActivity) return;
    if (!id) return;
    if (!isAuth || workspaceServiceActive !== true || !serviceId) return;
    setIsClientFetchingTab(true);
    try {
      const consumers = await api.workspace.listServiceConsumers(serviceId);
      // Hosted source apps share the app consumer group while MCP retains its transport grouping.
      setDependentSDKs(consumers.filter((consumer) => consumer.kind !== "mcp"));
      setDependentMCPs(consumers.filter((consumer) => consumer.kind === "mcp"));
    } catch (e) {
      console.error(e);
    } finally {
      setIsClientFetchingTab(false);
    }
  }

  useEffect(() => {
    if (activeTab === "analytics") {
      loadAnalyticsData();
    }
  }, [id, activeTab, workspaceServiceActive, canReadActivity]);

  // loadData refreshes the same service projection used by the route loader.
  async function loadData() {
    if (!id) return;

    setLoading(true);
    autoExpandedServiceId.current = null;
    // One document prevents client refreshes from drifting from loader fields.
    const queryStr = serviceDetailQuery(provider);
    const variables: Record<string, string | undefined> = {
      id: id as string,
      version,
    };
    if (provider) variables.provider = provider;
    api
      .graphql<{
        service: Service;
        serviceVersions: ServiceGenerationResult["serviceVersions"];
      }>(queryStr, variables)
      .then(async (data) => {
        const service = data.service;
        if (!service) {
          if (!isAuth) {
            window.location.href = `/login?next=${encodeURIComponent(
              location.pathname + location.search
            )}`;
            return;
          }
          throw new Error("Service not found");
        }

        setRes(() => {
          return {
            service,
            serviceVersions: data.serviceVersions || [],
            integrations: [],
          };
        });
      })
      .catch((e) => setError(e.message))
      .finally(() => setLoading(false));
  }
  useEffect(() => {
    loadData();
  }, [id, version]);

  const autoExpandedServiceId = useRef<string | null>(null);

  useEffect(() => {
    if (res?.service?.id && autoExpandedServiceId.current !== res.service.id && res?.service?.resources && res.service.resources.length > 0) {
      autoExpandedServiceId.current = res.service.id;
      const firstThree = res.service.resources.slice(0, 3);
      firstThree.forEach((resource) => {
        // Expand instead of toggle, but only if we haven't loaded it yet
        if (!integrationsByResource[resource.id] && !loadingResources[resource.id] && !expandedResources[resource.name]) {
          toggleResource(resource.id, resource.name);
        }
      });
    }
  }, [serviceId, serviceResources(res)]); // toggleResource intentionally omitted so it only triggers on service change

  useEffect(() => {
    if (res?.service?.name) {
      document.title = `${
        res.service.name.charAt(0).toUpperCase() + res.service.name.slice(1)
      } - Fused`;
    }
  }, [res]);

  async function handleApply(driftId: string) {
    if (!id || !serviceId || !res) return;
    setDriftAction(driftId);
    try {
      await refreshContractFromDrift(driftId);
    } catch (e: unknown) {
      toast.error(
        e instanceof Error ? e.message : "Failed to plan the source refresh"
      );
    } finally {
      setDriftAction(null);
    }
  }

  async function refreshContractFromDrift(driftId: string) {
    if (!res || !serviceId) return;
    const sourceURL = requireRemoteSource(res.service.source_url);
    const targetVersion = resolveProviderVersion(
      version,
      res.serviceVersions || []
    );
    const plan = await api.integrations.planImport({
      name: res.service.name,
      slug: res.service.slug,
      version: targetVersion,
      source_url: sourceURL,
    });
    const confirmed = await toast.confirm(importPlanConfirmation(plan));
    if (!confirmed) return;
    await api.integrations.applyImport(plan.plan_id, plan.review_hash);
    await api.integrations.dismissDrift(serviceId, driftId);
    setDrift((items) => items.filter((item) => item.id !== driftId));
    await loadData();
  }

  async function handleDismiss(driftId: string) {
    if (!id || !serviceId) return;
    setDriftAction(driftId);
    try {
      await api.integrations.dismissDrift(serviceId, driftId);
      setDrift((d) => d.filter((s) => s.id !== driftId));
      setRes((r) =>
        r
          ? {
              ...r,
              integrations: r.integrations.map((i) => ({
                ...i,
                status: "active",
              })),
            }
          : r
      );
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "Failed");
    } finally {
      setDriftAction(null);
    }
  }

  async function handleToggleDriftWatch(
    e: React.ChangeEvent<HTMLInputElement>
  ) {
    if (!id || !res || !serviceId) return;
    const watch = e.target.checked;
    setSavingDrift(true);
    try {
      await api.integrations.updateDriftWatch(serviceId, watch);
      setRes({ ...res, service: { ...res.service, watch_for_drift: watch } });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to update drift watch setting");
    } finally {
      setSavingDrift(false);
    }
  }

  async function handleTogglePublic() {
    if (!id || !res) return;
    try {
      const newStatus = !res.service.is_public;
      await api.integrations.updatePublic(res.service.id, newStatus);
      setRes({
        ...res,
        service: { ...res.service, is_public: newStatus },
      });
    } catch (e) {
      toast.error("Failed to update public status: " + (e instanceof Error ? e.message : String(e)));
    }
  }

  // handleToggleVersionPublic is handleTogglePublic's per-version sibling: it
  // flips is_public for just the currently viewed version (the same one
  // VersionSelector shows/selects), independent of the service-level Public
  // toggle above. Server-side, this is owner-only -- enforced by the Registry
  // handler, mirrored here by only rendering the control when canManage.
  async function handleToggleVersionPublic() {
    if (!id || !res || !currentVersionEntry) return;
    try {
      const newStatus = !currentVersionEntry.is_public;
      await api.integrations.updateVersionPublic(
        res.service.id,
        currentVersionEntry.name,
        newStatus
      );
      setRes({
        ...res,
        serviceVersions: (res.serviceVersions || []).map((v) =>
          v.name === currentVersionEntry.name ? { ...v, is_public: newStatus } : v
        ),
      });
    } catch (e) {
      toast.error("Failed to update version public status: " + (e instanceof Error ? e.message : String(e)));
    }
  }

  async function handleClearImportWarnings() {
    if (!id || !res) return;
    try {
      await api.integrations.clearImportWarnings(res.service.id);
      setRes({
        ...res,
        service: { ...res.service, import_warnings: [] },
      });
      toast.success("Import warnings cleared.");
    } catch (e) {
      toast.error("Failed to clear import warnings: " + (e instanceof Error ? e.message : String(e)));
    }
  }

  return {
    toast, loaderData, paramId, provider, id, isAuth, res, serviceId,
    access, canReadActivity,
    serviceVersions, currentVersionEntry,
    workspaceServiceActive, setWorkspaceServiceActive, removingWorkspaceService, handleRemoveFromWorkspace, drift, loading, error,
    driftAction, showShareMenu, setShowShareMenu, shareMenuRef,
    showVisibilityMenu, setShowVisibilityMenu, visibilityMenuRef, savingDrift,
    selectedEndpoint, setSelectedEndpoint, version, resourceVersions,
    setResourceVersions, expandedResources, integrationsByResource,
    loadingResources, hasMoreResources, toggleResource, loadMoreEndpoints,
    activeTab, serviceImport, setServiceImport, mcpImportRequest, agentImportRequest, openSurfaceImport, isClientFetchingTab, handleTabChange, syncWebhookParams,
    webhookEvents, webhookPage, setWebhookPage, webhookTotal, webhookLimit,
    webhookFilterEvent, setWebhookFilterEvent, webhookStartDate,
    setWebhookStartDate, webhookEndDate, setWebhookEndDate, webhookAnalytics,
    executionEvents, executionTotal, executionPage, setExecutionPage,
    executionLimit, executionTransport, setExecutionTransport, executionStatus,
    setExecutionStatus, executionAnalytics, dependentSDKs, dependentMCPs,
    searchQuery, setSearchQuery, isSearching, searchResults, hasMoreSearch,
    handleSearch, loadMoreSearchResults, handleClearSearch,
    notificationServiceRefs, markNotificationRead, dismissNotification,
    canUpdateNotifications,
    serviceNotifications, loadWebhookData, loadData, handleDismiss,
    handleApply, handleToggleDriftWatch, handleTogglePublic,
    handleToggleVersionPublic, handleClearImportWarnings,
  };
}

type DetailModel = ReturnType<typeof useIntegrationDetailModel>;

const DetailContext = createContext<DetailModel | null>(null);

function useDetail(): DetailModel {
  const detail = useContext(DetailContext);
  if (!detail) throw new Error("Integration detail context is unavailable");
  return detail;
}

export default function IntegrationDetail() {
  const detail = useIntegrationDetailModel();
  return (
    <DetailContext.Provider value={detail}>
      <DetailState />
    </DetailContext.Provider>
  );
}

function DetailState() {
  const { loading, error, res } = useDetail();
  if (loading && !res) {
    return (
      <div className="flex min-h-[400px] flex-1 flex-col items-center justify-center text-slate-400">
        <Loader2 className="mb-4 h-8 w-8 animate-spin text-blue-500" />
        <p className="animate-pulse font-medium text-slate-500">Loading service details...</p>
      </div>
    );
  }
  if (error && !res) return <p className="text-sm text-red-600">{error}</p>;
  if (!res) return null;
  return <LoadedDetail />;
}

/** Places parent navigation above owner controls and binds service and agent import review to the selected version. */
function LoadedDetail() {
  const detail = useDetail();
  const srv = detail.res!.service;
  const integrations = detail.res!.integrations ?? [];
  const overallStatus = serviceStatus(integrations);
  const importWarnings = srv.import_warnings ?? [];
  const totalEndpoints = endpointTotal(detail.searchResults, srv);

  return (
    <div className="min-w-0 space-y-5 sm:space-y-6">
      <PageBackLink to="/integrations">Back to services</PageBackLink>
      <DetailHeader
        srv={srv}
        overallStatus={overallStatus}
        importWarnings={importWarnings}
      />
      <DetailNotices srv={srv} importWarnings={importWarnings} />
      <ServiceConfiguration srv={srv} />
      <WebhookConfiguration srv={srv} />
      <DetailTabs srv={srv} totalEndpoints={totalEndpoints} />
      <ServiceMetadata srv={srv} />
      <SelectedEndpointSidebar srv={srv} />
      <ServiceImportPanels srv={srv} />
      <AgentServiceImport key={`${srv.id}:${detail.version}`} service={srv} version={selectedVersionName(detail.version, srv.current_service_version)} onSaved={detail.loadData} />
    </div>
  );
}

// DetailHeader supplies service-specific controls to the identity layout shared with agent details.
function DetailHeader({
  srv,
  overallStatus,
  importWarnings,
}: {
  srv: Service;
  overallStatus: string;
  importWarnings: NonNullable<Service["import_warnings"]>;
}) {
  const { serviceVersions } = useDetail();
  return <IntegrationDetailHeader
    title={formatServiceName(srv.name)}
    icon={<ServiceIcon name={srv.name} iconURL={srv.icon_url} />}
    identity={<ProviderIdentity srv={srv} />}
    metadata={<>
      {/* Version visibility remains owned by the existing selector and controls. */}
      <VersionSelector currentVersionTag={srv.current_service_version} versions={serviceVersions} />
      <VisibilityControl srv={srv} />
      <DriftStatusBadge status={overallStatus} />
      <ServiceHeaderWarningIcon warningCount={importWarnings.length} />
      {/* Drift-watch configuration remains unavailable in the service UI. */}
      <ShareControl serviceName={srv.name} />
    </>}
    actions={<HeaderActions srv={srv} />}
  />;
}

function DriftStatusBadge({ status }: { status: string }) {
  if (status === "active") return null;
  return <Badge label={status} color={serviceStatusColor(status)} />;
}

function ShareControl({ serviceName }: { serviceName: string }) {
  const { toast, showShareMenu, setShowShareMenu, shareMenuRef } = useDetail();
  return (
    <div className="relative" ref={shareMenuRef}>
      <button
        data-track="open_share_menu"
        onClick={() => setShowShareMenu(!showShareMenu)}
        className="rounded-md p-1.5 text-slate-400 transition-colors hover:bg-slate-100 hover:text-slate-600"
        title="Share Integration"
      >
        <Share2 className="h-4 w-4" />
      </button>
      {showShareMenu && (
        <div className="absolute right-0 top-full z-50 mt-1 w-48 overflow-hidden rounded-lg border border-slate-200 bg-white py-1 shadow-lg sm:left-0 sm:right-auto">
          <button
            data-track="share_on_twitter"
            onClick={() => {
              window.open(`https://twitter.com/intent/tweet?url=${encodeURIComponent(window.location.href)}&text=${encodeURIComponent(`Check out the ${serviceName} integration on Fused!`)}`, "_blank");
              setShowShareMenu(false);
            }}
            className="flex w-full items-center gap-2 px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50"
          >
            <MessageSquare className="h-4 w-4" /> Share on Twitter
          </button>
          <button
            data-track="share_on_linkedin"
            onClick={() => {
              window.open(`https://www.linkedin.com/sharing/share-offsite/?url=${encodeURIComponent(window.location.href)}`, "_blank");
              setShowShareMenu(false);
            }}
            className="flex w-full items-center gap-2 px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50"
          >
            <Briefcase className="h-4 w-4" /> Share on LinkedIn
          </button>
          <button
            data-track="copy_integration_link"
            onClick={() => {
              navigator.clipboard.writeText(window.location.href);
              toast.success("Link copied to clipboard");
              setShowShareMenu(false);
            }}
            className="mt-1 flex w-full items-center gap-2 border-t border-slate-100 px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50"
          >
            <Copy className="h-4 w-4 text-slate-400" /> Copy Link
          </button>
        </div>
      )}
    </div>
  );
}

// ProviderIdentity uses the canonical tag to identify the publisher without repeating its display name.
function ProviderIdentity({ srv }: { srv: Service }) {
  // Services without a canonical tag do not need an empty identity line.
  if (!srv.canonical_ref) return null;
  return (
    <div className="mt-1 flex min-w-0 flex-wrap items-center gap-1.5 text-sm text-slate-500">
      <CopyableCanonicalRef text={srv.canonical_ref} />
    </div>
  );
}

/** Keeps service-specific actions beside its title while the global notification control stays above. */
function HeaderActions({ srv }: { srv: Service }) {
  const detail = useDetail();
  return <div className="relative flex shrink-0 flex-wrap items-center gap-2">
    {/* Only confirmed workspace members with readable service metadata can enter app creation here. */}
    {detail.isAuth && detail.workspaceServiceActive === true && serviceReadAllowed(detail.access, srv.id) && <CreateAppMenu service={{ id: srv.id, name: srv.name }} />}
    <WorkspaceMembershipControl srv={srv} />
  </div>;
}

function VisibilityControl({ srv }: { srv: Service }) {
  const detail = useDetail();
  const canManage = canManageService(detail.isAuth, srv.is_owner, detail.paramId, detail.provider);
  if (!canManage) {
    return srv.is_public
      ? <Badge label="PUBLIC SERVICE" color="bg-blue-50 text-blue-700" />
      : <Badge label="PRIVATE SERVICE" color="bg-slate-100 text-slate-600" />;
  }
  return (
    <div className="relative" ref={detail.visibilityMenuRef}>
      <button
        type="button"
        aria-expanded={detail.showVisibilityMenu}
        aria-haspopup="dialog"
        onClick={() => detail.setShowVisibilityMenu((open) => !open)}
        className="inline-flex h-9 items-center gap-2 rounded-md border border-slate-200 bg-white px-3 text-sm font-medium text-slate-700 shadow-sm hover:bg-slate-50"
      >
        {srv.is_public ? <Globe2 className="h-4 w-4" /> : <Lock className="h-4 w-4 text-slate-500" />}
        {srv.is_public ? "Public service" : "Private service"}
        <ChevronDown className="h-3.5 w-3.5 text-slate-400" />
      </button>
      {detail.showVisibilityMenu && <VisibilityMenu srv={srv} />}
    </div>
  );
}

function VisibilitySwitch({
  label,
  checked,
  onClick,
}: {
  label: string;
  checked: boolean;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-label={label}
      aria-checked={checked}
      onClick={onClick}
      className={`relative mt-0.5 inline-flex h-5 w-9 shrink-0 rounded-full ${checked ? "bg-slate-900" : "bg-slate-300"}`}
    >
      <span className={`absolute top-0.5 h-4 w-4 rounded-full bg-white shadow-sm transition-transform ${checked ? "translate-x-4" : "translate-x-0.5"}`} />
    </button>
  );
}

function VisibilityMenu({ srv }: { srv: Service }) {
  const { currentVersionEntry, handleTogglePublic, handleToggleVersionPublic } = useDetail();
  return (
    <div role="dialog" aria-label="Service visibility" className="absolute left-0 top-full z-50 mt-2 w-[min(22rem,calc(100vw-2rem))] rounded-md border border-slate-200 bg-white p-4 shadow-xl xl:left-auto xl:right-0">
      <h2 className="text-sm font-semibold text-slate-900">Visibility</h2>
      <div className="mt-3 divide-y divide-slate-100">
        <div className="flex items-start justify-between gap-4 pb-3">
          <div>
            <p className="text-sm font-medium text-slate-800">Service</p>
            <p className="mt-0.5 text-xs leading-5 text-slate-500">{srv.is_public ? "Discoverable outside your workspace." : "Only your workspace can discover it."}</p>
          </div>
          <VisibilitySwitch label="Make service public" checked={Boolean(srv.is_public)} onClick={handleTogglePublic} />
        </div>
        {currentVersionEntry && (
          <div className="flex items-start justify-between gap-4 pt-3">
            <div>
              <p className="text-sm font-medium text-slate-800">Consumer access</p>
              <p className="mt-0.5 text-xs leading-5 text-slate-500">{currentVersionEntry.is_public ? "Available when the service is public." : "This version is held back from consumers."}</p>
            </div>
            <VisibilitySwitch label="Allow consumer access to this version" checked={Boolean(currentVersionEntry.is_public)} onClick={handleToggleVersionPublic} />
          </div>
        )}
      </div>
    </div>
  );
}

/** Shares one removal label while routing owners to lifecycle options and consumers to confirmation. */
function WorkspaceMembershipControl({ srv }: { srv: Service }) {
  const detail = useDetail();
  const [menuOpen, setMenuOpen] = useState(false);
  const [editingDetails, setEditingDetails] = useState(false);
  const [editingLifecycle, setEditingLifecycle] = useState(false);
  const menuRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);

  // Dismissal listeners exist only while the transient actions menu is visible.
  useEffect(() => {
    // Closed menus must not intercept pointer or keyboard activity elsewhere on the page.
    if (!menuOpen) return;
    // Outside pointer activity closes the menu without invoking its destructive command.
    function dismissOutside(event: PointerEvent) {
      // Pointer events within the disclosure belong to its trigger or menu item.
      if (!menuRef.current?.contains(event.target as Node)) setMenuOpen(false);
    }
    // Escape closes the menu and returns keyboard focus to its trigger.
    function dismissOnEscape(event: KeyboardEvent) {
      // Ordinary key presses remain available to the focused menu item.
      if (event.key !== "Escape") return;
      event.preventDefault();
      setMenuOpen(false);
      triggerRef.current?.focus();
    }
    document.addEventListener("pointerdown", dismissOutside);
    document.addEventListener("keydown", dismissOnEscape);
    // Closing or unmounting cannot leave document-level listeners behind.
    return () => {
      document.removeEventListener("pointerdown", dismissOutside);
      document.removeEventListener("keydown", dismissOnEscape);
    };
  }, [menuOpen]);

  // Anonymous and unresolved membership states must not expose a speculative mutation.
  if (!detail.isAuth || detail.workspaceServiceActive === null) return null;
  // Services outside the workspace retain the existing version-pinned activation control.
  if (detail.workspaceServiceActive === false && !srv.is_owner) {
    return <AddToWorkspaceButton serviceId={srv.id} serviceName={srv.name} versionTag={srv.current_service_version} onAdded={() => detail.setWorkspaceServiceActive(true)} />;
  }
  // Narrow the resolved identity before checking its workspace-management grant.
  const canRemove = !!detail.serviceId && hasResourcePermission(detail.access, "service.manage", "SERVICE", detail.serviceId);
  // Read-only users can see membership without being invited to attempt a forbidden removal.
  if (!canRemove) return <Badge label="IN WORKSPACE" color="bg-emerald-50 text-emerald-700" />;

  // The disclosure trigger changes presentation state without performing a workspace mutation.
  function toggleActionsMenu() {
    // The actions menu and its edit popover share an anchor and must not overlap.
    setEditingDetails(false);
    setEditingLifecycle(false);
    setMenuOpen((open) => !open);
  }

  // Editing opens a draft; only the editor's Save button persists it.
  function editDetails() { setMenuOpen(false); setEditingDetails(true); }

  // Closing discards local draft state by unmounting the editor.
  function closeDetails() { setEditingDetails(false); }

  // Reload the canonical service projection after a successful owner edit.
  function detailsSaved() { setEditingDetails(false); void detail.loadData(); }

  // Lifecycle controls remain distinct from local membership and never mutate on opening.
  function editLifecycle() { setMenuOpen(false); setEditingLifecycle(true); }
  // Closing the lifecycle editor discards unsaved date input.
  function closeLifecycle() { setEditingLifecycle(false); }
  // Reload the service and advisory notice after a persisted schedule change.
  function lifecycleSaved() { setEditingLifecycle(false); window.location.reload(); }

  // A selected destructive action closes the disclosure before confirmation begins.
  function requestWorkspaceRemoval() {
    setMenuOpen(false);
    detail.handleRemoveFromWorkspace();
  }

  const versionName = selectedVersionName(detail.version, srv.current_service_version);
  const canImportSurfaces = Boolean(
    detail.workspaceServiceActive === true &&
      canEditWebhook(srv.is_owner, detail.access) &&
      versionName
  );
  const surfaces = selectedServiceSurfaces(srv, detail.version, detail.serviceVersions);

  // Opens an additional surface import drawer or protocol tab directly from More actions.
  function startSurfaceImport(kind: "endpoints" | "webhooks" | "mcp" | "agent") {
    setMenuOpen(false);
    detail.openSurfaceImport(kind);
  }

  return (
    <div ref={menuRef} className="relative">
      <button
        ref={triggerRef}
        type="button"
        onClick={toggleActionsMenu}
        aria-label="More actions"
        aria-haspopup="menu"
        aria-expanded={menuOpen}
        className="inline-flex h-11 shrink-0 items-center gap-2 whitespace-nowrap rounded-md border border-slate-200 bg-white px-3 text-sm font-medium text-slate-700 shadow-sm transition-colors hover:bg-slate-50 sm:h-9"
      >
        More actions
        <ChevronDown className={`h-3.5 w-3.5 text-slate-400 transition-transform ${menuOpen ? "rotate-180" : ""}`} />
      </button>
      {/* Destructive workspace membership changes remain one explicit selection beyond opening the menu. */}
      {menuOpen && (
        <div role="menu" aria-label="More actions" className="absolute right-0 top-full z-40 mt-2 w-64 rounded-lg border border-slate-200 bg-white p-1.5 shadow-xl">
          {/* Let confirmed service owners attach or update additional protocol surfaces without hunting for hidden empty tabs. */}
          {canImportSurfaces && (
            <>
              <div className="px-3 py-1.5 text-[11px] font-semibold uppercase tracking-wider text-slate-400">
                Import &amp; surfaces
              </div>
              <button type="button" role="menuitem" onClick={() => startSurfaceImport("mcp")} className="block w-full rounded-md px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50">
                {surfaces.mcpCatalog ? "Update MCP server" : "Import MCP server"}
              </button>
              <button type="button" role="menuitem" onClick={() => startSurfaceImport("agent")} className="block w-full rounded-md px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50">
                {surfaces.agentCard ? "Update A2A Agent Card" : "Import A2A Agent Card"}
              </button>
              <button type="button" role="menuitem" onClick={() => startSurfaceImport("webhooks")} className="block w-full rounded-md px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50">
                {(srv.webhook_count ?? 0) > 0 ? "Update Webhooks" : "Import Webhooks"}
              </button>
              <button type="button" role="menuitem" onClick={() => startSurfaceImport("endpoints")} className="block w-full rounded-md px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50">
                Import API spec (OpenAPI / GraphQL)
              </button>
              <div className="my-1.5 border-t border-slate-100" role="separator" />
            </>
          )}
          {/* Workspace management alone does not confer ownership of a provider's service. */}
          {srv.is_owner && <button type="button" role="menuitem" onClick={editDetails} className="block w-full rounded-md px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50">Edit details</button>}
          {/* Owners manage the service lifecycle rather than removing only their workspace copy. */}
          {srv.is_owner && <button type="button" role="menuitem" onClick={editLifecycle} className="block w-full rounded-md px-3 py-2 text-left text-sm text-slate-700 hover:bg-slate-50">Remove from Workspace</button>}
          {/* Only confirmed non-owners receive the workspace-only removal action. */}
          {srv.is_owner === false && detail.workspaceServiceActive && <button
            type="button"
            role="menuitem"
            data-track="remove_workspace_service"
            onClick={requestWorkspaceRemoval}
            disabled={detail.removingWorkspaceService}
            aria-busy={detail.removingWorkspaceService}
            className="flex w-full items-center gap-2 whitespace-nowrap rounded-md px-3 py-2 text-left text-sm font-medium text-slate-950 hover:bg-slate-50 focus:bg-slate-50 disabled:cursor-wait disabled:opacity-60"
          >
            {detail.removingWorkspaceService ? <Loader2 className="h-4 w-4 animate-spin" /> : <Trash2 className="h-4 w-4" />}
            {detail.removingWorkspaceService ? "Removing…" : "Remove from Workspace"}
          </button>}
        </div>
      )}
      {/* Recheck ownership while the editor is open if permissions refresh. */}
      {editingLifecycle && srv.is_owner && <ServiceLifecycleEditor service={srv} anchor={triggerRef} onClose={closeLifecycle} onSaved={lifecycleSaved} />}
      {editingDetails && srv.is_owner && <ServiceDetailsEditor service={srv} anchor={triggerRef} onClose={closeDetails} onSaved={detailsSaved} />}
    </div>
  );
}

// DetailNotices combines service-wide lifecycle warnings with existing import and notification notices.
function DetailNotices({ srv, importWarnings }: { srv: Service; importWarnings: NonNullable<Service["import_warnings"]> }) {
  const detail = useDetail();
  const canManage = canManageService(detail.isAuth, srv.is_owner, detail.paramId, detail.provider);
  const versionName = selectedVersionName(detail.version, srv.current_service_version);
  const selectedVersion = detail.serviceVersions.find((item) => item.name === versionName);
  const hasMcp = Boolean(selectedVersion?.mcp_catalog ?? srv.mcp_catalog);
  const hasAgent = Boolean(selectedVersion?.agent_card ?? srv.agent_card);
  const hasEndpoints = (srv.endpoint_count ?? 0) > 0;
  return (
    <>
      <ServiceLifecycleNotice serviceId={srv.id} />
      <ImportMethodBadge method={srv.import_method} canManage={canManage} hasMcp={hasMcp} hasAgent={hasAgent} hasEndpoints={hasEndpoints} />
      {srv.description && <p className="text-sm text-slate-600">{srv.description}</p>}
      <ImportWarningPanel warnings={importWarnings} onClear={detail.handleClearImportWarnings} />
      <ServiceNotificationBanner />
    </>
  );
}

function ImportMethodBadge({ method, canManage, hasMcp, hasAgent, hasEndpoints }: { method?: string; canManage: boolean; hasMcp: boolean; hasAgent: boolean; hasEndpoints: boolean }) {
  if (!method || !canManage) return <div className="mb-4" />;
  // Derive an accurate import label instead of treating every non-openapi value as Docs.
  const label =
    method === "docs" || method === "crawl"
      ? "Imported via Docs"
      : hasMcp && hasAgent && !hasEndpoints
      ? "MCP & A2A Agent"
      : hasAgent && !hasEndpoints && !hasMcp
      ? "Imported via Agent Card"
      : hasMcp && !hasEndpoints && !hasAgent
      ? "Imported via MCP"
      : "Imported via Specification";
  return (
    <div className="mb-4 flex gap-4 text-xs">
      <span className="rounded-md border border-slate-200 bg-slate-100 px-2 py-1 font-medium uppercase tracking-wider text-slate-600">
        {label}
      </span>
    </div>
  );
}

// ServiceNotificationBanner resets contextual disclosure state when navigation selects another service.
function ServiceNotificationBanner() {
  const detail = useDetail();
  // Unauthenticated and empty contexts do not reserve space for notifications.
  if (!detail.isAuth || !detail.res || detail.serviceNotifications.length === 0) return null;
  return <NotificationBanner key={detail.res.service.id} items={detail.serviceNotifications} serviceRefs={detail.notificationServiceRefs} onMarkRead={detail.markNotificationRead} onDismiss={detail.dismissNotification} canUpdate={detail.canUpdateNotifications} />;
}

const configCardClass = "group rounded-lg border border-slate-100 bg-slate-50 p-3";

/** Provides a stable destination for the service-level configuration menu, including MCP and Agent metadata. */
function ServiceConfiguration({ srv }: { srv: Service }) {
  const detail = useDetail();
  const versionName = selectedVersionName(detail.version, srv.current_service_version);
  const selectedVersion = detail.serviceVersions.find((item) => item.name === versionName);
  const mcpCatalog = selectedVersion?.mcp_catalog ?? srv.mcp_catalog;
  const agentCard = selectedVersion?.agent_card ?? srv.agent_card;

  return (
    <section id="service-configuration" tabIndex={-1} className="scroll-mt-24 rounded-lg border border-slate-200 bg-white p-4 sm:p-5">
      <h2 className="mb-4 text-sm font-semibold text-slate-900">Service configuration</h2>
      {/* Align cards to the top of each track so expanding one disclosure never stretches its neighbors. */}
      <dl className="grid items-start gap-3 text-sm sm:grid-cols-2 lg:grid-cols-4">
        <ServerConfigCard srv={srv} />
        <AuthConfigCard srv={srv} />
        <RateLimitConfigCard srv={srv} />
        <RetryConfigCard srv={srv} />
        {/* Surface attached MCP server and A2A Agent Card URLs/metadata alongside REST config. */}
        {mcpCatalog && <McpServerConfigCard catalog={mcpCatalog} />}
        {agentCard && <AgentCardConfigCard card={agentCard} />}
      </dl>
    </section>
  );
}

/** Shows the attached MCP server URL and expandable protocol/capability summary in Service configuration. */
function McpServerConfigCard({ catalog }: { catalog: NonNullable<Service["mcp_catalog"]> }) {
  const serverName = catalog.server?.title || catalog.server?.name || "";
  const counts = [
    catalog.tools?.length ? `${catalog.tools.length} tools` : null,
    catalog.prompts?.length ? `${catalog.prompts.length} prompts` : null,
    catalog.resources?.length ? `${catalog.resources.length} resources` : null,
    catalog.resource_templates?.length ? `${catalog.resource_templates.length} templates` : null,
  ].filter(Boolean).join(" · ");
  // Combine server identity and capability counts into one compact subtitle line below the endpoint URL.
  const subtitle = [serverName, counts].filter(Boolean).join(" · ");

  return (
    <details className={`${configCardClass} cursor-pointer transition-colors hover:bg-slate-100 sm:col-span-2`}>
      <summary className="block list-none outline-none [&::-webkit-details-marker]:hidden">
        <div className="flex items-center justify-between gap-2">
          <dt className="text-xs font-medium text-slate-500">MCP Server</dt>
          <div className="flex shrink-0 items-center gap-1.5">
            {/* Show negotiated protocol version in the header so collapsed cards still convey runtime metadata. */}
            {catalog.protocol_version && (
              <span className="rounded bg-slate-200/80 px-1.5 py-0.5 font-mono text-[10px] font-medium text-slate-600">
                MCP {catalog.protocol_version}
              </span>
            )}
            <ChevronDown className="h-4 w-4 shrink-0 text-slate-400 transition-transform group-open:rotate-180" />
          </div>
        </div>
        <dd className="mt-1.5 flex min-w-0 items-center gap-1">
          <code className="min-w-0 truncate select-all font-mono text-xs font-medium text-slate-800" title={catalog.url}>
            {catalog.url}
          </code>
          {/* Anchor the copy button directly next to the URL with negative vertical margin so row height stays tight. */}
          {catalog.url && (
            <span className="-my-1.5 shrink-0">
              <CopyButton value={catalog.url} label="MCP server URL" />
            </span>
          )}
        </dd>
        {subtitle && <p className="mt-1 truncate text-xs text-slate-500" title={subtitle}>{subtitle}</p>}
      </summary>
      <div className="mt-3 space-y-1.5 border-t border-slate-200 pt-3 text-xs text-slate-700">
        {serverName && <ConfigRow label="Server" value={serverName} />}
        {catalog.server?.version && <ConfigRow label="Version" value={catalog.server.version} mono />}
        {catalog.protocol_version && <ConfigRow label="Protocol" value={`MCP ${catalog.protocol_version}`} mono />}
        {counts && <ConfigRow label="Capabilities" value={counts} />}
      </div>
    </details>
  );
}

/** Shows the attached A2A Agent Card interface URL and expandable protocol/mode metadata in Service configuration. */
function AgentCardConfigCard({ card }: { card: NonNullable<Service["agent_card"]> }) {
  const interfaces = card.supportedInterfaces ?? [];
  // Prefer HTTP+JSON as the primary displayed interface when multiple A2A bindings are declared.
  const primaryInterface = interfaces.find((iface) => iface.protocolBinding === "HTTP+JSON") ?? interfaces[0];
  const primaryURL = primaryInterface?.url || card.source_url || "";
  const skillCount = card.skills?.length ?? 0;
  const protocolBadge = primaryInterface
    ? `${primaryInterface.protocolBinding} ${primaryInterface.protocolVersion}`
    : "A2A";
  // Keep collapsed metadata scannable on one line matching the sibling MCP Server card.
  const subtitle = [
    card.name,
    card.version ? `v${card.version}` : null,
    `${skillCount} ${skillCount === 1 ? "skill" : "skills"}`,
  ].filter(Boolean).join(" · ");

  return (
    <details className={`${configCardClass} cursor-pointer transition-colors hover:bg-slate-100 sm:col-span-2`}>
      <summary className="block list-none outline-none [&::-webkit-details-marker]:hidden">
        <div className="flex items-center justify-between gap-2">
          <dt className="text-xs font-medium text-slate-500">Agent Card</dt>
          <div className="flex shrink-0 items-center gap-1.5">
            <span className="rounded bg-slate-200/80 px-1.5 py-0.5 font-mono text-[10px] font-medium text-slate-600">
              {protocolBadge}
            </span>
            <ChevronDown className="h-4 w-4 shrink-0 text-slate-400 transition-transform group-open:rotate-180" />
          </div>
        </div>
        <dd className="mt-1.5 flex min-w-0 items-center gap-1">
          <code className="min-w-0 truncate select-all font-mono text-xs font-medium text-slate-800" title={primaryURL || "Not declared"}>
            {primaryURL || "Not declared"}
          </code>
          {primaryURL && (
            <span className="-my-1.5 shrink-0">
              <CopyButton value={primaryURL} label="agent interface URL" />
            </span>
          )}
        </dd>
        {subtitle && <p className="mt-1 truncate text-xs text-slate-500" title={subtitle}>{subtitle}</p>}
      </summary>
      <div className="mt-3 space-y-2 border-t border-slate-200 pt-3 text-xs text-slate-700">
        <div className="space-y-1">
          {card.name && <ConfigRow label="Agent" value={card.name} />}
          {card.version && <ConfigRow label="Card version" value={card.version} mono />}
          <ConfigRow label="Skills" value={`${skillCount}`} />
          {card.defaultInputModes?.length > 0 && <ConfigRow label="Input modes" value={card.defaultInputModes.join(", ")} mono />}
          {card.defaultOutputModes?.length > 0 && <ConfigRow label="Output modes" value={card.defaultOutputModes.join(", ")} mono />}
        </div>
        {/* Use CopyValue inside expanded disclosures so long card and interface URLs stay on one scrollable row. */}
        {card.source_url && (
          <div className="space-y-1 border-t border-slate-200 pt-2">
            <div className="text-slate-500">Agent Card URL</div>
            <CopyValue value={card.source_url} label="Agent Card URL" className="bg-white" sensitive={false} />
          </div>
        )}
        {interfaces.length > 1 && (
          <div className="space-y-1.5 border-t border-slate-200 pt-2">
            <div className="text-slate-500">Supported interfaces</div>
            {interfaces.map((iface, index) => (
              <CopyValue
                key={`${iface.protocolBinding}:${iface.url}:${index}`}
                prefix={iface.protocolBinding}
                value={iface.url}
                label={`${iface.protocolBinding} URL`}
                className="bg-white"
                sensitive={false}
              />
            ))}
          </div>
        )}
      </div>
    </details>
  );
}

/** Shows authoritative provider URLs with copy controls that do not toggle the disclosure. */
function ServerConfigCard({ srv }: { srv: Service }) {
  const multiple = Boolean(srv.servers && srv.servers.length > 1);
  const baseURL = srv.base_url || srv.servers?.[0]?.url || "";
  return (
    <details className={`${configCardClass} ${multiple ? "cursor-pointer transition-colors hover:bg-slate-100" : ""}`}>
      <summary className="block list-none outline-none [&::-webkit-details-marker]:hidden">
        <div className="flex items-center justify-between gap-2">
          <dt className="text-xs text-slate-500">Base URL</dt>
          {/* Keep the disclosure chevron aligned with the label row rather than diagonally offset from the copy button. */}
          {multiple && <ChevronDown className="h-4 w-4 shrink-0 text-slate-400 transition-transform group-open:rotate-180" />}
        </div>
        <dd className="mt-1 flex min-w-0 items-center gap-1">
          <code className="min-w-0 truncate select-all text-xs text-slate-800" title={baseURL || "Not declared"}>{baseURL || "Not declared"}</code>
          {/* Missing URLs are not copyable placeholders. */}
          {baseURL && (
            <span className="-my-1.5 shrink-0">
              <CopyButton value={baseURL} label="base URL" />
            </span>
          )}
        </dd>
      </summary>
      {multiple && (
        <div className="mt-3 space-y-2 border-t border-slate-200 pt-3 text-xs text-slate-700">
          {srv.servers?.map((server, index) => (
            <div key={index} className="space-y-1">
              <CopyValue value={server.url} label="server URL" className="bg-white" sensitive={false} />
              <div className="flex gap-2 text-slate-500">
                {server.environment && <span>{server.environment}</span>}
                {server.is_default && <span className="rounded bg-blue-100 px-1 text-[10px] font-bold uppercase text-blue-700">Default</span>}
              </div>
            </div>
          ))}
        </div>
      )}
    </details>
  );
}

// AuthConfigCard makes service-defined scheme names the primary discovery surface before expanding method details.
function AuthConfigCard({ srv }: { srv: Service }) {
  const authConfigs = srv.auth_configs ?? [];
  const hasAuth = authConfigs.length > 0;
  // Empty contracts have no auth selector to reveal or copy.
  return (
    <details className={`${configCardClass} ${hasAuth ? "cursor-pointer hover:bg-slate-100" : ""}`}>
      <summary className="flex list-none items-start justify-between outline-none">
        <div className="min-w-0">
          <dt className="text-xs text-slate-500">Authentication schemes · auth.name</dt>
          <dd className="mt-1 space-y-1 text-slate-800">
            {/* Names are exact and case-sensitive; missing metadata must never be inferred from type. */}
            {hasAuth ? authConfigs.map((auth, index) => (
              <div key={index} className="break-all"><code className="font-mono text-xs">{auth.name || "Name not provided"}</code> <span className="text-xs text-slate-500">({auth.type})</span></div>
            )) : "None"}
          </dd>
        </div>
        {hasAuth && <ChevronDown className="mt-1 h-4 w-4 shrink-0 text-slate-400 transition-transform group-open:rotate-180" />}
      </summary>
      {hasAuth && <AuthConfigDetails authConfigs={authConfigs} />}
    </details>
  );
}

// AuthConfigDetails explains which names the service defines without conflating them with stored credentials or wire keys.
function AuthConfigDetails({ authConfigs }: { authConfigs: AuthConfig[] }) {
  return (
    <div className="mt-3 space-y-3 border-t border-slate-200 pt-3 text-xs text-slate-700">
      <p className="leading-relaxed text-slate-500">This service defines the scheme names below. Use the exact, case-sensitive name as <code>auth.name</code> in SDK/MCP config. Credentials stay in the bucket; <code>end_user_ref</code> identifies a connected user. Operations within this service may require different auth methods.</p>
      {/* Separate schemes visually while keeping optional provider fields truthful to the contract. */}
      {authConfigs.map((auth, index) => (
        <div key={index} className={index > 0 ? "border-t border-slate-200 pt-3" : ""}>
          <AuthNameField name={auth.name} />
          {auth.type && <ConfigRow label="Provider type" value={auth.type} />}
          {auth.scheme && <ConfigRow label="HTTP scheme" value={auth.scheme} />}
          {auth.location && <ConfigRow label="Location" value={auth.location} />}
          {auth.key_name && <ConfigRow label="Request key" value={auth.key_name} mono />}
          <OAuth2FlowDetails auth={auth} />
        </div>
      ))}
    </div>
  );
}

/** Renders one aligned key-value metadata row inside an expanded configuration card. */
function ConfigRow({ label, value, mono = false }: { label: string; value: string; mono?: boolean }) {
  return (
    <div className="mt-1 flex items-baseline justify-between gap-4">
      <span className="shrink-0 text-slate-500">{label}</span>
      <span className={mono ? "min-w-0 break-all text-right font-mono text-slate-900" : "min-w-0 break-words text-right font-medium text-slate-900"}>{value}</span>
    </div>
  );
}

// ExpandablePolicyCard renders a collapsible policy summary tile shared by rate-limit and retry policies.
function ExpandablePolicyCard({
  label,
  summary,
  hasDetails,
  children,
}: {
  label: string;
  summary: string;
  hasDetails: boolean;
  children?: React.ReactNode;
}) {
  return (
    <details className={`${configCardClass} ${hasDetails ? "cursor-pointer hover:bg-slate-100" : ""}`}>
      <summary className="flex list-none items-start justify-between outline-none">
        <div><dt className="text-xs text-slate-500">{label}</dt><dd className="mt-1 text-slate-800">{summary}</dd></div>
        {/* Only expandable policies render a disclosure chevron. */}
        {hasDetails && <ChevronDown className="mt-1 h-4 w-4 shrink-0 text-slate-400 transition-transform group-open:rotate-180" />}
      </summary>
      {/* Keep detail body unmounted when no policy rules are configured. */}
      {hasDetails && (
        <div className="mt-3 space-y-2 border-t border-slate-200 pt-3 text-xs text-slate-700">
          {children}
        </div>
      )}
    </details>
  );
}

// RateLimitConfigCard summarizes the v3 policy set and reveals exact policy details on demand.
function RateLimitConfigCard({ srv }: { srv: Service }) {
  const rateLimit = srv.rate_limit;
  return (
    <ExpandablePolicyCard label="Rate limit" summary={rateLimitSummary(rateLimit)} hasDetails={Boolean(rateLimit)}>
      {rateLimit?.policies.map((policy) => <RateLimitPolicyCard key={policy.name} policy={policy} />)}
    </ExpandablePolicyCard>
  );
}

// rateLimitIdentityLabel renders the ordered dimensions that form a provider quota bucket.
function rateLimitIdentityLabel(policy: NonNullable<Service["rate_limit"]>["policies"][number]): string {
  return policy.identity.inputs
    .map((input) => input.name || input.binding || input.kind)
    .map((value) => value.replace(/[_-]+/g, " "))
    .join(" + ");
}

// RateLimitPolicyCard renders every supported v3 rate-limit algorithm without legacy aliases.
function RateLimitPolicyCard({ policy }: { policy: NonNullable<Service["rate_limit"]>["policies"][number] }) {
  // Mode uses a restrained semantic tint so the quota remains the visual focus.
  const modeClass = policy.mode === "observe"
    ? "bg-amber-50 text-amber-700 ring-amber-200"
    : "bg-emerald-50 text-emerald-700 ring-emerald-200";
  return (
    <div className="overflow-hidden rounded-md border border-slate-200 bg-white shadow-sm">
      <div className="p-2.5">
        <div className="flex min-w-0 items-center justify-between gap-2">
          <span className="truncate font-semibold text-slate-900" title={policy.name}>
            {rateLimitPolicyName(policy.name)}
          </span>
          <span className={`shrink-0 rounded-full px-1.5 py-0.5 text-[10px] font-semibold capitalize ring-1 ring-inset ${modeClass}`}>
            {policy.mode}
          </span>
        </div>
        <div className="mt-2 text-sm font-semibold tracking-tight text-slate-900">
          {rateLimitPolicyQuotaLabel(policy)}
        </div>
      </div>
      <div className="flex flex-wrap gap-1.5 border-t border-slate-100 bg-slate-50/80 px-2.5 py-2 text-[10px] font-medium text-slate-600">
        <span className="rounded-full bg-white px-1.5 py-0.5 ring-1 ring-inset ring-slate-200">
          {rateLimitAlgorithmLabel(policy.algorithm)}
        </span>
        <span className="rounded-full bg-white px-1.5 py-0.5 ring-1 ring-inset ring-slate-200">
          {rateLimitIdentityLabel(policy) || "Unscoped"}
        </span>
        <span className="rounded-full bg-white px-1.5 py-0.5 ring-1 ring-inset ring-slate-200">
          Cost {policy.cost.default}
        </span>
      </div>
    </div>
  );
}

// retryPredicateSummary condenses a rule's independently optional predicates for the card header.
function retryPredicateSummary(rule: NonNullable<Service["retry_config"]>["rules"][number]): string {
  const predicates = rule.predicates;
  const labels = [
    ...predicates.methods,
    ...predicates.operation_kinds,
    ...predicates.statuses.map((status) => `${status.min}-${status.max}`),
    ...predicates.errors,
  ];
  return labels.join(", ") || "Any admitted request";
}

// RetryRuleCard displays the bounded action paired with one exact v3 predicate set.
function RetryRuleCard({ rule }: { rule: NonNullable<Service["retry_config"]>["rules"][number] }) {
  return (
    <div className="rounded border border-slate-200 bg-white p-2">
      <div className="font-medium text-slate-900">{retryPredicateSummary(rule)}</div>
      <ConfigRow label="Max attempts" value={String(rule.action.max_attempts)} />
      <ConfigRow label="Max elapsed" value={formatDuration(rule.action.max_elapsed_ms) || "Not recorded"} />
      <ConfigRow label="Backoff" value={rule.action.backoff.strategy} />
    </div>
  );
}

// RetryConfigCard summarizes v3 rules instead of reading the removed legacy strategy fields.
function RetryConfigCard({ srv }: { srv: Service }) {
  const retry = srv.retry_config;
  return (
    <ExpandablePolicyCard label="Retry" summary={retrySummary(retry)} hasDetails={Boolean(retry)}>
      {retry?.rules.map((rule, index) => <RetryRuleCard key={index} rule={rule} />)}
    </ExpandablePolicyCard>
  );
}

function WebhookConfiguration({ srv }: { srv: Service }) {
  const webhook = srv.incoming_webhook_config;
  if (!webhook) return null;
  return (
    <section className="mb-6 mt-6 rounded-lg border border-slate-200 bg-white p-4 sm:p-5">
      <h2 className="mb-4 text-sm font-semibold text-slate-900">Webhook configuration</h2>
      <dl className="grid gap-4 text-sm sm:grid-cols-2 lg:grid-cols-4">
        <details className={`${configCardClass} cursor-pointer hover:bg-slate-100`}>
          <summary className="flex list-none items-start justify-between outline-none">
            <div><dt className="text-xs text-slate-500">Webhook verification</dt><dd className="mt-1 text-slate-800">{webhook.auth_type || "None"}</dd></div>
            <ChevronDown className="mt-1 h-4 w-4 shrink-0 text-slate-400 transition-transform group-open:rotate-180" />
          </summary>
          <div className="mt-3 space-y-1 border-t border-slate-200 pt-3 text-xs text-slate-700">
            {webhook.auth_type && <ConfigRow label="Auth type" value={webhook.auth_type} />}
            {webhook.auth_location && <ConfigRow label="Location" value={webhook.auth_location} />}
            {webhook.auth_key_name && <ConfigRow label="Key name" value={webhook.auth_key_name} mono />}
            {webhook.signature_header && <ConfigRow label="Sig. header" value={webhook.signature_header} mono />}
          </div>
        </details>
      </dl>
    </section>
  );
}

function tabClass(active: boolean) {
  return `shrink-0 rounded-md px-3 py-1.5 text-xs font-medium transition-all sm:px-4 sm:text-sm ${active ? "bg-white text-slate-900 shadow-sm" : "text-slate-500 hover:text-slate-700"}`;
}

function DetailTabs({ srv, totalEndpoints }: { srv: Service; totalEndpoints: number }) {
  return (
    <>
      <TabNavigation srv={srv} totalEndpoints={totalEndpoints} />
      <TabLoadingIndicator />
      <div className="relative"><ActiveTabContent srv={srv} /></div>
    </>
  );
}

/** Counts total tools, prompts, resources, and templates declared in an attached MCP catalog. */
function mcpCatalogEntryCount(catalog?: Service["mcp_catalog"]): number {
  // Missing catalogs expose zero MCP entries without treating the surface as attached.
  if (!catalog) return 0;
  return (
    (catalog.tools?.length ?? 0) +
    (catalog.prompts?.length ?? 0) +
    (catalog.resources?.length ?? 0) +
    (catalog.resource_templates?.length ?? 0)
  );
}

/** Resolves the active version's attached MCP catalog and A2A agent card, falling back to service-level snapshots. */
function selectedServiceSurfaces(srv: Service, version: string, serviceVersions: ServiceVersion[]) {
  const versionName = selectedVersionName(version, srv.current_service_version);
  const selectedVersion = serviceVersions.find((item) => item.name === versionName);
  return {
    mcpCatalog: selectedVersion?.mcp_catalog ?? srv.mcp_catalog,
    agentCard: selectedVersion?.agent_card ?? srv.agent_card,
  };
}

/** Computes surface counts and visibility flags so empty protocol tabs stay hidden until populated or opened directly. */
function serviceSurfaceTabState(
  srv: Service,
  activeTab: DetailTab,
  version: string,
  serviceVersions: ServiceVersion[]
) {
  const { mcpCatalog, agentCard } = selectedServiceSurfaces(srv, version, serviceVersions);
  const webhookCount = srv.webhook_count ?? 0;
  const mcpCount = mcpCatalogEntryCount(mcpCatalog);
  const skillCount = agentCard?.skills?.length ?? 0;
  return {
    webhookCount,
    mcpCount,
    skillCount,
    showWebhooks: webhookCount > 0 || activeTab === "webhooks",
    showMcp: Boolean(mcpCatalog) || activeTab === "mcp",
    showAgent: Boolean(agentCard) || activeTab === "agent",
  };
}

/** Shows only populated provider surfaces (webhooks, MCP, agent) alongside Operations and Activity. */
function TabNavigation({ srv, totalEndpoints }: { srv: Service; totalEndpoints: number }) {
  const { activeTab, handleTabChange, isAuth, workspaceServiceActive, canReadActivity, version, serviceVersions } = useDetail();
  const surfaces = serviceSurfaceTabState(srv, activeTab, version, serviceVersions);
  const showActivity = isAuth && workspaceServiceActive === true && canReadActivity;
  const mcpLabel = surfaces.mcpCount > 0 ? `MCP (${surfaces.mcpCount})` : "MCP";
  const agentLabel = surfaces.skillCount > 0 ? `Agent (${surfaces.skillCount})` : "Agent";
  return (
    <div className="mb-6 flex max-w-full overflow-x-auto whitespace-nowrap rounded-lg bg-slate-100/80 p-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden">
      <button data-track="view_endpoints_tab" onClick={() => handleTabChange("endpoints")} className={tabClass(activeTab === "endpoints")}>Operations ({totalEndpoints})</button>
      {/* Hide empty secondary protocol tabs unless the service exposes that surface or a direct URL opened it. */}
      {surfaces.showWebhooks && (
        <button data-track="view_webhooks_tab" onClick={() => handleTabChange("webhooks")} className={tabClass(activeTab === "webhooks")}>Webhooks ({surfaces.webhookCount})</button>
      )}
      {surfaces.showMcp && (
        <button data-track="view_mcp_catalog_tab" onClick={() => handleTabChange("mcp")} className={tabClass(activeTab === "mcp")}>{mcpLabel}</button>
      )}
      {surfaces.showAgent && (
        <button data-track="view_agent_tab" onClick={() => handleTabChange("agent")} className={tabClass(activeTab === "agent")}>{agentLabel}</button>
      )}
      {/* Activity requires audit access to an enabled workspace service. */}
      {showActivity && (
        <button data-track="view_activity_tab" onClick={() => handleTabChange("analytics")} className={tabClass(activeTab === "analytics")}>Activity</button>
      )}
    </div>
  );
}

function TabLoadingIndicator() {
  const { isClientFetchingTab } = useDetail();
  if (!isClientFetchingTab) return null;
  return (
    <div className="absolute left-1/2 top-1/2 z-10 flex -translate-x-1/2 -translate-y-1/2 flex-col items-center justify-center rounded-lg border border-slate-100 bg-white/80 p-4 shadow-sm backdrop-blur-sm">
      <Loader2 className="mb-2 h-6 w-6 animate-spin text-blue-500" />
      <p className="text-xs font-medium text-slate-500">Updating...</p>
    </div>
  );
}

// Routes each selected service tab to its version-scoped catalog or permission-gated activity.
function ActiveTabContent({ srv }: { srv: Service }) {
  const { activeTab, canReadActivity } = useDetail();
  // Operation browsing remains the default read-only view.
  if (activeTab === "endpoints") return <EndpointTabContent />;
  // Webhook definitions and their owner import action share the tab-local header.
  if (activeTab === "webhooks") return <ServiceWebhooks srv={srv} />;
  // MCP catalog displays Registry-backed catalogs and legacy Engine-local snapshots.
  if (activeTab === "mcp") return <ServiceMcpCatalog srv={srv} />;
  // Agent tab renders A2A Agent Card capabilities and unified import controls.
  if (activeTab === "agent") return <ServiceAgentCatalog srv={srv} />;
  // A direct analytics URL must fall back to ordinary service content when
  // the Activity capability is absent; its data effects are also gated.
  return canReadActivity ? <ActivityTabContent /> : <EndpointTabContent />;
}

/** Supplies tab-local imports only for the confirmed owner of an enabled, versioned service. */
function useServiceImportAction(srv: Service, kind: "endpoints" | "webhooks") {
  const detail = useDetail();
  // Public browsing, unresolved membership, and missing versions cannot open workspace import editors.
  const allowed = detail.isAuth && detail.workspaceServiceActive === true && canEditWebhook(srv.is_owner, detail.access) && !!selectedVersionName(detail.version, srv.current_service_version);
  /** Rechecks the current render's authorization before mounting the existing review flow. */
  function openImport() {
    // A stale or unavailable command must not mount an owner editor.
    if (!allowed) return;
    detail.setServiceImport(kind);
  }
  // Absence of a command also removes its Options entry for non-owners.
  return allowed ? openImport : undefined;
}

/** Connects the webhook catalog's local Options menu to its existing owner editor. */
function ServiceWebhooks({ srv }: { srv: Service }) {
  const detail = useDetail();
  const onImport = useServiceImportAction(srv, "webhooks");
  return <WebhooksTab srv={srv} setSelectedEndpoint={detail.setSelectedEndpoint} onImport={onImport} />;
}

/** Binds the MCP catalog tab to the selected version and Registry-backed unified import flow. */
function ServiceMcpCatalog({ srv }: { srv: Service }) {
  const detail = useDetail();
  // The resolved service UUID owns catalog identity; public route slugs never become storage keys.
  const serviceID = detail.serviceId ?? srv.id;
  const versionName = selectedVersionName(detail.version, srv.current_service_version);
  const selectedVersion = detail.serviceVersions.find((item) => item.name === versionName);
  const versionID = selectedVersion?.id;
  const registryCatalog = selectedVersion?.mcp_catalog ?? srv.mcp_catalog;
  // Public Registry browsing can display published mcp_catalog snapshots; private mutations require ownership.
  const canRead = Boolean(registryCatalog) || (detail.isAuth && hasResourcePermission(detail.access, "service.read", "SERVICE", serviceID));
  // A workspace management grant never substitutes for Registry-confirmed service ownership.
  const canManage = detail.isAuth && canEditWebhook(srv.is_owner, detail.access) && hasResourcePermission(detail.access, "service.manage", "SERVICE", serviceID);
  return (
    <McpCatalogTab
      serviceID={serviceID}
      versionID={versionID}
      canRead={canRead}
      canManage={canManage}
      registryCatalog={registryCatalog}
      serviceName={srv.name}
      serviceSlug={srv.slug}
      canonicalRef={srv.canonical_ref ?? undefined}
      versionName={versionName}
      openImportRequest={detail.mcpImportRequest}
      onSaved={() => detail.loadData()}
    />
  );
}

/** Binds the lightweight Agent tab to the selected service version's A2A Agent Card. */
function ServiceAgentCatalog({ srv }: { srv: Service }) {
  const detail = useDetail();
  const serviceID = detail.serviceId ?? srv.id;
  const versionName = selectedVersionName(detail.version, srv.current_service_version);
  const selectedVersion = detail.serviceVersions.find((item) => item.name === versionName);
  const card = selectedVersion?.agent_card ?? srv.agent_card;
  const canManage = detail.isAuth && canEditWebhook(srv.is_owner, detail.access) && hasResourcePermission(detail.access, "service.manage", "SERVICE", serviceID);
  return (
    <ServiceAgentTab
      serviceID={serviceID}
      serviceName={srv.name}
      serviceSlug={srv.slug ?? ""}
      canonicalRef={srv.canonical_ref ?? undefined}
      versionName={versionName ?? ""}
      card={card}
      canManage={canManage}
      openImportRequest={detail.agentImportRequest}
      onSaved={() => detail.loadData()}
    />
  );
}

/** Mounts import editors only after an explicit owner-menu action, including direct component access. */
function ServiceImportPanels({ srv }: { srv: Service }) {
  const detail = useDetail();
  const version = selectedVersionName(detail.version, srv.current_service_version);
  // Missing ownership, import permission, or version fails closed before private source is loaded.
  if (!canEditWebhook(srv.is_owner, detail.access) || !version) return null;
  /** A confirmed commit closes the panel and reloads the same service definition. */
  function saved() { detail.setServiceImport(null); void detail.loadData(); }
  /** Closing a panel leaves its service and selected version intact. */
  function close() { detail.setServiceImport(null); }
  // Each menu command mounts exactly one purpose-specific editor.
  if (detail.serviceImport === "webhooks") return <WebhookDefinitionEditor key={`${srv.id}:${version}`} service={srv} version={version} onClose={close} onSaved={saved} />;
  if (detail.serviceImport === "endpoints") return <ServiceEndpointImport key={`${srv.id}:${version}`} service={srv} version={version} onClose={close} onSaved={saved} />;
  return null;
}

/** Connects the operation catalog to its owner-only import drawer without leaving the selected tab. */
function EndpointTabContent() {
  const detail = useDetail();
  const onImport = useServiceImportAction(detail.res!.service, "endpoints");
  return (
    <EndpointsTab
      res={detail.res!}
      onImport={onImport}
      searchQuery={detail.searchQuery}
      setSearchQuery={detail.setSearchQuery}
      searchResults={detail.searchResults}
      isSearching={detail.isSearching}
      handleSearch={detail.handleSearch}
      handleClearSearch={detail.handleClearSearch}
      resourceVersions={detail.resourceVersions}
      setResourceVersions={detail.setResourceVersions}
      expandedResources={detail.expandedResources}
      integrationsByResource={detail.integrationsByResource}
      loadingResources={detail.loadingResources}
      toggleResource={detail.toggleResource}
      hasMoreResources={detail.hasMoreResources}
      loadMoreEndpoints={detail.loadMoreEndpoints}
      hasMoreSearch={detail.hasMoreSearch}
      loadMoreSearchResults={detail.loadMoreSearchResults}
      selectedEndpoint={detail.selectedEndpoint}
      setSelectedEndpoint={detail.setSelectedEndpoint}
    />
  );
}

function nextPageValue(page: number | ((value: number) => number), current: number) {
  return typeof page === "function" ? page(current) : page;
}

/** Renders service activity only after its audit permission is established. */
function ActivityTabContent() {
  const detail = useDetail();
  return (
    <ActivityTab
      res={detail.res!}
      executionEvents={detail.executionEvents}
      executionTotal={detail.executionTotal}
      executionPage={detail.executionPage}
      setExecutionPage={detail.setExecutionPage}
      executionLimit={detail.executionLimit}
      executionTransport={detail.executionTransport}
      setExecutionTransport={(transport) => {
        detail.setExecutionPage(1);
        detail.setExecutionTransport(transport);
      }}
      executionStatus={detail.executionStatus}
      setExecutionStatus={(status) => {
        detail.setExecutionPage(1);
        detail.setExecutionStatus(status);
      }}
      executionAnalytics={detail.executionAnalytics}
      webhookEvents={detail.webhookEvents}
      webhookTotal={detail.webhookTotal}
      webhookPage={detail.webhookPage}
      setWebhookPage={(page) => {
        const nextPage = nextPageValue(page, detail.webhookPage);
        detail.setWebhookPage(nextPage);
        detail.syncWebhookParams({ page: nextPage });
      }}
      webhookLimit={detail.webhookLimit}
      webhookFilterEvent={detail.webhookFilterEvent}
      setWebhookFilterEvent={detail.setWebhookFilterEvent}
      webhookStartDate={detail.webhookStartDate}
      setWebhookStartDate={(date) => {
        detail.setWebhookStartDate(date);
        detail.syncWebhookParams({ startDate: date });
      }}
      webhookEndDate={detail.webhookEndDate}
      setWebhookEndDate={(date) => {
        detail.setWebhookEndDate(date);
        detail.syncWebhookParams({ endDate: date });
      }}
      webhookAnalytics={detail.webhookAnalytics}
      loadWebhookData={detail.loadWebhookData}
      dependentSDKs={detail.dependentSDKs}
      dependentMCPs={detail.dependentMCPs}
    />
  );
}

function ServiceMetadata({ srv }: { srv: Service }) {
  return (
    <div className="mt-8 flex flex-col gap-2 border-t border-slate-100 pt-6 text-xs text-slate-400 sm:flex-row sm:flex-wrap sm:items-center sm:gap-6">
      <span suppressHydrationWarning>Created {new Date(srv.created_at).toLocaleString()}</span>
      <span suppressHydrationWarning>Updated {new Date(srv.updated_at).toLocaleString()}</span>
      <span className="break-all font-mono">Source: {srv.source_url || "N/A"}</span>
    </div>
  );
}

// SelectedEndpointSidebar pins schema expansion to the same visible version as the selected operation.
function SelectedEndpointSidebar({ srv }: { srv: Service }) {
  const detail = useDetail();
  // No operation means no schema identity to resolve.
  if (!detail.selectedEndpoint) return null;
  // An unresolved version never silently borrows the current version's dictionary.
  const componentScope = detail.currentVersionEntry?.id || "unresolved";
  const allowRemoteRefs = Boolean(detail.currentVersionEntry?.id);
  return (
    <EndpointDetailsSidebar
      selectedEndpoint={detail.selectedEndpoint}
      setSelectedEndpoint={detail.setSelectedEndpoint}
      srv={srv}
      drift={detail.drift}
      driftAction={detail.driftAction}
      handleDismiss={detail.handleDismiss}
      handleApply={detail.handleApply}
      componentScope={componentScope}
      allowRemoteRefs={allowRemoteRefs}
    />
  );
}

function CopyableCanonicalRef({ text }: { text: string }) {
  const [copied, setCopied] = useState(false);
  return (
    <span
      onClick={() => {
        navigator.clipboard.writeText(text);
        setCopied(true);
        setTimeout(() => setCopied(false), 2000);
      }}
      className="relative break-all cursor-pointer group hover:text-slate-700 transition-colors"
      title="Click to copy"
    >
      {text}
      {copied && (
        <span className="absolute bottom-full mb-1 left-1/2 -translate-x-1/2 bg-slate-800 text-white text-[10px] px-1.5 py-0.5 rounded shadow-sm whitespace-nowrap z-10 pointer-events-none">
          Copied
          <span className="absolute top-full left-1/2 -translate-x-1/2 border-4 border-transparent border-t-slate-800" />
        </span>
      )}
    </span>
  );
}
