import { UnifiedAppHeaderActions } from "~/components/apps/UnifiedAppHeaderActions";
import { UnifiedAppWebhooks } from "~/components/apps/UnifiedAppWebhooks";
import { unifiedAppTabs, selectedUnifiedAppTab } from "~/lib/unified-app-tabs";
import { UnifiedAppSchedules } from "~/components/apps/UnifiedAppSchedules";
import { useEffect, useState, type ReactNode } from "react";
import { useNavigate, useParams, useSearchParams } from "@remix-run/react";
import { UnifiedAppContract } from "~/components/apps/UnifiedAppContract";
import { UnifiedAppFeaturesInspector, UnifiedAppMultiFileSourceView } from "~/components/apps/UnifiedAppFeaturesInspector";
import { UnifiedAppUsage } from "~/components/apps/UnifiedAppUsage";
import { AppConnectedServices } from "~/components/apps/AppConnectedServices";
import { AppExecutionEndpoint } from "~/components/apps/AppExecutionEndpoint";
import { AppExecutionTokens } from "~/components/apps/AppExecutionTokens";
import { Download, Loader2 } from "lucide-react";
import { api } from "~/lib/api";
import { deleteAppFamilyWithFeedback } from "~/lib/app-family-deactivation";
import { appConnectedServiceSelections, type AppConnectedServiceSelection, type AppServiceSummary } from "~/lib/app-connected-services";
import type { AppSelectionPayload } from "~/lib/app-selection-v3";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasResourcePermission, hasWorkspacePermission } from "~/lib/current-actor-access";
import { AppDetailBackLink, AppDetailHeader, AppDetailTabs } from "~/components/apps/AppDetailChrome";
import { type AppVersionHistoryItem } from "~/components/apps/AppVersionHistory";
import { AppVersionSelect } from "~/components/apps/AppVersionSelect";
import { AppActivityOverview } from "~/components/activity/AppActivityOverview";
import { AppRequestsPanel } from "~/components/activity/AppRequestsPanel";
import { useToast } from "~/components/Toast";
import { manifestFromPayload, publicExportNamesFromManifest, repositoryUrlFromConfig, sourceFilesFromConfig, unwrapConfig, type ManifestV2, type ManifestV2SourceFile } from "~/lib/unified-app-manifest-inspector";

interface AppSDKArtifactSummary {
  language: string;
  status: string;
  generator_version: string;
  checksum_sha256?: string | null;
  size_bytes?: number | null;
  failure_code: string;
  ready_at?: string | null;
}

interface UnifiedApp { app_id: string; app_family_id: string; name: string; description: string; version: string; status: string; kind: string; created_at: string; selections: AppSelectionPayload[]; sdk_artifacts?: AppSDKArtifactSummary[] }
interface ManifestSnapshot {
  manifest: ManifestV2 | null;
  promotedManifest: ManifestV2 | null;
  promotedVersion?: string;
  files: ManifestV2SourceFile[];
  repositoryUrl?: string;
}

/** Reads an optional Manifest v2 bundle payload without failing the detail page for read-only callers. */
async function readOptionalManifestPayload(appID: string): Promise<Record<string, unknown> | undefined> {
  try {
    return await api.appConfig.source<Record<string, unknown>>(appID);
  } catch {
    // Non-managers and legacy apps without v2 source remain inspectable via OpenAPI and service summaries.
    return undefined;
  }
}

/** Loads every immutable version of one Unified App family for history display and full-app deletion. */
function readUnifiedAppVersions(family: string): Promise<AppVersionHistoryItem[]> {
  return api.mcpGraphql<{ appVersions: AppVersionHistoryItem[] }>(`query UnifiedAppVersions($family: String!) {
          appVersions(app_family_id: $family) { id: app_id version created_at }
        }`, { family }).then((history) => history.appVersions);
}

