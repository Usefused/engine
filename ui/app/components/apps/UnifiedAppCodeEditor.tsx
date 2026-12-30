import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { Loader2, Plus, Search, X } from "lucide-react";
import { TypeScriptEditor, type TypeScriptEditorHandle } from "~/components/code/TypeScriptEditor";
import { api, type ActivatedService } from "~/lib/api";
import { searchServiceEndpoints } from "~/hooks/useEndpointSearch";
import type { UnifiedServicePin } from "~/lib/unified-app-contract";
import {
  assignCanonicalCallServiceSlugs,
  canonicalCallServiceSlug,
  filterFusedCallSuggestions,
  planFusedCallSearchRequests,
  type FusedCallServiceTarget,
  type FusedCallSuggestion,
} from "~/lib/fused-call-autocomplete";

const MAX_CACHE_ENTRIES = 100;
const SEARCH_DEBOUNCE_MS = 180;
const MAX_QUICK_INSERT_CHIPS = 6;

export interface UnifiedAppCodeEditorProps {
  source: string;
  disabled?: boolean;
  onSource: (source: string) => void;
  selectedServices?: Record<string, UnifiedServicePin>;
}

/** Resolves the active runnable version string from one workspace service record. */
function activeWorkspaceServiceVersion(service: ActivatedService): string {
  // Prefer the first non-deprecated explicitly enabled version before falling back to the summary version.
  const active = service.enabled_versions?.find((item) => item.status !== "deprecated" && item.version?.trim());
  return (active?.version || service.version || "").trim();
}

/** Picks the raw service identifier from one workspace record, preferring provider-scoped `@provider/slug` refs. */
function rawWorkspaceServiceRef(service: ActivatedService): string {
  const candidates = [service.canonical_ref, service.service_slug, service.registry_slug, service.service_name];
  // Prefer provider-qualified refs when present so workspace-wide disambiguation preserves provider scope on collisions.
  const scoped = candidates.find((value) => Boolean(value?.trim()) && value!.trim().startsWith("@"));
  if (scoped) return scoped.trim().toLowerCase();
  const plain = [service.service_slug, service.registry_slug, service.canonical_ref, service.service_name].find((value) =>
    Boolean(value?.trim()),
  );
  return (plain ?? "").trim().toLowerCase();
}

/** Converts one workspace service record into a searchable call target before workspace-wide bare-slug disambiguation. */
function toServiceTarget(service: ActivatedService): FusedCallServiceTarget | null {
  const version = activeWorkspaceServiceVersion(service);
  const rawRef = rawWorkspaceServiceRef(service);
  const bareSlug = canonicalCallServiceSlug(rawRef);
  // Skip services lacking a valid runnable version or flat-catalog slug.
  if (!service.service_id || !version || !bareSlug) return null;
  return {
    serviceId: service.service_id,
    serviceSlug: rawRef,
    serviceName: service.service_name || bareSlug,
    canonicalRef: rawRef.startsWith("@") ? rawRef : service.canonical_ref || service.service_slug || undefined,
    version,
  };
}

/** Maps Engine's enabled workspace services into searchable flat-catalog call targets with clean bare-slug disambiguation. */
function toServiceTargets(services: ActivatedService[]): FusedCallServiceTarget[] {
  const rawTargets = services.map(toServiceTarget).filter((item): item is FusedCallServiceTarget => item !== null);
  return assignCanonicalCallServiceSlugs(rawTargets);
}

/** Computes the fallback call slug for a Config-selected alias before workspaceServices finishes loading. */
function fallbackPinServiceSlug(alias: string, selectedBareCounts: Map<string, number>): string {
  const trimmedAlias = alias.trim().toLowerCase();
  const bareAlias = canonicalCallServiceSlug(trimmedAlias);
  // Preserve scoped alias on bare-slug collisions before workspaceServices loads; otherwise use the clean bare slug.
  if (trimmedAlias.startsWith("@") && bareAlias && (selectedBareCounts.get(bareAlias) ?? 0) > 1) {
    return trimmedAlias;
  }
  return bareAlias;
}

