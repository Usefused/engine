import { FieldLabel } from "~/components/forms/FieldLabel";
import { ImportPlanPreviewCard } from "~/components/ImportPlanPreviewCard";
import { importedMcpEnabled } from "~/lib/features";
import { McpCatalogDetails, catalogTypeBadges } from "./McpCatalogDetails";
import { ServiceCatalogHeader, ServiceCatalogOptions } from "~/components/integration-details/ServiceCatalogHeader";
import { useEffect, useRef, useState, type FormEvent, type KeyboardEvent as ReactKeyboardEvent, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { ChevronDown, Loader2, Search } from "lucide-react";
import { Select } from "~/components/forms/Select";
import { api, type RegistryMcpCatalog, type SpecificationImportPlan } from "~/lib/api";
import { handleDrawerKeyboard } from "~/lib/focus-trap";
import { filterMcpItems, mcpCatalogSections, mcpItemKey, type McpCatalog, type McpCatalogItem, type McpCatalogKind, type McpCatalogPreview, type McpCatalogSnapshot, type McpDiscoveryInput } from "~/lib/mcp-catalog";

const inputClass = "w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-100";
const buttonClass = "inline-flex items-center justify-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-700 disabled:cursor-not-allowed disabled:opacity-50";

/** Converts a Registry-persisted mcp_catalog document into the shared display snapshot shape. */
function snapshotFromRegistryCatalog(catalog: RegistryMcpCatalog, versionID: string): McpCatalogSnapshot {
  return {
    id: versionID,
    url: catalog.url,
    created_at: new Date().toISOString(),
    catalog: {
      protocol_version: catalog.protocol_version,
      server: catalog.server,
      supported: catalog.supported,
      tools: (catalog.tools ?? []) as unknown as McpCatalogItem[],
      prompts: (catalog.prompts ?? []) as unknown as McpCatalogItem[],
      resources: (catalog.resources ?? []) as unknown as McpCatalogItem[],
      resource_templates: (catalog.resource_templates ?? []) as unknown as McpCatalogItem[],
    },
  };
}

export interface McpCatalogTabProps {
  serviceID: string;
  versionID?: string;
  canRead: boolean;
  canManage: boolean;
  registryCatalog?: RegistryMcpCatalog | null;
  serviceName?: string;
  serviceSlug?: string;
  versionName?: string;
  onSaved?: () => void | Promise<void>;
}

/** Mounts Registry-backed or legacy Engine-local MCP catalogs under the exact selected service version. */
export default function McpCatalogTab({
  serviceID,
  versionID,
  canRead,
  canManage,
  registryCatalog,
  serviceName,
  serviceSlug,
  versionName,
  onSaved,
}: McpCatalogTabProps) {
  const usesRegistry = Boolean(serviceSlug && versionName);
  // Keep legacy Engine-local-only callers behind the operator feature flag.
  if (!usesRegistry && !registryCatalog && !importedMcpEnabled()) return null;
  // A private catalog must never initiate discovery or reads from a public service page.
  if (!canRead && !registryCatalog) return <p className="rounded-xl border border-slate-200 bg-white p-8 text-sm text-slate-500">Sign in with service access to view your imported MCP catalog.</p>;
  // Catalogs attach to an exact active workspace version, never a floating service label.
  if (!versionID && !usesRegistry) return <p className="rounded-xl border border-slate-200 bg-white p-8 text-sm text-slate-500">Select a service version enabled in this workspace to import an MCP server.</p>;
  return (
    <CatalogWorkspace
      key={`${serviceID}:${versionID ?? versionName ?? ""}`}
      serviceID={serviceID}
      versionID={versionID ?? versionName ?? ""}
      canManage={canManage}
      registryCatalog={registryCatalog}
      serviceName={serviceName}
      serviceSlug={serviceSlug}
      versionName={versionName}
      onSaved={onSaved}
    />
  );
}

/** Owns discovery and reviewed imports via unified /integrations/import/* (with legacy Engine-local fallback). */
function CatalogWorkspace({
  serviceID,
  versionID,
  canManage,
  registryCatalog,
  serviceName,
  serviceSlug,
  versionName,
  onSaved,
}: {
  serviceID: string;
  versionID: string;
  canManage: boolean;
  registryCatalog?: RegistryMcpCatalog | null;
  serviceName?: string;
  serviceSlug?: string;
  versionName?: string;
  onSaved?: () => void | Promise<void>;
}) {
  const usesUnifiedImport = Boolean(serviceSlug && versionName);
  const initialSnapshot = registryCatalog ? snapshotFromRegistryCatalog(registryCatalog, versionID) : null;
  const [saved, setSaved] = useState<McpCatalogSnapshot | null>(initialSnapshot);
  const [preview, setPreview] = useState<McpCatalogPreview | null>(null);
  const [unifiedPreview, setUnifiedPreview] = useState<SpecificationImportPlan | null>(null);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [busy, setBusy] = useState(initialSnapshot || !importedMcpEnabled() ? "" : "Loading catalog");
  const [error, setError] = useState("");
  const [drawerError, setDrawerError] = useState("");
  const [reload, setReload] = useState(0);
  const controller = useRef<AbortController | null>(null);

  // Sync Registry-backed catalog props when the parent service version reloads.
  useEffect(() => {
    if (registryCatalog) {
      setSaved(snapshotFromRegistryCatalog(registryCatalog, versionID));
      setBusy("");
    } else if (usesUnifiedImport && !importedMcpEnabled()) {
      setSaved(null);
      setBusy("");
    }
  }, [registryCatalog, versionID, usesUnifiedImport]);

  // Load legacy Engine-local snapshot only when no Registry-backed catalog is present and feature flag is enabled.
  useEffect(() => {
    if (registryCatalog || !importedMcpEnabled()) return;
    const current = new AbortController();
    controller.current = current;
    api.mcpCatalog.get(serviceID, versionID, current.signal).then((result) => {
      // Aborted responses must not replace the next mounted catalog state.
      if (!current.signal.aborted) setSaved(result.catalog);
    }).catch((cause) => {
      // Navigation cancellation is expected and should not appear as a provider failure.
      if (!current.signal.aborted) setError(cause.message);
    }).finally(() => {
      // The initial load owns its pending indicator until cancelled or settled.
      if (!current.signal.aborted) setBusy("");
    });
    return () => controller.current?.abort();
  }, [serviceID, versionID, reload, registryCatalog]);

  /** Creates a fresh reviewable draft using the unified import endpoint when available. */
  async function discover(input: McpDiscoveryInput) {
    controller.current?.abort();
    setDrawerOpen(true);
    setBusy("Discovering server");
    setDrawerError("");
    setPreview(null);
    setUnifiedPreview(null);
    try {
      // Route owner MCP imports/refreshes through the unified Registry plan/apply endpoints.
      if (usesUnifiedImport) {
        const plan = await api.integrations.planImport({
          name: serviceName || serviceSlug!,
          slug: serviceSlug!,
          target_type: "mcp",
          destination_version: versionName!,
          source_url: input.url.trim(),
        });
        setUnifiedPreview(plan);
        return;
      }
      const current = new AbortController();
      controller.current = current;
      const result = await api.mcpCatalog.discover(serviceID, versionID, input, current.signal);
      // Only the current, mounted request may expose a draft for approval.
      if (!current.signal.aborted) setPreview(result);
    } catch (cause) {
      // Cancelled discovery never discards or replaces a previously imported catalog.
      setDrawerError(String((cause as Error).message));
    } finally {
      setBusy("");
    }
  }

  /** Applies the exact server-held draft once the user has reviewed its catalog and diff. */
  async function apply() {
    setBusy("Importing catalog");
    setDrawerError("");
    try {
      if (unifiedPreview) {
        await api.integrations.applyImport(unifiedPreview.plan_id, unifiedPreview.review_hash);
        setUnifiedPreview(null);
        setDrawerOpen(false);
        await onSaved?.();
        return;
      }
      // Only a completed preview is eligible for legacy apply.
      if (!preview) return;
      const current = new AbortController();
      controller.current = current;
      const result = await api.mcpCatalog.apply(serviceID, versionID, preview.id, current.signal);
      // Navigation must not surface an old service's success in the new tab.
      if (!current.signal.aborted) {
        setSaved(result);
        setPreview(null);
        setDrawerOpen(false);
      }
    } catch (cause) {
      // Preserve the preview so failed imports remain reviewable and recoverable.
      setDrawerError(String((cause as Error).message));
    } finally {
      setBusy("");
    }
  }

  /** Opens the MCP import slide-over drawer and clears any stale draft. */
  function openImportDrawer() {
    setPreview(null);
    setUnifiedPreview(null);
    setDrawerError("");
    setDrawerOpen(true);
  }

  /** Dismisses the MCP import drawer when no network write is running. */
  function closeImportDrawer() {
    if (busy) return;
    setPreview(null);
    setUnifiedPreview(null);
    setDrawerError("");
    setDrawerOpen(false);
  }

  // A draft is displayed inside the drawer and never replaces the saved connection before apply.
  const visible = saved;
  return (
    <section className="space-y-5" aria-label="MCP catalog">
      <CatalogSections
        catalog={visible?.catalog}
        actions={
          <CatalogActions
            saved={saved}
            canManage={canManage}
            busy={!!busy || drawerOpen}
            onEdit={openImportDrawer}
            onRefresh={discover}
          />
        }
      >
        {/* The connection belongs to this service; upstream handshake names are not a second service identity. */}
        {visible && (
          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 bg-slate-50/50 px-4 py-2.5 text-xs sm:px-5">
            <p className="min-w-0 break-all text-slate-600"><span className="mr-2 text-slate-400">Server URL</span>{visible.url}</p>
            {!registryCatalog && <span className="text-slate-400">Updated {new Date(visible.created_at).toLocaleString()}</span>}
          </div>
        )}
        {/* Failed catalog loads remain explicit rather than presenting an empty successful catalog. */}
        {error && (
          <div role="alert" className="m-4 rounded-lg border border-red-200 bg-red-50 p-4 text-sm text-red-800">
            {error}
            {!usesUnifiedImport && (
              <button className="ml-3 underline" disabled={!!busy} onClick={() => { setPreview(null); setDrawerOpen(false); setError(""); setBusy("Loading catalog"); setReload((value) => value + 1); }}>
                Reload saved catalog
              </button>
            )}
          </div>
        )}
        {!drawerOpen && busy && (
          <p role="status" className="flex items-center gap-2 px-5 py-3 text-sm text-slate-500">
            <Loader2 size={16} className="animate-spin" />{busy}…
          </p>
        )}
        <CatalogEmpty
          visible={!!visible}
          busy={!!busy}
          editing={drawerOpen}
          error={error}
          canManage={canManage}
          onImport={openImportDrawer}
        />
      </CatalogSections>

      {/* Owner MCP imports use the same right-hand slide-over drawer as endpoint and webhook imports. */}
      {drawerOpen && canManage && (
        <McpImportDrawer
          serviceName={serviceName || serviceSlug || "Service"}
          versionName={versionName || versionID}
          saved={saved}
          unifiedPreview={unifiedPreview}
          legacyPreview={preview}
          busy={busy}
          error={drawerError}
          onDiscover={discover}
          onApply={apply}
          onChangeSource={() => { setUnifiedPreview(null); setPreview(null); setDrawerError(""); }}
          onClose={closeImportDrawer}
        />
      )}
    </section>
  );
}

/** Names the action after whether this service already has an attached server. */
function connectionActionLabel(saved: McpCatalogSnapshot | null) {
  // Existing attachments are edited in place instead of creating a second identity.
  return saved ? "Change server URL" : "Import MCP server";
}

/** Explains the single import entry point and exposes a direct owner CTA after a successful empty read. */
function CatalogEmpty({ visible, busy, editing, error, canManage, onImport }: { visible: boolean; busy: boolean; editing: boolean; error: string; canManage: boolean; onImport: () => void }) {
  // Pending, failed, and drawer states must never masquerade as an empty saved catalog.
  if (visible || busy || editing || error) return null;
  return (
    <div className="flex flex-col items-center justify-center gap-3 px-5 py-12 text-center">
      <p className="text-sm text-slate-500">No MCP server connected to this service version yet.</p>
      {/* Give confirmed owners a direct button to attach an MCP server without hunting inside Options. */}
      {canManage && (
        <button type="button" onClick={onImport} className={buttonClass + " cursor-pointer"}>
          Import MCP server
        </button>
      )}
    </div>
  );
}

/** Keeps connection editing and refresh scoped to the service owner and selected catalog. */
function CatalogActions({ saved, canManage, busy, onEdit, onRefresh }: { saved: McpCatalogSnapshot | null; canManage: boolean; busy: boolean; onEdit: () => void; onRefresh: (input: McpDiscoveryInput) => Promise<void> }) {
  // Catalog read access never implies authority to change the service's MCP attachment.
  if (!canManage) return null;
  const actions = [{ label: connectionActionLabel(saved), onSelect: onEdit }];
  // Refresh always discovers anonymously, including catalogs imported by an older release.
  if (saved) actions.push({ label: "Refresh catalog", onSelect: () => { void onRefresh({ url: saved.url }); } });
  return <ServiceCatalogOptions actions={actions} disabled={busy} />;
}

/** Right-hand slide-over drawer for discovering, reviewing, and importing an MCP catalog. */
function McpImportDrawer({
  serviceName,
  versionName,
  saved,
  unifiedPreview,
  legacyPreview,
  busy,
  error,
  onDiscover,
  onApply,
  onChangeSource,
  onClose,
}: {
  serviceName: string;
  versionName: string;
  saved: McpCatalogSnapshot | null;
  unifiedPreview: SpecificationImportPlan | null;
  legacyPreview: McpCatalogPreview | null;
  busy: string;
  error: string;
  onDiscover: (input: McpDiscoveryInput) => Promise<void>;
  onApply: () => Promise<void>;
  onChangeSource: () => void;
  onClose: () => void;
}) {
  const [url, setURL] = useState(saved?.url ?? "");
  const panel = useRef<HTMLElement>(null);

  // Move focus into the drawer on open and return it to the trigger on close.
  useEffect(() => {
    const previous = document.activeElement as HTMLElement | null;
    panel.current?.focus();
    return () => previous?.focus();
  }, []);

  /** Submits the server URL to anonymous Streamable HTTP discovery. */
  function submit(event: FormEvent) {
    event.preventDefault();
    if (!url.trim()) return;
    void onDiscover({ url: url.trim() });
  }

  /** Traps keyboard focus and dismisses cleanly on Escape. */
  function handleKeyDown(event: ReactKeyboardEvent<HTMLElement>) {
    handleDrawerKeyboard(event, panel.current, onClose, {
      selector: 'button:not(:disabled), input:not(:disabled), [tabindex="0"]',
      includePanelOnShiftTab: true,
    });
  }

  return createPortal(
    <div className="contents">
      <div className="fixed inset-0 z-40 bg-slate-900/30" aria-hidden="true" onClick={onClose} />
      <section
        ref={panel}
        tabIndex={-1}
        onKeyDown={handleKeyDown}
        data-fused-detail-sidebar
        role="dialog"
        aria-modal="true"
        aria-labelledby="mcp-import-title"
        className="fixed inset-y-0 right-0 z-50 flex w-full max-w-2xl flex-col overflow-y-auto bg-white p-6 shadow-xl outline-none"
      >
        <header className="mb-6 flex items-start justify-between gap-4">
          <div>
            <h2 id="mcp-import-title" className="text-lg font-semibold text-slate-900">{connectionActionLabel(saved)}</h2>
            <p className="mt-1 text-sm text-slate-500">{serviceName} · {versionName}</p>
          </div>
          <button type="button" aria-label="Close MCP import" disabled={!!busy} onClick={onClose} className="rounded-full p-1.5 text-slate-400 hover:bg-slate-100 hover:text-slate-600 cursor-pointer disabled:opacity-50">
            ✕
          </button>
        </header>

        <p className="mb-5 text-sm text-slate-600">
          Discover tools, prompts, and resources from a Streamable HTTP MCP server and attach them to this service version.
        </p>

        {error && (
          <p role="alert" className="mb-4 rounded-md bg-red-50 p-3 text-sm text-red-700">{error}</p>
        )}

        {busy && (
          <p role="status" className="mb-4 flex items-center gap-2 text-sm text-slate-500">
            <Loader2 size={16} className="animate-spin" />{busy}…
          </p>
        )}

        {unifiedPreview ? (
          <div className="space-y-5">
            <ImportPlanPreviewCard plan={unifiedPreview} />
            <div className="flex items-center gap-3">
              <button type="button" disabled={!!busy} onClick={() => { void onApply(); }} className={buttonClass + " cursor-pointer"}>
                {saved ? "Save changes" : "Import catalog"}
              </button>
              <button type="button" disabled={!!busy} onClick={onChangeSource} className="text-sm text-slate-600 hover:text-slate-900 cursor-pointer">
                Change server URL
              </button>
            </div>
          </div>
        ) : legacyPreview ? (
          <div className="space-y-5">
            <div className="rounded-lg border border-slate-200 bg-slate-50/50 p-4 text-sm text-slate-700">
              <p className="font-medium text-slate-900">Review discovered catalog</p>
              <p className="mt-1 text-xs text-slate-600">
                {legacyPreview.changes.added} added · {legacyPreview.changes.changed} changed · {legacyPreview.changes.removed} removed. Preview expires {new Date(legacyPreview.expires_at).toLocaleTimeString()}.
              </p>
            </div>
            <div className="flex items-center gap-3">
              <button type="button" disabled={!!busy} onClick={() => { void onApply(); }} className={buttonClass + " cursor-pointer"}>
                {saved ? "Save changes" : "Import catalog"}
              </button>
              <button type="button" disabled={!!busy} onClick={onChangeSource} className="text-sm text-slate-600 hover:text-slate-900 cursor-pointer">
                Change server URL
              </button>
            </div>
          </div>
        ) : (
          <form className="space-y-4" onSubmit={submit}>
            <label className="block space-y-1 text-xs font-medium text-slate-700">
              <FieldLabel required>Server URL</FieldLabel>
              <input
                className={inputClass}
                required
                type="url"
                pattern="https?://.*"
                placeholder="https://example.com/mcp"
                value={url}
                disabled={!!busy}
                onChange={(event) => setURL(event.target.value)}
              />
            </label>
            <p className="text-xs text-slate-500">Remote Streamable HTTP servers over HTTPS are supported.</p>
            <p className="text-xs text-slate-500">Discovery must be available without signing in. Authenticated discovery isn't supported yet.</p>
            <div className="flex items-center gap-3 pt-2">
              <button className={buttonClass + " cursor-pointer"} disabled={!!busy} type="submit">Discover server</button>
              <button type="button" disabled={!!busy} className="text-sm text-slate-500 cursor-pointer" onClick={onClose}>Cancel</button>
            </div>
          </form>
        )}
      </section>
    </div>,
    document.body
  );
}

/** Opens MCP metadata using the same row-to-inspector flow as operation endpoints. */
function CatalogResourceRow({ kind, item, onSelect }: { kind: McpCatalogKind; item: McpCatalogItem; onSelect: () => void }) {
  const badge = catalogTypeBadges[kind];
  return <button type="button" onClick={onSelect} className="block w-full px-4 py-4 text-left transition-colors hover:bg-slate-50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-slate-950 sm:px-5 cursor-pointer">
    <span className="mb-1 flex items-start justify-between gap-3 sm:items-center"><span className="flex min-w-0 items-start gap-3 sm:items-center"><span className={`shrink-0 rounded px-1.5 py-0.5 text-xs font-bold ${badge.color}`}>{badge.label}</span><code className="min-w-0 break-all text-sm text-slate-700">{mcpItemKey(kind, item)}</code></span><ChevronDown aria-hidden="true" className="h-4 w-4 shrink-0 -rotate-90 text-slate-400" /></span>
    {/* Long provider copy is bounded in the list and available in full inside the inspector. */}
    {item.description && <span className="mt-1 block line-clamp-3 whitespace-pre-wrap text-xs text-slate-500">{item.description}</span>}
  </button>;
}

/** Mirrors operation resource groups while keeping each MCP capability independently collapsible. */
function CatalogResourceGroup({ kind, label, items, onSelect }: { kind: McpCatalogKind; label: string; items: McpCatalogItem[]; onSelect: (kind: McpCatalogKind, item: McpCatalogItem) => void }) {
  const [expanded, setExpanded] = useState(true);
  return <div>
    <button type="button" aria-expanded={expanded} onClick={() => setExpanded(!expanded)} className="flex w-full items-center gap-2 border-y border-slate-100 bg-slate-50 px-4 py-2.5 text-left text-xs text-slate-600 hover:bg-slate-100 sm:px-5"><ChevronDown aria-hidden="true" className={`h-4 w-4 text-slate-400 ${expanded ? "" : "-rotate-90"}`} /><span className="font-semibold uppercase tracking-wider">{label}</span><span className="text-slate-400">({items.length})</span></button>
    {/* Collapsing a group affects presentation only; its snapshot and filters are preserved. */}
    {expanded && <div className="divide-y divide-slate-100">{items.map((item) => <CatalogResourceRow key={mcpItemKey(kind, item)} kind={kind} item={item} onSelect={() => onSelect(kind, item)} />)}</div>}
  </div>;
}

/** Shows the currently selected declaration and discards selection on a new catalog revision. */
function CatalogGroups({ catalog, query, kind }: { catalog?: McpCatalog; query: string; kind: McpCatalogKind | "all" }) {
  const [selected, setSelected] = useState<{ kind: McpCatalogKind; item: McpCatalogItem } | null>(null);
  // A discovery preview or refresh must never leave the previous definition open as current data.
  useEffect(() => setSelected(null), [catalog]);
  const sections = mcpCatalogSections.filter((section) => kind === "all" || section.kind === kind);
  return <><div aria-label="MCP resources">{sections.map((section) => {
    // Unsupported and empty capabilities do not add empty resource groups to the catalog.
    const items = catalog?.supported[section.kind] ? filterMcpItems(catalog[section.kind], query) : [];
    if (!items.length) return null;
    return <CatalogResourceGroup key={section.kind} kind={section.kind} label={section.label} items={items} onSelect={(selectedKind, item) => setSelected({ kind: selectedKind, item })} />;
  })}</div>{/* Selection is metadata-only; inspecting a resource never contacts its URI. */}{selected && <McpCatalogDetails key={`${selected.kind}:${mcpItemKey(selected.kind, selected.item)}`} kind={selected.kind} item={selected.item} onClose={() => setSelected(null)} />}</>;
}

/** Presents a single endpoint-style list with intersecting metadata and resource-type filters. */
export function CatalogSections({ catalog, actions, children }: { catalog?: McpCatalog; actions?: ReactNode; children?: ReactNode }) {
  const [query, setQuery] = useState("");
  const [kind, setKind] = useState<McpCatalogKind | "all">("all");
  // All types preserve the provider's ordering within each list; a type selection narrows that same catalog.
  const sections = mcpCatalogSections.filter((section) => kind === "all" || section.kind === kind);
  // Unsupported capabilities never contribute rows, even if stale provider data happens to be present.
  const rows = sections.flatMap((section) => catalog?.supported[section.kind]
    ? filterMcpItems(catalog[section.kind], query).map((item) => ({ kind: section.kind, item }))
    : []);
  const unsupported = kind !== "all" && !catalog?.supported[kind];

  return <div className="min-w-0 rounded-xl border border-slate-200 bg-white">
    <ServiceCatalogHeader title="Explore MCP resources" description="Browse tools, prompts, and resources available for this service.">{actions}</ServiceCatalogHeader>
    <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 px-4 py-3 sm:px-5">
      <div className="relative w-full min-w-0 sm:w-auto sm:min-w-[250px] sm:flex-1">
        <Search aria-hidden="true" className="absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400" />
        <input aria-label="Search MCP catalog" className="w-full rounded-md border border-slate-300 py-1.5 pl-9 pr-8 text-sm focus:border-slate-500 focus:outline-none focus:ring-1 focus:ring-gray-500" placeholder="Search tools, prompts, resources…" value={query} onChange={(event) => setQuery(event.target.value)} />
        {/* Clearing search retains the selected type so the two filters remain independent. */}
        {query && <button type="button" aria-label="Clear MCP search" className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-600" onClick={() => setQuery("")}>✕</button>}
      </div>
      <Select aria-label="MCP resource type" density="compact" value={kind} onChange={(event) => setKind(event.target.value as McpCatalogKind | "all")} className="w-full text-xs text-slate-600 sm:w-auto">
        <option value="all">All types</option>
        {/* Counts refer to the full catalog, so a search never hides which types the server offers. */}
        {mcpCatalogSections.map((section) => <option key={section.kind} value={section.kind}>{section.label} ({catalog?.[section.kind].length ?? 0})</option>)}
      </Select>
      <span role="status" className="text-xs text-slate-400">{rows.length} shown</span>
    </div>
    {children}
    <div className="divide-y divide-slate-100">
      <CatalogGroups catalog={catalog} query={query} kind={kind} />
      {/* A missing capability needs different guidance from an empty catalog or a search miss. */}
      {catalog && rows.length === 0 && <p className="p-8 text-center text-sm text-slate-500">{unsupported ? "This server does not advertise this capability." : query.trim() ? "No matching MCP capabilities." : "This server reported no capabilities."}</p>}
    </div>
  </div>;
}