/** Groups app automation and source actions behind family management and catalogue publication permissions. */
export default function UnifiedAppDetails() {
  const { id: routeID } = useParams();
  const id = String(routeID);
  const [params, setParams] = useSearchParams();
  const navigate = useNavigate();
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const [app, setApp] = useState<UnifiedApp | null>(null);
  const [services, setServices] = useState<AppServiceSummary[]>([]);
  const [selections, setSelections] = useState<AppConnectedServiceSelection[]>([]);
  const [versions, setVersions] = useState<AppVersionHistoryItem[]>([]);
  const [snapshot, setSnapshot] = useState<ManifestSnapshot>({ manifest: null, promotedManifest: null, files: [] });
  const [error, setError] = useState("");
  const [deleting, setDeleting] = useState("");
  const [deletingApp, setDeletingApp] = useState(false);
  const [promoting, setPromoting] = useState("");
  const [traffic, setTraffic] = useState<string | null>(null);

  // Late responses from a sibling version must never replace the current immutable app.
  useEffect(() => {
    let current = true;
    setApp(null); setError(""); setServices([]); setSelections([]); setVersions([]); setTraffic(null);
    setSnapshot({ manifest: null, promotedManifest: null, files: [] });
    /** Loads exact identity before asking for its authorized family history. */
    async function load() {
      try {
        const data = await api.mcpGraphql<{ app: UnifiedApp; appServices: AppServiceSummary[] }>(`query UnifiedAppDetails($id: String!) {
          app(app_id: $id) {
            app_id app_family_id name description version status kind created_at
            sdk_artifacts { language status generator_version checksum_sha256 size_bytes failure_code ready_at }
            selections { mcp_capabilities { kind name operation_id } service_id service_version_id schema_version endpoint_ids operation_names webhook_ids webhook_names select_all webhook_select_all }
          }
          appServices(app_id: $id) { service_id service_name service_slug version select_all endpoint_count webhook_count }
        }`, { id });
        // Other adapters cannot accidentally render as a hosted Unified App.
        if (data.app?.kind !== "unified_app") throw new Error("Unified App not found.");
        const detailedSelections = appConnectedServiceSelections(data.app.selections, data.appServices);
        const appVersions = await readUnifiedAppVersions(data.app.app_family_id);
        const deployment = await api.appConfig.traffic(id);
        const rawSource = await readOptionalManifestPayload(id);
        // Unwrap nested object configs safely so malformed array payloads never break source extraction.
        const rawConfig = unwrapConfig(rawSource);
        const manifest = manifestFromPayload(rawSource);
        let promotedManifest: ManifestV2 | null = null;
        let promotedVersion: string | undefined;
        // Fetch the promoted baseline only when inspecting a different candidate version with a v2 manifest.
        if (manifest && deployment.active_app_id && deployment.active_app_id !== id) {
          const promotedRaw = await readOptionalManifestPayload(deployment.active_app_id);
          promotedManifest = manifestFromPayload(promotedRaw);
          promotedVersion = appVersions.find((item) => item.id === deployment.active_app_id)?.version;
        }
        // Cleanup owns the stale response boundary for all dependent requests.
        if (current) {
          setApp(data.app);
          setServices(data.appServices);
          setSelections(detailedSelections);
          setVersions(appVersions);
          setTraffic(deployment.active_app_id);
          setSnapshot({
            manifest,
            promotedManifest,
            promotedVersion,
            files: sourceFilesFromConfig(rawConfig),
            repositoryUrl: repositoryUrlFromConfig(rawSource),
          });
        }
      } catch (cause) { if (current) setError(String(cause)); }
    }
    void load();
    return () => { current = false; };
  }, [id]);

  /** Deletes one selected immutable version using the shared app lifecycle endpoint. */
  async function deleteVersion(version: AppVersionHistoryItem) {
    const confirmed = await toast.confirm(`Permanently delete Unified App version ${version.version}? If it receives traffic, execution stops until another version is deployed.`);
    // Cancelled deletion must preserve the active runtime and its historical views.
    if (!confirmed) return;
    setDeleting(version.id);
    try {
      await api.sdks.deactivate(version.id);
      // Removing the viewed immutable resource requires leaving its now-invalid URL.
      if (version.id === id) navigate("/integrations/sdks?type=unified_app");
      else {
        setVersions((items) => items.filter((item) => item.id !== version.id));
        setTraffic(null);
        setTraffic((await api.appConfig.traffic(id)).active_app_id);
      }
    } catch (cause) { toast.error(String(cause)); }
    finally { setDeleting(""); }
  }

  /** Permanently deactivates all versions of this Unified App and archives its family identity. */
  async function deleteApp() {
    // Family deletion requires a loaded app identity and an active family management grant.
    if (!app || deletingApp || !hasResourcePermission(access, "app.unified_app.manage", "APP", app.app_family_id)) return;
    await deleteAppFamilyWithFeedback({
      familyId: app.app_family_id,
      name: app.name,
      kindLabel: "Unified App",
      redirectTo: "/integrations/sdks?type=unified_app",
      listVersions: (familyId) => readUnifiedAppVersions(familyId).then((items) => items.map((item) => ({ app_id: item.id }))),
      deactivate: api.sdks.deactivate,
      archiveFamily: api.sdks.archiveFamily,
      toast,
      navigate,
      setDeleting: setDeletingApp,
    });
  }

  /** Switches new traffic only after the user reviews the exact retained version. */
  async function promoteVersion(version: AppVersionHistoryItem) {
    // Unknown deployment state must not authorize a blind switch.
    if (traffic === null) return;
    const confirmed = await toast.confirm(`Switch new traffic to version ${version.version}? The current version will stop accepting new executions. Clients using an exact version URL must use the selected version's URL.`);
    // Cancelling keeps the serving pointer unchanged.
    if (!confirmed) return;
    setPromoting(version.id);
    try {
      const result = await api.appConfig.promote(version.id, traffic);
      setTraffic(result.active_app_id);
      toast.success(`Version ${version.version} is now receiving traffic.`);
    } catch (cause) {
      toast.error(String(cause));
      // An uncertain response requires fresh state before another user-driven attempt.
      setTraffic(null);
      try { setTraffic((await api.appConfig.traffic(id)).active_app_id); }
      catch { toast.error("Could not refresh traffic status. Reload this page before switching traffic."); }
    } finally { setPromoting(""); }
  }

  /** Keeps the serving badge independent of the version currently being viewed. */
  function versionActions(version: AppVersionHistoryItem) {
    // The active badge represents the authoritative serving pointer, not version ordering.
    if (version.id === traffic) return <span className="rounded-md bg-emerald-50 px-2 py-1 text-xs font-medium text-emerald-700">Receiving traffic</span>;
    // Only family managers can promote a retained version; readiness is checked by Engine.
    if (!canManage) return null;
    return <button type="button" disabled={traffic === null || Boolean(promoting) || Boolean(deleting)} onClick={() => promoteVersion(version)} className="inline-flex min-h-11 items-center justify-center rounded-lg border border-slate-200 bg-white px-4 text-sm font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 sm:min-h-8 sm:px-3 sm:text-xs">{promoting === version.id ? "Switching…" : "Make active"}</button>;
  }

  // Failed loading never fabricates an empty successful app or activity summary.
  if (error) return <div className="space-y-4"><AppDetailBackLink to="/integrations/sdks?type=unified_app" /><p role="alert" className="text-red-700">{error}</p></div>;
  if (!app) return <p role="status" className="flex items-center gap-2 text-slate-500"><Loader2 className="h-4 w-4 animate-spin" />Loading Unified App…</p>;
  const canReadActivity = hasResourcePermission(access, "app.unified_app.read", "APP", app.app_family_id) && hasWorkspacePermission(access, "audit.read");
  const canManage = hasResourcePermission(access, "app.unified_app.manage", "APP", app.app_family_id);
  // Publishing requires access to both the private source and catalogue management.
  const canPublishTemplate = canManage && hasWorkspacePermission(access, "catalogue.manage");
  // Historical schemas remain readable, but only the current version offers live invocation controls.
  const executionFamilyID = traffic === id ? app.app_family_id : undefined;
  // Preserve an explicit empty array whenever a Manifest v2 contract is present so zero-export apps fail closed.
  const publicExports = snapshot.manifest ? publicExportNamesFromManifest(snapshot.manifest) : undefined;
  const tabs = unifiedAppTabs(canManage, canReadActivity);
  // Unknown or denied deep links resolve to Overview without mounting unauthorized consumers.
  const active = selectedUnifiedAppTab(tabs, params.get("tab"));
  return <div className="space-y-6">
    <AppDetailBackLink to="/integrations/sdks?type=unified_app" />
    {/* Private source, successor deployment, and family deletion require management of this exact family. */}
    <AppDetailHeader kind="unified_app" name={app.name} summary={app.description} status={app.status} version={app.version} createdAt={app.created_at} action={<div className="flex shrink-0 items-center gap-2"><UnifiedAppUsage key={id} app={app} executionFamilyID={executionFamilyID} publicExports={publicExports} />{canManage && <UnifiedAppHeaderActions key={id} appID={id} canPublishTemplate={canPublishTemplate} canDelete={canManage} deleting={deletingApp} onDelete={deleteApp} />}</div>} />
    <AppDetailTabs label="Unified App details" active={active} tabs={tabs} onChange={(tab) => setParams({ tab })} />
    <UnifiedAppTabBody
      active={active}
      app={app}
      id={id}
      services={services}
      selections={selections}
      versions={versions}
      traffic={traffic}
      snapshot={snapshot}
      publicExports={publicExports}
      busy={[promoting, deleting, deletingApp].some(Boolean)}
      canManage={canManage}
      onSelectVersion={(next) => navigate(`/integrations/unified-apps/${next}?tab=changes`)}
      onDeleteVersion={deleteVersion}
      versionActions={versionActions({ id, version: app.version, created_at: app.created_at })}
    />
  </div>;
}

