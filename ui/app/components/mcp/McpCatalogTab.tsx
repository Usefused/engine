import { DiscoveryAuthFields, SearchableSelectField } from "~/components/forms/DiscoveryAuthFields";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { ImportPlanPreviewCard } from "~/components/ImportPlanPreviewCard";
import { McpCatalogDetails, catalogTypeBadges } from "./McpCatalogDetails";
import { ServiceCatalogHeader, ServiceCatalogOptions } from "~/components/integration-details/ServiceCatalogHeader";
import {
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type FormEvent,
  type KeyboardEvent as ReactKeyboardEvent,
  type ReactNode,
} from "react";
import { createPortal } from "react-dom";
import { ChevronDown, FolderKanban, Loader2, RefreshCw, Search } from "lucide-react";
import { Select } from "~/components/forms/Select";
import {
  api,
  type AuthConnection,
  type BucketSummary,
  type RegistryMcpCatalog,
  type SecretMeta,
  type SpecImportDiscoveryAuth,
  type SpecificationImportPlan,
} from "~/lib/api";
import { preferredBucketID, readBucketContents, readBuckets } from "~/lib/buckets";
import {
  formatBucketOptionLabel,
  listEligibleDiscoveryCredentials,
  type SearchableOptionGroup,
} from "~/lib/discovery-auth";
import { handleDrawerKeyboard } from "~/lib/focus-trap";
import {
  filterMcpItems,
  mcpCatalogSections,
  mcpItemKey,
  synthesizeMcpCatalogCallIdMap,
  type McpBucketDiscoveryRequest,
  type McpCatalog,
  type McpCatalogItem,
  type McpCatalogKind,
  type McpCatalogPreview,
  type McpCatalogSnapshot,
  type McpDiscoveryInput,
  type McpSyncedBucketSummary,
} from "~/lib/mcp-catalog";

const REGISTRY_SCOPE_KEY = "__registry__";
const ANON_CREDENTIAL_KEY = "__anonymous__";
const MANUAL_SECRET_KEY = "__manual_secret__";
const OAUTH_CONN_PREFIX = "conn:";
const SECRET_OPT_PREFIX = "sec:";

const inputClass =
  "w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-100";
const buttonClass =
  "inline-flex items-center justify-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-700 disabled:cursor-not-allowed disabled:opacity-50";

const EMPTY_BUCKET_PAGES = {
  secrets: { limit: 100, offset: 0 },
  values: { limit: 1, offset: 0 },
  connections: { limit: 100, offset: 0 },
  services: { limit: 1, offset: 0 },
  connectionServices: { limit: 1, offset: 0 },
};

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
  canonicalRef?: string;
  versionName?: string;
  openImportRequest?: number;
  onSaved?: () => void | Promise<void>;
}

/** Mounts Registry baseline and bucket-scoped MCP catalogs under the exact selected service version. */
export default function McpCatalogTab({
  serviceID,
  versionID,
  canRead,
  canManage,
  registryCatalog,
  serviceName,
  serviceSlug,
  canonicalRef,
  versionName,
  openImportRequest,
  onSaved,
}: McpCatalogTabProps) {
  const usesRegistry = Boolean(serviceSlug && versionName);
  // A private catalog must never initiate discovery or bucket reads from a public unauthenticated service page.
  if (!canRead && !registryCatalog) {
    return (
      <p className="rounded-xl border border-slate-200 bg-white p-8 text-sm text-slate-500">
        Sign in with service access to view or sync MCP capabilities for your credential buckets.
      </p>
    );
  }
  // Catalogs attach to an exact active workspace version, never a floating service label.
  if (!versionID && !usesRegistry) {
    return (
      <p className="rounded-xl border border-slate-200 bg-white p-8 text-sm text-slate-500">
        Select a service version enabled in this workspace to import or sync an MCP server.
      </p>
    );
  }
  return (
    <CatalogWorkspace
      key={`${serviceID}:${versionID ?? versionName ?? ""}`}
      serviceID={serviceID}
      versionID={versionID ?? versionName ?? ""}
      hasWorkspaceVersion={Boolean(versionID)}
      canRead={canRead}
      canManage={canManage}
      registryCatalog={registryCatalog}
      serviceName={serviceName}
      serviceSlug={serviceSlug}
      canonicalRef={canonicalRef}
      versionName={versionName}
      openImportRequest={openImportRequest}
      onSaved={onSaved}
    />
  );
}

