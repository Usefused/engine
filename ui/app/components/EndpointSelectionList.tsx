import { useEffect, useState } from "react";
import { ChevronDown, ChevronRight, Search, X, Loader2 } from "lucide-react";
import { type IntegrationObject } from "~/lib/api";
import { stripLinks } from "~/lib/format";
import { SelectionCheckboxRow } from "~/components/SelectionCheckboxRow";
import { ObserverTarget } from "~/components/ObserverTarget";

/** Derive a readable resource group heading from an endpoint's explicit resource label or first static path segment. */
function deriveResourceLabel(resource: string | undefined, path: string | undefined): string {
  const trimmed = resource?.trim();
  // Prefer the Registry resource group name whenever present.
  if (trimmed) return trimmed;
  const segments = (path || "").split("/").filter(Boolean);
  const candidate = segments.find((segment) => !segment.startsWith("{") && !segment.startsWith(":")) || segments[0];
  // Fall back to a stable group heading for root or pathless operations.
  if (!candidate) return "Default";
  return candidate.replace(/[-_]/g, " ");
}

/** Check whether an endpoint matches the active case-insensitive search query across path, name, description, method, or resource. */
function matchesSearchTerm(ep: IntegrationObject, term: string): boolean {
  return Boolean(
    ep.path?.toLowerCase().includes(term) ||
    ep.name?.toLowerCase().includes(term) ||
    ep.description?.toLowerCase().includes(term) ||
    ep.method?.toLowerCase().includes(term) ||
    ep.resource?.toLowerCase().includes(term)
  );
}

/** Count how many loaded endpoints in a resource group are currently selected. */
function countSelectedInGroup(eps: IntegrationObject[], selectedIds: Set<string>, isSelectAll: boolean, getId: (ep: IntegrationObject) => string): number {
  // Whole-service select-all treats every loaded endpoint in the group as selected.
  if (isSelectAll) return eps.length;
  let count = 0;
  for (const ep of eps) {
    // Count only endpoints belonging to this resource group.
    if (selectedIds.has(getId(ep))) count += 1;
  }
  return count;
}

const METHOD_BADGE_COLORS: Record<string, string> = {
  GET: "bg-green-100 text-green-700 border border-green-200",
  POST: "bg-blue-100 text-blue-700 border border-blue-200",
  DELETE: "bg-red-100 text-red-700 border border-red-200",
  PUT: "bg-amber-100 text-amber-700 border border-amber-200",
  PATCH: "bg-amber-100 text-amber-700 border border-amber-200",
};

function responseCodeColors(code: string) {
  if (code.startsWith('2')) return { badge: 'bg-emerald-50 text-emerald-600 border border-emerald-100', dot: 'bg-emerald-400' };
  if (code.startsWith('4') || code.startsWith('5')) return { badge: 'bg-rose-50 text-rose-600 border border-rose-100', dot: 'bg-rose-400' };
  return { badge: 'bg-slate-50 text-slate-600 border border-slate-200', dot: 'bg-slate-400' };
}

function ResponseCodeBadges({ responses }: { responses?: Record<string, unknown> }) {
  if (!responses || Object.keys(responses).length === 0) return null;
  return (
    <div className="mt-1.5 flex flex-wrap gap-1">
      {Object.keys(responses).map(code => {
        const { badge, dot } = responseCodeColors(code);
        return (
          <span key={code} title={`Response schema captured for HTTP ${code}`} className={`text-[9px] font-bold px-1.5 py-0.5 rounded flex items-center gap-1 ${badge}`}>
            <div className={`w-1.5 h-1.5 rounded-full ${dot}`}></div>
            {code}
          </span>
        );
      })}
    </div>
  );
}

interface EndpointSelectionRowProps {
  ep: IntegrationObject;
  id: string;
  isSelected: boolean;
  disabled: boolean;
  onToggle: (id: string, selected: boolean) => void;
}

