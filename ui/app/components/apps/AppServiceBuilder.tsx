import { useState, useEffect, useRef, type FormEvent } from "react";
import { useSearchParams } from "@remix-run/react";
import { ChevronLeft, ChevronRight } from "lucide-react";
import { CompactServiceCapabilities } from "./CompactServiceCapabilities";
import { AppSelectionSearch } from "./AppSelection";
import { Select } from "../forms/Select.ts";
import { loadDescribedSelection } from "~/lib/app-describe-selection";
import { describeSelectionKey, type AppServicePin } from "~/lib/app-describe-contract";
import { findServiceAppSource } from "~/lib/service-app-launch";
import { api, type Service, type IntegrationObject, type WebhookObject, type ServiceVersion } from "~/lib/api";
import { listAppBuildSelectors } from "~/lib/app-builder";
import { effectiveAppBuilderServiceURL } from "~/lib/app-builder-contract";
import { useToast } from "~/components/Toast";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasAnyPermission } from "~/lib/current-actor-access";

// The service-versions query fetches header_value (the value clients send in
// the version-pinning header), which the shared ServiceVersion type omits.
type SdkServiceVersion = ServiceVersion & { header_value?: string };

type ServiceData = {
  service: Service;
  integrations: IntegrationObject[];
  webhooks: WebhookObject[];
  serviceVersions: SdkServiceVersion[];
};

type AppSelection = {
  service_id: string;
  service_name?: string;
  service_slug?: string;
  select_all: boolean;
  endpoint_ids: string[];
  webhook_ids: string[];
  service_version_id?: string;
};

type SelectionMaps = {
  selections: Record<string, Set<string>>;
  selectAllServices: Set<string>;
  webhookSelections: Record<string, Set<string>>;
  versionSelections: Record<string, string>;
};

const BUILDER_RESOURCE_GQL = `
  query($resourceId: String!, $serviceId: String!, $serviceVersionId: String!, $limit: Int, $offset: Int) {
    resourceIntegrations(resourceId: $resourceId, serviceId: $serviceId, service_version_id: $serviceVersionId, limit: $limit, offset: $offset) {
      id service_id name description version status method path deprecated deprecation_date
    }
  }
`;

type BuilderVersionService = Pick<
  Service,
  "current_service_version" | "base_url" | "servers" | "resources"
> & { webhooks?: WebhookObject[] };

type BuilderVersionContract = { service: BuilderVersionService | null };

type BuilderServiceBootstrap = {
  service: Pick<
    Service,
    | "current_service_version"
    | "base_url"
    | "servers"
    | "resources"
    | "webhooks"
    | "endpoint_count"
    | "webhook_count"
    | "event_extraction_path"
    | "incoming_webhook_config"
  > | null;
  serviceVersions: SdkServiceVersion[];
};

/** Checks whether a service has any explicitly selected operation or event capability. */
function hasServiceSelection(serviceId: string, maps: SelectionMaps): boolean {
  return maps.selectAllServices.has(serviceId) ||
    (maps.selections[serviceId]?.size || 0) > 0 ||
    (maps.webhookSelections[serviceId]?.size || 0) > 0;
}

/** Resolves the explicit version pin before falling back to the service's first loaded version. */
function selectedBuilderVersion(maps: SelectionMaps, serviceId: string, data?: ServiceData): string | undefined {
  return maps.versionSelections[serviceId] || data?.serviceVersions[0]?.id;
}

/** Builds one exact-version service selection from current picker state. */
function buildAppSelection(
  serviceId: string,
  data: ServiceData[],
  maps: SelectionMaps,
): AppSelection {
  const serviceData = data.find((candidate) => candidate.service.id === serviceId);
  const serviceVersionId = selectedBuilderVersion(maps, serviceId, serviceData);
  // Wildcard selections omit individual endpoint IDs; exact selections convert their Set once.
  const endpointIds = maps.selectAllServices.has(serviceId)
    ? []
    : Array.from(maps.selections[serviceId] || new Set<string>());
  // Provider-qualified identity keeps two publishers with the same slug from colliding.
  const serviceKey = serviceData ? serviceReference(serviceData.service) : undefined;
  return {
    service_id: serviceId,
    service_name: serviceData?.service.name,
    service_slug: serviceKey || serviceData?.service.slug,
    select_all: maps.selectAllServices.has(serviceId),
    endpoint_ids: endpointIds,
    webhook_ids: Array.from(maps.webhookSelections[serviceId] || new Set<string>()),
    service_version_id: serviceVersionId,
  };
}

/** Collects every service with at least one selected capability. */
function buildAppSelections(data: ServiceData[], maps: SelectionMaps): AppSelection[] {
  const serviceIds = new Set([
    ...Object.keys(maps.selections),
    ...maps.selectAllServices,
    ...Object.keys(maps.webhookSelections),
  ]);
  return Array.from(serviceIds)
    .filter((serviceId) => hasServiceSelection(serviceId, maps))
    .map((serviceId) => buildAppSelection(serviceId, data, maps));
}