/** Converts one selected service pin into immediate high-priority autocomplete entries. */
function pinToCallSuggestions(
  alias: string,
  pin: UnifiedServicePin,
  byId: Map<string, FusedCallServiceTarget>,
  selectedBareCounts: Map<string, number>,
): FusedCallSuggestion[] {
  const target = byId.get(pin.service_id);
  const serviceSlug = target?.serviceSlug || fallbackPinServiceSlug(alias, selectedBareCounts);
  // Skip malformed selections without a valid service slug.
  if (!serviceSlug) return [];
  const serviceName = target?.serviceName || serviceSlug;
  const serviceRef = target?.canonicalRef || alias;
  return pin.operations.filter(Boolean).map((operationName) => ({
    callId: `${serviceSlug}:${operationName}`,
    serviceSlug,
    serviceName,
    serviceRef,
    operationName,
    selected: true,
  }));
}

/** Projects operations already chosen in Config into immediate high-priority autocomplete candidates. */
function pickerCallSuggestions(
  selectedServices: Record<string, UnifiedServicePin> | undefined,
  workspaceServices: FusedCallServiceTarget[],
): FusedCallSuggestion[] {
  // Empty or absent selections contribute no immediate picker candidates.
  if (!selectedServices) return [];
  const byId = new Map(workspaceServices.map((item) => [item.serviceId, item]));
  // Count bare slugs across selected aliases for collision-safe fallback while workspaceServices loads.
  const selectedBareCounts = new Map<string, number>();
  for (const alias of Object.keys(selectedServices)) {
    const bare = canonicalCallServiceSlug(alias);
    // Track each non-empty bare slug across selected services.
    if (bare) selectedBareCounts.set(bare, (selectedBareCounts.get(bare) ?? 0) + 1);
  }
  return Object.entries(selectedServices).flatMap(([alias, pin]) =>
    pinToCallSuggestions(alias, pin, byId, selectedBareCounts),
  );
}

/** Inserts one cached search page while bounding memory usage in long editing sessions. */
function writeBoundedCache(
  cache: Map<string, FusedCallSuggestion[]>,
  key: string,
  value: FusedCallSuggestion[],
): void {
  // Evict the oldest cached search entry once the map reaches its cap.
  if (cache.size >= MAX_CACHE_ENTRIES && !cache.has(key)) {
    const oldest = cache.keys().next().value;
    if (oldest !== undefined) cache.delete(oldest);
  }
  cache.set(key, value);
}

/** Maps HTTP verb labels to compact semantic badges inside quick-search operation rows. */
function quickMethodBadge(method?: string): string {
  switch ((method ?? "").toUpperCase()) {
    case "GET":
      return "bg-emerald-50 text-emerald-700";
    case "POST":
      return "bg-blue-50 text-blue-700";
    case "PUT":
    case "PATCH":
      return "bg-amber-50 text-amber-700";
    case "DELETE":
      return "bg-red-50 text-red-700";
    default:
      return "bg-slate-100 text-slate-600";
  }
}