/** Keep exact operation identity and metadata within the shared capability checkbox row. */
function EndpointSelectionRow({ ep, id, isSelected, disabled, onToggle }: EndpointSelectionRowProps) {
  return <SelectionCheckboxRow label={ep.name} checked={isSelected} disabled={disabled} onChange={/** Forward the reviewed operation ID without changing its version pin. */ selected => onToggle(id, selected)}>
        <div className="flex items-center gap-2 mb-1 font-sans">
          {/* Unknown methods keep a neutral badge without changing their selectable identity. */}
          <span className={`text-[10px] font-bold px-1.5 py-0.5 rounded shadow-sm ${ep.method ? (METHOD_BADGE_COLORS[ep.method] ?? "bg-slate-100 text-slate-700 border border-slate-200") : "bg-slate-100 text-slate-700 border border-slate-200"}`}>
            {ep.method}
          </span>
          {/* Selected paths share the row highlight while retaining their full method/path identity. */}
          <span className={`text-sm font-medium truncate ${isSelected ? 'text-blue-900' : 'text-slate-900'}`}>
            {ep.path}
          </span>
          {/* Deprecation remains visible when the operation is selected. */}
          {(ep.deprecated || ep.deprecation_date) ? (
            <span title="Deprecated" className="ml-1 text-red-500">
              <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><path d="m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3Z"></path><line x1="12" y1="9" x2="12" y2="13"></line><line x1="12" y1="17" x2="12.01" y2="17"></line></svg>
            </span>
          ) : null}
        </div>
        <div className="text-xs text-slate-500 truncate [&_p]:inline [&_code]:bg-slate-100 [&_code]:px-1 [&_code]:py-0.5 [&_code]:rounded">
          {/* Descriptions are optional metadata and never affect operation scope. */}
          {ep.name} {ep.description ? <span> - <span dangerouslySetInnerHTML={{ __html: stripLinks(ep.description) }} /></span> : ""}
        </div>
        <ResponseCodeBadges responses={ep.responses} />
  </SelectionCheckboxRow>;
}

interface ResourceGroupSectionProps {
  resource: string;
  eps: IntegrationObject[];
  selectedCount: number;
  isCollapsed: boolean;
  isLoading: boolean;
  isStub: boolean;
  hasMore: boolean;
  onHeaderClick: () => void;
  onLoadStub?: () => void;
  onLoadMore?: () => void;
  isSelectAll: boolean;
  selectedIds: Set<string>;
  disabled: boolean;
  getId: (ep: IntegrationObject) => string;
  onToggle: (id: string, selected: boolean) => void;
}

/** Check whether a resource-keyed boolean map is enabled by either its display name or stable Registry ID. */
function isResourceFlagged(flags: Record<string, boolean>, resourceName: string, resourceId?: string): boolean {
  // Support callers keyed by Registry resource ID alongside callers keyed by display name.
  if (flags[resourceName]) return true;
  return Boolean(resourceId && flags[resourceId]);
}

/** Group endpoints into ordered buckets keyed by their derived resource label. */
function groupEndpointsByResource(endpoints: IntegrationObject[]): Record<string, IntegrationObject[]> {
  const grouped: Record<string, IntegrationObject[]> = {};
  for (const ep of endpoints) {
    const label = deriveResourceLabel(ep.resource, ep.path);
    // Initialize the group bucket on first occurrence to preserve provider order.
    if (!grouped[label]) grouped[label] = [];
    grouped[label].push(ep);
  }
  return grouped;
}

/** Render the expanded body of one resource group: loading state, unloaded stub action, or operation rows with paging. */
function ResourceGroupBody({
  resource,
  eps,
  isLoading,
  isStub,
  hasMore,
  onLoadStub,
  onLoadMore,
  isSelectAll,
  selectedIds,
  disabled,
  getId,
  onToggle,
}: Omit<ResourceGroupSectionProps, "selectedCount" | "isCollapsed" | "onHeaderClick">) {
  // Show a spinner while the first page of operations for this resource is in flight.
  if (isLoading) {
    return (
      <div className="flex items-center justify-center gap-2 py-4 text-slate-400">
        <Loader2 className="w-3.5 h-3.5 animate-spin" />
        <span className="text-xs">Loading...</span>
      </div>
    );
  }
  // Unloaded resources exposed via search offer an explicit one-click fetch action.
  if (isStub) {
    return (
      <div className="px-4 py-3 text-xs text-slate-400">
        {onLoadStub ? (
          <button type="button" onClick={onLoadStub} className="font-medium text-[var(--brand-violet)] hover:underline">
            Load {resource} operations
          </button>
        ) : "Expand to load endpoints"}
      </div>
    );
  }
  return (
    <>
      {eps.map((ep, idx) => {
        const id = getId(ep);
        return (
          <EndpointSelectionRow
            key={`${id}-${idx}`}
            ep={ep}
            id={id}
            isSelected={isSelectAll || selectedIds.has(id)}
            disabled={disabled || isSelectAll}
            onToggle={onToggle}
          />
        );
      })}
      {/* Infinite-scroll trigger loads subsequent pages strictly within this resource. */}
      {hasMore && onLoadMore && <ObserverTarget disabled={false} onIntersect={onLoadMore} />}
    </>
  );
}

