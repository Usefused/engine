import { CataloguePageHeader } from "~/components/layout/CataloguePageHeader";
import { hasAnyAppPermission } from "~/lib/current-actor-access";
import { useState, useEffect, useRef, useId } from "react";
import { Link, useNavigate, useSearchParams, type MetaFunction } from "@remix-run/react";
import { Archive as ArchiveIcon, Layers3, Package, Play, ServerCrash, Trash2, Loader2, Search, X, MoreHorizontal } from "lucide-react";
import { api } from "~/lib/api";
import { deactivateFamilyVersions, deleteAppFamilies, pruneSelectedFamilyIds, type AppVersionIdentity } from "~/lib/app-family-deactivation";
import { useToast } from "~/components/Toast";
import { AppRuntimeStatus } from "~/components/apps/AppRuntimeStatus";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasResourcePermission, hasWorkspacePermission } from "~/lib/current-actor-access";
import { AnchoredPopover } from "~/components/forms/AnchoredPopover";
import { CreateAppMenu } from "~/components/apps/CreateAppMenu";

/** Sets the document title for the Apps catalogue route. */
export const meta: MetaFunction = ({ matches }) => {
  const parentMeta = matches.filter((m) => m.id === "root").flatMap((m) => m.meta ?? []);
  return [
    ...parentMeta.filter((m) => !("title" in m)),
    { title: "Apps - Fused" },
  ];
};

interface AppCatalogueItem {
  app_id: string | null;
  app_family_id: string;
  name: string;
  version: string | null;
  version_count: number;
  kind: string;
  updated_at?: string;
  status: string | null;
  archived_at?: string;
}

type AppPage = { items: AppCatalogueItem[]; total: number };
type AppCatalogueState = "active" | "archive";
type AppLifecycleAction = "deprecate" | "restore";

const APP_PAGE_SIZE = 20;
const CAPABILITY_APP_KIND = "unified_app";

/** Resolves live or archived family discovery from URL state. */
function appCatalogueState(value: string | null): AppCatalogueState {
  // Only the explicit archive value may expose retired family history.
  if (value === "archive") return "archive";
  return "active";
}

/** Names the server-side catalogue scope currently searched by the text field. */
function appSearchPlaceholder(state: AppCatalogueState): string {
  // Archived discovery is distinct enough to name explicitly; the default keeps the concise label.
  if (state === "archive") return "Search archived apps...";
  return "Search apps...";
}

/** Returns the exact-version detail route for an App. */
function appDetailPath(appId: string): string {
  return `/integrations/unified-apps/${appId}`;
}

/** Reads one authorized App family page before server-side pagination. */
function readAppPage(query: string, page: number, state: AppCatalogueState): Promise<AppPage> {
  const document = `
    query Applications($kind: String!, $search: String!, $archived: Boolean!, $limit: Int!, $offset: Int!) {
      appFamilies(kind: $kind, search: $search, archived: $archived, limit: $limit, offset: $offset) {
        items {
          app_family_id
          app_id: latest_version_id
          name
          version: latest_version
          version_count
          kind
          updated_at
          status: latest_status
          archived_at
        }
        total
      }
    }
  `;
  return api
    .mcpGraphql<{ appFamilies: AppPage }>(document, {
      kind: CAPABILITY_APP_KIND,
      search: query.trim(),
      archived: state === "archive",
      limit: APP_PAGE_SIZE,
      offset: page * APP_PAGE_SIZE,
    })
    .then(({ appFamilies }) => appFamilies);
}

interface AppRowProps {
  app: AppCatalogueItem;
  canManage: boolean;
  selectedIds: string[];
  setSelectedIds: React.Dispatch<React.SetStateAction<string[]>>;
  onNavigate: (id: string) => void;
  onDeactivate: (id: string, name: string, version: string) => void;
  onDeleteApp: (app: AppCatalogueItem) => void;
  onLifecycle: (app: AppCatalogueItem, action: AppLifecycleAction) => void;
  archived: boolean;
}

/** Groups app metadata with its name and exposes the complete name when desktop text is truncated. */
function AppNameCell({ app, archived }: { app: AppCatalogueItem; archived: boolean }) {
  return (
    <div className="min-w-0">
      <div className="flex min-w-0 flex-wrap items-center gap-2 md:flex-nowrap">
        {/* Mobile names wrap; the native hover tooltip reveals truncated desktop names. */}
        <span title={app.name} className="block w-full min-w-0 whitespace-normal [overflow-wrap:anywhere] font-medium leading-5 text-slate-900 md:w-auto md:truncate md:font-semibold">{app.name}</span>
        <span className="rounded bg-violet-100 px-2 py-0.5 text-[10px] font-bold uppercase text-violet-700">Unified App</span>
      </div>
      {/* Archive rows describe deleted logical identities; live empty families remain eligible for explicit deletion. */}
      {archived ? (
        <span className="mt-0.5 block text-xs text-slate-400">Deleted</span>
      ) : app.status ? (
        <AppRuntimeStatus className="mt-0.5" status={app.status} />
      ) : (
        <span className="mt-0.5 block text-xs text-slate-400">No active versions</span>
      )}
      {/* Version metadata belongs directly to the identity on compact rows. */}
      <div className="mt-1.5 md:hidden"><AppVersionBadges app={app} /></div>
    </div>
  );
}