/** Loads enabled workspace operations and runs debounced server-side searchEndpoints lookups for inline and quick-insert UX. */
function useWorkspaceCallOperations(selectedServices?: Record<string, UnifiedServicePin>) {
  const [workspaceServices, setWorkspaceServices] = useState<FusedCallServiceTarget[]>([]);
  const [remoteSuggestions, setRemoteSuggestions] = useState<FusedCallSuggestion[]>([]);
  const [searching, setSearching] = useState(false);
  const servicesRef = useRef<FusedCallServiceTarget[]>([]);
  servicesRef.current = workspaceServices;
  const cacheRef = useRef<Map<string, FusedCallSuggestion[]>>(new Map());
  const debounceRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const requestSeqRef = useRef(0);

  // Load enabled workspace services once on mount without failing isolated tests or unauthorized views.
  useEffect(() => {
    let active = true;
    const getServices = api?.workspace?.getServices;
    // Skip workspace discovery when no Engine workspace client is mounted.
    if (typeof getServices !== "function") return;
    getServices()
      .then((rows) => {
        // Ignore late workspace responses after unmount.
        if (!active || !Array.isArray(rows)) return;
        setWorkspaceServices(toServiceTargets(rows));
      })
      .catch(() => {
        // Keep editing usable even when workspace service listing is unavailable or denied.
      });
    return () => {
      active = false;
      if (debounceRef.current) clearTimeout(debounceRef.current);
    };
  }, []);

  /** Runs debounced bounded `searchEndpoints` queries across matching enabled workspace services. */
  const searchOperations = useCallback((rawQuery: string) => {
    if (debounceRef.current) clearTimeout(debounceRef.current);
    const services = servicesRef.current;
    // Avoid scheduling timers when no enabled workspace services are available to search.
    if (services.length === 0) {
      setSearching(false);
      return;
    }
    const requests = planFusedCallSearchRequests(services, rawQuery, 6);
    if (requests.length === 0) {
      setSearching(false);
      return;
    }

    const seq = ++requestSeqRef.current;
    // Serve fully cached queries synchronously without flashing a loading spinner.
    const allCached = requests.every((req) =>
      cacheRef.current.has(`${req.service.serviceId}:${req.service.version}:${req.q.toLowerCase()}`),
    );
    if (allCached) {
      const cached = requests.flatMap((req) =>
        cacheRef.current.get(`${req.service.serviceId}:${req.service.version}:${req.q.toLowerCase()}`) ?? [],
      );
      setRemoteSuggestions(cached);
      setSearching(false);
      return;
    }

    setSearching(true);
    debounceRef.current = setTimeout(async () => {
      const settled = await Promise.allSettled(
        requests.map(async (req) => {
          const cacheKey = `${req.service.serviceId}:${req.service.version}:${req.q.toLowerCase()}`;
          const existing = cacheRef.current.get(cacheKey);
          // Reuse cached pages so repeated keystrokes and backspacing avoid redundant Registry queries.
          if (existing) return existing;
          const endpoints = await searchServiceEndpoints(req.service.serviceId, req.service.version, req.q, 20, 0);
          const mapped: FusedCallSuggestion[] = endpoints.map((endpoint) => ({
            callId: `${req.service.serviceSlug}:${endpoint.name}`,
            serviceSlug: req.service.serviceSlug,
            serviceName: req.service.serviceName,
            serviceRef: req.service.canonicalRef,
            operationName: endpoint.name,
            method: endpoint.method,
            path: endpoint.path,
            description: endpoint.description,
            deprecated: Boolean(endpoint.deprecated),
          }));
          writeBoundedCache(cacheRef.current, cacheKey, mapped);
          return mapped;
        }),
      );
      // Discard superseded responses when a newer search started before these requests finished.
      if (seq !== requestSeqRef.current) return;
      const merged: FusedCallSuggestion[] = [];
      for (const outcome of settled) {
        if (outcome.status === "fulfilled") merged.push(...outcome.value);
      }
      setRemoteSuggestions(merged);
      setSearching(false);
    }, SEARCH_DEBOUNCE_MS);
  }, []);

  const pickerSuggestions = useMemo(
    () => pickerCallSuggestions(selectedServices, workspaceServices),
    [selectedServices, workspaceServices],
  );
  const allSuggestions = useMemo(
    () => [...pickerSuggestions, ...remoteSuggestions],
    [pickerSuggestions, remoteSuggestions],
  );

  return {
    workspaceServices,
    pickerSuggestions,
    allSuggestions,
    searching,
    searchOperations,
  };
}

