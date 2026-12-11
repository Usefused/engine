import { CataloguePageHeader } from "~/components/layout/CataloguePageHeader";
import { hasAnyAppPermission } from "~/lib/current-actor-access";
import { useState, useEffect, useRef, useId } from "react";
import { Link, useNavigate, useSearchParams, type MetaFunction } from "@remix-run/react";

export const meta: MetaFunction = ({ matches }) => {
  const parentMeta = matches.filter((m) => m.id === "root").flatMap((m) => m.meta ?? []);
  return [
    ...parentMeta.filter((m) => !('title' in m)),
    { title: "Apps - Fused" },
  ];
};
import { Archive as ArchiveIcon, Layers3, Download, Globe2, Package, Play, ServerCrash, TerminalSquare, Trash2, Loader2, Search, X, MoreHorizontal } from "lucide-react";
import { api } from "~/lib/api";
import { deactivateFamilyVersions, deleteAppFamilies, pruneSelectedFamilyIds, type AppVersionIdentity } from "~/lib/app-family-deactivation";
import { useToast } from "~/components/Toast";
import { AppRuntimeStatus } from "~/components/apps/AppRuntimeStatus";
import { formatAppDownloadCount } from "~/lib/app-downloads";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasResourcePermission, hasWorkspacePermission } from "~/lib/current-actor-access";
import { AnchoredPopover } from "~/components/forms/AnchoredPopover";
import { CreateAppMenu } from "~/components/apps/CreateAppMenu";

interface SdkListItem {
  app_id: string | null;
  app_family_id: string;
  name: string;
  description?: string;
  version: string | null;
  version_count: number;
  kind: "sdk" | "mcp" | "unified_app";
  delivery_mode?: "sdk" | "api";
  hosted_mcp?: boolean;
  target_type: string;
  target_language?: string;
  sandbox_url?: string;
  is_downloadable?: boolean;
  has_update_available?: boolean;
  has_deprecated_endpoints?: boolean;
  updated_at?: string;
  killed_at?: string;
  downloads?: string | null;
  status: string | null;
  archived_at?: string;
}

type SdkPage = { items: SdkListItem[]; total: number };
type AppCatalogueState = "active" | "archive";
type AppCatalogueType = "mcp" | "unified_app" | "sdk" | "api";
type McpLifecycleAction = "deprecate" | "restore";

const SDK_PAGE_SIZE = 20;
const APP_CATALOGUE_TYPES: Array<{ type: AppCatalogueType; label: string }> = [
  { type: "mcp", label: "MCP" },
  { type: "unified_app", label: "Unified App" },
  { type: "sdk", label: "SDK" },
  { type: "api", label: "REST" },
];

/** Resolves one visible app type without broadening an invalid URL to every family. */
function appCatalogueType(value: string | null): AppCatalogueType {
  // The first tab is the default for an untyped or unknown catalogue URL.
  return APP_CATALOGUE_TYPES.find((item) => item.type === value)?.type ?? "mcp";
}

/** Resolves live or archived family discovery from URL state. */
function appCatalogueState(value: string | null): AppCatalogueState {
  // Only the explicit archive value may expose retired family history.
  if (value === "archive") return "archive";
  return "active";
}

/** Names the server-side catalogue scope currently searched by the text field. */
function appSearchPlaceholder(state: AppCatalogueState): string {
  // Archived discovery is distinct enough to name explicitly; the default keeps the established concise label.
  if (state === "archive") return "Search archived apps...";
  return "Search apps...";
}

/** Returns the existing exact-version detail route for the row's runtime adapter. */
function appDetailPath(app: SdkListItem, appId: string): string {
  // Hosted source uses its own detail surface and the same family lifecycle.
  if (app.kind === "unified_app") return `/integrations/unified-apps/${appId}`;
  // MCP retains its transport-specific detail controls; SDK and REST share the SDK-kind detail projection.
  if (app.target_type === "mcp") return `/integrations/mcp/${appId}`;
  return `/integrations/sdks/${appId}`;
}

/** Describes the delivery-specific state removed by app deactivation. */
function appRemovalScope(targetType: string, plural = false): string {
  // Generated SDKs own package artifacts in addition to the runtime shared by every app view.
  if (targetType === "sdk") return plural ? "runtimes and packages" : "runtime and package";
  return plural ? "runtimes" : "runtime";
}

/** Converts persisted kind and delivery metadata into the row's user-facing delivery type. */
function appTargetType(app: Pick<SdkListItem, "kind" | "delivery_mode">): "sdk" | "mcp" | "api" | "unified_app" {
  // Hosted source remains a distinct persisted kind.
  if (app.kind === "unified_app") return "unified_app";
  // MCP owns its runtime adapter; SDK-kind families split only by generated-package or direct-REST delivery.
  if (app.kind === "mcp") return "mcp";
  return app.delivery_mode === "api" ? "api" : "sdk";
}

