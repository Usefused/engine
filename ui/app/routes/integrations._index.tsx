import { importErrorDiagnostics } from "~/components/ImportDiagnostics";
import type { SpecificationImportDiagnostic } from "~/lib/api";
import { Layers, Plus } from "lucide-react";
import { CataloguePageHeader, catalogueActionClassName } from "~/components/layout/CataloguePageHeader";
import { useState, useEffect, useRef, useCallback, type ComponentProps, type FormEvent } from "react";
import { useNavigate, useSearchParams, useRouteLoaderData, type MetaFunction } from "@remix-run/react";

export const meta: MetaFunction = ({ matches }) => {
  const parentMeta = matches.filter((m) => m.id === "root").flatMap((m) => m.meta ?? []);
  return [
    ...parentMeta.filter((m) => !('title' in m)),
    { title: "Services - Fused" },
  ];
};
import { api, type Service, type SpecificationImportPlan, type ActivatedService } from "~/lib/api";
import ExtractionWizard from "~/components/ExtractionWizard";
import IntegrationsListTab, { fromService, fromActivatedService } from "~/components/IntegrationsListTab";
import { notifyDiscoverySessionsChanged } from "~/components/notifications/useActiveDiscoverySessions";
import { DefineServiceDrawer, type ServiceImportMethod } from "~/components/DefineServiceDrawer";
import { useToast } from "~/components/Toast";
import { isImportVersionRequired } from "~/lib/authorization-error";
import { hasWorkspacePermission, loadCurrentActorAccess } from "~/lib/current-actor-access";
import {
  closeDiscoverySessionQuery,
  discoveryNavigationFromQuery,
  openDiscoverySessionQuery,
} from "~/lib/discovery-navigation";

type ImportSource = { url?: string; content?: string };
type ImportIdentity = {
  repair_mode?: "safe" | "report_only";
  name: string;
  slug?: string;
  version?: string;
  target_type?: "endpoints" | "webhooks" | "mcp" | "agent";
  create_only?: boolean;
  is_public?: boolean;
  registry_target?: "local" | "cloud";
};
type CatalogPage = {
  data: Service[];
  total: number;
  page: number;
  limit: number;
};
type CatalogLoadOptions = { knownWorkspaceServiceIds?: string[]; query?: string; page?: number };

const CATALOG_PAGE_LIMIT = 10;

const CATALOG_PAGE_QUERY = `
  query($page: Int!, $limit: Int!) {
    services(page: $page, limit: $limit, publicOnly: true) {
      data {
        id name description icon_url endpoint_count webhook_count base_url servers { url description }
        is_public is_owner slug provider { name handle } canonical_ref
      }
      total
      page
      limit
    }
  }
`;

const CATALOG_SEARCH_QUERY = `
  query($q: String!) {
    searchServices(q: $q, publicOnly: true) {
      id name description icon_url endpoint_count webhook_count base_url servers { url description }
      is_public is_owner slug provider { name handle } canonical_ref
    }
  }
`;

// browseCatalogServices pages the public Registry catalog without exposing private services.
async function browseCatalogServices(page: number, limit: number = CATALOG_PAGE_LIMIT): Promise<CatalogPage> {
  const response = await api.graphql<{ services: CatalogPage | null }>(CATALOG_PAGE_QUERY, { page, limit });
  // Normalize absent payloads into an empty page so pagination controls stay bounded.
  return response.services ?? { data: [], total: 0, page, limit };
}

// searchCatalogServices keeps the global catalog public-only even for owners,
// whose private services remain available through Workspace services.
async function searchCatalogServices(q: string): Promise<Service[]> {
  const response = await api.graphql<{ searchServices: Service[] | null }>(CATALOG_SEARCH_QUERY, { q });
  return response.searchServices || [];
}

// fetchCatalogPage uses paginated public listing for browsing and bounded lexical search for queries.
async function fetchCatalogPage(query: string = "", page: number = 1): Promise<CatalogPage> {
  // Empty browse requests use server pagination so every page of public services is reachable.
  if (!query.trim()) {
    return browseCatalogServices(page, CATALOG_PAGE_LIMIT);
  }
  const data = await searchCatalogServices(query);
  // Registry search is deliberately capped in SQL, so advertising a second
  // page would promise a pagination contract this query does not have.
  return { data, total: data.length, page: 1, limit: Math.max(data.length, 1) };
}

// parsePageParam converts an untrusted URL page parameter into a positive page index.
function parsePageParam(value: string | null): number {
  const parsed = value ? parseInt(value, 10) : 1;
  // Non-numeric or non-positive URL page parameters fall back to page 1.
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 1;
}