/** Keeps Fused v1 App code in one lightweight TypeScript editor with inline `fused.call("` autocomplete and quick-insert. */
export function UnifiedAppCodeEditor({ source, disabled, onSource, selectedServices }: UnifiedAppCodeEditorProps) {
  // The initial source remains the comparison baseline for later edits in this editor session.
  const [baseline] = useState(source);
  const editorHandleRef = useRef<TypeScriptEditorHandle | null>(null);
  const quickSearchRef = useRef<HTMLDivElement>(null);
  const [quickQuery, setQuickQuery] = useState("");
  const [quickOpen, setQuickOpen] = useState(false);
  const [quickIndex, setQuickIndex] = useState(0);

  const { workspaceServices, pickerSuggestions, allSuggestions, searching, searchOperations } =
    useWorkspaceCallOperations(selectedServices);

  // Trigger server-backed operation search as the user types or opens the quick-insert bar.
  useEffect(() => {
    if (!quickOpen && !quickQuery.trim()) return;
    searchOperations(quickQuery);
  }, [quickOpen, quickQuery, workspaceServices.length, searchOperations]);

  const quickResults = useMemo(
    () => (quickOpen ? filterFusedCallSuggestions(allSuggestions, quickQuery, 8) : []),
    [quickOpen, allSuggestions, quickQuery],
  );

  // Keep the highlighted quick-search index within bounds as results arrive.
  useEffect(() => {
    setQuickIndex(0);
  }, [quickQuery, quickResults.length]);

  // Close the quick-insert dropdown when clicking outside its container.
  useEffect(() => {
    if (!quickOpen) return;
    /** Dismisses the quick-search results when pointer focus moves outside the bar. */
    function handleOutside(event: PointerEvent) {
      if (!quickSearchRef.current?.contains(event.target as Node)) setQuickOpen(false);
    }
    document.addEventListener("pointerdown", handleOutside);
    return () => document.removeEventListener("pointerdown", handleOutside);
  }, [quickOpen]);

  /** Drops one operation snippet at the active editor cursor and closes the quick-insert popover. */
  function insertOperation(item: FusedCallSuggestion) {
    // Locked editors ignore click-to-insert triggers.
    if (disabled) return;
    editorHandleRef.current?.insertCall(item);
    setQuickOpen(false);
    setQuickQuery("");
  }

  /** Supports keyboard selection inside the operation quick-search bar without stealing ordinary typing. */
  function handleQuickKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.key === "Escape") {
      event.preventDefault();
      setQuickOpen(false);
      return;
    }
    if (!quickOpen || quickResults.length === 0) return;
    if (event.key === "ArrowDown") {
      event.preventDefault();
      setQuickIndex((index) => (index + 1) % quickResults.length);
      return;
    }
    if (event.key === "ArrowUp") {
      event.preventDefault();
      setQuickIndex((index) => (index - 1 + quickResults.length) % quickResults.length);
      return;
    }
    if (event.key === "Enter") {
      event.preventDefault();
      insertOperation(quickResults[Math.min(quickIndex, quickResults.length - 1)]);
    }
  }

  const quickChips = pickerSuggestions.slice(0, MAX_QUICK_INSERT_CHIPS);

  return (
    <section className="space-y-2.5" aria-label="App code">
      {/* Compact quick-insert search bar reuses the same searchEndpoints index as inline fused.call(" autocomplete. */}
      <div ref={quickSearchRef} className="relative">
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative min-w-[220px] flex-1">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400" aria-hidden="true" />
            <input
              type="text"
              aria-label="Insert workspace operation"
              disabled={disabled}
              value={quickQuery}
              onFocus={() => setQuickOpen(true)}
              onChange={(event) => {
                setQuickQuery(event.target.value);
                setQuickOpen(true);
              }}
              onKeyDown={handleQuickKeyDown}
              placeholder='Insert operation — try "stripe:", "stripe:refund", or "refund invoice"'
              className="h-8 w-full rounded-lg border border-slate-200 bg-white pl-8 pr-8 text-xs text-slate-800 placeholder:text-slate-400 focus:border-violet-300 focus:outline-none focus:ring-2 focus:ring-violet-100 disabled:bg-slate-50 disabled:text-slate-400"
            />
            {searching ? (
              <Loader2 className="absolute right-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 animate-spin text-slate-400" aria-hidden="true" />
            ) : quickQuery ? (
              <button
                type="button"
                aria-label="Clear operation search"
                onClick={() => {
                  setQuickQuery("");
                  setQuickOpen(false);
                }}
                className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-slate-400 hover:text-slate-600"
              >
                <X className="h-3 w-3" aria-hidden="true" />
              </button>
            ) : null}
          </div>
          {/* One-click insert chips surface operations already selected in Config directly above the editor. */}
          {quickChips.length > 0 && (
            <div className="flex flex-wrap items-center gap-1" aria-label="Selected operations quick insert">
              {quickChips.map((item) => (
                <button
                  key={item.callId}
                  type="button"
                  disabled={disabled}
                  onClick={() => insertOperation(item)}
                  title={`Insert await fused.call("${item.callId}", ...)`}
                  className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-slate-50 px-2 py-1 font-mono text-[11px] text-slate-700 hover:border-violet-300 hover:bg-violet-50 hover:text-violet-900 disabled:opacity-50"
                >
                  <Plus className="h-3 w-3 text-slate-400" aria-hidden="true" />
                  <span>{item.callId}</span>
                </button>
              ))}
            </div>
          )}
        </div>

        {/* Bounded quick-search dropdown lists matching workspace operations for one-click insertion at the cursor. */}
        {quickOpen && !disabled && (
          <div
            role="listbox"
            aria-label="Insert workspace operation results"
            className="absolute left-0 right-0 top-full z-30 mt-1 max-w-2xl overflow-hidden rounded-lg border border-slate-200 bg-white shadow-lg"
          >
            {quickResults.length > 0 ? (
              <div className="max-h-56 overflow-y-auto py-1">
                {quickResults.map((item, index) => {
                  const active = index === quickIndex;
                  return (
                    <button
                      key={item.callId}
                      type="button"
                      role="option"
                      aria-selected={active}
                      onMouseEnter={() => setQuickIndex(index)}
                      onClick={() => insertOperation(item)}
                      className={`flex w-full items-start justify-between gap-3 px-3 py-1.5 text-left transition-colors ${active ? "bg-violet-50 text-slate-950" : "text-slate-700 hover:bg-slate-50"}`}
                    >
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center gap-1.5">
                          <span className="truncate font-mono text-xs font-medium text-slate-900">{item.callId}</span>
                          {item.selected && <span className="shrink-0 rounded bg-violet-100 px-1.5 py-0.5 text-[10px] font-medium text-violet-700">Selected</span>}
                          {item.deprecated && <span className="shrink-0 rounded bg-amber-100 px-1.5 py-0.5 text-[10px] font-medium text-amber-800">Deprecated</span>}
                        </div>
                        {(item.path || item.description) && (
                          <p className="mt-0.5 truncate text-[11px] text-slate-500">
                            {item.path && <span className="font-mono text-slate-600">{item.path}</span>}
                            {item.path && item.description && " · "}
                            {item.description}
                          </p>
                        )}
                      </div>
                      <div className="flex shrink-0 items-center gap-1.5 pt-0.5">
                        {item.method && (
                          <span className={`rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold uppercase ${quickMethodBadge(item.method)}`}>
                            {item.method}
                          </span>
                        )}
                        <span className="inline-flex items-center gap-0.5 rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-600">
                          <Plus className="h-2.5 w-2.5" aria-hidden="true" />
                          Insert
                        </span>
                      </div>
                    </button>
                  );
                })}
              </div>
            ) : (
              <p className="px-3 py-2.5 text-xs text-slate-500">
                {searching
                  ? "Searching workspace operations…"
                  : workspaceServices.length === 0
                    ? "Enable services in your workspace to search and insert operations."
                    : 'No matching workspace operations. Try "service:", "service:op", or a description.'}
              </p>
            )}
          </div>
        )}
      </div>

      <TypeScriptEditor
        id="unified-app-source"
        baseline={baseline}
        required
        value={source}
        disabled={disabled}
        onChange={onSource}
        callCompletions={allSuggestions}
        onSearchCallCompletions={searchOperations}
        loadingCompletions={searching}
        editorHandleRef={editorHandleRef}
      />
    </section>
  );
}