/** Maps selected endpoint IDs back to exact operation names. */
function appOperations(selection: AppSelection, service?: ServiceData): string[] {
  // Select-all rows carry no enumerated operation names.
  if (selection.select_all) return [];
  const selected = new Set(selection.endpoint_ids);
  return (service?.integrations || []).filter((endpoint) => selected.has(endpoint.id)).map((endpoint) => endpoint.name);
}

/** Maps selected webhook IDs back to exact event names. */
function appWebhooks(selection: AppSelection, service?: ServiceData): string[] {
  const selected = new Set(selection.webhook_ids);
  return (service?.webhooks || []).filter((webhook) => selected.has(webhook.id)).map((webhook) => webhook.name);
}

/** Renders the stable canonical or provider-scoped identity for one service. */
function serviceReference(service: Service): string {
  // Prefer canonical_ref returned by Registry; fall back to provider handle and slug.
  if (service.canonical_ref) return service.canonical_ref;
  if (service.provider) return `@${service.provider.handle}/${service.slug}`;
  return "";
}

/** Prevents duplicate service-contract requests for an already loaded or loading row. */
function canLoadBuilderService(
  service: ServiceData | undefined,
  loaded: boolean,
  loading: boolean,
): boolean {
  return Boolean(service) && !loaded && !loading;
}

/** Normalizes nullable GraphQL lists returned during service bootstrap. */
function builderBootstrapRows(response: BuilderServiceBootstrap) {
  return {
    service: response.service,
    webhooks: response.service?.webhooks || [],
    versions: response.serviceVersions || [],
  };
}

/** Replaces only the expanded service row with its lazily loaded contract metadata. */
function mergeBuilderServiceBootstrap(
  candidate: ServiceData,
  serviceId: string,
  bootstrap: ReturnType<typeof builderBootstrapRows>,
): ServiceData {
  // Sibling services retain their existing selection and pagination state.
  if (candidate.service.id !== serviceId) return candidate;
  const {
    current_service_version,
    base_url = "",
    servers = [],
    resources = [],
    endpoint_count,
    webhook_count,
    event_extraction_path,
    incoming_webhook_config,
  } = bootstrap.service ?? {};
  const mergedService: Service = {
    ...candidate.service,
    current_service_version,
    base_url: effectiveAppBuilderServiceURL({ base_url, servers }) || base_url,
    servers,
    resources,
    endpoint_count,
    webhook_count,
    event_extraction_path,
    incoming_webhook_config,
  };
  return {
    ...candidate,
    service: mergedService,
    webhooks: bootstrap.webhooks,
    serviceVersions: bootstrap.versions,
  };
}

/** Selects the version matching the bootstrap service contract before falling back to the latest version. */
function effectiveBuilderVersion(
  versions: SdkServiceVersion[],
  currentVersion?: string,
): SdkServiceVersion | undefined {
  return versions.find((candidate) => candidate.name === currentVersion) || versions[0];
}

/** Loads resources and webhooks for one immutable service version after a pin change. */
async function loadBuilderVersionContract(
  serviceId: string,
  version: string,
): Promise<BuilderVersionService> {
  const response = await api.graphql<BuilderVersionContract>(`
    query($id: String!, $version: String!) {
      service(id: $id, version: $version) {
        current_service_version
        base_url
        servers { url description environment is_default }
        resources { id name }
        webhooks { id name description method }
      }
    }
  `, { id: serviceId, version });
  // Reject absent version snapshots rather than clearing an existing contract silently.
  if (!response.service) throw new Error("Selected service version was not found");
  return response.service;
}

/** Hydrates authorized Engine selector IDs with Registry metadata. */
async function loadRegistryServicesByIDs(serviceIds: string[]): Promise<Service[]> {
  // Skip Registry calls when no selector IDs were returned for the current page.
  if (serviceIds.length === 0) return [];
  const response = await api.graphql<{ servicesByIds: Service[] }>(`
    query AppBuilderServices($serviceIds: [String!]!) {
      servicesByIds(serviceIds: $serviceIds) {
        id name slug canonical_ref provider { name handle } description base_url
        servers { url description environment is_default }
      }
    }
  `, { serviceIds });
  return response.servicesByIds || [];
}

/** Selects recovery guidance tailored to the active search or workspace membership state. */
function emptyServiceCopy(input: {
  query: string;
  workspaceServicesLoaded: boolean;
  workspaceServiceCount: number;
}): { title: string; detail: string } {
  // A filtered catalogue needs different recovery guidance from missing workspace access.
  if (input.query) {
    return {
      title: "No services in your workspace match your search.",
      detail: "Try another service name or activate one from the service catalog.",
    };
  }
  // Empty workspaces guide operators to activate services first.
  if (input.workspaceServicesLoaded && input.workspaceServiceCount === 0) {
    return {
      title: "No services added yet.",
      detail: "Add a service from the catalogue to select its operations.",
    };
  }
  return {
    title: "No services are available with your access.",
    detail: "Ask a workspace administrator for access to the services you need.",
  };
}