/** Keeps version metadata quiet beside mobile identities and explicit in desktop columns. */
function AppVersionBadges({ app }: { app: AppCatalogueItem }) {
  return (
    <div className="flex flex-wrap items-center gap-2">
      {/* Latest is catalogue metadata only; detail navigation remains pinned to its exact version ID. */}
      <span className="inline-flex items-center text-xs text-slate-500 md:px-2 md:py-0.5 md:rounded md:font-medium md:bg-slate-100 md:text-slate-700 md:border md:border-slate-200">
        {app.version ?? "—"}
      </span>
      <span className="text-xs text-slate-300 md:hidden" aria-hidden="true">·</span>
      <span className="text-xs text-slate-400">{app.version_count} {app.version_count === 1 ? "version" : "versions"}</span>
    </div>
  );
}

interface AppActionButtonsProps {
  app: AppCatalogueItem;
  onDeactivate: (id: string, name: string, version: string) => void;
  onDeleteApp: (app: AppCatalogueItem) => void;
  onLifecycle: (app: AppCatalogueItem, action: AppLifecycleAction) => void;
  archived: boolean;
  onAction?: () => void;
}

type AppRowAction = { label: string; icon: typeof Trash2; run: () => void; disabled?: boolean; destructive?: boolean };

/** Projects only reversible lifecycle transitions supported by the current immutable version. */
function appLifecycleActions(app: AppCatalogueItem, onLifecycle: AppActionButtonsProps["onLifecycle"]): AppRowAction[] {
  // Unrecognized states never acquire a guessed transition.
  const action = app.status === "active" ? "deprecate" : app.status === "deprecated" ? "restore" : null;
  // Unsupported lifecycle states have no reversible command to render.
  if (!action) return [];
  // Each state names its available reverse transition explicitly.
  const label = action === "deprecate" ? "Deprecate" : "Restore";
  const icon = action === "deprecate" ? ServerCrash : Play;
  return [{ label, icon, run: () => onLifecycle(app, action) }];
}

/** Defines one labeled options list shared across viewport sizes. */
function appRowActions({ app, onDeactivate, onDeleteApp, onLifecycle }: AppActionButtonsProps): AppRowAction[] {
  // Versionless families expose only name release, never version-scoped commands.
  if (!app.app_id || !app.version) {
    return [{ label: "Delete app", icon: ArchiveIcon, destructive: true, run: () => onDeleteApp(app) }];
  }
  const actions: AppRowAction[] = [];
  actions.push(...appLifecycleActions(app, onLifecycle));
  actions.push({ label: "Deactivate", icon: ArchiveIcon, run: () => onDeactivate(app.app_id!, app.name, app.version!) });
  // Full family deletion is available directly from every live manageable app row.
  actions.push({ label: "Delete app", icon: Trash2, destructive: true, run: () => onDeleteApp(app) });
  return actions;
}

/** Labels every authorized command inside the options disclosure. */
function AppActionButtons(props: AppActionButtonsProps) {
  const { archived, onAction } = props;
  // Archived history cannot acquire runtime or lifecycle actions through either presentation.
  if (archived) return null;
  const actions = appRowActions(props);
  return <div className="space-y-1 p-1.5">
    {actions.map(({ label, icon: Icon, run, disabled, destructive }, index) => <button key={label} type="button" title={label} aria-label={label} disabled={disabled}
      // Focus the first available command when the user opens options.
      autoFocus={index === actions.findIndex((action) => !action.disabled)}
      // Visually distinguish irreversible app deletion from non-destructive row commands.
      className={`flex min-h-11 w-full items-center gap-3 rounded-lg px-3 py-2 text-left text-sm disabled:opacity-40 ${destructive ? "text-red-600 hover:bg-red-50 focus:bg-red-50" : "text-slate-700 hover:bg-slate-50 focus:bg-slate-50"}`}
      onClick={(event) => {
        // A lifecycle command must not also navigate the row; confirmation stays with the route handlers.
        event.stopPropagation();
        onAction?.();
        run();
      }}>
      <Icon className="h-4 w-4 shrink-0" aria-hidden="true" />
      {/* Text labels keep destructive commands explicit at every viewport size. */}
      <span>{label}</span>
    </button>)}
  </div>;
}