/** Coordinates Registry baseline MCP definitions alongside bucket-scoped MCP capability snapshots. */
function CatalogWorkspace({
  serviceID,
  versionID,
  hasWorkspaceVersion,
  canRead,
  canManage,
  registryCatalog,
  serviceName,
  serviceSlug,
  canonicalRef,
  versionName,
  openImportRequest,
  onSaved,
}: {
  serviceID: string;
  versionID: string;
  hasWorkspaceVersion: boolean;
  canRead: boolean;
  canManage: boolean;
  registryCatalog?: RegistryMcpCatalog | null;
  serviceName?: string;
  serviceSlug?: string;
  canonicalRef?: string;
  versionName?: string;
  openImportRequest?: number;
  onSaved?: () => void | Promise<void>;
}) {
  const scopeSelectID = useId();
  const usesUnifiedImport = Boolean(serviceSlug && versionName);
  const registrySnapshot = useMemo(
    () => (registryCatalog ? snapshotFromRegistryCatalog(registryCatalog, versionID) : null),
    [registryCatalog, versionID],
  );

  const [scope, setScope] = useState<string>(REGISTRY_SCOPE_KEY);
  const [buckets, setBuckets] = useState<BucketSummary[]>([]);
  const [syncedBuckets, setSyncedBuckets] = useState<McpSyncedBucketSummary[]>([]);
  const [bucketSnapshot, setBucketSnapshot] = useState<McpCatalogSnapshot | null>(null);
  const [bucketSource, setBucketSource] = useState<"bucket" | "registry" | "none">("none");

  const [preview, setPreview] = useState<McpCatalogPreview | null>(null);
  const [unifiedPreview, setUnifiedPreview] = useState<SpecificationImportPlan | null>(null);
  const [drawerMode, setDrawerMode] = useState<"registry" | "bucket" | null>(null);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [drawerError, setDrawerError] = useState("");
  const [reload, setReload] = useState(0);
  const controller = useRef<AbortController | null>(null);
  const handledOpenRequest = useRef(0);

  // Open the owner Registry MCP import drawer when triggered from the Service header's More actions menu.
  useEffect(() => {
    // Ignore already-handled or unauthorized header menu open triggers.
    if (!canManage || !openImportRequest || openImportRequest <= handledOpenRequest.current) return;
    handledOpenRequest.current = openImportRequest;
    setPreview(null);
    setUnifiedPreview(null);
    setDrawerError("");
    setDrawerMode("registry");
  }, [canManage, openImportRequest]);

  // Load authorized workspace buckets when the viewer has service read access on an enabled workspace version.
  useEffect(() => {
    // Skip bucket discovery on public unauthenticated catalog views or unactivated Registry versions.
    if (!canRead || !hasWorkspaceVersion) return;
    let active = true;
    readBuckets(100, 0)
      .then((res) => {
        // Ignore late responses after component unmount.
        if (!active) return;
        setBuckets(res.bucketSummaries);
      })
      .catch(() => {
        // Degrade quietly when the actor lacks bucket.read permissions.
        if (active) setBuckets([]);
      });
    return () => {
      active = false;
    };
  }, [canRead, hasWorkspaceVersion]);

  // Load synced bucket summaries and (when inspecting a bucket scope) the selected bucket's effective snapshot.
  useEffect(() => {
    // Skip Engine workspace catalog queries when the version is not enabled in the workspace.
    if (!canRead || !hasWorkspaceVersion) return;
    const current = new AbortController();
    controller.current = current;
    const bucketParam = scope !== REGISTRY_SCOPE_KEY ? scope : undefined;
    // Show loading feedback only when switching into an explicit bucket scope.
    if (bucketParam) setBusy("Loading bucket catalog");
    setError("");
    api.mcpCatalog
      .get(serviceID, versionID, bucketParam, current.signal)
      .then((result) => {
        // Discard responses superseded by another scope switch or unmount.
        if (current.signal.aborted) return;
        setSyncedBuckets(result.synced_buckets ?? []);
        // Update bucket-specific snapshot state only when a concrete bucket scope is selected.
        if (bucketParam) {
          setBucketSnapshot(result.catalog);
          setBucketSource(result.source ?? (result.catalog ? "bucket" : "none"));
        }
      })
      .catch((cause: unknown) => {
        // Surface unexpected store errors only when actively inspecting a bucket scope.
        if (!current.signal.aborted && bucketParam) {
          setError(cause instanceof Error ? cause.message : "Failed to load bucket MCP catalog.");
        }
      })
      .finally(() => {
        // Clear pending indicator once the active scope fetch settles.
        if (!current.signal.aborted) setBusy("");
      });
    return () => current.abort();
  }, [canRead, hasWorkspaceVersion, serviceID, versionID, scope, reload]);

  const syncedByName = useMemo(() => {
    const map = new Map<string, McpSyncedBucketSummary>();
    for (const item of syncedBuckets) {
      map.set(item.bucket_name, item);
    }
    return map;
  }, [syncedBuckets]);

  const scopeGroups = useMemo<SearchableOptionGroup[]>(() => {
    const baseCount = registrySnapshot?.catalog.protocol_version === "deferred"
      ? "Endpoint only"
      : registrySnapshot
        ? `${registrySnapshot.catalog.tools.length} tools`
        : "Not attached";
    const groups: SearchableOptionGroup[] = [
      {
        label: "Service baseline",
        items: [{ value: REGISTRY_SCOPE_KEY, label: "Registry baseline", badge: baseCount }],
      },
    ];
    // Append authorized workspace buckets with live tool-count badges when available.
    if (buckets.length > 0) {
      groups.push({
        label: "Credential buckets",
        items: buckets.map((b) => {
          const synced = syncedByName.get(b.name);
          return {
            value: b.name,
            label: formatBucketOptionLabel(b),
            badge: synced ? `${synced.tool_count} tools` : "Not synced",
          };
        }),
      });
    }
    return groups;
  }, [buckets, registrySnapshot, syncedByName]);

  const selectedScopeLabel = useMemo(() => {
    // Label the baseline Registry scope clearly.
    if (scope === REGISTRY_SCOPE_KEY) return "Registry baseline";
    const matched = buckets.find((b) => b.name === scope);
    return matched ? `Bucket: ${formatBucketOptionLabel(matched)}` : `Bucket: ${scope}`;
  }, [buckets, scope]);

  const visible = scope === REGISTRY_SCOPE_KEY ? registrySnapshot : bucketSnapshot ?? registrySnapshot;
  const isDeferredCatalog = visible?.catalog.protocol_version === "deferred";
  const drawerOpen = drawerMode !== null;

  /** Creates a reviewable Registry import plan or bucket-scoped MCP catalog preview. */
  async function discover(input: McpDiscoveryInput) {
    controller.current?.abort();
    setBusy(input.skip_discovery ? "Registering endpoint" : "Discovering server");
    setDrawerError("");
    setPreview(null);
    setUnifiedPreview(null);
    try {
      // Route bucket-scoped capability discovery to Engine's per-bucket /mcp-catalog/discover endpoint.
      if (input.bucket_sync) {
        const current = new AbortController();
        controller.current = current;
        const result = await api.mcpCatalog.discover(serviceID, versionID, input.bucket_sync, current.signal);
        // Expose preview only if the drawer request is still current.
        if (!current.signal.aborted) setPreview(result);
        return;
      }
      // Route service-level MCP attachment updates through Registry's unified plan/apply pipeline.
      if (usesUnifiedImport) {
        const plan = await api.integrations.planImport({
          name: serviceName || serviceSlug!,
          slug: serviceSlug!,
          target_type: "mcp",
          destination_version: versionName!,
          source_url: input.url.trim(),
          ...(input.skip_discovery ? { skip_discovery: true } : {}),
          ...(!input.skip_discovery && input.discovery_auth ? { discovery_auth: input.discovery_auth } : {}),
        });
        setUnifiedPreview(plan);
      }
    } catch (cause) {
      setDrawerError(String((cause as Error).message));
    } finally {
      setBusy("");
    }
  }

  /** Commits either the reviewed Registry MCP plan or the reviewed bucket-scoped MCP catalog draft. */
  async function apply(targetBucket?: string) {
    setBusy("Saving catalog");
    setDrawerError("");
    try {
      // Apply Registry service version plans when in owner Registry mode.
      if (unifiedPreview) {
        await api.integrations.applyImport(unifiedPreview.plan_id, unifiedPreview.review_hash);
        setUnifiedPreview(null);
        setDrawerMode(null);
        await onSaved?.();
        return;
      }
      // Require both a server-held bucket preview and target bucket name for bucket-scoped promotion.
      if (!preview || !targetBucket) return;
      const current = new AbortController();
      controller.current = current;
      const result = await api.mcpCatalog.apply(serviceID, versionID, targetBucket, preview.id, current.signal);
      // Switch the active scope to the newly synced bucket immediately upon completion.
      if (!current.signal.aborted) {
        setBucketSnapshot(result);
        setBucketSource("bucket");
        setScope(targetBucket);
        setPreview(null);
        setDrawerMode(null);
        setReload((v) => v + 1);
      }
    } catch (cause) {
      setDrawerError(String((cause as Error).message));
    } finally {
      setBusy("");
    }
  }

  /** Opens the slide-over drawer in either owner Registry mode or team bucket-sync mode. */
  function openDrawer(mode: "registry" | "bucket") {
    setPreview(null);
    setUnifiedPreview(null);
    setDrawerError("");
    setDrawerMode(mode);
  }

  /** Dismisses the slide-over drawer when no mutation is running. */
  function closeDrawer() {
    // Keep the drawer visible while a plan or apply request is in flight.
    if (busy) return;
    setPreview(null);
    setUnifiedPreview(null);
    setDrawerError("");
    setDrawerMode(null);
  }

  const defaultSyncBucketName = useMemo(() => {
    // Prefer the currently inspected bucket scope when already viewing a bucket.
    if (scope !== REGISTRY_SCOPE_KEY) return scope;
    const prefID = preferredBucketID(buckets);
    return buckets.find((b) => b.id === prefID)?.name ?? buckets[0]?.name ?? "";
  }, [buckets, scope]);

  return (
    <section className="space-y-4" aria-label="MCP catalog">
      {/* Bucket scope switcher lets teams inspect and sync per-bucket MCP tool catalogs without mutating Registry baselines. */}
      {canRead && hasWorkspaceVersion && (buckets.length > 0 || Boolean(registrySnapshot)) && (
        <div className="flex flex-wrap items-end justify-between gap-3 rounded-xl border border-slate-200 bg-white px-4 py-3 sm:px-5">
          <div className="w-full sm:w-80 text-xs">
            <SearchableSelectField
              id={scopeSelectID}
              label="Catalog scope"
              ariaLabel="Catalog scope"
              value={scope}
              displayLabel={selectedScopeLabel}
              searchPlaceholder="Search buckets…"
              emptyLabel="No matching buckets"
              disabled={Boolean(busy) || drawerOpen}
              groups={scopeGroups}
              onSelect={setScope}
            />
          </div>
          <div className="flex flex-wrap items-center gap-2.5">
            {scope !== REGISTRY_SCOPE_KEY && (
              <span className="inline-flex items-center gap-1.5 rounded-md border border-slate-200 bg-slate-50 px-2.5 py-1 text-xs text-slate-600">
                <FolderKanban className="h-3.5 w-3.5 text-slate-400" aria-hidden="true" />
                {bucketSource === "bucket"
                  ? `Synced for ${scope}${bucketSnapshot?.end_user_ref ? ` (OAuth: ${bucketSnapshot.end_user_ref})` : bucketSnapshot?.secret_name ? ` (${bucketSnapshot.secret_name})` : ""}`
                  : "Using Registry baseline (not yet synced for this bucket)"}
              </span>
            )}
            {buckets.length > 0 && (visible?.url || registrySnapshot?.url) && (
              <button
                type="button"
                disabled={Boolean(busy) || drawerOpen}
                onClick={() => openDrawer("bucket")}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-300 bg-white px-3 py-2 text-xs font-medium text-slate-800 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
              >
                <RefreshCw className="h-3.5 w-3.5 text-slate-500" aria-hidden="true" />
                {scope !== REGISTRY_SCOPE_KEY && bucketSource === "bucket" ? "Re-sync bucket catalog" : "Sync bucket catalog"}
              </button>
            )}
          </div>
        </div>
      )}

      <CatalogSections
        catalog={visible?.catalog}
        serviceSlug={canonicalRef || serviceSlug}
        isDeferred={Boolean(isDeferredCatalog)}
        scopeLabel={scope === REGISTRY_SCOPE_KEY ? undefined : scope}
        actions={
          <CatalogActions
            saved={registrySnapshot}
            canManage={canManage}
            canSyncBucket={canRead && hasWorkspaceVersion && buckets.length > 0 && Boolean(visible?.url)}
            busy={Boolean(busy) || drawerOpen}
            onEditRegistry={() => openDrawer("registry")}
            onSyncBucket={() => openDrawer("bucket")}
          />
        }
      >
        {/* Surface the pinned MCP server endpoint and bucket sync timestamp cleanly. */}
        {visible && (
          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 bg-slate-50/50 px-4 py-2.5 text-xs sm:px-5">
            <p className="min-w-0 break-all text-slate-600">
              <span className="mr-2 text-slate-400">Server URL</span>
              {visible.url}
            </p>
            {scope !== REGISTRY_SCOPE_KEY && bucketSource === "bucket" && (
              <span className="text-slate-400">Synced {new Date(visible.created_at).toLocaleString()}</span>
            )}
          </div>
        )}
        {error && (
          <div role="alert" className="m-4 rounded-lg border border-red-200 bg-red-50 p-4 text-sm text-red-800">
            {error}
            <button
              type="button"
              className="ml-3 underline cursor-pointer"
              disabled={Boolean(busy)}
              onClick={() => {
                setError("");
                setReload((value) => value + 1);
              }}
            >
              Retry
            </button>
          </div>
        )}
        {!drawerOpen && busy && (
          <p role="status" className="flex items-center gap-2 px-5 py-3 text-sm text-slate-500">
            <Loader2 size={16} className="animate-spin" />
            {busy}…
          </p>
        )}
        <CatalogEmpty
          visible={Boolean(visible)}
          busy={Boolean(busy)}
          editing={drawerOpen}
          error={error}
          canManage={canManage}
          onImport={() => openDrawer("registry")}
        />
      </CatalogSections>

      {drawerMode === "registry" && canManage && (
        <McpRegistryImportDrawer
          serviceID={serviceID}
          serviceName={serviceName || serviceSlug || "Service"}
          versionName={versionName || versionID}
          saved={registrySnapshot}
          unifiedPreview={unifiedPreview}
          busy={busy}
          error={drawerError}
          onDiscover={discover}
          onApply={() => apply()}
          onChangeSource={() => {
            setUnifiedPreview(null);
            setDrawerError("");
          }}
          onClose={closeDrawer}
        />
      )}

      {drawerMode === "bucket" && canRead && hasWorkspaceVersion && (
        <McpBucketSyncDrawer
          serviceID={serviceID}
          serviceName={serviceName || serviceSlug || "Service"}
          versionName={versionName || versionID}
          defaultURL={visible?.url ?? registrySnapshot?.url ?? ""}
          buckets={buckets}
          initialBucketName={defaultSyncBucketName}
          preview={preview}
          busy={busy}
          error={drawerError}
          onDiscover={discover}
          onApply={apply}
          onChangeSource={() => {
            setPreview(null);
            setDrawerError("");
          }}
          onClose={closeDrawer}
        />
      )}
    </section>
  );
}