/** Renders access-aware guidance when no selectable services are available. */
function BuilderEmptyServices(props: {
  query: string;
  workspaceServicesLoaded: boolean;
  workspaceServiceCount: number;
}) {
  const copy = emptyServiceCopy(props);
  return (
    <div className="px-4 py-10 text-center text-sm text-slate-500">
      <p className="font-medium text-slate-600">{copy.title}</p>
      <p className="mt-1 text-sm">{copy.detail}</p>
    </div>
  );
}

/** Retains server-backed service search inside the embedded picker. */
function BuilderSearchForm({
  query,
  setQuery,
  searching,
  handleSearch,
  handleClear,
}: {
  query: string;
  setQuery: (query: string) => void;
  searching: boolean;
  handleSearch: (event: FormEvent) => void;
  handleClear: () => void;
}) {
  return (
    <AppSelectionSearch
      query={query}
      onChange={setQuery}
      searching={searching}
      onSearch={handleSearch}
      onClear={handleClear}
      label="Search services"
      placeholder="Search services"
      trackingName="search_services"
      clearTrackingName="clear_service_search"
      toolName="search_services_app"
      toolDescription="Search for services or endpoints to include in the app."
    />
  );
}

/** Renders server-backed pages only for unfiltered multi-page catalogues. */
function BuilderPagination(props: {
  loading: boolean;
  query: string;
  page: number;
  totalPages: number;
  totalItems: number;
  setPage: (page: number | ((previous: number) => number)) => void;
}) {
  // Single-page, loading, or filtered lists do not need page navigation controls.
  if (props.loading || props.query || props.totalPages <= 1) return null;
  const start = props.totalItems === 0 ? 0 : (props.page - 1) * 20 + 1;
  return (
    <div className="flex items-center justify-between gap-3 border border-slate-200 px-4 py-3 bg-white rounded-xl shadow-sm mt-4">
      <p className="text-xs text-slate-500">
        {start}-{Math.min(props.totalItems, props.page * 20)} of {props.totalItems}
      </p>
      <div className="flex items-center gap-1">
        <button
          type="button"
          data-track="paginate_previous"
          onClick={() => props.setPage((page) => Math.max(1, page - 1))}
          disabled={props.page === 1}
          className="rounded-md p-1.5 text-slate-500 hover:bg-slate-100 disabled:opacity-40 disabled:hover:bg-transparent"
          aria-label="Previous page"
          title="Previous"
        >
          <ChevronLeft className="w-4 h-4" />
        </button>
        <span className="text-xs text-slate-500 pl-2">Page</span>
        <Select
          density="compact"
          className="mx-1"
          value={props.page}
          onChange={(event) => props.setPage(parseInt(event.target.value, 10))}
        >
          {Array.from({ length: props.totalPages }, (_, index) => index + 1).map((page) => (
            <option key={page} value={page}>{page}</option>
          ))}
        </Select>
        <span className="text-xs font-medium text-slate-500 pr-2">of {props.totalPages}</span>
        <button
          type="button"
          data-track="paginate_next"
          onClick={() => props.setPage((page) => page + 1)}
          disabled={props.page >= props.totalPages}
          className="rounded-md p-1.5 text-slate-500 hover:bg-slate-100 disabled:opacity-40 disabled:hover:bg-transparent"
          aria-label="Next page"
          title="Next"
        >
          <ChevronRight className="w-4 h-4" />
        </button>
      </div>
    </div>
  );
}

/** Chooses the single expanded service row, respecting explicit collapse while defaulting to the first reviewed row. */
function resolveExpandedCompactService(
  activeServiceId: string | null | undefined,
  rows: ServiceData[],
  browsing: boolean,
): string | null {
  // Explicit user collapse keeps every service row closed until another row is opened.
  if (activeServiceId === null) return null;
  // Preserve the user's currently open service whenever it remains visible in the current list.
  if (activeServiceId && rows.some((row) => row.service.id === activeServiceId)) return activeServiceId;
  // Review mode opens only the first service by default; catalogue browsing starts collapsed for scannability.
  return browsing ? null : (rows[0]?.service.id ?? null);
}

/** Carries exact deep-linked service IDs into the authorized selector load, never overriding existing edits. */
function initialPickerServiceId(searchParams: URLSearchParams): string | undefined {
  // Existing app and template baselines take precedence over unrelated service parameters.
  if (searchParams.has("app") || searchParams.has("edit") || searchParams.has("template")) return undefined;
  return searchParams.get("serviceId") || undefined;
}

export interface PickerOptions {
  seed: Record<string, AppServicePin>;
  onChange: (services: Record<string, AppServicePin>) => void;
  onPendingChange: (pending: boolean) => void;
  allowWebhooks?: boolean;
}