/** Keeps lifecycle actions behind an explicit options control at every viewport size. */
function AppRowOptions(props: AppActionButtonsProps) {
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const id = useId();
  /** Dismisses options and restores the invoking control without performing an action. */
  function close() {
    setOpen(false);
    trigger.current?.focus();
  }
  // Read-only archive rows do not show an empty options trigger.
  if (props.archived) return null;
  return <div className="flex justify-end">
    <button ref={trigger} type="button" title="Options" aria-label={`Options for ${props.app.name}`} aria-expanded={open} aria-controls={id} aria-haspopup="dialog"
      className="flex h-11 w-11 items-center justify-center rounded-lg text-slate-500 hover:bg-slate-50 hover:text-slate-900"
      onClick={(event) => {
        // Disclosure is independent of opening the selected immutable version.
        event.stopPropagation();
        setOpen((previous) => !previous);
      }}><MoreHorizontal className="h-5 w-5" aria-hidden="true" /></button>
    {/* Portalling prevents the last row's options from being clipped by the catalogue border. */}
    {open && <AnchoredPopover anchor={trigger} onClose={close} width={192}>
      <div id={id} role="dialog" aria-label={`Options for ${props.app.name}`} onClick={(event) => {
        // Portal clicks still bubble through React; empty panel space must not open the underlying row.
        event.stopPropagation();
      }}><AppActionButtons {...props} onAction={close} /></div>
    </AnchoredPopover>}
  </div>;
}

/** Formats the latest app update or retained deletion date used by a catalogue row. */
function appCatalogueDate(app: AppCatalogueItem, archived: boolean): string {
  // Archived history uses the deletion event; live rows use the server-owned update timestamp.
  const value = archived ? app.archived_at : app.updated_at;
  // Missing family timestamps remain blank rather than inventing a lifecycle date.
  if (!value) return "";
  return new Date(value).toLocaleDateString(undefined, { month: "short", day: "numeric", year: "numeric" });
}

/** Returns cursor styling only when a row can navigate to an exact immutable version. */
function appRowCursor(appId: string | null): string {
  // Versionless live families and archived families have no detail route.
  return appId ? "cursor-pointer" : "cursor-default";
}

/** Keeps the family checkbox discoverable on all live manageable rows, including deactivated ones. */
function selectionControlOpacity(selectable: boolean, showCheckbox: boolean): string {
  // Read-only archive rows cannot participate in bulk lifecycle mutations.
  if (!selectable) return "pointer-events-none opacity-0";
  // Touch users cannot hover, so selection remains visible on small screens and whenever any row is checked.
  return showCheckbox ? "opacity-100" : "opacity-100 md:opacity-0 md:group-hover:opacity-100 md:focus-within:opacity-100";
}

/** Groups mobile identity and version metadata beside a secondary-action disclosure, preserving desktop columns. */
function AppRow({ app, canManage, selectedIds, setSelectedIds, onNavigate, onDeactivate, onDeleteApp, onLifecycle, archived }: AppRowProps) {
  const appId = app.app_id;
  const familyId = app.app_family_id;
  // Bulk selection tracks the logical family so both active and deactivated rows stay selectable across reloads.
  const selectable = !archived && canManage;
  const isSelected = selectable && selectedIds.includes(familyId);
  const showCheckbox = selectedIds.length > 0 || isSelected;
  return (
    <tr
      className={`grid grid-cols-[minmax(0,1fr)_56px] items-start md:table-row transition-colors group ${isSelected ? "bg-slate-50/80" : "hover:bg-slate-50/50"} ${appRowCursor(appId)}`}
      onClick={() => {
        // Family rows open the deterministic latest immutable version when one exists.
        if (appId) onNavigate(appId);
      }}
    >
      <td className="min-w-0 pl-3 pr-0 py-4 md:px-6 md:py-4">
        <div className="flex min-w-0 items-start gap-3 md:items-center">
          <div className="relative mt-0.5 w-5 h-5 shrink-0 md:mt-0 md:w-8 md:h-8">
            {/* Management controls require an exact family grant and never appear on read-only or archived rows. */}
            {selectable && (
              <label className={`absolute -left-3 -top-3 z-10 h-11 w-11 md:inset-0 md:h-8 md:w-8 md:bg-white/90 rounded flex items-center justify-center cursor-pointer transition-opacity duration-200 ${selectionControlOpacity(selectable, showCheckbox)}`} onClick={(e) => e.stopPropagation()}>
                <input
                  type="checkbox"
                  className="rounded border-slate-300 text-blue-600 focus:ring-blue-500 w-4 h-4 cursor-pointer"
                  checked={isSelected}
                  aria-label={`Select ${app.name}`}
                  onChange={() => {
                    // Toggle by family ID so deactivated rows remain selectable for bulk deletion.
                    setSelectedIds((prev) => prev.includes(familyId) ? prev.filter((i) => i !== familyId) : [...prev, familyId]);
                  }}
                />
              </label>
            )}
            <div className="absolute inset-0 rounded bg-blue-100 hidden md:flex items-center justify-center text-blue-600">
              <Layers3 className="w-4 h-4" />
            </div>
          </div>
          <AppNameCell app={app} archived={archived} />
        </div>
      </td>
      <td className="hidden min-w-0 px-3 py-4 md:table-cell">
        <AppVersionBadges app={app} />
      </td>
      <td className="hidden md:table-cell px-3 py-4 text-slate-500">
        {appCatalogueDate(app, archived)}
      </td>
      <td className="px-1 pt-1 text-right md:px-3 md:py-4">
        {/* Options retain the exact-family management permission and existing confirmation flow. */}
        {canManage &&
          <AppRowOptions app={app} onDeactivate={onDeactivate} onDeleteApp={onDeleteApp} onLifecycle={onLifecycle} archived={archived} />
        }
      </td>
    </tr>
  );
}