// pageCount computes a positive total-page count from a bounded page response.
function pageCount(total: number, limit: number): number {
  // Always expose at least one page so empty or zero-limit responses stay valid.
  return Math.ceil(total / Math.max(limit, 1)) || 1;
}

// catalogLoadTarget resolves default query and page arguments for a catalog request.
function catalogLoadTarget(options: CatalogLoadOptions, activeSearch: string): { searchQuery: string; targetPage: number } {
  // Explicit caller options take precedence over URL defaults during search transitions.
  return { searchQuery: options.query ?? activeSearch, targetPage: options.page ?? 1 };
}

// catalogPaginationForAuth binds public visitors to the primary page param while keeping signed-in catalog paging independent.
function catalogPaginationForAuth(
  isAuth: boolean,
  page: number,
  catalogPage: number,
  setPage: (p: number | ((prev: number) => number)) => void,
  setCatalogPage: (p: number | ((prev: number) => number)) => void,
) {
  // Signed-in browsing renders Workspace and Service catalog together, so each needs its own pager.
  return isAuth
    ? { page: catalogPage, onPageChange: setCatalogPage }
    : { page, onPageChange: setPage };
}

// filterCatalogMatches hides already-enabled workspace services only during combined search.
function filterCatalogMatches(services: Service[], workspaceServiceIds: string[], query: string): Service[] {
  // Browse mode retains every public page row with "In workspace" badges rather than shortening pages.
  if (!query.trim()) return services;
  const membership = new Set(workspaceServiceIds);
  return services.filter(service => !membership.has(service.id));
}

// catalogErrorMessage extracts a readable failure message from unknown transport errors.
function catalogErrorMessage(error: unknown): string {
  // Prefer concrete Error messages while falling back to a safe generic string.
  return error instanceof Error ? error.message : "Failed to load services";
}

function importSource(method: ServiceImportMethod, sourceType: "url" | "text", url: string, content: string): ImportSource {
  // File/paste content applies only to spec and Agent Card uploads; MCP and docs always use URLs.
  if ((method === "openapi" || method === "agent") && sourceType === "text") {
    return { content: content.trim() };
  }
  return { url: url.trim() };
}

function canStartImport(method: ServiceImportMethod, sourceType: "url" | "text", name: string, version: string, source: ImportSource, requireVersion: boolean): boolean {
  if (!name.trim()) return false;
  if ((requireVersion || method === "docs") && !version.trim()) return false;
  // MCP and docs always validate a URL input.
  if (method === "mcp" || method === "docs") return Boolean(source.url);
  return sourceType === "text" ? Boolean(source.content) : Boolean(source.url);
}

// requireNewServiceImportPlan guards the Define a service drawer against older
// Registry servers that ignore create_only and return an implicit update plan.
export function requireNewServiceImportPlan(plan: SpecificationImportPlan): SpecificationImportPlan {
  // Creation flows may only proceed when the server confirms a brand-new service.
  if (!plan.is_new_service || plan.action !== "create_service") {
    throw new Error("A service with this slug already exists in your account. Choose a different slug, or open the existing service to update it.");
  }
  return plan;
}

// createSpecificationPlan lets source-aware Registry validation reveal fields
// that cannot be inferred reliably in the browser.
async function createSpecificationPlan(
  source: ImportSource,
  identity: ImportIdentity & {
    skip_discovery?: boolean;
    discovery_auth?: Parameters<typeof api.integrations.planImport>[0]["discovery_auth"];
  },
  setRequireVersion: (required: boolean) => void,
) {
  try {
    return await api.integrations.planImport({
      ...identity,
      source_url: source.url,
      source_content: source.content,
    });
  } catch (error: unknown) {
    // Only the Registry parser can reliably determine whether each supported
    // specification format declares a version.
    if (isImportVersionRequired(error)) setRequireVersion(true);
    throw error;
  }
}

// workspaceListProjection derives stable empty-state and pagination values from one optional page response.
function workspaceListProjection(page: { data: ActivatedService[]; total: number } | null) {
  const data = page?.data ?? [];
  const total = page?.total ?? 0;
  return { integrations: data.map(fromActivatedService), total, pages: Math.ceil(total / 10) || 1 };
}

// EmptyWorkspaceCatalogIntro explains why catalogue discovery is expanded for a new workspace.
function EmptyWorkspaceCatalogIntro({ visible }: { visible: boolean }) {
  // Established workspaces do not need onboarding copy above their optional catalogue collection.
  if (!visible) return null;
  return (
    <div className="mb-6 rounded-xl border border-blue-100 bg-blue-50/70 px-5 py-4">
      <p className="text-sm font-semibold text-slate-900">Start with the service catalog</p>
      <p className="mt-1 text-sm text-slate-600">Add a service to make its operations and versions available to this workspace.</p>
    </div>
  );
}