/** Names the owner Registry action after whether this service already has an attached MCP server. */
function connectionActionLabel(saved: McpCatalogSnapshot | null) {
  // Existing attachments are edited in place instead of creating a second identity.
  return saved ? "Change server URL" : "Import MCP server";
}

/** Explains the single import entry point and exposes a direct owner CTA when no MCP server is attached. */
function CatalogEmpty({
  visible,
  busy,
  editing,
  error,
  canManage,
  onImport,
}: {
  visible: boolean;
  busy: boolean;
  editing: boolean;
  error: string;
  canManage: boolean;
  onImport: () => void;
}) {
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

/** Renders owner Registry attachment actions alongside team bucket-sync options. */
function CatalogActions({
  saved,
  canManage,
  canSyncBucket,
  busy,
  onEditRegistry,
  onSyncBucket,
}: {
  saved: McpCatalogSnapshot | null;
  canManage: boolean;
  canSyncBucket: boolean;
  busy: boolean;
  onEditRegistry: () => void;
  onSyncBucket: () => void;
}) {
  const actions: Array<{ label: string; onSelect: () => void }> = [];
  // Expose bucket catalog sync to workspace consumers even on public portfolio services they do not own.
  if (canSyncBucket) {
    actions.push({ label: "Sync bucket catalog", onSelect: onSyncBucket });
  }
  // Restrict Registry baseline edits strictly to confirmed service owners.
  if (canManage) {
    actions.push({ label: connectionActionLabel(saved), onSelect: onEditRegistry });
  }
  // Hide the options menu completely when the viewer has neither owner nor bucket-sync actions.
  if (actions.length === 0) return null;
  return <ServiceCatalogOptions actions={actions} disabled={busy} />;
}

/** Slide-over drawer for service owners attaching or updating the Registry baseline MCP server. */
function McpRegistryImportDrawer({
  serviceID,
  serviceName,
  versionName,
  saved,
  unifiedPreview,
  busy,
  error,
  onDiscover,
  onApply,
  onChangeSource,
  onClose,
}: {
  serviceID: string;
  serviceName: string;
  versionName: string;
  saved: McpCatalogSnapshot | null;
  unifiedPreview: SpecificationImportPlan | null;
  busy: string;
  error: string;
  onDiscover: (input: McpDiscoveryInput) => Promise<void>;
  onApply: () => Promise<void>;
  onChangeSource: () => void;
  onClose: () => void;
}) {
  const [url, setURL] = useState(saved?.url ?? "");
  const [skipDiscovery, setSkipDiscovery] = useState(saved?.catalog.protocol_version === "deferred");
  const [discoveryAuth, setDiscoveryAuth] = useState<SpecImportDiscoveryAuth | undefined>(undefined);
  const panel = useRef<HTMLElement>(null);

  // Move focus into the drawer on open and return it to the trigger on close.
  useEffect(() => {
    const previous = document.activeElement as HTMLElement | null;
    panel.current?.focus();
    return () => previous?.focus();
  }, []);

  /** Submits the server URL for either endpoint-only registration or authenticated live discovery. */
  function submit(event: FormEvent) {
    event.preventDefault();
    // Require a non-empty MCP server URL before submitting.
    if (!url.trim()) return;
    void onDiscover({
      url: url.trim(),
      skip_discovery: skipDiscovery || undefined,
      ...(!skipDiscovery && discoveryAuth ? { discovery_auth: discoveryAuth } : {}),
    });
  }

  /** Traps keyboard focus and dismisses cleanly on Escape. */
  function handleKeyDown(event: ReactKeyboardEvent<HTMLElement>) {
    handleDrawerKeyboard(event, panel.current, onClose, {
      selector: 'button:not(:disabled), input:not(:disabled), select:not(:disabled), [tabindex="0"]',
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
            <h2 id="mcp-import-title" className="text-lg font-semibold text-slate-900">
              {connectionActionLabel(saved)}
            </h2>
            <p className="mt-1 text-sm text-slate-500">
              {serviceName} · {versionName}
            </p>
          </div>
          <button
            type="button"
            aria-label="Close MCP import"
            disabled={Boolean(busy)}
            onClick={onClose}
            className="rounded-full p-1.5 text-slate-400 hover:bg-slate-100 hover:text-slate-600 cursor-pointer disabled:opacity-50"
          >
            ✕
          </button>
        </header>

        <p className="mb-5 text-sm text-slate-600">
          Attach a Streamable HTTP MCP endpoint to this service version, either by discovering a baseline catalog now or registering the endpoint so each team syncs tools per bucket.
        </p>

        {error && <p role="alert" className="mb-4 rounded-md bg-red-50 p-3 text-sm text-red-700">{error}</p>}
        {busy && (
          <p role="status" className="mb-4 flex items-center gap-2 text-sm text-slate-500">
            <Loader2 size={16} className="animate-spin" />
            {busy}…
          </p>
        )}

        {unifiedPreview ? (
          <div className="space-y-5">
            <ImportPlanPreviewCard plan={unifiedPreview} />
            <div className="flex items-center gap-3">
              <button type="button" disabled={Boolean(busy)} onClick={() => { void onApply(); }} className={buttonClass + " cursor-pointer"}>
                {saved ? "Save changes" : "Import MCP server"}
              </button>
              <button type="button" disabled={Boolean(busy)} onClick={onChangeSource} className="text-sm text-slate-600 hover:text-slate-900 cursor-pointer">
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
                placeholder="https://mcp.example.com"
                value={url}
                disabled={Boolean(busy)}
                onChange={(event) => setURL(event.target.value)}
              />
            </label>
            <p className="text-xs text-slate-500">Remote Streamable HTTP servers over HTTPS are supported.</p>

            <label className="flex items-start gap-2.5 rounded-lg border border-slate-200 bg-slate-50/70 p-3 text-xs cursor-pointer">
              <input
                type="checkbox"
                checked={skipDiscovery}
                disabled={Boolean(busy)}
                onChange={(event) => setSkipDiscovery(event.target.checked)}
                className="mt-0.5 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
              />
              <span>
                <span className="block font-medium text-slate-900">Register endpoint only (discover capabilities per bucket)</span>
                <span className="mt-0.5 block text-slate-500">
                  Publishes the MCP URL without credentials or live probing so each team discovers the exact tools unlocked by its own bucket.
                </span>
              </span>
            </label>

            {!skipDiscovery && (
              <DiscoveryAuthFields
                serviceID={serviceID}
                error={error}
                disabled={Boolean(busy)}
                value={discoveryAuth}
                onChange={setDiscoveryAuth}
              />
            )}

            <div className="flex items-center gap-3 pt-2">
              <button className={buttonClass + " cursor-pointer"} disabled={Boolean(busy)} type="submit">
                {skipDiscovery ? "Preview endpoint registration" : "Discover server"}
              </button>
              <button type="button" disabled={Boolean(busy)} className="text-sm text-slate-500 cursor-pointer" onClick={onClose}>
                Cancel
              </button>
            </div>
          </form>
        )}
      </section>
    </div>,
    document.body,
  );
}

/** Slide-over drawer for discovering and pinning an MCP catalog scoped to one specific credential bucket. */
function McpBucketSyncDrawer({
  serviceID,
  serviceName,
  versionName,
  defaultURL,
  buckets,
  initialBucketName,
  preview,
  busy,
  error,
  onDiscover,
  onApply,
  onChangeSource,
  onClose,
}: {
  serviceID: string;
  serviceName: string;
  versionName: string;
  defaultURL: string;
  buckets: BucketSummary[];
  initialBucketName: string;
  preview: McpCatalogPreview | null;
  busy: string;
  error: string;
  onDiscover: (input: McpDiscoveryInput) => Promise<void>;
  onApply: (bucketName: string) => Promise<void>;
  onChangeSource: () => void;
  onClose: () => void;
}) {
  const bucketFieldID = useId();
  const credentialFieldID = useId();
  const headerFieldID = useId();
  const manualSecretFieldID = useId();

  const [url, setURL] = useState(defaultURL);
  const [bucketName, setBucketName] = useState(initialBucketName || buckets[0]?.name || "");
  const [secrets, setSecrets] = useState<SecretMeta[]>([]);
  const [connections, setConnections] = useState<AuthConnection[]>([]);
  const [loadingCreds, setLoadingCreds] = useState(false);
  const [selectedCredentialKey, setSelectedCredentialKey] = useState(ANON_CREDENTIAL_KEY);
  const [manualSecretName, setManualSecretName] = useState("");
  const [headerOverride, setHeaderOverride] = useState("");
  const panel = useRef<HTMLElement>(null);

  // Move focus into the drawer on open and return it to the trigger on close.
  useEffect(() => {
    const previous = document.activeElement as HTMLElement | null;
    panel.current?.focus();
    return () => previous?.focus();
  }, []);

  const selectedBucket = useMemo(
    () => buckets.find((b) => b.name === bucketName) ?? buckets[0],
    [buckets, bucketName],
  );

  // Load both secret metadata and connected OAuth accounts for the selected bucket so teams can sync with either.
  useEffect(() => {
    // Clear credential lists cleanly when no bucket is selected.
    if (!selectedBucket) {
      setSecrets([]);
      setConnections([]);
      return;
    }
    let active = true;
    setLoadingCreds(true);
    Promise.all([
      readBucketContents(
        selectedBucket.id,
        "secrets",
        EMPTY_BUCKET_PAGES,
        { values: false, secrets: true, connections: false, services: false },
      ).catch(() => ({ secretMetas: [] as SecretMeta[] })),
      readBucketContents(
        selectedBucket.id,
        "connected-users",
        {
          ...EMPTY_BUCKET_PAGES,
          connections: { limit: 100, offset: 0, serviceId: serviceID },
        },
        { values: false, secrets: false, connections: true, services: false },
      ).catch(() => ({ authConnections: [] as AuthConnection[] })),
    ])
      .then(([secState, connState]) => {
        // Ignore stale credential responses if the user switched buckets mid-flight.
        if (!active) return;
        const loadedSecrets = secState.secretMetas ?? [];
        const loadedConns = connState.authConnections ?? [];
        setSecrets(loadedSecrets);
        setConnections(loadedConns);

        const eligible = listEligibleDiscoveryCredentials(loadedSecrets, serviceID);
        const preferredServiceSecret = eligible.find((item) => item.group === "this_service");
        // Auto-select this service's own credential or first connected OAuth account for one-click bucket sync.
        if (preferredServiceSecret) {
          setSelectedCredentialKey(`${SECRET_OPT_PREFIX}${preferredServiceSecret.optionKey}`);
        } else if (loadedConns.length > 0) {
          setSelectedCredentialKey(`${OAUTH_CONN_PREFIX}${loadedConns[0].id}`);
        } else if (eligible.length > 0) {
          setSelectedCredentialKey(`${SECRET_OPT_PREFIX}${eligible[0].optionKey}`);
        } else {
          setSelectedCredentialKey(ANON_CREDENTIAL_KEY);
        }
      })
      .finally(() => {
        // Clear credential spinner once both bucket queries settle.
        if (active) setLoadingCreds(false);
      });
    return () => {
      active = false;
    };
  }, [selectedBucket?.id, serviceID]);

  const eligibleSecrets = useMemo(
    () => listEligibleDiscoveryCredentials(secrets, serviceID),
    [secrets, serviceID],
  );

  const bucketGroups = useMemo<SearchableOptionGroup[]>(
    () => [
      {
        items: buckets.map((b) => ({
          value: b.name,
          label: formatBucketOptionLabel(b),
          badge: `${b.secret_count} secret${b.secret_count === 1 ? "" : "s"}`,
        })),
      },
    ],
    [buckets],
  );

  const credentialGroups = useMemo<SearchableOptionGroup[]>(() => {
    const groups: SearchableOptionGroup[] = [
      {
        label: "Public",
        items: [{ value: ANON_CREDENTIAL_KEY, label: "No authentication (public MCP endpoint)" }],
      },
    ];
    // List connected OAuth accounts for this service so OAuth-only MCP servers can sync bucket catalogs directly.
    if (connections.length > 0) {
      groups.push({
        label: "Connected OAuth accounts",
        items: connections.map((conn) => ({
          value: `${OAUTH_CONN_PREFIX}${conn.id}`,
          label: `${conn.end_user_ref}${conn.auth_name ? ` · ${conn.auth_name}` : ""}`,
          badge: "OAuth",
          keywords: `${conn.end_user_ref} ${conn.auth_name ?? ""} oauth`,
        })),
      });
    }
    const thisSvc = eligibleSecrets.filter((c) => c.group === "this_service");
    // Prioritize credentials scoped to this workspace service.
    if (thisSvc.length > 0) {
      groups.push({
        label: "This service",
        items: thisSvc.map((c) => ({
          value: `${SECRET_OPT_PREFIX}${c.optionKey}`,
          label: c.label,
          keywords: `${c.secretName} ${c.serviceSlug}`,
        })),
      });
    }
    const bucketSecs = eligibleSecrets.filter((c) => c.group === "bucket_secrets");
    // Include reusable bucket-wide secrets next.
    if (bucketSecs.length > 0) {
      groups.push({
        label: "Bucket secrets",
        items: bucketSecs.map((c) => ({
          value: `${SECRET_OPT_PREFIX}${c.optionKey}`,
          label: c.label,
          keywords: c.secretName,
        })),
      });
    }
    const otherSvc = eligibleSecrets.filter((c) => c.group === "other_services");
    // Allow reusing another service's bearer/API key credential in the same bucket when needed.
    if (otherSvc.length > 0) {
      groups.push({
        label: "Other service credentials",
        items: otherSvc.map((c) => ({
          value: `${SECRET_OPT_PREFIX}${c.optionKey}`,
          label: c.label,
          keywords: `${c.secretName} ${c.serviceSlug}`,
        })),
      });
    }
    return groups;
  }, [connections, eligibleSecrets]);

  const credentialDisplayLabel = useMemo(() => {
    // Describe loading state while fetching bucket secrets and OAuth connections.
    if (loadingCreds) return "Loading bucket credentials…";
    // Describe manual secret entry mode cleanly.
    if (selectedCredentialKey === MANUAL_SECRET_KEY) return "Enter bucket secret name manually…";
    // Describe anonymous discovery mode cleanly.
    if (selectedCredentialKey === ANON_CREDENTIAL_KEY) return "No authentication (public MCP endpoint)";
    // Match connected OAuth account labels.
    if (selectedCredentialKey.startsWith(OAUTH_CONN_PREFIX)) {
      const id = selectedCredentialKey.slice(OAUTH_CONN_PREFIX.length);
      const conn = connections.find((c) => c.id === id);
      return conn ? `${conn.end_user_ref}${conn.auth_name ? ` · ${conn.auth_name}` : ""} (OAuth)` : "Connected OAuth account";
    }
    const optKey = selectedCredentialKey.slice(SECRET_OPT_PREFIX.length);
    return eligibleSecrets.find((c) => c.optionKey === optKey)?.label ?? "Select credential…";
  }, [connections, eligibleSecrets, loadingCreds, selectedCredentialKey]);

  /** Builds the bucket-scoped discovery payload from the chosen secret, OAuth connection, or anonymous option. */
  function submit(event: FormEvent) {
    event.preventDefault();
    // Require both an MCP server URL and target bucket name.
    if (!url.trim() || !bucketName.trim()) return;
    const reqPayload: McpBucketDiscoveryRequest = {
      url: url.trim(),
      bucket: bucketName.trim(),
    };
    // Attach connected OAuth connection_id when an OAuth account was chosen.
    if (selectedCredentialKey.startsWith(OAUTH_CONN_PREFIX)) {
      reqPayload.connection_id = selectedCredentialKey.slice(OAUTH_CONN_PREFIX.length);
    } else if (selectedCredentialKey === MANUAL_SECRET_KEY) {
      // Attach manually entered bucket secret name and optional header override.
      if (manualSecretName.trim()) {
        reqPayload.secret_name = manualSecretName.trim();
        if (headerOverride.trim()) reqPayload.header = headerOverride.trim();
      }
    } else if (selectedCredentialKey.startsWith(SECRET_OPT_PREFIX)) {
      const optKey = selectedCredentialKey.slice(SECRET_OPT_PREFIX.length);
      const matched = eligibleSecrets.find((c) => c.optionKey === optKey);
      // Forward both secret_name and service_id when a service-scoped credential was chosen.
      if (matched) {
        reqPayload.secret_name = matched.secretName;
        if (matched.serviceID) reqPayload.service_id = matched.serviceID;
        if (headerOverride.trim()) reqPayload.header = headerOverride.trim();
      }
    }
    void onDiscover({ url: url.trim(), bucket_sync: reqPayload });
  }

  /** Traps keyboard focus and dismisses cleanly on Escape. */
  function handleKeyDown(event: ReactKeyboardEvent<HTMLElement>) {
    handleDrawerKeyboard(event, panel.current, onClose, {
      selector: 'button:not(:disabled), input:not(:disabled), select:not(:disabled), [tabindex="0"]',
      includePanelOnShiftTab: true,
    });
  }

  const showHeaderOverride =
    selectedCredentialKey === MANUAL_SECRET_KEY || selectedCredentialKey.startsWith(SECRET_OPT_PREFIX);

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
        aria-labelledby="mcp-bucket-sync-title"
        className="fixed inset-y-0 right-0 z-50 flex w-full max-w-2xl flex-col overflow-y-auto bg-white p-6 shadow-xl outline-none"
      >
        <header className="mb-6 flex items-start justify-between gap-4">
          <div>
            <h2 id="mcp-bucket-sync-title" className="text-lg font-semibold text-slate-900">
              Sync bucket MCP catalog
            </h2>
            <p className="mt-1 text-sm text-slate-500">
              {serviceName} · {versionName}
            </p>
          </div>
          <button
            type="button"
            aria-label="Close bucket MCP sync"
            disabled={Boolean(busy)}
            onClick={onClose}
            className="rounded-full p-1.5 text-slate-400 hover:bg-slate-100 hover:text-slate-600 cursor-pointer disabled:opacity-50"
          >
            ✕
          </button>
        </header>

        <p className="mb-5 text-sm text-slate-600">
          Discover and pin the exact MCP tools, prompts, and resources exposed to this bucket&apos;s API key or connected OAuth account. Other buckets and the Registry baseline remain untouched.
        </p>

        {error && <p role="alert" className="mb-4 rounded-md bg-red-50 p-3 text-sm text-red-700">{error}</p>}
        {busy && (
          <p role="status" className="mb-4 flex items-center gap-2 text-sm text-slate-500">
            <Loader2 size={16} className="animate-spin" />
            {busy}…
          </p>
        )}

        {preview ? (
          <div className="space-y-5">
            <div className="rounded-lg border border-slate-200 bg-slate-50/50 p-4 text-sm text-slate-700">
              <p className="font-medium text-slate-900">
                Discovered {preview.catalog.tools.length} tool{preview.catalog.tools.length === 1 ? "" : "s"} for bucket &ldquo;{bucketName}&rdquo;
              </p>
              <p className="mt-1 text-xs text-slate-600">
                {preview.changes.added} added · {preview.changes.changed} changed · {preview.changes.removed} removed. Preview expires {new Date(preview.expires_at).toLocaleTimeString()}.
              </p>
            </div>
            <div className="flex items-center gap-3">
              <button
                type="button"
                disabled={Boolean(busy)}
                onClick={() => {
                  void onApply(bucketName);
                }}
                className={buttonClass + " cursor-pointer"}
              >
                Save bucket catalog
              </button>
              <button
                type="button"
                disabled={Boolean(busy)}
                onClick={onChangeSource}
                className="text-sm text-slate-600 hover:text-slate-900 cursor-pointer"
              >
                Change credential
              </button>
            </div>
          </div>
        ) : (
          <form className="space-y-4" onSubmit={submit}>
            <div className="text-xs">
              <SearchableSelectField
                id={bucketFieldID}
                label="Target credential bucket"
                ariaLabel="Target credential bucket"
                value={bucketName}
                displayLabel={selectedBucket ? formatBucketOptionLabel(selectedBucket) : bucketName || "Select bucket…"}
                searchPlaceholder="Search buckets…"
                emptyLabel="No matching buckets"
                disabled={Boolean(busy)}
                groups={bucketGroups}
                onSelect={setBucketName}
              />
            </div>

            <div className="text-xs">
              <SearchableSelectField
                id={credentialFieldID}
                label="Discovery credential"
                ariaLabel="Discovery credential"
                value={selectedCredentialKey}
                displayLabel={credentialDisplayLabel}
                searchPlaceholder="Search secrets or connected OAuth accounts…"
                emptyLabel="No matching credentials in this bucket"
                disabled={Boolean(busy) || loadingCreds}
                groups={credentialGroups}
                footerOption={{ value: MANUAL_SECRET_KEY, label: "Enter bucket secret name manually…" }}
                onSelect={setSelectedCredentialKey}
              />
            </div>

            {selectedCredentialKey === MANUAL_SECRET_KEY && (
              <label htmlFor={manualSecretFieldID} className="block space-y-1 text-xs font-medium text-slate-700">
                <FieldLabel required>Bucket secret name</FieldLabel>
                <input
                  id={manualSecretFieldID}
                  type="text"
                  required
                  value={manualSecretName}
                  disabled={Boolean(busy)}
                  placeholder="STRIPE_SECRET_KEY"
                  onChange={(e) => setManualSecretName(e.target.value)}
                  className={inputClass}
                />
              </label>
            )}

            {showHeaderOverride && (
              <label htmlFor={headerFieldID} className="block space-y-1 text-xs font-medium text-slate-700">
                <span>
                  HTTP header override <span className="font-normal text-slate-400">(optional)</span>
                </span>
                <input
                  id={headerFieldID}
                  type="text"
                  value={headerOverride}
                  disabled={Boolean(busy)}
                  placeholder="Authorization (Bearer <secret>)"
                  onChange={(e) => setHeaderOverride(e.target.value)}
                  className={inputClass}
                />
              </label>
            )}

            <label className="block space-y-1 text-xs font-medium text-slate-700">
              <FieldLabel required>Server URL</FieldLabel>
              <input
                className={inputClass}
                required
                type="url"
                pattern="https?://.*"
                placeholder="https://mcp.example.com"
                value={url}
                disabled={Boolean(busy)}
                onChange={(event) => setURL(event.target.value)}
              />
            </label>

            <div className="flex items-center gap-3 pt-2">
              <button className={buttonClass + " cursor-pointer"} disabled={Boolean(busy) || !bucketName} type="submit">
                Discover for bucket
              </button>
              <button type="button" disabled={Boolean(busy)} className="text-sm text-slate-500 cursor-pointer" onClick={onClose}>
                Cancel
              </button>
            </div>
          </form>
        )}
      </section>
    </div>,
    document.body,
  );
}

/** Opens MCP metadata using the same row-to-inspector flow as operation endpoints, showing canonical `<slug>/mcp:<op>` call IDs. */
function CatalogResourceRow({
  kind,
  item,
  callId,
  onSelect,
}: {
  kind: McpCatalogKind;
  item: McpCatalogItem;
  callId?: string;
  onSelect: () => void;
}) {
  const badge = catalogTypeBadges[kind];
  const rawKey = mcpItemKey(kind, item);
  // Display the canonical `<slug>/mcp:<op>` call ID when service slug metadata is present.
  const primaryIdentity = callId || rawKey;
  return (
    <button
      type="button"
      onClick={onSelect}
      className="block w-full px-4 py-4 text-left transition-colors hover:bg-slate-50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-slate-950 sm:px-5 cursor-pointer"
    >
      <span className="mb-1 flex items-start justify-between gap-3 sm:items-center">
        <span className="flex min-w-0 items-start gap-3 sm:items-center">
          <span className={`shrink-0 rounded px-1.5 py-0.5 text-xs font-bold ${badge.color}`}>{badge.label}</span>
          <code className="min-w-0 break-all text-sm text-slate-700">{primaryIdentity}</code>
        </span>
        <ChevronDown aria-hidden="true" className="h-4 w-4 shrink-0 -rotate-90 text-slate-400" />
      </span>
      {/* Retain original resource URI/template subtitle when distinct from the synthesized call ID. */}
      {callId && (kind === "resources" || kind === "resource_templates") && rawKey !== primaryIdentity && (
        <span className="mt-0.5 block break-all font-mono text-[11px] text-slate-400">{rawKey}</span>
      )}
      {/* Long provider copy is bounded in the list and available in full inside the inspector. */}
      {item.description && <span className="mt-1 block line-clamp-3 whitespace-pre-wrap text-xs text-slate-500">{item.description}</span>}
    </button>
  );
}

/** Mirrors operation resource groups while keeping each MCP capability independently collapsible. */
function CatalogResourceGroup({
  kind,
  label,
  items,
  callIdMap,
  onSelect,
}: {
  kind: McpCatalogKind;
  label: string;
  items: McpCatalogItem[];
  callIdMap: Map<string, { operationName: string; callId: string }>;
  onSelect: (kind: McpCatalogKind, item: McpCatalogItem) => void;
}) {
  const [expanded, setExpanded] = useState(true);
  return (
    <div>
      <button
        type="button"
        aria-expanded={expanded}
        onClick={() => setExpanded(!expanded)}
        className="flex w-full items-center gap-2 border-y border-slate-100 bg-slate-50 px-4 py-2.5 text-left text-xs text-slate-600 hover:bg-slate-100 sm:px-5"
      >
        <ChevronDown aria-hidden="true" className={`h-4 w-4 text-slate-400 ${expanded ? "" : "-rotate-90"}`} />
        <span className="font-semibold uppercase tracking-wider">{label}</span>
        <span className="text-slate-400">({items.length})</span>
      </button>
      {/* Collapsing a group affects presentation only; its snapshot and filters are preserved. */}
      {expanded && (
        <div className="divide-y divide-slate-100">
          {items.map((item) => {
            const key = mcpItemKey(kind, item);
            const resolved = callIdMap.get(`${kind}:${key}`);
            return (
              <CatalogResourceRow
                key={key}
                kind={kind}
                item={item}
                callId={resolved?.callId}
                onSelect={() => onSelect(kind, item)}
              />
            );
          })}
        </div>
      )}
    </div>
  );
}

/** Shows the currently selected declaration and discards selection on a new catalog revision. */
function CatalogGroups({
  catalog,
  serviceSlug,
  query,
  kind,
}: {
  catalog?: McpCatalog;
  serviceSlug?: string;
  query: string;
  kind: McpCatalogKind | "all";
}) {
  const [selected, setSelected] = useState<{ kind: McpCatalogKind; item: McpCatalogItem } | null>(null);
  const callIdMap = useMemo(() => synthesizeMcpCatalogCallIdMap(serviceSlug, catalog), [serviceSlug, catalog]);
  // A discovery preview or refresh must never leave the previous definition open as current data.
  useEffect(() => setSelected(null), [catalog]);
  const sections = mcpCatalogSections.filter((section) => kind === "all" || section.kind === kind);
  const selectedCallId = selected
    ? callIdMap.get(`${selected.kind}:${mcpItemKey(selected.kind, selected.item)}`)?.callId
    : undefined;
  return (
    <>
      <div aria-label="MCP resources">
        {sections.map((section) => {
          // Unsupported and empty capabilities do not add empty resource groups to the catalog.
          const items = catalog?.supported?.[section.kind] ? filterMcpItems(catalog[section.kind] ?? [], query) : [];
          if (!items.length) return null;
          return (
            <CatalogResourceGroup
              key={section.kind}
              kind={section.kind}
              label={section.label}
              items={items}
              callIdMap={callIdMap}
              onSelect={(selectedKind, item) => setSelected({ kind: selectedKind, item })}
            />
          );
        })}
      </div>
      {/* Selection is metadata-only; inspecting a resource never contacts its URI. */}
      {selected && (
        <McpCatalogDetails
          key={`${selected.kind}:${mcpItemKey(selected.kind, selected.item)}`}
          kind={selected.kind}
          item={selected.item}
          callId={selectedCallId}
          onClose={() => setSelected(null)}
        />
      )}
    </>
  );
}

/** Presents a single endpoint-style list with intersecting metadata and resource-type filters. */
export function CatalogSections({
  catalog,
  serviceSlug,
  isDeferred,
  scopeLabel,
  actions,
  children,
}: {
  catalog?: McpCatalog;
  serviceSlug?: string;
  isDeferred?: boolean;
  scopeLabel?: string;
  actions?: ReactNode;
  children?: ReactNode;
}) {
  const [query, setQuery] = useState("");
  const [kind, setKind] = useState<McpCatalogKind | "all">("all");
  const sections = mcpCatalogSections.filter((section) => kind === "all" || section.kind === kind);
  const rows = sections.flatMap((section) =>
    catalog?.supported?.[section.kind]
      ? filterMcpItems(catalog[section.kind] ?? [], query).map((item) => ({ kind: section.kind, item }))
      : [],
  );
  const unsupported = kind !== "all" && !catalog?.supported?.[kind];

  return (
    <div className="min-w-0 rounded-xl border border-slate-200 bg-white">
      <ServiceCatalogHeader
        title="Explore MCP resources"
        description={
          scopeLabel
            ? `Browse MCP capabilities available to credential bucket "${scopeLabel}".`
            : "Browse tools, prompts, and resources available for this service."
        }
      >
        {actions}
      </ServiceCatalogHeader>
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 px-4 py-3 sm:px-5">
        <div className="relative w-full min-w-0 sm:w-auto sm:min-w-[250px] sm:flex-1">
          <Search aria-hidden="true" className="absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400" />
          <input
            aria-label="Search MCP catalog"
            className="w-full rounded-md border border-slate-300 py-1.5 pl-9 pr-8 text-sm focus:border-slate-500 focus:outline-none focus:ring-1 focus:ring-gray-500"
            placeholder="Search tools, prompts, resources…"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
          />
          {query && (
            <button
              type="button"
              aria-label="Clear MCP search"
              className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-600"
              onClick={() => setQuery("")}
            >
              ✕
            </button>
          )}
        </div>
        <Select
          aria-label="MCP resource type"
          density="compact"
          value={kind}
          onChange={(event) => setKind(event.target.value as McpCatalogKind | "all")}
          className="w-full text-xs text-slate-600 sm:w-auto"
        >
          <option value="all">All types</option>
          {mcpCatalogSections.map((section) => (
            <option key={section.kind} value={section.kind}>
              {section.label} ({catalog?.[section.kind]?.length ?? 0})
            </option>
          ))}
        </Select>
        <span role="status" className="text-xs text-slate-400">
          {rows.length} shown
        </span>
      </div>
      {children}
      <div className="divide-y divide-slate-100">
        <CatalogGroups catalog={catalog} serviceSlug={serviceSlug} query={query} kind={kind} />
        {catalog && rows.length === 0 && (
          <p className="p-8 text-center text-sm text-slate-500">
            {isDeferred
              ? "Endpoint-only MCP registration — select a credential bucket above and click Sync bucket catalog to discover the tools unlocked by that bucket."
              : unsupported
                ? "This server does not advertise this capability."
                : query.trim()
                  ? "No matching MCP capabilities."
                  : "This server reported no capabilities."}
          </p>
        )}
      </div>
    </div>
  );
}