interface AppListContentProps {
  state: AppCatalogueState;
  canCreate: boolean;
  canManage: (app: AppCatalogueItem) => boolean;
  loading: boolean;
  searching: boolean;
  apps: AppCatalogueItem[];
  query: string;
  selectedIds: string[];
  setSelectedIds: React.Dispatch<React.SetStateAction<string[]>>;
  navigate: (path: string) => void;
  onDeactivate: (id: string, name: string, version: string) => void;
  onDeleteApp: (app: AppCatalogueItem) => void;
  onLifecycle: (app: AppCatalogueItem, action: AppLifecycleAction) => void;
}

/** Renders the empty catalogue without coupling it to lifecycle-state selection. */
function AppCatalogueEmpty({ state, query, canCreate }: { state: AppCatalogueState; query: string; canCreate: boolean }) {
  const archived = state === "archive";
  return (
    <div className="bg-white rounded-xl border border-slate-200 p-12 text-center">
      <div className="mx-auto mb-4 flex h-12 w-12 items-center justify-center text-slate-300"><Package className="h-6 w-6" /></div>
      {/* Lifecycle-aware copy distinguishes an empty history from a workspace that has never created an app. */}
      <h3 className="text-lg font-medium text-slate-900 mb-1">
        {query ? `No ${archived ? "archived " : ""}apps found` : archived ? "No archived apps" : "No apps yet"}
      </h3>
      <p className="text-slate-500 max-w-md mx-auto">
        {archived
          ? "Deleted apps appear here after their final version is deactivated and their family is removed."
          : query
          ? "No apps match your search."
          : "Create a Unified App to compose approved services into reusable capability functions."}
      </p>
      {/* Keep creation available directly from the empty state when permitted. */}
      {!archived && !query && canCreate && (
        <CreateAppMenu align="center" className="mt-5" />
      )}
    </div>
  );
}

/** Selects the loading, empty, or populated app-list presentation. */
function AppListContent({ state, canCreate, canManage, loading, searching, apps, query, selectedIds, setSelectedIds, navigate, onDeactivate, onDeleteApp, onLifecycle }: AppListContentProps) {
  const archived = state === "archive";
  // Loading and debounced search share one bounded placeholder to prevent stale rows from flashing.
  if (loading || searching) {
    return (
      <div className="flex flex-col items-center justify-center py-20 text-slate-400">
        <Loader2 className="w-8 h-8 text-blue-500 animate-spin mb-4" />
        <p className="animate-pulse font-medium text-slate-500">Loading apps...</p>
      </div>
    );
  }
  // The lifecycle-specific empty state explains whether creation or deletion history is absent.
  if (apps.length === 0) {
    return <AppCatalogueEmpty state={state} query={query} canCreate={canCreate} />;
  }
  // Every live manageable family—active or already deactivated—can participate in bulk deactivate/delete actions.
  const selectableIds = archived ? [] : apps.flatMap((app) => canManage(app) ? [app.app_family_id] : []);
  const allSelected = selectableIds.length > 0 && selectableIds.every((id) => selectedIds.includes(id));
  return (
    <div className="bg-white rounded-xl border border-slate-200 overflow-hidden md:overflow-x-auto">
      {/* Mobile rows use their full width; bounded desktop columns keep long names from pushing actions off-screen. */}
      <table className="block w-full text-left text-sm md:table md:table-fixed md:whitespace-nowrap">
        <thead className="block bg-slate-50 border-b border-slate-200 text-slate-500 md:table-header-group">
          <tr className="block md:table-row">
            <th className="block px-3 py-1 font-medium md:table-cell md:px-6 md:py-4">
              <div className="flex items-center gap-0 md:gap-3">
                {/* Keep touch selection discoverable and prevent selecting a page with no manageable families. */}
                <label className={`-ml-3 flex items-center justify-center w-11 h-11 md:ml-0 md:w-8 md:h-8 ${selectableIds.length > 0 ? "cursor-pointer" : "pointer-events-none opacity-0"}`}>
                  <div className={`transition-opacity duration-200 ${selectedIds.length > 0 ? "opacity-100" : "opacity-100 md:opacity-0 md:focus-within:opacity-100"}`}>
                    <input
                      type="checkbox"
                      className="rounded border-slate-300 text-blue-600 focus:ring-blue-500 w-4 h-4 cursor-pointer"
                      checked={allSelected}
                      aria-label="Select all apps on this page"
                      disabled={selectableIds.length === 0}
                      onChange={() => {
                        // Select-all toggles every manageable live family on the current page.
                        if (allSelected) {
                          setSelectedIds([]);
                        } else {
                          setSelectedIds(selectableIds);
                        }
                      }}
                    />
                  </div>
                </label>
                <span className="text-xs font-normal md:hidden">Select page</span><span className="hidden md:inline">App</span>
              </div>
            </th>
            <th className="hidden w-32 md:table-cell px-3 py-4 font-medium">Latest version</th>
            {/* Archived rows preserve deletion history instead of implying a live update. */}
            <th className="hidden w-32 md:table-cell px-3 py-4 font-medium">{archived ? "Deleted" : "Last updated"}</th>
            <th className="hidden w-16 md:table-cell px-3 py-4 font-medium text-right"><span className="sr-only">Options</span></th>
          </tr>
        </thead>
        <tbody className="block divide-y divide-slate-100 md:table-row-group">
          {apps.map((app) => (
            <AppRow
              key={app.app_family_id}
              app={app}
              canManage={canManage(app)}
              selectedIds={selectedIds}
              setSelectedIds={setSelectedIds}
              onNavigate={(id) => navigate(appDetailPath(id))}
              onDeactivate={onDeactivate}
              onDeleteApp={onDeleteApp}
              onLifecycle={onLifecycle}
              archived={archived}
            />
          ))}
        </tbody>
      </table>
    </div>
  );
}