// catalogVisible always includes Registry discovery in search; the toggle controls browse mode only.
function catalogVisible(isAuth: boolean, preference: boolean | null, serviceIDs: string[] | null, query: string = ""): boolean {
  // Public visitors have only the catalogue surface available.
  if (!isAuth) return true;
  // Search must discover services available to add even when catalogue browsing is collapsed.
  if (query.trim()) return true;
  // Clearing search restores the user's browse preference instead of permanently expanding discovery.
  if (preference !== null) return preference;
  return serviceIDs !== null && serviceIDs.length === 0;
}

// workspaceIsEmpty distinguishes an authoritative empty membership response from the initial unknown state.
function workspaceIsEmpty(isAuth: boolean, serviceIDs: string[] | null): boolean {
  return Boolean(isAuth && serviceIDs !== null && serviceIDs.length === 0);
}

// catalogErrorForAuth prevents the combined authenticated page from rendering the same request error twice.
function catalogErrorForAuth(isAuth: boolean, error: string): string {
  // Public visitors have only the catalogue collection, so it owns request feedback there.
  return isAuth ? "" : error;
}

// CatalogToggle keeps discovery subordinate to Workspace instead of presenting it as another navigation destination.
function CatalogToggle({ checked, onChange }: { checked: boolean; onChange: () => void }) {
  return (
    <div className="mb-6 flex items-center justify-between gap-5 rounded-xl border border-slate-200 bg-slate-50/70 px-4 py-3">
      <div>
        <p className="text-sm font-semibold text-slate-900">Show catalog</p>
        <p className="mt-1 text-xs text-slate-500">Browse public services beneath your workspace services.</p>
      </div>
      {/* The switch's color and thumb position share the accessible checked state. */}
      <button type="button" role="switch" aria-checked={checked} onClick={onChange} data-track="toggle_service_catalogue"
        className={`relative h-6 w-11 shrink-0 rounded-full transition-colors ${checked ? "bg-slate-950" : "bg-slate-300"}`}>
        <span className={`absolute left-0.5 top-0.5 h-5 w-5 rounded-full bg-white shadow-sm transition-transform ${checked ? "translate-x-5" : "translate-x-0"}`} />
      </button>
    </div>
  );
}

// combinedSearchPage fills a single ten-row page with workspace matches followed by Registry-only matches.
function combinedSearchPage(workspace: ComponentProps<typeof IntegrationsListTab>, catalog: ComponentProps<typeof IntegrationsListTab>) {
  const offset = (workspace.page - 1) * 10;
  const workspaceTotal = workspace.totalItems ?? 0;
  const seen = new Set(workspace.integrations.map(service => service.id));
  // A Registry identity can appear only once, even if a response repeats a match.
  const available = catalog.integrations.filter(service => {
    if (seen.has(service.id)) return false;
    seen.add(service.id);
    return true;
  });
  const catalogOffset = Math.max(0, offset - workspaceTotal);
  const totalItems = workspaceTotal + available.length;
  return {
    integrations: [...workspace.integrations, ...available.slice(catalogOffset, catalogOffset + Math.max(0, 10 - workspace.integrations.length))],
    totalItems,
    totalPages: Math.max(1, Math.ceil(totalItems / 10)),
  };
}

// ServicesContent shares progress feedback across workspace and catalogue loads while preserving separate browse results.
function ServicesContent({ isAuth, showCatalog, emptyWorkspace, onToggleCatalog, catalog, workspace }: {
  isAuth: boolean;
  showCatalog: boolean;
  emptyWorkspace: boolean;
  onToggleCatalog: () => void;
  catalog: ComponentProps<typeof IntegrationsListTab>;
  workspace: ComponentProps<typeof IntegrationsListTab>;
}) {
  // Anonymous visitors have no local workspace projection to place above the catalogue.
  if (!isAuth) return <IntegrationsListTab {...catalog} />;
  const isSearch = Boolean(workspace.query.trim());
  // One list owns loading, pagination and empty feedback across both search sources.
  if (isSearch) return <IntegrationsListTab {...workspace} {...combinedSearchPage(workspace, catalog)}
    viewType="search" loading={workspace.loading || catalog.loading} hideEmptyState={false}
    activeServiceIds={catalog.activeServiceIds} pendingServiceIds={catalog.pendingServiceIds}
    searchPlaceholder="Search workspace and catalog" />;
  return (
    <>
      {/* Search always includes both sources; the optional toggle applies only to browsing. */}
      <CatalogToggle checked={showCatalog} onChange={onToggleCatalog} />
      {/* Imported and activated services remain the first collection on the page. */}
      {!emptyWorkspace && <h2 className="mb-4 text-sm font-semibold text-slate-900">Workspace services</h2>}
      {/* Browse mode defers a new workspace's empty state to the catalogue; search feedback is handled above. */}
      <IntegrationsListTab {...workspace} hideEmptyState={emptyWorkspace} searchPlaceholder="Search workspace and catalog" />
      {/* The workspace list owns progress until its combined load settles, avoiding a second loader during catalogue discovery. */}
      {showCatalog && !workspace.loading && !workspace.searching && <section className="mt-6">
        <EmptyWorkspaceCatalogIntro visible={emptyWorkspace} />
        {!emptyWorkspace && <div className="mb-4"><h2 className="text-sm font-semibold text-slate-900">Service catalog</h2><p className="mt-1 text-xs text-slate-500">Add public services without displacing what is already in your workspace.</p></div>}
        <IntegrationsListTab {...catalog} showSearch={false} />
      </section>}
    </>
  );
}