/** Embeds exact operation and event selection for Fused App authoring. */
export function AppOperationPicker({ seed, onChange, onPendingChange, allowWebhooks }: PickerOptions) {
  const { access } = useCurrentActorAccess();
  const canReadServices = hasAnyPermission(access, "service.read");
  const toast = useToast();
  const [searchParams, setSearchParams] = useSearchParams();
  const initialSelectedServiceId = initialPickerServiceId(searchParams);

  const [data, setData] = useState<ServiceData[]>([]);
  // Only non-empty proposals start in review mode; empty drafts start in service discovery.
  const [browsingServices, setBrowsingServices] = useState(Object.keys(seed).length === 0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [query, setQuery] = useState(searchParams.get("q") ?? "");
  const [searching, setSearching] = useState(false);
  const [activeServiceId, setActiveServiceId] = useState<string | null | undefined>(undefined);
  const [resourceOffsets, setResourceOffsets] = useState<Record<string, number>>({});
  const [hasMoreResources, setHasMoreResources] = useState<Record<string, boolean>>({});
  const [loadingResource, setLoadingResource] = useState<Record<string, boolean>>({});
  const [loadingResourceByName, setLoadingResourceByName] = useState<Record<string, boolean>>({});
  const [loadedServices, setLoadedServices] = useState<Record<string, boolean>>({});
  const [loadingService, setLoadingService] = useState<Record<string, boolean>>({});
  const [selections, setSelections] = useState<Record<string, Set<string>>>({});
  const [selectAllServices, setSelectAllServices] = useState<Set<string>>(new Set());
  const [webhookSelections, setWebhookSelections] = useState<Record<string, Set<string>>>({});
  const [versionSelections, setVersionSelections] = useState<Record<string, string>>({});
  const [workspaceServiceIds, setWorkspaceServiceIds] = useState<Set<string>>(new Set());
  const [workspaceServicesLoaded, setWorkspaceServicesLoaded] = useState(false);
  const [seedBusy, setSeedBusy] = useState(false);
  const [totalPages, setTotalPages] = useState(1);
  const [totalItems, setTotalItems] = useState(0);
  const [focusedServiceAdmission, setFocusedServiceAdmission] = useState("");

  const focusedServiceAttempt = useRef("");
  const catalogueRequest = useRef(0);
  const selectionRef = useRef(new Set<string>());
  selectionRef.current = new Set([
    ...Object.keys(selections).filter((id) => selections[id].size),
    ...selectAllServices,
    ...Object.keys(webhookSelections).filter((id) => webhookSelections[id].size),
  ]);
  const pickerChange = useRef(onChange);
  pickerChange.current = onChange;
  const emittedSelection = useRef("");
  const hydratedSeed = useRef<Record<string, AppServicePin> | null>(null);

  const pageParam = searchParams.get("page");
  const page = pageParam ? parseInt(pageParam, 10) : 1;

  /** Updates server-backed pagination state in route query parameters. */
  const setPage = (p: number | ((prev: number) => number)) => {
    const newPage = typeof p === "function" ? p(page) : p;
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      next.set("page", newPage.toString());
      return next;
    }, { replace: true });
  };

  /** Commits hydrated seed pins and focuses review without discarding catalogue rows needed for later additions. */
  function acceptSelection(proposal: Awaited<ReturnType<typeof loadDescribedSelection>>) {
    // Empty seed hydration must leave manual service discovery reachable.
    setBrowsingServices(proposal.data.length === 0);
    selectionRef.current = new Set(proposal.data.map((row) => row.service.id));
    setData((previous) => [...proposal.data, ...previous.filter((row) => !proposal.loadedServices[row.service.id])]);
    setSelections(proposal.selections);
    setWebhookSelections(proposal.webhookSelections);
    setSelectAllServices(proposal.selectAllServices);
    setVersionSelections(proposal.versionSelections);
    setLoadedServices(proposal.loadedServices);
    setError("");
  }

  // Templates and saved edits initialize the picker; stale requests cannot replace newer seeds.
  useEffect(() => {
    let current = true;
    focusedServiceAttempt.current = "";
    setSeedBusy(true);
    loadDescribedSelection(seed).then((proposal) => {
      // Navigation or a newer seed supersedes pending hydration.
      if (!current) return;
      hydratedSeed.current = seed;
      emittedSelection.current = describeSelectionKey(seed);
      acceptSelection(proposal);
    }).catch((cause) => {
      // Surface hydration errors only while this seed still owns the picker.
      if (current) setError(String(cause));
    }).finally(() => {
      // Only the current seed request owns the loading indicator.
      if (current) setSeedBusy(false);
    });
    return () => { current = false; };
  }, [seed]);

  // Publish only complete manual selections; loading a template must never briefly clear its dependencies.
  useEffect(() => {
    // In-flight version changes cannot publish old row IDs under a new version pin.
    if (hydratedSeed.current !== seed || seedBusy || Object.values(loadingService).some(Boolean)) return;
    const pins: Record<string, AppServicePin> = {};
    for (const selection of buildAppSelections(data, { selections, selectAllServices, webhookSelections, versionSelections })) {
      const row = data.find((item) => item.service.id === selection.service_id);
      const version = row?.serviceVersions.find((item) => item.id === selection.service_version_id);
      // A loading or unpinned row cannot become a valid capability pin.
      if (!row || !version) return;
      const operations = appOperations(selection, row);
      // Selected row IDs must all have loaded exact names before source compilation can see them.
      if (operations.length !== selection.endpoint_ids.length) return;
      pins[serviceReference(row.service)] = {
        service_id: selection.service_id,
        service_version_id: version.id,
        version: version.name,
        operations,
        webhooks: appWebhooks(selection, row),
      };
    }
    const serialized = describeSelectionKey(pins);
    // Referentially new callbacks and catalogue refreshes do not count as user edits.
    if (serialized === emittedSelection.current) return;
    emittedSelection.current = serialized;
    pickerChange.current(pins);
  }, [seed, seedBusy, loadingService, data, selections, selectAllServices, webhookSelections, versionSelections]);

  const selectionPending = seedBusy || hydratedSeed.current !== seed || Object.values(loadingService).some(Boolean);
  // Compilation must wait until version changes and exact seed hydration have finished.
  useEffect(() => { onPendingChange(selectionPending); }, [selectionPending, onPendingChange]);

  type RawServiceWithExtras = Omit<Service, "resources"> & {
    resources?: (NonNullable<Service["resources"]>[number] & {
      integrations?: Omit<IntegrationObject, "resource" | "resource_id">[];
    })[];
    serviceVersions?: SdkServiceVersion[];
  };

  /** Normalizes authorized service rows into picker state while retaining selected services. */
  const processResponse = (servicesData: RawServiceWithExtras[], total: number) => {
    const validResults: ServiceData[] = servicesData.map((s) => {
      const integrations: IntegrationObject[] = [];
      // Flatten preloaded resource endpoints into a single list when returned inline.
      if (s.resources) {
        s.resources.forEach((res) => {
          // Only preloaded resources carry inline operations; unloaded resources fetch lazily on expansion.
          if (res.integrations) {
            // A full 50-item page signals additional operations may exist on subsequent offsets.
            if (res.integrations.length === 50) {
              setHasMoreResources((prev) => ({ ...prev, [res.id]: true }));
              setResourceOffsets((prev) => ({ ...prev, [res.id]: 50 }));
            } else {
              // Fewer than 50 operations means the inline response already contains the complete resource.
              setHasMoreResources((prev) => ({ ...prev, [res.id]: false }));
            }
            res.integrations.forEach((intg) => {
              integrations.push({ ...intg, resource: res.name, resource_id: res.id });
            });
          }
        });
      }
      return { service: s, integrations, webhooks: s.webhooks || [], serviceVersions: s.serviceVersions || [] };
    });

    // Browsing cannot discard rows backing already-selected operations.
    setData((previous) => {
      const retained = previous.filter((row) => selectionRef.current.has(row.service.id));
      const retainedIDs = new Set(retained.map((row) => row.service.id));
      return [...retained, ...validResults.filter((row) => !retainedIDs.has(row.service.id))];
    });
    setTotalItems(total);
    setSelections((prev) => {
      const next = { ...prev };
      validResults.forEach((r) => {
        // Initialize an empty selection set for each newly visible service row.
        if (!next[r.service.id]) next[r.service.id] = new Set();
      });
      return next;
    });
    setWebhookSelections((prev) => {
      const next = { ...prev };
      validResults.forEach((r) => {
        // Initialize an empty webhook set for each newly visible service row.
        if (!next[r.service.id]) next[r.service.id] = new Set();
      });
      return next;
    });
  };

  /** Loads authorized service selectors from Engine and hydrates their Registry metadata. */
  async function loadData(pageNum: number, search = "", focusService = true) {
    // Only browse mode queries paginated selectors.
    if (!browsingServices) return;
    const request = ++catalogueRequest.current;
    setFocusedServiceAdmission("");
    setLoading(true);
    setError("");
    try {
      const limit = 20;
      // A deep link is an identity request, never permission to bypass Engine's usable-service scope.
      const focusedID = focusService && !search ? initialSelectedServiceId : undefined;
      const selectors = focusedID
        ? {
            items: [await findServiceAppSource(focusedID, (pageLimit, offset) =>
              listAppBuildSelectors("", "SERVICE", searchParams.get("serviceName") || "", pageLimit, offset)
            )],
            total: 1,
          }
        : await listAppBuildSelectors("", "SERVICE", search, limit, (pageNum - 1) * limit);
      const servicesData = await loadRegistryServicesByIDs(selectors.items.map((item) => item.resource_id));
      // A late search response must not replace a newer authorized catalogue page.
      if (request !== catalogueRequest.current) return;
      processResponse(servicesData, selectors.total);
      // Only this completed selector lookup admits a route-selected service for automatic expansion.
      if (focusedID) setFocusedServiceAdmission(focusedID);
      setTotalPages(Math.ceil(selectors.total / limit) || 1);
    } catch (err) {
      // Stale request errors cannot obscure the active catalogue result.
      if (request === catalogueRequest.current) setError(err instanceof Error ? err.message : "Failed to load services");
    } finally {
      // The newest request alone owns the catalogue loading indicator.
      if (request === catalogueRequest.current) setLoading(false);
    }
  }

  /** Resets pagination and performs a server-backed service search. */
  async function runSearch(q: string) {
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      next.set("q", q);
      next.set("page", "1");
      next.delete("serviceId");
      return next;
    }, { replace: true });
    setSearching(true);
    setError("");
    try {
      await loadData(1, q.trim(), false);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to search services");
    } finally {
      setSearching(false);
    }
  }

  // Debounce live search inputs to avoid per-keystroke selector queries.
  useEffect(() => {
    // Clearing the query resets searching state immediately without waiting for a debounce timer.
    if (!query.trim()) {
      setSearching(false);
      return;
    }
    setLoading(false);
    setSearching(true);
    const id = setTimeout(() => runSearch(query), 400);
    return () => clearTimeout(id);
  }, [query]);

  /** Submits the active service search query without full page navigation. */
  async function handleSearch(e: FormEvent) {
    e.preventDefault();
    runSearch(query);
  }

  /** Clears search filters and reloads the unfiltered first selector page. */
  async function handleClear() {
    setQuery("");
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      next.delete("q");
      next.delete("serviceId");
      next.set("page", "1");
      return next;
    }, { replace: true });
    loadData(1, "", false);
  }

  // Reopening discovery fetches authorized services; review mode never broad-loads the catalogue.
  useEffect(() => {
    if (!browsingServices) return;
    setPage(1);
    void loadData(1, query.trim());
  }, [browsingServices, initialSelectedServiceId]);

  // Re-fetch authorized services when navigating beyond page 1.
  useEffect(() => {
    if (page > 1) {
      loadData(page, query.trim());
    }
  }, [page]);

  // Track workspace services best-effort so empty-state copy distinguishes empty workspaces from access restrictions.
  useEffect(() => {
    // Actors without service.read skip workspace enumeration rather than triggering a forbidden read.
    if (!canReadServices) {
      setWorkspaceServicesLoaded(false);
      return;
    }
    api.workspace.getServices()
      .then((services) => setWorkspaceServiceIds(new Set(services.map((s) => s.service_id))))
      .catch(() => {})
      .finally(() => setWorkspaceServicesLoaded(true));
  }, [canReadServices]);

  /** Loads service versions and contract metadata lazily on first expansion. */
  const loadServiceIntegrations = async (serviceId: string) => {
    const serviceData = data.find((s) => s.service.id === serviceId);
    // Avoid redundant bootstrap requests when the service is already loaded or in flight.
    if (!canLoadBuilderService(serviceData, loadedServices[serviceId], loadingService[serviceId])) return;

    setLoadingService((prev) => ({ ...prev, [serviceId]: true }));
    try {
      const webhookRes = await api.graphql<BuilderServiceBootstrap>(`
        query($id: String!) {
          service(id: $id) {
            current_service_version
            base_url
            servers { url description environment is_default }
            endpoint_count
            webhook_count
            event_extraction_path
            incoming_webhook_config { auth_type }
            resources { id name }
            webhooks { id name description method }
          }
          serviceVersions(serviceId: $id) { id name header_value status }
        }
      `, { id: serviceId });

      const bootstrap = builderBootstrapRows(webhookRes);
      setData((previous) => previous.map((candidate) => mergeBuilderServiceBootstrap(candidate, serviceId, bootstrap)));
      const serviceVersion = effectiveBuilderVersion(bootstrap.versions, bootstrap.service?.current_service_version);
      // Pin the loaded service to its authoritative default version when available.
      if (serviceVersion) {
        setVersionSelections((prev) => ({ ...prev, [serviceId]: serviceVersion.id }));
      }
      setLoadedServices((prev) => ({ ...prev, [serviceId]: true }));
    } catch (err) {
      toast.error("Failed to load service data: " + (err instanceof Error ? err.message : String(err)));
    } finally {
      setLoadingService((prev) => ({ ...prev, [serviceId]: false }));
    }
  };

  // Expand a deep-linked service once after authorized selector admission completes.
  useEffect(() => {
    // Seed hydration owns edit/template scope and must settle before a shortcut opens a row.
    if (!initialSelectedServiceId || seedBusy || hydratedSeed.current !== seed) return;
    // Load metadata only after the selector explicitly admitted the requested service.
    if (focusedServiceAdmission !== initialSelectedServiceId || focusedServiceAttempt.current === initialSelectedServiceId || !data.some((row) => row.service.id === initialSelectedServiceId)) return;
    focusedServiceAttempt.current = initialSelectedServiceId;
    setActiveServiceId(initialSelectedServiceId);
    void loadServiceIntegrations(initialSelectedServiceId);
  }, [initialSelectedServiceId, focusedServiceAdmission, data, seedBusy, seed]);

  /** Replaces all version-bound operation and webhook rows together when changing a service pin. */
  async function handleVersionSelection(serviceId: string, serviceVersionId: string) {
    const serviceData = data.find((candidate) => candidate.service.id === serviceId);
    const selected = serviceData?.serviceVersions.find((candidate) => candidate.id === serviceVersionId);
    // Only a loaded immutable version can replace the current pin.
    if (!serviceData || !selected) return;

    setLoadingService((previous) => ({ ...previous, [serviceId]: true }));
    const previousVersionId = versionSelections[serviceId];
    setVersionSelections((previous) => ({ ...previous, [serviceId]: serviceVersionId }));
    try {
      const contract = await loadBuilderVersionContract(serviceId, selected.name);
      setData((previous) => previous.map((candidate) =>
        candidate.service.id === serviceId
          ? {
              ...candidate,
              service: {
                ...candidate.service,
                current_service_version: contract.current_service_version,
                base_url: effectiveAppBuilderServiceURL(contract) || contract.base_url || "",
                servers: contract.servers || [],
                resources: contract.resources || [],
              },
              integrations: [],
              webhooks: contract.webhooks || [],
            }
          : candidate
      ));
      // Explicit IDs belong to one version and must be cleared on pin changes.
      setSelections((previous) => ({ ...previous, [serviceId]: new Set() }));
      setWebhookSelections((previous) => ({ ...previous, [serviceId]: new Set() }));
      setSelectAllServices((previous) => {
        const next = new Set(previous);
        next.delete(serviceId);
        return next;
      });
    } catch (cause) {
      setVersionSelections((previous) => {
        const next = { ...previous };
        // A failed version read restores the previous complete selection.
        if (previousVersionId) next[serviceId] = previousVersionId;
        else delete next[serviceId];
        return next;
      });
      toast.error(cause instanceof Error ? cause.message : "Failed to load the selected service version");
    } finally {
      setLoadingService((previous) => ({ ...previous, [serviceId]: false }));
    }
  }

  /** Loads the first page of operations for a resource under the pinned service version. */
  const loadResourceEndpoints = async (serviceId: string, resourceId: string, resourceName: string) => {
    const serviceVersionId = versionSelections[serviceId];
    // Require a pinned version and deduplicate concurrent resource requests.
    if (!serviceVersionId || loadingResourceByName[resourceName]) return;
    setLoadingResourceByName((prev) => ({ ...prev, [resourceName]: true }));
    try {
      const response = await api.graphql<{ resourceIntegrations: IntegrationObject[] }>(
        BUILDER_RESOURCE_GQL,
        { resourceId, serviceId, serviceVersionId, limit: 50, offset: 0 },
      );
      const enriched = response.resourceIntegrations.map((ep) => ({ ...ep, resource: resourceName, resource_id: resourceId }));
      setData((prev) => prev.map((s) => {
        // Leave sibling services untouched when merging freshly loaded operations for one service.
        if (s.service.id !== serviceId) return s;
        const existing = new Set(s.integrations.map((e) => e.id));
        return { ...s, integrations: [...s.integrations, ...enriched.filter((e) => !existing.has(e.id))] };
      }));
      const hasMore = response.resourceIntegrations.length === 50;
      setHasMoreResources((prev) => ({ ...prev, [resourceId]: hasMore }));
      setResourceOffsets((prev) => ({ ...prev, [resourceId]: hasMore ? 50 : 0 }));
    } catch (err) {
      toast.error("Failed to load endpoints for " + resourceName + ": " + (err instanceof Error ? err.message : String(err)));
    } finally {
      setLoadingResourceByName((prev) => ({ ...prev, [resourceName]: false }));
    }
  };

  /** Appends the next page of operations without crossing the pinned version boundary. */
  const loadMoreResource = async (serviceId: string, resourceName: string) => {
    const serviceData = data.find((s) => s.service.id === serviceId);
    // Require a loaded service row with a sample operation to locate the resource ID.
    if (!serviceData) return;
    const sample = serviceData.integrations.find((ep) => ep.resource === resourceName);
    // Pagination requires a concrete resource ID; skip when no prior endpoint established one.
    if (!sample || !sample.resource_id) return;

    const resourceId = sample.resource_id;
    const serviceVersionId = versionSelections[serviceId];
    // Exact scopes must never load an unversioned union of operations.
    if (!serviceVersionId || loadingResource[resourceId] || !hasMoreResources[resourceId]) return;

    setLoadingResource((prev) => ({ ...prev, [resourceId]: true }));
    try {
      const currentOffset = resourceOffsets[resourceId] || 0;
      const response = await api.graphql<{ resourceIntegrations: IntegrationObject[] }>(BUILDER_RESOURCE_GQL, {
        resourceId,
        serviceId,
        serviceVersionId,
        limit: 50,
        offset: currentOffset,
      });
      const enriched = response.resourceIntegrations.map((ep) => ({ ...ep, resource: resourceName, resource_id: resourceId }));
      setData((prev) => prev.map((s) => (s.service.id === serviceId ? { ...s, integrations: [...s.integrations, ...enriched] } : s)));
      setResourceOffsets((prev) => ({ ...prev, [resourceId]: currentOffset + 50 }));
      setHasMoreResources((prev) => ({ ...prev, [resourceId]: response.resourceIntegrations.length === 50 }));
    } catch (err) {
      toast.error("Failed to load more endpoints: " + (err instanceof Error ? err.message : String(err)));
    } finally {
      setLoadingResource((prev) => ({ ...prev, [resourceId]: false }));
    }
  };

  /** Toggles one explicit operation selection inside a service. */
  const toggleEndpoint = (serviceId: string, endpointId: string) => {
    setSelections((prev) => {
      const nextSet = new Set(prev[serviceId]);
      // Toggle membership cleanly without mutating the previous render's Set.
      if (nextSet.has(endpointId)) nextSet.delete(endpointId);
      else nextSet.add(endpointId);
      return { ...prev, [serviceId]: nextSet };
    });
  };

  /** Toggles one explicit inbound event selection inside a service. */
  const toggleWebhook = (serviceId: string, webhookId: string) => {
    setWebhookSelections((prev) => {
      const nextSet = new Set(prev[serviceId]);
      // Toggle membership cleanly without mutating the previous render's Set.
      if (nextSet.has(webhookId)) nextSet.delete(webhookId);
      else nextSet.add(webhookId);
      return { ...prev, [serviceId]: nextSet };
    });
  };

  const selected = data.filter((row) => hasServiceSelection(row.service.id, { selections, selectAllServices, webhookSelections, versionSelections }));
  // Clearing the last capability must keep discovery reachable.
  const browsing = browsingServices || selected.length === 0;
  const rows = browsing ? data : selected;
  const expandedServiceId = resolveExpandedCompactService(activeServiceId, rows, browsing);

  /** Keeps at most one service expanded at a time and loads unloaded catalogue rows on expand. */
  function toggleCompactService(serviceId: string) {
    const next = expandedServiceId === serviceId ? null : serviceId;
    setActiveServiceId(next);
    // Expanding an unloaded service fetches its exact versions and capabilities immediately.
    if (next && !loadedServices[serviceId] && !loadingService[serviceId]) {
      void loadServiceIntegrations(serviceId);
    }
  }

  return (
    <fieldset disabled={selectionPending} className="min-w-0 space-y-4">
      {seedBusy && <p role="status" className="text-sm text-slate-500">Loading selected operations…</p>}
      {error && <p role="alert" className="text-sm text-red-700">{error}</p>}
      <div className="min-w-0 space-y-3">
        {/* Catalogue browsing is explicit without nesting a second selected-services header. */}
        {selected.length > 0 && (
          <div className="flex justify-end">
            <button
              type="button"
              onClick={/** Switching catalogue visibility leaves all reviewed selections intact. */ () => setBrowsingServices(!browsing)}
              className="text-xs font-medium text-[var(--brand-violet)]"
            >
              {browsing ? "Done selecting" : "Add services"}
            </button>
          </div>
        )}
        {browsing && (
          <BuilderSearchForm
            query={query}
            setQuery={setQuery}
            searching={searching}
            handleSearch={handleSearch}
            handleClear={handleClear}
          />
        )}
        {/* Empty catalogue results retain permission-aware recovery guidance. */}
        {rows.length === 0 && (
          <BuilderEmptyServices
            query={query}
            workspaceServicesLoaded={workspaceServicesLoaded}
            workspaceServiceCount={workspaceServiceIds.size}
          />
        )}
        {rows.map((item) => (
          <CompactServiceCapabilities
            key={item.service.id}
            item={item}
            selectedOperations={selections[item.service.id] ?? new Set<string>()}
            selectedEvents={webhookSelections[item.service.id] ?? new Set<string>()}
            version={versionSelections[item.service.id] ?? item.serviceVersions[0]?.id ?? ""}
            loaded={Boolean(loadedServices[item.service.id])}
            loading={Boolean(loadingService[item.service.id])}
            allowEvents={Boolean(allowWebhooks)}
            expanded={expandedServiceId === item.service.id}
            onToggleExpanded={/** Keep only one service expanded at a time while preserving selections in collapsed rows. */ () => toggleCompactService(item.service.id)}
            onLoad={/** Bootstrap remains directly retryable after a failed contract read. */ () => loadServiceIntegrations(item.service.id)}
            onVersion={/** Changing the version invalidates stale operation and resource identities. */ (version) => handleVersionSelection(item.service.id, version)}
            onOperation={/** Toggle only the exact operation represented by this row. */ (id) => toggleEndpoint(item.service.id, id)}
            onEvent={/** Provider events remain a separate explicit selection. */ (id) => toggleWebhook(item.service.id, id)}
            onResource={/** Resource loading is presentation-only and never activates a provider service. */ (id, name) => loadResourceEndpoints(item.service.id, id, name)}
            onMore={/** Paging retains the selected service and version rather than resolving a newer contract. */ (name) => loadMoreResource(item.service.id, name)}
            resourceLoading={loadingResourceByName}
            resourceMore={hasMoreResources}
          />
        ))}
        {browsing && (
          <BuilderPagination
            loading={loading}
            query={query}
            page={page}
            totalPages={totalPages}
            totalItems={totalItems}
            setPage={setPage}
          />
        )}
      </div>
    </fieldset>
  );
}