/** Renders bounded page navigation from the server-reported total. */
function AppPagination({ page, total, onPage }: {
  page: number;
  total: number;
  onPage: (page: number) => void;
}) {
  const pageCount = Math.max(1, Math.ceil(total / APP_PAGE_SIZE));
  // A single page needs no navigation controls.
  if (pageCount <= 1) return null;
  return (
    <div className="flex flex-wrap items-center justify-between gap-3 text-sm text-slate-600">
      <span>Page {page + 1} of {pageCount}</span>
      <div className="flex items-center gap-2">
        <button
          type="button"
          disabled={page === 0}
          onClick={() => onPage(page - 1)}
          className="min-h-11 rounded-lg border border-slate-300 px-3 py-2 disabled:opacity-40 md:min-h-0 md:py-1.5"
        >
          Previous
        </button>
        <button
          type="button"
          disabled={page + 1 >= pageCount}
          onClick={() => onPage(page + 1)}
          className="min-h-11 rounded-lg border border-slate-300 px-3 py-2 disabled:opacity-40 md:min-h-0 md:py-1.5"
        >
          Next
        </button>
      </div>
    </div>
  );
}

/** Aligns app discovery with the shared catalogue header while keeping bulk lifecycle controls near the list. */
function AppsCatalogueHeader({
  canBrowseTemplates,
  canCreate,
  selectedCount,
  deactivatableCount,
  deactivating,
  deleting,
  onDeactivateSelected,
  onDeleteSelected,
}: {
  canBrowseTemplates: boolean;
  canCreate: boolean;
  selectedCount: number;
  deactivatableCount: number;
  deactivating: boolean;
  deleting: boolean;
  onDeactivateSelected: () => void;
  onDeleteSelected: () => void;
}) {
  const busy = deactivating || deleting;
  return <CataloguePageHeader title="Apps" icon={Layers3} description="Combine approved services into typed Fused App functions for onboarding, fulfillment, or reporting." actions={
    // Creation remains gated by the actor's Unified App creation permission.
    canCreate && <CreateAppMenu appearance="catalogue" />
  }>
    {/* Template discovery remains gated by catalogue read permission. */}
    {canBrowseTemplates && <Link className="inline-block text-sm font-medium text-[var(--brand-violet)] hover:underline" to="/integrations/unified-apps/templates">Browse Unified App templates</Link>}
    {/* Bulk lifecycle controls appear only for the user's current selection; deactivated rows still expose bulk deletion. */}
    {selectedCount > 0 && (
      <div className="flex flex-wrap items-center justify-end gap-2">
        {deactivatableCount > 0 && (
          <button
            type="button"
            onClick={onDeactivateSelected}
            disabled={busy}
            className="inline-flex items-center justify-center gap-2 rounded-lg border border-slate-300 bg-white px-4 py-2 text-sm font-medium text-slate-950 transition-colors hover:bg-slate-50 disabled:opacity-50"
          >
            <ArchiveIcon className="h-4 w-4" aria-hidden="true" />
            {deactivating ? "Deactivating..." : `Deactivate selected (${deactivatableCount})`}
          </button>
        )}
        <button
          type="button"
          onClick={onDeleteSelected}
          disabled={busy}
          className="inline-flex items-center justify-center gap-2 rounded-lg border border-red-200 bg-red-50 px-4 py-2 text-sm font-medium text-red-700 transition-colors hover:bg-red-100 disabled:opacity-50"
        >
          <Trash2 className="h-4 w-4" aria-hidden="true" />
          {deleting ? "Deleting..." : `Delete selected (${selectedCount})`}
        </button>
      </div>
    )}
  </CataloguePageHeader>;
}