/** Renders the active Unified App tab so only the selected permission-checked panel mounts its consumers. */
function UnifiedAppTabBody({
  active,
  app,
  id,
  services,
  selections,
  versions,
  traffic,
  snapshot,
  publicExports,
  busy,
  canManage,
  onSelectVersion,
  onDeleteVersion,
  versionActions,
}: {
  active: string;
  app: UnifiedApp;
  id: string;
  services: AppServiceSummary[];
  selections: AppConnectedServiceSelection[];
  versions: AppVersionHistoryItem[];
  traffic: string | null;
  snapshot: ManifestSnapshot;
  publicExports?: string[];
  busy: boolean;
  canManage: boolean;
  onSelectVersion: (next: string) => void;
  onDeleteVersion: (version: AppVersionHistoryItem) => void;
  versionActions: ReactNode;
}) {
  // Each tab branch mounts its own data consumer only when active.
  if (active === "overview") {
    return (
      <div className="space-y-6">
        <section aria-label="API endpoint" className="rounded-xl border border-slate-200 bg-white p-5">
          <div className="flex items-center justify-between gap-3">
            <h2 className="font-semibold text-slate-900">API endpoint</h2>
            {/* Key by immutable version ID so switching versions clears any draft selectedOps scope. */}
            <AppExecutionTokens key={id} familyID={app.app_family_id} kind="unified_app" appID={id} publicExports={publicExports} />
          </div>
          <AppExecutionEndpoint appID={app.app_family_id} appName={app.name} />
          <p className="mt-2 text-xs text-slate-500">This URL follows the active version. Your URL and tokens stay the same when traffic switches.</p>
        </section>
        {/* Display per-language generated SDK artifact status and download triggers when present. */}
        {app.sdk_artifacts && app.sdk_artifacts.length > 0 && (
          <UnifiedAppSDKArtifacts app={app} artifacts={app.sdk_artifacts} />
        )}
        <UnifiedAppContract key={id} appID={id} version={app.version} publicExports={publicExports} />
        {/* Mount the Services & Features Used inspector whenever a Manifest v2 contract is available. */}
        {snapshot.manifest && (
          <UnifiedAppFeaturesInspector
            manifest={snapshot.manifest}
            promotedManifest={snapshot.promotedManifest}
            promotedVersion={snapshot.promotedVersion}
          />
        )}
        {/* Show read-only multi-file source when available so operators can inspect without inline editing. */}
        {snapshot.files.length > 0 && (
          <UnifiedAppMultiFileSourceView files={snapshot.files} repositoryUrl={snapshot.repositoryUrl} />
        )}
        <section aria-label="Connected services" className="space-y-3">
          <h2 className="font-semibold text-slate-900">Connected services</h2>
          <AppConnectedServices selections={selections} />
        </section>
      </div>
    );
  }
  if (active === "analytics") return <AppActivityOverview key={id} appId={id} downloads={null} pendingDriftCount={0} hostedSource services={services} />;
  if (active === "requests") return <AppRequestsPanel key={id} appId={id} consumerName={app.name} />;
  // Webhook management follows current traffic even when viewing a retained version.
  if (active === "webhooks") return <UnifiedAppWebhooks key={traffic || id} appID={traffic || id} active={Boolean(traffic)} />;
  // Scheduling reuses the current family traffic target even when viewing a retained version.
  if (active === "schedules") return <UnifiedAppSchedules key={app.app_family_id} appID={id} />;
  if (active === "changes") return <AppVersionSelect versions={versions} current={{ id, version: app.version, created_at: app.created_at }} activeId={traffic} busy={busy} canDelete={canManage} onSelect={onSelectVersion} onDelete={onDeleteVersion} actions={versionActions} />;
  return null;
}