/** Render one collapsible resource group header with lazy-loaded operations and infinite-scroll paging. */
function ResourceGroupSection({
  resource,
  eps,
  selectedCount,
  isCollapsed,
  isLoading,
  isStub,
  hasMore,
  onHeaderClick,
  onLoadStub,
  onLoadMore,
  isSelectAll,
  selectedIds,
  disabled,
  getId,
  onToggle,
}: ResourceGroupSectionProps) {
  return (
    <div className="bg-white">
      <button
        type="button"
        aria-expanded={!isCollapsed}
        className="w-full px-3 py-2 bg-slate-100 border-y border-slate-200 first:border-t-0 flex items-center justify-between sticky top-0 cursor-pointer hover:bg-slate-200/70 transition-colors select-none z-10 text-left"
        onClick={onHeaderClick}
      >
        <div className="flex items-center gap-1.5 min-w-0">
          {isCollapsed ? <ChevronRight className="w-3.5 h-3.5 shrink-0 text-slate-400" /> : <ChevronDown className="w-3.5 h-3.5 shrink-0 text-slate-400" />}
          <span className="text-xs font-bold text-slate-600 uppercase tracking-wider truncate">{resource}</span>
          {/* Surface active selections on the resource header even when the group is collapsed. */}
          {selectedCount > 0 && (
            <span className="shrink-0 rounded-full bg-violet-100 px-1.5 py-0.5 text-[10px] font-semibold text-violet-700">
              {selectedCount} selected
            </span>
          )}
        </div>
        {isLoading && <Loader2 className="w-3.5 h-3.5 shrink-0 animate-spin text-slate-400" />}
      </button>
      {!isCollapsed && (
        <div className="divide-y divide-slate-100">
          <ResourceGroupBody
            resource={resource}
            eps={eps}
            isLoading={isLoading}
            isStub={isStub}
            hasMore={hasMore}
            onLoadStub={onLoadStub}
            onLoadMore={onLoadMore}
            isSelectAll={isSelectAll}
            selectedIds={selectedIds}
            disabled={disabled}
            getId={getId}
            onToggle={onToggle}
          />
        </div>
      )}
    </div>
  );
}

type ResourceMetadata = { id: string; name: string };

export interface EndpointSelectionListProps {
  endpoints: IntegrationObject[];
  selectedIds: Set<string>;
  isSelectAll?: boolean;
  onToggle: (id: string, selected: boolean) => void;
  getId: (ep: IntegrationObject) => string;
  maxHeightClass?: string;
  disabled?: boolean;
  hasMoreResources?: Record<string, boolean>;
  onLoadMoreResource?: (resourceName: string) => void;
  // For lazy loading: resource stubs to show before any endpoints are loaded
  resourceMetadata?: ResourceMetadata[];
  loadingResources?: Record<string, boolean>;
  onResourceExpand?: (resourceId: string, resourceName: string) => void;
}

/** Build initial expanded map opening resource groups that already contain selected or preloaded endpoints. */
function initialExpandedResources(endpoints: IntegrationObject[], selectedIds: Set<string>, getId: (ep: IntegrationObject) => string): Record<string, boolean> {
  const expanded: Record<string, boolean> = {};
  for (const ep of endpoints) {
    // Open resource groups holding active selections immediately so checked operations are visible without extra clicks.
    if (selectedIds.has(getId(ep))) {
      expanded[deriveResourceLabel(ep.resource, ep.path)] = true;
    }
  }
  // When no endpoints are selected yet but only one resource group is loaded, open it by default for quick picking.
  if (Object.keys(expanded).length === 0 && endpoints.length > 0) {
    const groups = new Set(endpoints.map((ep) => deriveResourceLabel(ep.resource, ep.path)));
    if (groups.size === 1) {
      expanded[[...groups][0]] = true;
    }
  }
  return expanded;
}

/** Filter endpoints by query, group them by resource, and preserve Registry resource ordering. */
function buildResourceGroups(
  endpoints: IntegrationObject[],
  resourceMetadata: ResourceMetadata[],
  trimmedQuery: string,
): {
  grouped: Record<string, IntegrationObject[]>;
  metaByName: Map<string, ResourceMetadata>;
  resourceNames: string[];
} {
  // Filter loaded operations only when the user entered a non-blank search query.
  const filtered = trimmedQuery ? endpoints.filter((ep) => matchesSearchTerm(ep, trimmedQuery)) : endpoints;
  const grouped = groupEndpointsByResource(filtered);
  const metaByName = new Map(resourceMetadata.map((meta) => [meta.name, meta]));
  const baseOrder = Array.from(new Set([
    ...resourceMetadata.map((r) => r.name),
    ...Object.keys(grouped),
  ]));
  // During search, keep resources with matching loaded operations or whose resource name matches the query.
  const resourceNames = trimmedQuery
    ? baseOrder.filter((resource) => Boolean(grouped[resource]?.length) || resource.toLowerCase().includes(trimmedQuery))
    : baseOrder;
  return { grouped, metaByName, resourceNames };
}