/** Renders archive as the same compact checkbox filter used by other Fused catalogue lists. */
function AppArchiveFilter({ archived, onChange }: { archived: boolean; onChange: (state: AppCatalogueState) => void }) {
  /** Toggles between the live catalogue and retained family history. */
  const toggleArchive = () => {
    // The switch is binary: turning archive off always returns to the live catalogue.
    onChange(archived ? "active" : "archive");
  };

  return (
    <label className="inline-flex h-9 shrink-0 cursor-pointer items-center gap-1.5 px-1 text-sm text-slate-500 hover:text-slate-800">
      <input
        type="checkbox"
        checked={archived}
        onChange={toggleArchive}
        className="h-4 w-4 cursor-pointer rounded border-slate-300 text-blue-600 focus:ring-blue-500"
      />
      Archived
    </label>
  );
}

/** Renders the paged Apps catalogue with family lifecycle controls. */
export default function AppsCatalogue() {
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const [searchParams, setSearchParams] = useSearchParams();
  const state = appCatalogueState(searchParams.get("state"));
  const [apps, setApps] = useState<AppCatalogueItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [query, setQuery] = useState(searchParams.get("q") ?? "");
  const [searching, setSearching] = useState(false);
  const [page, setPage] = useState(0);
  const [total, setTotal] = useState(0);
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const requestID = useRef(0);
  const [isDeactivatingMultiple, setIsDeactivatingMultiple] = useState(false);
  const [isDeletingMultiple, setIsDeletingMultiple] = useState(false);
  const bulkMutationPending = useRef(false);
  const navigate = useNavigate();
  const canRead = hasAnyAppPermission(access, "read");
  const canCreate = hasWorkspacePermission(access, "app.unified_app.create");

  /** Checks lifecycle management for the exact family represented by one catalogue row. */
  const canManage = (app: AppCatalogueItem) => hasResourcePermission(access, "app.unified_app.manage", "APP", app.app_family_id);

  /** Loads one list or search page through the shared paged Engine contract. */
  const fetchApps = (search: string, pageNumber: number, preserveSelection = false) => {
    const currentRequest = ++requestID.current;
    // Creation does not imply read; an empty catalogue keeps permitted creation available.
    if (!canRead) { setApps([]); setTotal(0); setLoading(false); setSearching(false); return Promise.resolve(); }
    const isSearch = Boolean(search.trim());
    setLoading(!isSearch);
    setSearching(isSearch);
    setError("");
    return readAppPage(search, pageNumber, state)
      .then((result) => {
        // A slower response for an older search or state must not replace the current page.
        if (currentRequest !== requestID.current) return;
        // Deactivation or deletion can empty the last page; rewinding avoids presenting a
        // false empty state while earlier authorized results still exist.
        if (pageNumber > 0 && result.items.length === 0 && result.total > 0) {
          setPage(pageNumber - 1);
          return;
        }
        const loaded = result.items ?? [];
        setApps(loaded);
        setTotal(result.total);
        // Keep surviving families checked after deactivation/partial deletion; clear selection on navigation or filter changes.
        if (preserveSelection) {
          setSelectedIds((previous) => pruneSelectedFamilyIds(previous, loaded.map((item) => item.app_family_id)));
        } else {
          setSelectedIds([]);
        }
      })
      .catch((e) => {
        // Older failures belong to their original request and must not hide the current page.
        if (currentRequest !== requestID.current) return;
        setApps([]);
        setTotal(0);
        setError(e instanceof Error ? e.message : "Failed to load apps");
      })
      .finally(() => {
        // Only the latest read can clear the current loading state.
        if (currentRequest !== requestID.current) return;
        setLoading(false);
        setSearching(false);
      });
  };

  /** Selects the first page for an explicitly submitted search. */
  async function runSearch(q: string) {
    // Ignore blank submissions so clearing remains explicit.
    if (!q.trim()) return;
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      next.set("q", q);
      return next;
    }, { replace: true });
    // Changing pages triggers the shared effect; an already-first page needs
    // the explicit read so submitting can refresh without duplicate requests.
    if (page > 0) setPage(0);
    else await fetchApps(q, 0);
  }

  // Debounce live search queries while loading unfiltered pages immediately.
  useEffect(() => {
    if (!query.trim()) {
      fetchApps("", page);
      return;
    }
    const id = setTimeout(() => fetchApps(query, page), 400);
    return () => clearTimeout(id);
  }, [page, query, state, canRead]);

  /** Switches between live apps and retained deletion history. */
  function selectState(nextState: AppCatalogueState) {
    setPage(0);
    setSelectedIds([]);
    setSearchParams((previous) => {
      const next = new URLSearchParams(previous);
      // Live is the default so only Archive needs a persistent URL marker.
      if (nextState === "archive") next.set("state", "archive");
      else next.delete("state");
      return next;
    }, { replace: true });
  }

  /** Runs the current search immediately when the form is submitted. */
  function handleSearch(e: React.FormEvent) {
    e.preventDefault();
    runSearch(query);
  }

  /** Clears search state and lets the list effect load the first page. */
  function handleClear() {
    setQuery("");
    setPage(0);
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      next.delete("q");
      return next;
    }, { replace: true });
    setSelectedIds([]);
  }

  /** Uses unpaginated family discovery so older immutable versions cannot stay hidden behind a catalogue page. */
  const listFamilyVersions = async (familyId: string): Promise<AppVersionIdentity[]> => {
    const result = await api.mcpGraphql<{ appVersions: AppVersionIdentity[] }>(`
      query AppVersionsToDeactivate($familyId: String!) {
        appVersions(app_family_id: $familyId) { app_id }
      }
    `, { familyId });
    return result.appVersions;
  };

  /** Deactivates all reviewed immutable versions across selected manageable families while keeping rows checked. */
  const handleDeactivateFamilies = async (targets: AppCatalogueItem[]) => {
    // Prevent duplicate prompts and require exact family management permission for every selected target.
    if (bulkMutationPending.current || targets.length === 0 || targets.some((target) => !canManage(target))) return;
    bulkMutationPending.current = true;
    setIsDeactivatingMultiple(true);
    try {
      const result = await deactivateFamilyVersions(targets.map((target) => target.app_family_id), {
        listVersions: listFamilyVersions,
        /** Names the target scope and irreversible version count before any cleanup is dispatched. */
        confirm: (count) => {
          // A single-app action names its target; bulk actions name the reviewed app count.
          const subject = targets.length === 1 ? `Unified App "${targets[0].name}"` : `${targets.length} selected app(s)`;
          return toast.confirm(`Deactivate all ${count} version(s) of ${subject}? This permanently removes their runtimes. Their names remain reserved until you delete the apps.`);
        },
        deactivate: api.sdks.deactivate,
      });
      // Cancellation must not emit a success message or imply that runtime state changed.
      if (result.cancelled) return;
      // Partial cleanup and concurrent publication must never be presented as a fully stopped selection.
      if (result.failed > 0 || result.remaining !== 0) {
        // Unknown final state requires an explicit verification warning instead of a guessed count.
        const remaining = result.remaining === null ? "Could not verify the remaining versions. Refresh before retrying." : `${result.remaining} version(s) remain. Review them and retry.`;
        toast.error(`Deactivated ${result.removed} version(s); ${result.failed} request(s) failed. ${remaining}`);
      } else {
        toast.success(`All versions deactivated. ${targets.length} app(s) now have no remaining runtimes.`);
      }
    } catch (cause) {
      // Discovery failures occur before mutation and must remain visible to the operator.
      toast.error(`Could not deactivate selected apps: ${cause instanceof Error ? cause.message : "Unknown error"}`);
    } finally {
      bulkMutationPending.current = false;
      setIsDeactivatingMultiple(false);
      // Preserve ticked families across the refresh so the user can immediately delete them without re-selecting.
      await fetchApps(query, page, true);
    }
  };

  /** Deactivates one exact immutable version after explicit confirmation. */
  const handleDeactivate = async (id: string, name: string, version: string) => {
    const confirmed = await toast.confirm(`Deactivate Unified App "${name}" version "${version}"? This permanently removes its runtime.`);
    // No irreversible version cleanup may run after cancellation.
    if (!confirmed) return;
    try {
      await api.sdks.deactivate(id);
      await fetchApps(query, page, true);
      toast.success(`Unified App version "${name}" deactivated.`);
    } catch (err) {
      toast.error(`Failed to deactivate Unified App: ${err instanceof Error ? err.message : "Unknown error"}`);
    }
  };

  /** Permanently deletes one or more live manageable app families, deactivating any remaining versions first. */
  const handleDeleteFamilies = async (targets: AppCatalogueItem[]) => {
    // Prevent overlapping mutations and enforce exact family management permission for every target.
    if (bulkMutationPending.current || targets.length === 0 || targets.some((target) => !canManage(target))) return;
    bulkMutationPending.current = true;
    setIsDeletingMultiple(true);
    try {
      const result = await deleteAppFamilies(targets.map((target) => target.app_family_id), {
        listVersions: listFamilyVersions,
        confirm: ({ familyCount, versionCount }) => {
          // Single-app deletion names the target; bulk deletion reports exact family and version counts.
          if (familyCount === 1) {
            return toast.confirm(
              versionCount > 0
                ? `Delete Unified App "${targets[0].name}"? This permanently deactivates all ${versionCount} version(s) and removes its runtimes. Its name becomes reusable and its historical identity remains in Archive.`
                : `Delete Unified App "${targets[0].name}"? Its name becomes reusable and its historical identity remains in Archive.`
            );
          }
          return toast.confirm(
            versionCount > 0
              ? `Delete ${familyCount} app(s)? This permanently deactivates all ${versionCount} remaining version(s) and removes their runtimes. Their names become reusable and their historical identities remain in Archive.`
              : `Delete ${familyCount} app(s)? Their names become reusable and their historical identities remain in Archive.`
          );
        },
        deactivate: api.sdks.deactivate,
        archiveFamily: api.sdks.archiveFamily,
      });
      // Cancellation must leave every selected family and version untouched.
      if (result.cancelled) return;
      if (result.failedFamilies.length > 0) {
        toast.error(`Deleted ${result.deletedFamilies.length} of ${targets.length} app(s); ${result.failedFamilies.length} failed. Review the remaining selection and retry.`);
      } else if (targets.length === 1) {
        toast.success(`Unified App "${targets[0].name}" deleted and moved to Archive.`);
      } else {
        toast.success(`Deleted ${result.deletedFamilies.length} app(s) and moved them to Archive.`);
      }
    } catch (cause) {
      toast.error(`Failed to delete selected apps: ${cause instanceof Error ? cause.message : "Unknown error"}`);
    } finally {
      bulkMutationPending.current = false;
      setIsDeletingMultiple(false);
      // Prune deleted families from selection while leaving any failed families checked for retry.
      await fetchApps(query, page, true);
    }
  };

  /** Confirms and applies a reversible App lifecycle transition without leaving the catalogue. */
  const handleLifecycle = async (app: AppCatalogueItem, action: AppLifecycleAction) => {
    const label = action === "deprecate" ? "Deprecate" : "Restore";
    const confirmed = await toast.confirm(`${label} Unified App "${app.name}"?`);
    // Cancellation must leave the exact immutable version unchanged.
    if (!confirmed || !app.app_id) return;
    // Deprecation carries an operator message while restoration only needs immutable app identity.
    const document = action === "deprecate"
      ? `mutation($appId: String!, $message: String!) { deprecateApp(app_id: $appId, message: $message) }`
      : `mutation($appId: String!) { undeprecateApp(app_id: $appId) }`;
    try {
      await api.mcpGraphql(document, {
        appId: app.app_id,
        message: "A newer app version is available",
      });
      toast.success(`${app.name} ${action === "restore" ? "restored" : "deprecated"}.`);
      await fetchApps(query, page);
    } catch (cause) {
      toast.error(`${label} failed: ${cause instanceof Error ? cause.message : "Unknown error"}`);
    }
  };

  const selectedApps = state === "active" ? apps.filter((app) => canManage(app) && selectedIds.includes(app.app_family_id)) : [];
  const deactivatableApps = selectedApps.filter((app) => Boolean(app.app_id));

  /** Deactivates all versions of every currently checked app that still has active runtimes. */
  const handleDeactivateMultiple = async () => {
    // Only checked rows with remaining versions can be deactivated.
    if (deactivatableApps.length === 0) return;
    await handleDeactivateFamilies(deactivatableApps);
  };

  /** Deletes every currently checked live app family, whether active or already deactivated. */
  const handleDeleteMultiple = async () => {
    // Empty selections must not open a destructive confirmation.
    if (selectedApps.length === 0) return;
    await handleDeleteFamilies(selectedApps);
  };

  return (
    <div className="space-y-6">
      <AppsCatalogueHeader
        canBrowseTemplates={hasWorkspacePermission(access, "catalogue.read")}
        canCreate={canCreate && state === "active"}
        selectedCount={selectedApps.length}
        deactivatableCount={deactivatableApps.length}
        deactivating={isDeactivatingMultiple}
        deleting={isDeletingMultiple}
        onDeactivateSelected={handleDeactivateMultiple}
        onDeleteSelected={handleDeleteMultiple}
      />

      <div className="flex flex-col gap-3 sm:flex-row sm:items-center">
        <form
          onSubmit={handleSearch}
          className="relative min-w-0 flex-1"
        >
          <button
            type="submit"
            disabled={searching}
            className="absolute left-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-600 disabled:opacity-50 cursor-pointer"
            title="Search"
          >
            {searching ? (
              <Loader2 className="w-3.5 h-3.5 animate-spin" />
            ) : (
              <Search className="w-3.5 h-3.5" />
            )}
          </button>
          <input
            type="text"
            value={query}
            onChange={(e) => {
              setQuery(e.target.value);
              setPage(0);
            }}
            placeholder={appSearchPlaceholder(state)}
            className="w-full text-sm border border-slate-300 rounded-lg pl-9 pr-8 py-2 focus:outline-none focus:ring-2 focus:ring-blue-500"
          />
          {query && (
            <button
              type="button"
              onClick={handleClear}
              className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-600 cursor-pointer"
              aria-label="Clear search"
            >
              <X className="w-3.5 h-3.5" />
            </button>
          )}
        </form>
        <AppArchiveFilter archived={state === "archive"} onChange={selectState} />
      </div>

      {error && (
        <div className="mb-4 p-3 bg-red-50 border border-red-200 rounded-lg text-sm text-red-700">
          {error}
        </div>
      )}

      {/* Reserve the launcher footprint below the final row and pagination, including single-page searches. */}
      <div id="app-catalogue-panel" className="space-y-4 pb-24">
        <AppListContent
          state={state}
          canCreate={canCreate && state === "active"}
          canManage={canManage}
          loading={loading}
          searching={searching}
          apps={apps}
          query={query}
          selectedIds={selectedIds}
          setSelectedIds={setSelectedIds}
          navigate={navigate}
          onDeactivate={handleDeactivate}
          onDeleteApp={(app) => handleDeleteFamilies([app])}
          onLifecycle={handleLifecycle}
        />
        {!loading && !searching && <AppPagination page={page} total={total} onPage={setPage} />}
      </div>
    </div>
  );
}