/** Returns concise product copy for one delivery type without changing family identity. */
function appTypeLabel(targetType: string): string {
  // Hosted source is labelled independently from delivery adapters.
  if (targetType === "unified_app") return "Unified App";
  // Labels describe the remaining delivery adapters.
  if (targetType === "mcp") return "MCP server";
  if (targetType === "api") return "REST API";
  return "SDK";
}

/** Reads one authorized, type-filtered application page before server-side pagination. */
function readAppPage(query: string, page: number, state: AppCatalogueState, type: AppCatalogueType): Promise<SdkPage> {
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
          delivery_mode
          hosted_mcp
          target_language
          updated_at
          status: latest_status
          archived_at
          downloads
        }
        total
      }
    }
  `;
  return api
    .mcpGraphql<{ appFamilies: SdkPage }>(document, {
      kind: type,
      search: query.trim(),
      archived: state === "archive",
      limit: SDK_PAGE_SIZE,
      offset: page * SDK_PAGE_SIZE,
    })
    .then(({ appFamilies }) => appFamilies);
}

/** Displays the actual immutable package emitter, including unknown future targets. */
function LanguageBadge({ targetLanguage }: { targetLanguage?: string }) {
  // Go packages must not inherit the historical TypeScript fallback badge.
  if (targetLanguage === "go") return <span className="inline-flex items-center justify-center w-5 h-5 text-cyan-600 text-xs font-bold" title="Go" aria-label="Go">Go</span>;
  // Unknown emitters remain visible instead of being mislabeled as TypeScript.
  if (targetLanguage && targetLanguage !== "typescript" && targetLanguage !== "python") return <span title={targetLanguage}>{targetLanguage}</span>;
  // Python retains its recognizable language mark.
  if (targetLanguage === "python") {
    return (
      <span className="inline-flex items-center justify-center w-5 h-5" title="Python" aria-label="Python">
        <svg viewBox="0 0 32 32" className="w-3.5 h-3.5 shrink-0" aria-hidden="true">
          <path fill="#3776AB" d="M15.9 3c-6.3 0-5.9 2.7-5.9 2.7v2.8h6v.9H7.6S3 8.9 3 15.9 7 22.6 7 22.6h2.4v-3.4s-.1-4 4-4h6.7s3.7.1 3.7-3.5V5.9S24.4 3 18 3h-2.1Zm-3.3 2a1.2 1.2 0 1 1 0 2.3 1.2 1.2 0 0 1 0-2.3Z"/>
          <path fill="#FFD43B" d="M16.1 29c6.3 0 5.9-2.7 5.9-2.7v-2.8h-6v-.9h8.4s4.6.5 4.6-6.5-4-6.7-4-6.7h-2.4v3.4s.1 4-4 4H12s-3.7-.1-3.7 3.5v5.8S7.6 29 14 29h2.1Zm3.3-2a1.2 1.2 0 1 1 0-2.3 1.2 1.2 0 0 1 0 2.3Z"/>
        </svg>
      </span>
    );
  }

  return (
    <span className="inline-flex items-center justify-center w-5 h-5" title="TypeScript" aria-label="TypeScript">
      <svg viewBox="0 0 32 32" className="w-3.5 h-3.5 shrink-0" aria-hidden="true">
        <rect x="3" y="3" width="26" height="26" rx="3" fill="#3178C6" />
        <path fill="#fff" d="M11.3 13.1h9.8v2.2h-3.7V26h-2.4V15.3h-3.7v-2.2Zm10.6 0h-2.4v8.5c0 2.5 1.3 4.4 4.7 4.4 1.2 0 2.5-.3 3.5-.8v-2.1c-.9.5-1.8.8-2.7.8-1.7 0-3.1-.8-3.1-2.6v-8.2Z"/>
      </svg>
    </span>
  );
}

interface SdkRowProps {
  sdk: SdkListItem;
  showDownloads: boolean;
  canManage: boolean;
  selectedIds: string[];
  setSelectedIds: React.Dispatch<React.SetStateAction<string[]>>;
  onNavigate: (id: string) => void;
  onDownload: (id: string, name: string, version: string) => void;
  onDeactivate: (id: string, name: string, version: string) => void;
  onDeleteApp: (sdk: SdkListItem) => void;
  onMcpLifecycle: (sdk: SdkListItem, action: McpLifecycleAction) => void;
  archived: boolean;
}

/** Groups app metadata with its name and exposes the complete name when desktop text is truncated. */
function SdkNameCell({ sdk, archived }: { sdk: SdkListItem; archived: boolean }) {
  return (
    <div className="min-w-0">
      <div className="flex min-w-0 flex-wrap items-center gap-2 md:flex-nowrap">
        {/* Mobile names wrap; the native hover tooltip reveals truncated desktop names. The MCP tab already supplies its type. */}
        <span title={sdk.name} className="block w-full min-w-0 whitespace-normal [overflow-wrap:anywhere] font-medium leading-5 text-slate-900 md:w-auto md:truncate md:font-semibold">{sdk.name}</span>
        {/* Hosted source has a distinct identity in the shared app catalogue. */}
        {sdk.target_type === "unified_app" && <span className="rounded bg-violet-100 px-2 py-0.5 text-[10px] font-bold uppercase text-violet-700">Unified App</span>}
        {/* One combined family advertises MCP alongside its SDK and REST badges. */}
        {sdk.hosted_mcp && sdk.target_type !== "mcp" && (
          <span className="inline-flex items-center px-2 py-0.5 rounded text-[10px] font-bold bg-violet-100 text-violet-700 uppercase tracking-wider">MCP</span>
        )}
        {sdk.target_type !== "mcp" && (
          <span className="inline-flex items-center px-2 py-0.5 rounded text-[10px] font-bold bg-emerald-100 text-emerald-700 uppercase tracking-wider">
            REST
          </span>
        )}
        {sdk.target_type === "sdk" && (
          <LanguageBadge targetLanguage={sdk.target_language} />
        )}
      </div>
      {/* Archive rows describe deleted logical identities; live empty families remain eligible for explicit deletion. */}
      {archived ? (
		<span className="mt-0.5 block text-xs text-slate-400">Deleted</span>
	  ) : sdk.status ? (
		<AppRuntimeStatus className="mt-0.5" status={sdk.status} />
	  ) : (
		<span className="mt-0.5 block text-xs text-slate-400">No active versions</span>
	  )}
      {/* Version metadata belongs directly to the identity on compact rows. */}
      <div className="mt-1.5 md:hidden"><SdkVersionBadges sdk={sdk} /></div>
    </div>
  );
}

/** Renders the adapter-specific glyph inside the shared app row container. */
function AppCatalogueIcon({ view }: { view: string }) {
  // The icon mirrors the active delivery surface without changing app-family identity.
  if (view === "mcp") return <TerminalSquare className="w-4 h-4" />;
  if (view === "api") return <Globe2 className="w-4 h-4" />;
  return <Package className="w-4 h-4" />;
}

/** Keeps version metadata quiet beside mobile identities and explicit in desktop columns. */
function SdkVersionBadges({ sdk }: { sdk: SdkListItem }) {
  return (
    <div className="flex flex-wrap items-center gap-2">
      {/* Latest is catalogue metadata only; detail navigation remains pinned to its exact version ID. */}
      <span className="inline-flex items-center text-xs text-slate-500 md:px-2 md:py-0.5 md:rounded md:font-medium md:bg-slate-100 md:text-slate-700 md:border md:border-slate-200">
        {sdk.version ?? "—"}
      </span>
      <span className="text-xs text-slate-300 md:hidden" aria-hidden="true">·</span>
      <span className="text-xs text-slate-400">{sdk.version_count} {sdk.version_count === 1 ? "version" : "versions"}</span>
      {sdk.killed_at && (
        <span className="inline-flex items-center px-2 py-0.5 rounded text-xs font-medium bg-slate-100 text-slate-500 border border-slate-200">
          Killed
        </span>
      )}
      {sdk.has_deprecated_endpoints && (
        <span className="inline-flex items-center px-2 py-0.5 rounded text-[10px] font-bold bg-red-100 text-red-700 border border-red-200 uppercase tracking-wider">
          Deprecated Endpoints
        </span>
      )}
      {sdk.has_update_available && (
        <span className="inline-flex items-center px-2 py-0.5 rounded text-[10px] font-bold bg-green-100 text-green-700 border border-green-200 uppercase tracking-wider">
          Update Available
        </span>
      )}
    </div>
  );
}

interface SdkActionButtonsProps {
  sdk: SdkListItem;
  onDownload: (id: string, name: string, version: string) => void;
  onDeactivate: (id: string, name: string, version: string) => void;
  onDeleteApp: (sdk: SdkListItem) => void;
  onMcpLifecycle: (sdk: SdkListItem, action: McpLifecycleAction) => void;
  archived: boolean;
  onAction?: () => void;
}

type AppRowAction = { label: string; icon: typeof Trash2; run: () => void; disabled?: boolean; destructive?: boolean };

/** Projects only reversible MCP transitions supported by the current immutable version. */
function mcpRowActions(sdk: SdkListItem, onMcpLifecycle: SdkActionButtonsProps["onMcpLifecycle"]): AppRowAction[] {
  // Other adapters have no MCP lifecycle controls.
  if (sdk.target_type !== "mcp") return [];
  // Unrecognized states never acquire a guessed transition.
  const action = sdk.status === "active" ? "deprecate" : sdk.status === "deprecated" ? "restore" : null;
  // Unsupported lifecycle states have no reversible command to render.
  if (!action) return [];
  // Each state names its available reverse transition explicitly.
  const label = action === "deprecate" ? "Deprecate" : "Restore";
  const icon = action === "deprecate" ? ServerCrash : Play;
  // The route still owns lifecycle confirmation and persistence.
  return [{ label, icon, run: () => onMcpLifecycle(sdk, action) }];
}

/** Defines one labeled options list shared across viewport sizes. */
function appRowActions({ sdk, onDownload, onDeactivate, onDeleteApp, onMcpLifecycle }: SdkActionButtonsProps): AppRowAction[] {
  // Versionless families expose only name release, never version-scoped commands.
  if (!sdk.app_id || !sdk.version) {
    return [{ label: "Delete app", icon: ArchiveIcon, destructive: true, run: () => onDeleteApp(sdk) }];
  }
  const actions: AppRowAction[] = [];
  // Only generated SDKs have packages; unavailable packages remain visibly disabled.
  if (sdk.target_type === "sdk") {
    actions.push({ label: "Download", icon: Download, disabled: !sdk.is_downloadable, run: () => onDownload(sdk.app_id!, sdk.name, sdk.version!) });
  }
  actions.push(...mcpRowActions(sdk, onMcpLifecycle));
  // MCP rows represent the whole server; other adapters retain their existing version action.
  const deactivateLabel = sdk.target_type === "mcp" ? "Deactivate all" : "Deactivate";
  actions.push({ label: deactivateLabel, icon: ArchiveIcon, run: () => onDeactivate(sdk.app_id!, sdk.name, sdk.version!) });
  // Full family deletion is available directly from every live manageable app row across all app types.
  actions.push({ label: "Delete app", icon: Trash2, destructive: true, run: () => onDeleteApp(sdk) });
  return actions;
}

/** Labels every authorized command inside the options disclosure. */
function SdkActionButtons(props: SdkActionButtonsProps) {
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
function SdkRowOptions(props: SdkActionButtonsProps) {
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
    <button ref={trigger} type="button" title="Options" aria-label={`Options for ${props.sdk.name}`} aria-expanded={open} aria-controls={id} aria-haspopup="dialog"
      className="flex h-11 w-11 items-center justify-center rounded-lg text-slate-500 hover:bg-slate-50 hover:text-slate-900"
      onClick={(event) => {
        // Disclosure is independent of opening the selected immutable version.
        event.stopPropagation();
        setOpen((previous) => !previous);
      }}><MoreHorizontal className="h-5 w-5" aria-hidden="true" /></button>
    {/* Portalling prevents the last row's options from being clipped by the catalogue border. */}
    {open && <AnchoredPopover anchor={trigger} onClose={close} width={192}>
      <div id={id} role="dialog" aria-label={`Options for ${props.sdk.name}`} onClick={(event) => {
        // Portal clicks still bubble through React; empty panel space must not open the underlying row.
        event.stopPropagation();
      }}><SdkActionButtons {...props} onAction={close} /></div>
    </AnchoredPopover>}
  </div>;
}

/** Formats the latest app update or retained deletion date used by a catalogue row. */
function appCatalogueDate(sdk: SdkListItem, archived: boolean): string {
  // Archived history uses the deletion event; live rows use the server-owned update timestamp.
  const value = archived ? sdk.archived_at : sdk.updated_at;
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
function SdkRow({ sdk, showDownloads, canManage, selectedIds, setSelectedIds, onNavigate, onDownload, onDeactivate, onDeleteApp, onMcpLifecycle, archived }: SdkRowProps) {
  const appId = sdk.app_id;
  const familyId = sdk.app_family_id;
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
                  aria-label={`Select ${sdk.name}`}
                  onChange={() => {
                    // Toggle by family ID so deactivated rows remain selectable for bulk deletion.
                    setSelectedIds(prev => prev.includes(familyId) ? prev.filter(i => i !== familyId) : [...prev, familyId]);
                  }}
                />
              </label>
            )}
            <div className="absolute inset-0 rounded bg-blue-100 hidden md:flex items-center justify-center text-blue-600">
              <AppCatalogueIcon view={sdk.target_type} />
            </div>
          </div>
		  <SdkNameCell sdk={sdk} archived={archived} />
        </div>
      </td>
      <td className="hidden min-w-0 px-3 py-4 md:table-cell">
        <SdkVersionBadges sdk={sdk} />
      </td>
      {/* Download metrics describe generated packages, so only the SDK catalogue includes this cell. */}
      {showDownloads && <td className="hidden md:table-cell px-3 py-4 text-slate-500 font-medium">
        {formatAppDownloadCount(sdk.downloads)}
      </td>}
      <td className="hidden md:table-cell px-3 py-4 text-slate-500">
        {appCatalogueDate(sdk, archived)}
      </td>
      <td className="px-1 pt-1 text-right md:px-3 md:py-4">
        {/* Options retain the exact-family management permission and existing confirmation flow. */}
        {canManage &&
          <SdkRowOptions sdk={sdk} onDownload={onDownload} onDeactivate={onDeactivate} onDeleteApp={onDeleteApp} onMcpLifecycle={onMcpLifecycle} archived={archived} />
        }
      </td>
    </tr>
  );
}

interface SdkListContentProps {
  showDownloads: boolean;
	state: AppCatalogueState;
  canCreate: boolean;
  canManage: (sdk: SdkListItem) => boolean;
  loading: boolean;
  searching: boolean;
  sdks: SdkListItem[];
  query: string;
  selectedIds: string[];
  setSelectedIds: React.Dispatch<React.SetStateAction<string[]>>;
  navigate: (path: string) => void;
  onDownload: (id: string, name: string, version: string) => void;
  onDeactivate: (id: string, name: string, version: string) => void;
  onDeleteApp: (sdk: SdkListItem) => void;
  onMcpLifecycle: (sdk: SdkListItem, action: McpLifecycleAction) => void;
}

/** Renders the unified empty catalogue without coupling it to lifecycle-state selection. */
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
          : "Create an app to give it reusable access to selected services and operations."}
      </p>
	  {/* Creation stays in one catalogue while the menu makes the delivery adapter explicit. */}
	  {!archived && !query && canCreate && (
		<CreateAppMenu align="center" className="mt-5" />
      )}
    </div>
  );
}

/** Selects the loading, empty, or populated app-list presentation. */
function SdkListContent({ showDownloads, state, canCreate, canManage, loading, searching, sdks, query, selectedIds, setSelectedIds, navigate, onDownload, onDeactivate, onDeleteApp, onMcpLifecycle }: SdkListContentProps) {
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
  if (sdks.length === 0) {
	return <AppCatalogueEmpty state={state} query={query} canCreate={canCreate} />;
  }
  // Every live manageable family—active or already deactivated—can participate in bulk deactivate/delete actions.
  const selectableIds = archived ? [] : sdks.flatMap((sdk) => canManage(sdk) ? [sdk.app_family_id] : []);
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
                  <div className={`transition-opacity duration-200 ${selectedIds.length > 0 ? 'opacity-100' : 'opacity-100 md:opacity-0 md:focus-within:opacity-100'}`}>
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
            {/* Keep headers aligned with the SDK-only package metrics in each row. */}
            {showDownloads && <th className="hidden w-24 md:table-cell px-3 py-4 font-medium">Downloads</th>}
			{/* Archived rows preserve deletion history instead of implying a live update. */}
            <th className="hidden w-32 md:table-cell px-3 py-4 font-medium">{archived ? "Deleted" : "Last updated"}</th>
            <th className="hidden w-16 md:table-cell px-3 py-4 font-medium text-right"><span className="sr-only">Options</span></th>
          </tr>
        </thead>
        <tbody className="block divide-y divide-slate-100 md:table-row-group">
          {sdks.map((sdk) => (
            <SdkRow
              key={sdk.app_family_id}
              sdk={sdk}
              showDownloads={showDownloads}
              canManage={canManage(sdk)}
              selectedIds={selectedIds}
              setSelectedIds={setSelectedIds}
              onNavigate={(id) => navigate(appDetailPath(sdk, id))}
              onDownload={onDownload}
              onDeactivate={onDeactivate}
              onDeleteApp={onDeleteApp}
              onMcpLifecycle={onMcpLifecycle}
              archived={archived}
            />
          ))}
        </tbody>
      </table>
    </div>
  );
}

/** Renders bounded page navigation from the server-reported total. */
function SdkPagination({ page, total, onPage }: {
  page: number;
  total: number;
  onPage: (page: number) => void;
}) {
  const pageCount = Math.max(1, Math.ceil(total / SDK_PAGE_SIZE));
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
  type,
  canBrowseTemplates,
  canCreate,
  selectedCount,
  deactivatableCount,
  deactivating,
  deleting,
  onDeactivateSelected,
  onDeleteSelected,
}: {
  type: AppCatalogueType;
  canBrowseTemplates: boolean;
  canCreate: boolean;
  selectedCount: number;
  deactivatableCount: number;
  deactivating: boolean;
  deleting: boolean;
  onDeactivateSelected: () => void;
  onDeleteSelected: () => void;
}) {
  // Unified Apps explain their coordination role; other tabs share the app catalogue introduction.
  const description = type === "unified_app" ? "Combine approved services into one typed action for onboarding, fulfillment, or reporting." : "Choose which agents and service operations an app can use.";
  const busy = deactivating || deleting;
  return <CataloguePageHeader title="Apps" icon={Layers3} description={description} actions={
    // The menu retains the per-type creation permissions rather than defaulting to one app kind.
    canCreate && <CreateAppMenu appearance="catalogue" />
  }>
    {/* Template discovery remains scoped to the Unified App tab and its read permission. */}
    {type === "unified_app" && canBrowseTemplates && <Link className="inline-block text-sm font-medium text-[var(--brand-violet)] hover:underline" to="/integrations/unified-apps/templates">Browse Unified App templates</Link>}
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

/** Fits the four app types on narrow phones while retaining horizontal scrolling at tighter widths. */
function AppCatalogueTypeTabs({ selected, onSelect }: { selected: AppCatalogueType; onSelect: (type: AppCatalogueType) => void }) {
  return <div role="tablist" aria-label="App type" className="fused-tabs-scroll gap-1 md:gap-2 border-b border-slate-200 pb-3">
    {/* Every tab controls the same server-filtered result panel. */}
    {APP_CATALOGUE_TYPES.map((item) => <button key={item.type} id={`app-type-${item.type}`} type="button" role="tab" aria-controls="app-catalogue-panel" aria-selected={selected === item.type} onClick={() => onSelect(item.type)} className={`rounded-lg px-3 md:px-4 py-2 text-sm font-medium ${selected === item.type ? "bg-slate-950 text-white" : "text-slate-600 hover:bg-slate-100"}`}>{item.label}</button>)}
  </div>;
}

/** Renders archive as the same compact checkbox filter used by other Fused catalogue lists. */
function AppArchiveFilter({ archived, onChange }: { archived: boolean; onChange: (state: AppCatalogueState) => void }) {
  /** Toggles only the selected app type between its live catalogue and retained family history. */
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

/** Renders the shared paged app catalogue with type-scoped lifecycle controls. */
export default function SdkHistory() {
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const [searchParams, setSearchParams] = useSearchParams();
	const state = appCatalogueState(searchParams.get("state"));
  const type = appCatalogueType(searchParams.get("type"));
  const [sdks, setSdks] = useState<SdkListItem[]>([]);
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
  const canCreate = ["sdk", "mcp", "api", "unified_app"].some((kind) => hasWorkspacePermission(access, `app.${kind}.create`));

  /** Checks lifecycle management for the exact family represented by one catalogue row. */
  const canManage = (sdk: SdkListItem) => hasResourcePermission(access, `app.${appTargetType(sdk)}.manage`, "APP", sdk.app_family_id);

  /** Loads one list or search page through the same paged contract. */
  const fetchSdks = (search: string, pageNumber: number, preserveSelection = false) => {
    const currentRequest = ++requestID.current;
    // Creation does not imply read; an empty catalogue keeps permitted creation available.
    if (!canRead) { setSdks([]); setTotal(0); setLoading(false); setSearching(false); return Promise.resolve(); }
    const isSearch = Boolean(search.trim());
    setLoading(!isSearch);
    setSearching(isSearch);
    setError("");
	return readAppPage(search, pageNumber, state, type)
      .then(result => {
        // A slower response for a previous tab must not replace the selected type's page.
        if (currentRequest !== requestID.current) return;
        // Deactivation or deletion can empty the last page; rewinding avoids presenting a
        // false empty state while earlier authorized results still exist.
        if (pageNumber > 0 && result.items.length === 0 && result.total > 0) {
          setPage(pageNumber - 1);
          return;
        }
        // The selected tab filters families; persisted metadata still determines each row's delivery surface.
        const loaded = (result.items ?? []).map(item => ({
          ...item,
          target_type: appTargetType(item),
          is_downloadable: item.kind === "sdk" && item.delivery_mode !== "api",
          downloads: item.kind === "sdk" && item.delivery_mode !== "api" ? item.downloads : null,
        }));
        setSdks(loaded);
        setTotal(result.total);
        // Keep surviving families checked after deactivation/partial deletion; clear selection on navigation or filter changes.
        if (preserveSelection) {
          setSelectedIds((previous) => pruneSelectedFamilyIds(previous, loaded.map((item) => item.app_family_id)));
        } else {
          setSelectedIds([]);
        }
      })
      .catch(e => {
        // Older failures belong to their original tab and must not hide the current page.
        if (currentRequest !== requestID.current) return;
        setSdks([]);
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
    if (!q.trim()) return;
    setSearchParams(prev => {
      const next = new URLSearchParams(prev);
      next.set("q", q);
      return next;
    }, { replace: true });
    // Changing pages triggers the shared effect; an already-first page needs
    // the explicit read so submitting can refresh without duplicate requests.
    if (page > 0) setPage(0);
    else await fetchSdks(q, 0);
  }

  // Debounced search on type
  useEffect(() => {
    if (!query.trim()) {
      fetchSdks("", page);
      return;
    }
    const id = setTimeout(() => fetchSdks(query, page), 400);
    return () => clearTimeout(id);
	}, [page, query, state, type, canRead]);

  /** Changes the server-side type filter while preserving search and archive intent. */
  function selectType(nextType: AppCatalogueType) {
    // Re-selecting the current tab leaves the page and its bulk selection intact.
    if (nextType === type) return;
    // Invalidate an outstanding page before the URL change triggers the next read.
    requestID.current += 1;
    setLoading(true);
    setSdks([]);
    setTotal(0);
    setPage(0);
    setSelectedIds([]);
    setSearchParams((previous) => {
      const next = new URLSearchParams(previous);
      // MCP is the first tab and canonical default URL.
      if (nextType === "mcp") next.delete("type");
      else next.set("type", nextType);
      return next;
    });
  }

	/** Switches between live apps and retained deletion history without changing the adapter tab. */
	function selectState(nextState: AppCatalogueState) {
		setPage(0);
		setSelectedIds([]);
		setSearchParams(previous => {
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
    setSearchParams(prev => {
      const next = new URLSearchParams(prev);
      next.delete("q");
      return next;
    }, { replace: true });
    setSelectedIds([]);
  }

  /** Downloads the exact immutable package selected by the row. */
  const handleDownload = async (id: string, name: string, version: string) => {
    try {
      await api.sdks.download(id, name, version);
      await fetchSdks(query, page);
    } catch {
      toast.error("Failed to download SDK");
    }
  };

  /** Uses unpaginated family discovery so older immutable versions cannot stay hidden behind a catalogue page. */
  const listFamilyVersions = async (familyId: string): Promise<AppVersionIdentity[]> => {
    const result = await api.mcpGraphql<{ appVersions: AppVersionIdentity[] }>(`
            query MCPVersionsToDeactivate($familyId: String!) {
              appVersions(app_family_id: $familyId) { app_id }
            }
          `, { familyId });
    return result.appVersions;
  };

  /** Deactivates all reviewed immutable versions across selected manageable families while keeping rows checked. */
  const handleDeactivateFamilies = async (targets: SdkListItem[]) => {
    // Prevent duplicate prompts and require exact family management permission for every selected target.
    if (bulkMutationPending.current || targets.length === 0 || targets.some((target) => !canManage(target))) return;
    bulkMutationPending.current = true;
    setIsDeactivatingMultiple(true);
    try {
      const targetType = targets[0].target_type;
      const singleLabel = appTypeLabel(targetType);
      const removalScope = appRemovalScope(targetType, true);
      const result = await deactivateFamilyVersions(targets.map((target) => target.app_family_id), {
        listVersions: listFamilyVersions,
        /** Names the target scope and irreversible version count before any cleanup is dispatched. */
        confirm: (count) => {
          // A single-app action names its target; bulk actions name the reviewed app count.
          const subject = targets.length === 1 ? `${singleLabel} "${targets[0].name}"` : `${targets.length} selected app(s)`;
          return toast.confirm(`Deactivate all ${count} version(s) of ${subject}? This permanently removes their ${removalScope}. Their names remain reserved until you delete the apps.`);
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
      await fetchSdks(query, page, true);
    }
  };

  /** Routes MCP row deactivation to whole-family cleanup and retains exact-version actions for other adapters. */
  const handleDeactivate = async (id: string, name: string, version: string) => {
    const app = sdks.find((candidate) => candidate.app_id === id);
    // The MCP catalogue action covers all server versions, including older executable siblings.
    if (app?.target_type === "mcp") {
      await handleDeactivateFamilies([app]);
      return;
    }
    // Other catalogue views keep the existing SDK fallback for their exact-version action.
    const targetType = app?.target_type ?? "sdk";
    const typeLabel = appTypeLabel(targetType);
    const confirmed = await toast.confirm(`Deactivate ${typeLabel} "${name}" version "${version}"? This permanently removes its ${appRemovalScope(targetType)}.`);
    // No irreversible version cleanup may run after cancellation.
    if (!confirmed) return;
    try {
      await api.sdks.deactivate(id);
      await fetchSdks(query, page, true);
      toast.success(`${typeLabel} version "${name}" deactivated.`);
    } catch (err) {
      toast.error(`Failed to deactivate ${typeLabel}: ${err instanceof Error ? err.message : "Unknown error"}`);
    }
  };

  /** Permanently deletes one or more live manageable app families, deactivating any remaining versions first. */
  const handleDeleteFamilies = async (targets: SdkListItem[]) => {
    // Prevent overlapping mutations and enforce exact family management permission for every target.
    if (bulkMutationPending.current || targets.length === 0 || targets.some((target) => !canManage(target))) return;
    bulkMutationPending.current = true;
    setIsDeletingMultiple(true);
    try {
      const targetType = targets[0].target_type;
      const singleLabel = appTypeLabel(targetType);
      const removalScope = appRemovalScope(targetType, targets.length > 1);
      const result = await deleteAppFamilies(targets.map((target) => target.app_family_id), {
        listVersions: listFamilyVersions,
        confirm: ({ familyCount, versionCount }) => {
          // Single-app deletion names the target; bulk deletion reports exact family and version counts.
          if (familyCount === 1) {
            return toast.confirm(
              versionCount > 0
                ? `Delete ${singleLabel} "${targets[0].name}"? This permanently deactivates all ${versionCount} version(s) and removes its ${removalScope}. Its name becomes reusable and its historical identity remains in Archive.`
                : `Delete ${singleLabel} "${targets[0].name}"? Its name becomes reusable and its historical identity remains in Archive.`
            );
          }
          return toast.confirm(
            versionCount > 0
              ? `Delete ${familyCount} app(s)? This permanently deactivates all ${versionCount} remaining version(s) and removes their ${removalScope}. Their names become reusable and their historical identities remain in Archive.`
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
        toast.success(`${singleLabel} "${targets[0].name}" deleted and moved to Archive.`);
      } else {
        toast.success(`Deleted ${result.deletedFamilies.length} app(s) and moved them to Archive.`);
      }
    } catch (cause) {
      toast.error(`Failed to delete selected apps: ${cause instanceof Error ? cause.message : "Unknown error"}`);
    } finally {
      bulkMutationPending.current = false;
      setIsDeletingMultiple(false);
      // Prune deleted families from selection while leaving any failed families checked for retry.
      await fetchSdks(query, page, true);
    }
  };

  /** Confirms and applies a reversible MCP lifecycle transition without leaving the shared catalogue. */
  const handleMcpLifecycle = async (sdk: SdkListItem, action: McpLifecycleAction) => {
    const label = action === "deprecate" ? "Deprecate" : "Restore";
    const confirmed = await toast.confirm(`${label} MCP server "${sdk.name}"?`);
    // Cancellation must leave the exact immutable version unchanged.
    if (!confirmed || !sdk.app_id) return;
    // Deprecation carries an operator message while restoration only needs immutable app identity.
    const document = action === "deprecate"
      ? `mutation($appId: String!, $message: String!) { deprecateApp(app_id: $appId, message: $message) }`
      : `mutation($appId: String!) { undeprecateApp(app_id: $appId) }`;
    try {
      await api.mcpGraphql(document, {
        appId: sdk.app_id,
        message: "A newer MCP app version is available",
      });
      toast.success(`${sdk.name} ${action === "restore" ? "restored" : "deprecated"}.`);
      await fetchSdks(query, page);
    } catch (cause) {
      toast.error(`${label} failed: ${cause instanceof Error ? cause.message : "Unknown error"}`);
    }
  };

  const selectedApps = state === "active" ? sdks.filter((sdk) => canManage(sdk) && selectedIds.includes(sdk.app_family_id)) : [];
  const deactivatableApps = selectedApps.filter((sdk) => Boolean(sdk.app_id));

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
		type={type}
		canBrowseTemplates={hasWorkspacePermission(access, "catalogue.read")}
		canCreate={canCreate && state === "active"}
		selectedCount={selectedApps.length}
        deactivatableCount={deactivatableApps.length}
        deactivating={isDeactivatingMultiple}
        deleting={isDeletingMultiple}
        onDeactivateSelected={handleDeactivateMultiple}
        onDeleteSelected={handleDeleteMultiple}
      />

      <AppCatalogueTypeTabs selected={type} onSelect={selectType} />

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
	  <div id="app-catalogue-panel" role="tabpanel" aria-labelledby={`app-type-${type}`} className="space-y-4 pb-24">
      {/* Hosted MCP, Unified App, and REST runtimes do not have downloadable packages. */}
      <SdkListContent
        showDownloads={type === "sdk"}
		state={state}
		canCreate={canCreate && state === "active"}
        canManage={canManage}
        loading={loading}
        searching={searching}
        sdks={sdks}
        query={query}
        selectedIds={selectedIds}
        setSelectedIds={setSelectedIds}
        navigate={navigate}
        onDownload={handleDownload}
        onDeactivate={handleDeactivate}
        onDeleteApp={(sdk) => handleDeleteFamilies([sdk])}
        onMcpLifecycle={handleMcpLifecycle}
      />
      {!loading && !searching && <SdkPagination page={page} total={total} onPage={setPage} />}
	  </div>
    </div>
  );
}