/** Group loaded and lazy-loaded service operations into collapsible resource sections with search and paging. */
export default function EndpointSelectionList({
  endpoints,
  selectedIds,
  isSelectAll = false,
  onToggle,
  getId,
  maxHeightClass = "max-h-[300px]",
  disabled = false,
  hasMoreResources = {},
  onLoadMoreResource,
  resourceMetadata = [],
  loadingResources = {},
  onResourceExpand,
}: EndpointSelectionListProps) {
  const [expandedResources, setExpandedResources] = useState<Record<string, boolean>>(() => initialExpandedResources(endpoints, selectedIds, getId));
  const [searchTerm, setSearchTerm] = useState("");

  // Auto-open newly hydrated resource groups containing selected endpoints without collapsing manual expansions.
  useEffect(() => {
    setExpandedResources((prev) => {
      let changed = false;
      const next = { ...prev };
      for (const ep of endpoints) {
        if (!selectedIds.has(getId(ep))) continue;
        const label = deriveResourceLabel(ep.resource, ep.path);
        // Only open groups not yet explicitly toggled by the user.
        if (next[label] === undefined) {
          next[label] = true;
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  }, [endpoints, selectedIds, getId]);

  const trimmedQuery = searchTerm.trim().toLowerCase();
  const { grouped, metaByName, resourceNames: allResourceNames } = buildResourceGroups(endpoints, resourceMetadata, trimmedQuery);

  /** Trigger lazy contract loading for an unloaded resource group when expanded or explicitly requested. */
  const requestResourceLoad = (resourceName: string) => {
    // Only lazy-load when the parent provides a resource contract loader.
    if (!onResourceExpand) return;
    const meta = metaByName.get(resourceName);
    if (meta) onResourceExpand(meta.id, meta.name);
  };

  /** Toggle a resource group's collapse state and trigger lazy endpoint fetching on first expansion. */
  const handleResourceClick = (resourceName: string) => {
    const willExpand = !expandedResources[resourceName];
    setExpandedResources((prev) => ({ ...prev, [resourceName]: willExpand }));
    // Fetch operations on demand only when expanding a resource group that has not loaded any rows yet.
    if (willExpand && !grouped[resourceName]) {
      requestResourceLoad(resourceName);
    }
  };

  /** Render one visible resource group with normalized loading/pagination lookups. */
  const renderResourceGroup = (resource: string) => {
    const eps = grouped[resource] || [];
    const meta = metaByName.get(resource);
    const isCollapsed = trimmedQuery ? false : !expandedResources[resource];
    const isLoading = isResourceFlagged(loadingResources, resource, meta?.id);
    const isStub = eps.length === 0 && !isLoading;
    const hasMore = isResourceFlagged(hasMoreResources, resource, meta?.id);
    const onLoadStub = meta && onResourceExpand ? () => requestResourceLoad(resource) : undefined;
    const onLoadMore = onLoadMoreResource ? () => onLoadMoreResource(resource) : undefined;

    return (
      <ResourceGroupSection
        key={resource}
        resource={resource}
        eps={eps}
        selectedCount={countSelectedInGroup(eps, selectedIds, isSelectAll, getId)}
        isCollapsed={isCollapsed}
        isLoading={isLoading}
        isStub={isStub}
        hasMore={hasMore}
        onHeaderClick={() => handleResourceClick(resource)}
        onLoadStub={onLoadStub}
        onLoadMore={onLoadMore}
        isSelectAll={isSelectAll}
        selectedIds={selectedIds}
        disabled={disabled}
        getId={getId}
        onToggle={onToggle}
      />
    );
  };

  return (
    <div className="border border-slate-200 rounded-lg bg-white overflow-hidden flex flex-col shadow-sm">
      {/* Search Input */}
      <div className="relative border-b border-slate-100 bg-slate-50/50 p-2 flex items-center">
        <Search className="absolute left-4 w-4 h-4 text-slate-400 pointer-events-none" />
        <input
          type="text"
          value={searchTerm}
          onChange={(e) => setSearchTerm(e.target.value)}
          placeholder="Search operations..."
          className="w-full pl-9 pr-8 py-1.5 bg-white border border-slate-200 rounded-md text-xs placeholder:text-slate-400 focus:outline-none focus:ring-1 focus:ring-blue-500 focus:border-blue-500 transition-all text-slate-800"
        />
        {searchTerm && (
          <button
            data-track="clear_endpoint_search"
            type="button"
            onClick={() => setSearchTerm("")}
            className="absolute right-4 text-slate-400 hover:text-slate-600 focus:outline-none cursor-pointer flex items-center"
          >
            <X className="w-3.5 h-3.5" />
          </button>
        )}
      </div>

      {/* List */}
      <div className={`overflow-y-auto divide-y divide-slate-100 flex-1 ${maxHeightClass}`}>
        {allResourceNames.length === 0 ? (
          <div className="p-8 text-center text-sm text-slate-400">
            No matching endpoints found
          </div>
        ) : (
          allResourceNames.map(renderResourceGroup)
        )}
      </div>
    </div>
  );
}