/** Formats artifact status badge styling without hiding failed or staged states. */
function artifactBadgeClass(status: string): string {
  // Distinguish ready packages visually from staged, pending, and failed builds.
  if (status === "ready") return "bg-emerald-50 text-emerald-700";
  if (status === "failed") return "bg-red-50 text-red-700";
  return "bg-amber-50 text-amber-700";
}

/** Lists per-language v2 SDK artifacts with status badges and language-scoped download actions. */
export function UnifiedAppSDKArtifacts({ app, artifacts }: { app: UnifiedApp; artifacts: AppSDKArtifactSummary[] }) {
  const toast = useToast();
  const [downloading, setDownloading] = useState("");

  /** Triggers a language-scoped download for one ready SDK artifact. */
  async function handleDownload(language: string) {
    setDownloading(language);
    try {
      await api.sdks.download(app.app_id, app.name, app.version, language);
    } catch (cause) {
      // Surface Engine's error message when present so operators can diagnose failed artifact downloads.
      toast.error(cause instanceof Error ? cause.message : `Could not download ${language} SDK.`);
    } finally {
      setDownloading("");
    }
  }

  return (
    <section aria-label="SDK artifacts" className="rounded-xl border border-slate-200 bg-white p-5 space-y-3">
      <h2 className="font-semibold text-slate-900">SDK artifacts</h2>
      <ul className="divide-y divide-slate-100">
        {artifacts.map((artifact) => (
          <li key={artifact.language} className="flex flex-wrap items-center justify-between gap-3 py-2.5">
            <div className="flex items-center gap-2.5">
              <span className="font-mono text-sm font-medium text-slate-900">{artifact.language}</span>
              <span className={`rounded-md px-2 py-0.5 text-xs font-medium ${artifactBadgeClass(artifact.status)}`}>{artifact.status}</span>
              {/* Show the Engine failure code when an artifact build failed so operators know why download is hidden. */}
              {artifact.failure_code && <span className="text-xs text-red-700">{artifact.failure_code}</span>}
              {/* Display archive size only when reported (0 bytes is valid, null/undefined means not yet built). */}
              {artifact.size_bytes != null && <span className="text-xs text-slate-500">{artifact.size_bytes.toLocaleString()} bytes</span>}
            </div>
            {/* Offer downloads only for verified ready artifacts matching this exact version. */}
            {artifact.status === "ready" && (
              <button
                type="button"
                disabled={Boolean(downloading)}
                onClick={() => void handleDownload(artifact.language)}
                className="inline-flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
              >
                <Download className="h-3.5 w-3.5" aria-hidden="true" />
                {/* Reflect the active per-language request without renaming sibling artifact buttons. */}
                {downloading === artifact.language ? "Downloading…" : `Download ${artifact.language}`}
              </button>
            )}
          </li>
        ))}
      </ul>
    </section>
  );
}