// DefineServicePanel keeps drawer visibility out of the route's orchestration complexity.
function DefineServicePanel({ visible, props }: {
  visible: boolean;
  props: ComponentProps<typeof DefineServiceDrawer>;
}) {
  if (!visible) return null;
  return <DefineServiceDrawer {...props} />;
}

// ExtractionSessionPanel renders one active wizard and leaves its lifecycle callbacks with the route owner.
function ExtractionSessionPanel({ sessionID, reviewOnly, onClose, onComplete }: {
  sessionID: string | null;
  reviewOnly: boolean;
  onClose: () => void;
  onComplete: () => void;
}) {
  if (!sessionID) return null;
  return <ExtractionWizard sessionId={sessionID} reviewOnly={reviewOnly} onClose={onClose} onComplete={onComplete} />;
}

// IntegrationsIndex coordinates the combined Workspace surface and its separate import-progress view.
export default function IntegrationsIndex() {
  const toast = useToast();
  const rootData = useRouteLoaderData<{ isAuth: boolean }>("root");
  const isAuth = rootData?.isAuth ?? false;
  // View state driven by URL search parameter "tab"
  const [searchParams, setSearchParams] = useSearchParams();

  const [integrations, setIntegrations] = useState<Service[]>([]);
  const [activeWorkspaceServiceIds, setActiveWorkspaceServiceIds] = useState<string[] | null>(null);
  const activeWorkspaceServiceIdsRef = useRef<string[] | null>(null);
  activeWorkspaceServiceIdsRef.current = activeWorkspaceServiceIds;
  const pendingWorkspaceServiceIdsRef = useRef<Set<string>>(new Set());
  const [pendingWorkspaceServiceIds, setPendingWorkspaceServiceIds] = useState<string[]>([]);
  const [workspaceServicePageData, setWorkspaceServicePageData] = useState<{ data: ActivatedService[]; total: number } | null>(null);
  const [workspaceLoading, setWorkspaceLoading] = useState(isAuth && !searchParams.get("q"));
  const [catalogLoading, setCatalogLoading] = useState(!isAuth && !searchParams.get("q"));
  const [catalogPreference, setCatalogPreference] = useState<boolean | null>(null);
  const [error, setError] = useState("");
  const [query, setQuery] = useState(searchParams.get("q") ?? "");
  const [searching, setSearching] = useState(false);
  const activeSearch = searchParams.get("q")?.trim() ?? "";
  const workspaceRequest = useRef(0);
  const catalogRequest = useRef(0);
  const loadedBrowsePageRef = useRef<number | null>(null);
  const [totalPages, setTotalPages] = useState(1);
  const [totalItems, setTotalItems] = useState(0);
  const navigate = useNavigate();
  const discoveryNavigation = discoveryNavigationFromQuery(searchParams);
  const activeDiscoverySessionID = discoveryNavigation.sessionID;

  // Workspace and catalog browse keep separate URL page parameters so paging one never resets the other.
  const page = parsePageParam(searchParams.get("page"));
  const catalogPage = parsePageParam(searchParams.get("catalogPage"));
  const catalogPageRef = useRef(catalogPage);
  catalogPageRef.current = catalogPage;

  // setPage updates the primary page parameter for workspace results, combined search, or public catalog browsing.
  const setPage = (p: number | ((prev: number) => number)) => {
    const newPage = typeof p === "function" ? p(page) : p;
    setSearchParams(prev => {
      const newParams = new URLSearchParams(prev);
      newParams.set("page", newPage.toString());
      return newParams;
    }, { replace: true });
  };

  // setCatalogPage updates the catalog browse page independently of the authenticated workspace page.
  const setCatalogPage = (p: number | ((prev: number) => number)) => {
    const newPage = typeof p === "function" ? p(catalogPage) : p;
    setSearchParams(prev => {
      const newParams = new URLSearchParams(prev);
      newParams.set("catalogPage", newPage.toString());
      return newParams;
    }, { replace: true });
  };

  const catalogPagination = catalogPaginationForAuth(isAuth, page, catalogPage, setPage, setCatalogPage);

  // Side panel states
  const [showNewPanel, setShowNewPanel] = useState(false);
  const [newName, setNewName] = useState("");
  const [newSlug, setNewSlug] = useState("");
  const [isSlugManuallyEdited, setIsSlugManuallyEdited] = useState(false);
  const [newVersion, setNewVersion] = useState("");
  const [requireVersion, setRequireVersion] = useState(false);
  const [importMethod, setImportMethod] = useState<ServiceImportMethod>("openapi");
  const [sourceType, setSourceType] = useState<"url" | "text">("url");
  const [newUrl, setNewUrl] = useState("");
  const [newContent, setNewContent] = useState("");
  const [fileName, setFileName] = useState("");
  const [starting, setStarting] = useState(false);
  const [repairMode, setRepairMode] = useState<"safe" | "report_only">("safe");
  const [repairDiagnostics, setRepairDiagnostics] = useState<SpecificationImportDiagnostic[]>([]);
  const [startError, setStartError] = useState("");
  const [canPublishToCloud, setCanPublishToCloud] = useState(false);
  const [publishToCloud, setPublishToCloud] = useState(false);
  const [skipDiscovery, setSkipDiscovery] = useState(false);
  const [discoveryAuth, setDiscoveryAuth] = useState<Parameters<typeof api.integrations.planImport>[0]["discovery_auth"]>(undefined);

  const [importPlan, setImportPlan] = useState<SpecificationImportPlan | null>(null);

  // Load workspace Cloud publish permission once for authenticated actors so the drawer can offer explicit Cloud opt-in.
  useEffect(() => {
    if (!isAuth) {
      setCanPublishToCloud(false);
      return;
    }
    loadCurrentActorAccess()
      .then((access) => setCanPublishToCloud(hasWorkspacePermission(access, "catalogue.cloud.publish")))
      .catch(() => setCanPublishToCloud(false));
  }, [isAuth]);

  // openUIDiscoverySession records resumable UI work in the URL and strips any prior CLI authority marker.
  function openUIDiscoverySession(sessionID: string) {
    setSearchParams((current) => openDiscoverySessionQuery(current, sessionID), { replace: true });
  }

  // closeDiscoverySession removes both the opaque identity and its handoff origin while preserving the active tab.
  function closeDiscoverySession() {
    setSearchParams((current) => closeDiscoverySessionQuery(current), { replace: true });
  }

  // loadCatalogData normalizes authenticated and public catalogue pages for UI state.
  const loadCatalogData = useCallback(async (options: CatalogLoadOptions = {}) => {
    const request = ++catalogRequest.current;
    const { searchQuery, targetPage } = catalogLoadTarget(options, activeSearch);
    // Record the active browse page before awaiting so parallel effects skip duplicate requests.
    if (!searchQuery.trim()) loadedBrowsePageRef.current = targetPage;
    setCatalogLoading(true);
    try {
      const [catalogResult, workspaceServiceIds] = await Promise.all([
        fetchCatalogPage(searchQuery, targetPage),
        // Workspace loading already knows membership, so reuse it instead of repeating the Engine query.
        options.knownWorkspaceServiceIds !== undefined
          ? Promise.resolve(options.knownWorkspaceServiceIds)
          : isAuth ? api.workspace.getServiceIds() : Promise.resolve([]),
      ]);
      // An older search or page request must not replace results from a newer request.
      if (request !== catalogRequest.current) return;
      setIntegrations(filterCatalogMatches(catalogResult.data, workspaceServiceIds, searchQuery));
      setActiveWorkspaceServiceIds(workspaceServiceIds);
      setTotalPages(pageCount(catalogResult.total, catalogResult.limit));
      setTotalItems(catalogResult.total);
    } catch (e) {
      // Ignore errors from superseded searches.
      if (request !== catalogRequest.current) return;
      setError(catalogErrorMessage(e));
    } finally {
      // Only the latest request owns the visible loading state.
      if (request === catalogRequest.current) setCatalogLoading(false);
    }
  }, [isAuth, activeSearch]);

  // loadWorkspaceData keeps local services first and pairs combined search or expanded browse with Registry matches.
  const loadWorkspaceData = useCallback(async (p: number = page, searchQuery: string = activeSearch) => {
    const request = ++workspaceRequest.current;
    // Invalidate catalog results tied to the previous workspace search or reload.
    ++catalogRequest.current;
    setWorkspaceLoading(true);
    setError("");
    try {
      const [wsPageRes, workspaceServiceIds] = await Promise.all([
        api.workspace.getServicesPage(10, (p - 1) * 10, undefined, searchQuery),
        api.workspace.getServiceIds(),
      ]);
      // Paging and fast typing can complete out of order; only the newest request may publish.
      if (request !== workspaceRequest.current) return;
      setActiveWorkspaceServiceIds(workspaceServiceIds);
      // The workspace tab renders only the requested page, so it must not issue a second unpaginated membership projection.
      setWorkspaceServicePageData(wsPageRes);
      // Search and auto-expanded empty workspaces load catalogue matches alongside Engine results.
      if (catalogVisible(isAuth, catalogPreference, workspaceServiceIds, searchQuery)) {
        await loadCatalogData({ knownWorkspaceServiceIds: workspaceServiceIds, query: searchQuery, page: searchQuery ? 1 : catalogPageRef.current });
      }
    } catch (e) {
      // Superseded failures must not mask the latest successful result.
      if (request !== workspaceRequest.current) return;
      setError(catalogErrorMessage(e));
    } finally {
      // Earlier requests cannot clear the latest search spinner.
      if (request === workspaceRequest.current) setWorkspaceLoading(false);
    }
  // Catalog browse toggle and catalog page changes are handled by their own effect without reloading Workspace.
  }, [page, isAuth, activeSearch, loadCatalogData]);

  // loadVisibleData routes URL-backed search and paging to the visible collection.
  const loadVisibleData = useCallback(async (p: number = page) => {
    // Public browsing has no workspace collection to request first.
    if (!isAuth) {
      await loadCatalogData({ page: p });
      return;
    }

    // Workspace owns local results and combined search; catalog browsing loads independently below.
    await loadWorkspaceData(p);
  }, [isAuth, page, loadCatalogData, loadWorkspaceData]);

  // URL changes are the single trigger for search, browser history, and primary pagination loads.
  useEffect(() => {
    void loadVisibleData(page);
    // Navigation invalidates in-flight results without discarding the last visible page.
    return () => { ++workspaceRequest.current; ++catalogRequest.current; };
  }, [page, loadVisibleData]);

  const showCatalog = catalogVisible(isAuth, catalogPreference, activeWorkspaceServiceIds, activeSearch);

  // Authenticated catalog browsing loads and pages independently without reloading Workspace services.
  useEffect(() => {
    // Reset cached browse page whenever authenticated catalog browse is inactive.
    if (!isAuth || !showCatalog || activeSearch) {
      loadedBrowsePageRef.current = null;
      return;
    }
    // Skip duplicate fetches when loadWorkspaceData already loaded this exact browse page.
    if (loadedBrowsePageRef.current === catalogPage) return;
    void loadCatalogData({
      page: catalogPage,
      query: "",
      knownWorkspaceServiceIds: activeWorkspaceServiceIdsRef.current ?? undefined,
    });
    // Cancel stale browse pages if the user pages again, searches, or hides the catalog.
    return () => { ++catalogRequest.current; };
  }, [isAuth, showCatalog, activeSearch, catalogPage, loadCatalogData]);

  // Back/forward navigation must restore the search field as well as its result set.
  useEffect(() => { setQuery(activeSearch); }, [activeSearch]);



  // runSearch commits text and resets pagination together; the URL-driven loader fetches the resulting page.
  function runSearch(q: string) {
    const normalized = q.trim();
    setSearchParams(prev => {
      const next = new URLSearchParams(prev);
      // Empty text restores browse mode, whether removed by typing or the clear button.
      if (normalized) next.set("q", normalized);
      else next.delete("q");
      next.set("page", "1");
      return next;
    }, { replace: true });
    setSearching(false);
  }

  // Debounce only uncommitted text; initial links and pagination are handled by the URL-driven loader.
  useEffect(() => {
    // Matching URL text has already been submitted, including a cleared search.
    if (query.trim() === activeSearch) { setSearching(false); return; }
    setSearching(true);
    const id = setTimeout(() => runSearch(query), 400);
    return () => clearTimeout(id);
  }, [query, activeSearch]);

  // Explicit submission applies the current text immediately, including empty text.
  function handleSearch(e?: FormEvent) {
    // Tool callers may submit without a browser event.
    if (e) e.preventDefault();
    runSearch(query);
  }

  // Clearing synchronizes the field and URL so stale results cannot survive an empty query.
  function handleClear() {
    setQuery("");
    runSearch("");
  }

  // A fresh review clears prior diagnostics before submitting the selected repair policy.
  async function handleStart(e: FormEvent) {
    e.preventDefault();
    if (starting) return;
    const source = importSource(importMethod, sourceType, newUrl, newContent);
    if (!canStartImport(importMethod, sourceType, newName, newVersion, source, requireVersion)) return;
    setStarting(true);
    setStartError("");
    setRepairDiagnostics([]);
    try {
      // Docs URLs follow the discovery wizard; API specs, MCP servers, and Agent Cards share plan/apply.
      if (importMethod === "docs") {
        await handleDocsImport(source);
      } else {
        await handleSpecificationImport(source);
      }
    } catch (e: unknown) {
      setStartError(e instanceof Error ? e.message : "Failed to start");
      setRepairDiagnostics(importErrorDiagnostics(e));
    } finally {
      setStarting(false);
    }
  }

  // The immutable plan retains the policy reviewed with this source.
  async function handleSpecificationImport(source: ImportSource) {
    // Route to Fused Cloud Registry with public visibility only when explicitly selected by an authorized actor.
    const cloudOptIn = canPublishToCloud && publishToCloud;
    if (!importPlan) {
      // Map the selected drawer tab to Registry's explicit target_type contract.
      const targetType = importMethod === "mcp" ? "mcp" : importMethod === "agent" ? "agent" : undefined;
      const effectiveSkipDiscovery = Boolean(skipDiscovery && source.url && (targetType === "mcp" || targetType === "agent"));
      const plan = await createSpecificationPlan(source, {
        repair_mode: importMethod === "openapi" ? repairMode : undefined,
        name: newName.trim(),
        slug: newSlug.trim() || undefined,
        version: newVersion.trim() || undefined,
        target_type: targetType,
        create_only: true,
        is_public: cloudOptIn ? true : undefined,
        registry_target: cloudOptIn ? "cloud" : undefined,
        ...(effectiveSkipDiscovery ? { skip_discovery: true } : {}),
        // Forward workspace bucket discovery credentials only on Local Registry URL plans when live discovery runs.
        ...(source.url && !effectiveSkipDiscovery && !cloudOptIn && discoveryAuth ? { discovery_auth: discoveryAuth } : {}),
      }, setRequireVersion);
      // Reject implicit update plans if an older Registry ignored create_only.
      requireNewServiceImportPlan(plan);
      // The Registry parser is authoritative for declared source versions;
      // reflecting its result avoids presenting a fallback and parsed version
      // as two competing values.
      setNewVersion(plan.target_version);
      setRequireVersion(false);
      setImportPlan(plan);
      return;
    }
    const applied = await api.integrations.applyImport(importPlan.plan_id, importPlan.review_hash);
    const landingTab = importMethod === "mcp" ? "?tab=mcp" : importMethod === "agent" ? "?tab=agent" : "";
    setShowNewPanel(false);
    setImportPlan(null);
    setPublishToCloud(false);
    setSkipDiscovery(false);
    setDiscoveryAuth(undefined);
    navigate(`/integrations/${applied.service_id}${landingTab}`);
  }

  // handleChangeImportSource resets the planned source receipt and inferred version when switching inputs.
  function handleChangeImportSource() {
    // A resolved version belongs to the planned source, so retaining it while
    // editing another source could silently apply stale metadata on retry.
    setImportPlan(null);
    setNewVersion("");
    setRequireVersion(false);
    setStartError("");
  }

  // handleDocsImport gives a documentation URL the deterministic spec-first path before bounded crawling.
  async function handleDocsImport(source: ImportSource) {
    // Forward Cloud visibility and routing intent only when explicitly selected by an authorized actor.
    const cloudOptIn = canPublishToCloud && publishToCloud;
    const res = await api.integrations.startDiscovery({
      name: newName.trim(),
      slug: newSlug.trim(),
      version: newVersion.trim(),
      create_only: true,
      is_public: cloudOptIn ? true : undefined,
      registry_target: cloudOptIn ? "cloud" : undefined,
      source_url: source.url || "",
      source_mode: "auto",
      requested_workers: 0,
      crawl: { max_pages: 0, max_depth: 0 },
    });
    openUIDiscoverySession(res.session_id);
    // Notify the bell and Notifications page immediately when a new discovery run begins.
    notifyDiscoverySessionsChanged();
    setShowNewPanel(false);
    setNewName("");
    setNewSlug("");
    setNewVersion("");
    setNewUrl("");
    setNewContent("");
    setPublishToCloud(false);
    setImportPlan(null);
  }

  // handleAddWorkspace owns immediate per-card feedback and prevents duplicate activation writes for one service.
  async function handleAddWorkspace(e: React.MouseEvent, id: string, name: string) {
    e.preventDefault();
    // The synchronous ref closes the gap before React renders the disabled button.
    if (pendingWorkspaceServiceIdsRef.current.has(id)) return;
    pendingWorkspaceServiceIdsRef.current.add(id);
    setPendingWorkspaceServiceIds(Array.from(pendingWorkspaceServiceIdsRef.current));
    try {
      await api.workspace.addService(id, name, "", "");
      // Keep discovery visible after the first activation so the successful card remains in context until the next page refresh.
      if (catalogPreference === null && activeWorkspaceServiceIds?.length === 0) setCatalogPreference(true);
      // Successful activation updates membership locally without another database-backed page reload.
      setActiveWorkspaceServiceIds((current) => Array.from(new Set([...(current ?? []), id])));
      toast.success(`${name} added to your workspace.`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to add service to workspace");
    } finally {
      pendingWorkspaceServiceIdsRef.current.delete(id);
      setPendingWorkspaceServiceIds(Array.from(pendingWorkspaceServiceIdsRef.current));
    }
  }

  const workspaceList = workspaceListProjection(workspaceServicePageData);
  // Onboarding copy is reserved for authenticated workspaces whose membership has been authoritatively loaded as empty.
  const emptyWorkspace = workspaceIsEmpty(isAuth, activeWorkspaceServiceIds);
  // Authenticated requests share one error above Workspace; public visitors need it on their only collection.
  const catalogError = catalogErrorForAuth(isAuth, error);

  // The visible-data effect loads the catalogue once when this preference changes.
  function handleCatalogToggle() {
    setCatalogPreference(!showCatalog);
  }

  return (
    <div>
      <div className="mb-6">
        <CataloguePageHeader title="Services" icon={Layers} description="Services are APIs your apps can connect to, such as Stripe, Slack, or your own backend." actions={
          <button
            type="button"
            data-track="open_new_service_panel"
            // Keep service definition in its existing drawer without changing access or import flows.
            onClick={() => setShowNewPanel(true)}
            className={catalogueActionClassName}
          >
            <Plus className="h-3.5 w-3.5" aria-hidden="true" />Define service
          </button>
        } />
      </div>

      <ServicesContent
        isAuth={isAuth}
        showCatalog={showCatalog}
        emptyWorkspace={emptyWorkspace}
        onToggleCatalog={handleCatalogToggle}
        catalog={{
          integrations: integrations.map(fromService), loading: catalogLoading, error: catalogError, query, setQuery, handleSearch, handleClear,
          searching, setShowNewPanel, ...catalogPagination, totalPages, totalItems, isAuth,
          viewType: "catalog", handleAddWorkspace,
          activeServiceIds: activeWorkspaceServiceIds ?? [],
          pendingServiceIds: pendingWorkspaceServiceIds,
        }}
        workspace={{
          integrations: workspaceList.integrations, loading: workspaceLoading, error, query,
          setQuery, handleSearch, handleClear, searching, setShowNewPanel, page, onPageChange: setPage,
          totalPages: workspaceList.pages, totalItems: workspaceList.total, isAuth, viewType: "workspace",
          handleAddWorkspace,
        }}
      />

      <DefineServicePanel
        visible={showNewPanel}
        props={{
          isAuth,
          onClose: () => setShowNewPanel(false),
          onCancel: () => {
            setShowNewPanel(false);
            setImportPlan(null);
            setNewName("");
            setNewSlug("");
            setNewVersion("");
            setNewUrl("");
            setNewContent("");
            setFileName("");
            setPublishToCloud(false);
            setSkipDiscovery(false);
            setDiscoveryAuth(undefined);
            setStartError("");
          },
          repairMode, setRepairMode, repairDiagnostics, importPlan, newName, setNewName, isSlugManuallyEdited, setIsSlugManuallyEdited, newSlug, setNewSlug,
          requireVersion, setRequireVersion, importMethod, setImportMethod, newVersion, setNewVersion, sourceType,
          setSourceType, newUrl, setNewUrl, newContent, setNewContent, fileName, setFileName, starting, startError,
          setStartError, handleStart, handleChangeImportSource,
          canPublishToCloud, publishToCloud, setPublishToCloud,
          discoveryAuth, setDiscoveryAuth,
          skipDiscovery, setSkipDiscovery,
        }}
      />
      <ExtractionSessionPanel
        sessionID={activeDiscoverySessionID}
        reviewOnly={discoveryNavigation.cliHandoff}
        onClose={() => {
          // Closing preserves the durable session so it can be resumed from Notifications.
          closeDiscoverySession();
          notifyDiscoverySessionsChanged();
          loadVisibleData();
        }}
        onComplete={() => {
          closeDiscoverySession();
          notifyDiscoverySessionsChanged();
        }}
      />
    </div>
  );
}
