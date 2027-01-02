import { FieldLabel } from "~/components/forms/FieldLabel";
import { PageBackLink } from "~/components/layout/PageBackLink";
import { AppExecutionEndpoint } from "~/components/apps/AppExecutionEndpoint";
import type { DescribeProgress } from "~/lib/app-describe-contract";
import { AppCredentialWarning } from "~/components/apps/AppCredentialWarning";
import { useAppCredentialReview } from "~/components/apps/useAppCredentialReview";
import { UnifiedAppCodeEditor } from "~/components/apps/UnifiedAppCodeEditor";
import { UnifiedAppBuilderLayout, type UnifiedAppBuilderTab } from "~/components/apps/UnifiedAppBuilderLayout";
import { useFusedAgent } from "~/components/agent/FusedAgentContext";
import { AppOperationPicker } from "~/components/apps/AppServiceBuilder";
import { UnifiedAppCompileAction } from "~/components/apps/UnifiedAppCompileAction";
import { OwnerTeamAutocomplete } from "~/components/apps/OwnerTeamAutocomplete";
import { describeSelectionKey, type AppServicePin } from "~/lib/app-describe-contract";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { Link, useSearchParams } from "@remix-run/react";
import { ArrowRight, Check, Loader2, Sparkles } from "lucide-react";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { AppDetailBackLink } from "~/components/apps/AppDetailChrome";
import { reviseUnifiedApp, listUnifiedTemplates, planUnifiedApp } from "~/lib/unified-app-api";
import { unifiedConfig, unifiedMetadata, type UnifiedDraft, type UnifiedTemplate } from "~/lib/unified-app-contract";
import { readUnifiedAppSourceConfig, renderStarterFusedAppSource, unifiedAppSourceView } from "~/lib/unified-app-source-config";
import { unifiedAppDraftFromSource, type LockedUnifiedAppIdentity } from "~/lib/unified-app-source-draft";
import { applyApp } from "~/lib/app-builder";
import type { AppPlanResponse } from "~/lib/app-builder-contract";

const fieldClass = "h-9 w-full rounded-md border border-slate-300 bg-white px-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)] disabled:bg-slate-50 disabled:text-slate-500";
const buttonClass = "inline-flex items-center justify-center gap-2 rounded-lg bg-slate-950 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50";
const DEFAULT_APP_NAME = "my-app";
const DEFAULT_APP_VERSION = "1.0.0";

interface RouteLaunchParams {
  templateID: string | null;
  existingAppID: string;
  initialName: string;
  initialVersion: string;
  initialDescription: string;
  initialOwnerTeam: string;
  lockedIdentity?: LockedUnifiedAppIdentity;
}

/** Reads one trimmed optional URL search parameter cleanly. */
function trimmedParam(params: URLSearchParams, key: string): string {
  return (params.get(key) ?? "").trim();
}

/** Builds an immutable family lock when launched as a successor version of an existing App. */
function buildLockedIdentity(appID: string, appName: string, ownerTeam: string): LockedUnifiedAppIdentity | undefined {
  if (!appID || !appName) return undefined;
  return ownerTeam ? { name: appName, ownerTeam } : { name: appName };
}

/** Parses URL parameters for blank creation, portable template launch, or successor-version creation. */
function parseLaunchParams(params: URLSearchParams): RouteLaunchParams {
  const existingAppID = trimmedParam(params, "app");
  const existingAppName = trimmedParam(params, "name");
  const existingOwnerTeam = trimmedParam(params, "ownerTeam");
  return {
    templateID: params.get("template"),
    existingAppID,
    initialName: existingAppName || DEFAULT_APP_NAME,
    initialVersion: trimmedParam(params, "version") || DEFAULT_APP_VERSION,
    initialDescription: params.get("description") ?? "",
    initialOwnerTeam: existingOwnerTeam,
    lockedIdentity: buildLockedIdentity(existingAppID, existingAppName, existingOwnerTeam),
  };
}

/** Builds a ready-to-edit Fused v1 starter draft using app() and useFunction(). */
function createStarterDraft(name: string, version: string, description = "", ownerTeam = ""): UnifiedDraft {
  const safeName = name.trim() || DEFAULT_APP_NAME;
  const safeVersion = version.trim() || DEFAULT_APP_VERSION;
  const safeOwner = ownerTeam.trim();
  return {
    name: safeName,
    description,
    ownerTeam: safeOwner || undefined,
    source: renderStarterFusedAppSource(safeName, safeVersion, safeOwner),
    services: {},
  };
}

/** Extracts version and optional ownerTeam from a loaded v1 template while tolerating legacy templates for error display. */
function hydrateTemplateState(loaded: UnifiedTemplate): { draft: UnifiedDraft; name: string; version: string; ownerTeam: string } {
  let templateOwner = loaded.ownerTeam ?? "";
  let templateVersion = loaded.version || DEFAULT_APP_VERSION;
  try {
    const parsed = readUnifiedAppSourceConfig(loaded.source);
    // Prefer inline app(...) header values when the template carries valid Fused v1 source.
    templateOwner = parsed.ownerTeam || templateOwner;
    templateVersion = parsed.version || templateVersion;
  } catch {
    // Preserve raw template source so invalid or legacy templates surface clear editor diagnostics.
  }
  return {
    draft: { ...loaded, ownerTeam: templateOwner || undefined },
    name: loaded.name,
    version: templateVersion,
    ownerTeam: templateOwner,
  };
}

/** Projects the non-sensitive fields returned by POST /unified-app-config/plan for pre-deploy review. */
function planReviewSummary(plan: AppPlanResponse): Record<string, unknown> {
  return {
    name: plan.name,
    version: plan.version,
    config_key: plan.config_key,
    bundle_digest: plan.bundle_digest,
    entries: plan.entries ?? [],
    actions: plan.actions ?? [],
    warnings: plan.warnings ?? [],
  };
}

/** Renders the Config tab controls for Fused v1 app identity, optional owner team, description, and service discovery. */
function UnifiedAppConfigPanel({
  draft,
  name,
  version,
  ownerTeam,
  lockedIdentity,
  pickerSeed,
  sourceError,
  lockedControls,
  pickerDisabled,
  onName,
  onVersion,
  onOwnerTeam,
  onDescription,
  onSelectOperations,
  onPendingChange,
}: {
  draft: UnifiedDraft | null;
  name: string;
  version: string;
  ownerTeam: string;
  lockedIdentity?: LockedUnifiedAppIdentity;
  pickerSeed: Record<string, AppServicePin>;
  sourceError: string;
  lockedControls: boolean;
  pickerDisabled: boolean;
  onName: (value: string) => void;
  onVersion: (value: string) => void;
  onOwnerTeam: (value: string) => void;
  onDescription: (value: string) => void;
  onSelectOperations: (services: Record<string, AppServicePin>) => void;
  onPendingChange: (pending: boolean) => void;
}) {
  return (
    <fieldset disabled={Boolean(sourceError)} className="min-w-0 space-y-4">
      {/* Metadata stays concise; native required controls retain validation without oversized badges. */}
      {draft && (
        <fieldset aria-label="App settings" disabled={lockedControls} className="min-w-0 space-y-3">
          <div className="grid min-w-0 items-start gap-3 sm:grid-cols-[minmax(0,2fr)_8rem_minmax(0,1.25fr)]">
            <label className="min-w-0 space-y-1 text-xs font-medium text-slate-600">
              <FieldLabel required>App name</FieldLabel>
              <input required disabled={Boolean(lockedIdentity)} className={fieldClass} value={name} onChange={(event) => onName(event.target.value)} />
            </label>
            <label className="min-w-0 space-y-1 text-xs font-medium text-slate-600">
              <FieldLabel required>Version</FieldLabel>
              <input required className={fieldClass} value={version} onChange={(event) => onVersion(event.target.value)} />
            </label>
            <label className="min-w-0 space-y-1 text-xs font-medium text-slate-600">
              <FieldLabel>Owner team</FieldLabel>
              <OwnerTeamAutocomplete
                value={ownerTeam}
                disabled={Boolean(lockedIdentity?.ownerTeam)}
                inputClassName={fieldClass}
                onChange={onOwnerTeam}
              />
            </label>
          </div>
          <label className="block space-y-1 text-xs font-medium text-slate-600">
            <FieldLabel>Description</FieldLabel>
            <textarea rows={1} className={`${fieldClass} min-h-9 resize-y py-2`} maxLength={1024} value={draft.description} onChange={(event) => onDescription(event.target.value)} placeholder="What does this app do?" />
          </label>
        </fieldset>
      )}
      {/* Services picker omits retired webhook attachments so selection stays aligned with fused/v1. */}
      <section aria-label="Services" className="space-y-3 border-t border-slate-200 pt-4">
        <h3 className="text-sm font-medium text-slate-800">Services<span className="ml-2 text-xs font-normal text-slate-400">{Object.keys(draft?.services ?? pickerSeed).length} selected</span></h3>
        <fieldset id="app-service-selection" disabled={pickerDisabled} className="min-w-0 scroll-mt-6">
          <AppOperationPicker seed={pickerSeed} onChange={onSelectOperations} onPendingChange={onPendingChange} />
        </fieldset>
      </section>
    </fieldset>
  );
}

/** Renders either the reviewed ready-to-deploy summary or the compile trigger inside the builder footer. */
function UnifiedAppFooterActions({
  draft,
  name,
  version,
  plan,
  sourceError,
  compiling,
  progress,
  canManageBucket,
  onCompile,
  onDeploy,
}: {
  draft: UnifiedDraft;
  name: string;
  version: string;
  plan: AppPlanResponse | null;
  sourceError: string;
  compiling: boolean;
  progress: string;
  canManageBucket: (bucketID: string) => boolean;
  onCompile: () => void;
  onDeploy: () => void;
}) {
  if (plan) {
    return (
      <section className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <p className="inline-flex items-center gap-1.5 text-sm font-medium text-emerald-700"><Check className="h-4 w-4" />Ready to deploy</p>
          <button type="button" className={buttonClass} onClick={onDeploy}>Deploy App<ArrowRight className="h-4 w-4" /></button>
        </div>
        <AppCredentialWarning readiness={plan.credential_readiness} canManageBucket={canManageBucket} />
        <details>
          <summary className="cursor-pointer text-xs text-slate-500">Review deployment details</summary>
          <pre className="mt-2 max-h-40 overflow-auto whitespace-pre-wrap break-words rounded-md bg-slate-50 p-3 text-xs text-slate-600">{JSON.stringify(planReviewSummary(plan), null, 2)}</pre>
        </details>
      </section>
    );
  }
  return (
    <div className="flex flex-wrap items-start justify-between gap-3">
      <p className="max-w-sm pt-2 text-xs text-slate-500">Validate without running provider calls. Review before deploying.</p>
      <UnifiedAppCompileAction className={buttonClass} compiling={compiling} progress={progress} disabled={Boolean(sourceError) || !canCompile(name, version, draft.source)} onCompile={onCompile} />
    </div>
  );
}

/** Renders the shared validation, review, and deployment footer across both Config and Code tabs. */
function UnifiedAppBuilderFooter({
  draft,
  name,
  version,
  plan,
  error,
  sourceError,
  busy,
  compiling,
  progress,
  disabled,
  canManageBucket,
  onCompile,
  onDeploy,
}: {
  draft: UnifiedDraft | null;
  name: string;
  version: string;
  plan: AppPlanResponse | null;
  error: string;
  sourceError: string;
  busy: boolean;
  compiling: boolean;
  progress: string;
  disabled: boolean;
  canManageBucket: (bucketID: string) => boolean;
  onCompile: () => void;
  onDeploy: () => void;
}) {
  return (
    <fieldset disabled={disabled} className="space-y-3">
      {error && <p role="alert" className="text-sm text-red-700">{error}</p>}
      {sourceError && <p role="alert" className="text-sm text-red-700">{sourceError}</p>}
      {busy && !compiling && <p role="status" className="flex items-center gap-2 text-xs text-slate-500"><Loader2 className="h-3.5 w-3.5 animate-spin" />{progress || "Loading app…"}</p>}
      {draft && <UnifiedAppFooterActions draft={draft} name={name} version={version} plan={plan} sourceError={sourceError} compiling={compiling} progress={progress} canManageBucket={canManageBucket} onCompile={onCompile} onDeploy={onDeploy} />}
      {!draft && !busy && <p className="text-xs text-slate-500">Open a template or start a new Fused App to validate and deploy.</p>}
    </fieldset>
  );
}

/** Computes page heading and back-link metadata for create vs successor-version flows. */
function routeHeaderMeta(launch: RouteLaunchParams) {
  return {
    backHref: launch.existingAppID ? `/integrations/unified-apps/${encodeURIComponent(launch.existingAppID)}` : "/integrations/apps",
    backLabel: launch.existingAppID ? "Back to app" : "Back to apps",
    heading: launch.lockedIdentity ? `New version of ${launch.lockedIdentity.name}` : "Create a Fused App",
  };
}

/** Computes the initial form state synchronously from parsed URL launch parameters. */
function initialDraftState(launch: RouteLaunchParams) {
  if (launch.templateID) return { draft: null, name: "", version: DEFAULT_APP_VERSION, ownerTeam: "" };
  return {
    draft: createStarterDraft(launch.initialName, launch.initialVersion, launch.initialDescription, launch.initialOwnerTeam),
    name: launch.initialName,
    version: launch.initialVersion,
    ownerTeam: launch.initialOwnerTeam,
  };
}

/** Renders the Code tab panel with the Fused v1 TypeScript editor and inline operation autocomplete. */
function UnifiedAppCodePanel({
  draft,
  source,
  disabled,
  onSource,
}: {
  draft: UnifiedDraft | null;
  source: string;
  disabled: boolean;
  onSource: (source: string) => void;
}) {
  return (
    <fieldset disabled={disabled} className="min-w-0">
      {draft ? (
        <>
          <p className="mb-2 text-xs text-slate-500">Edit <code>app(...)</code> metadata here or in the Config tab. Type <code>fused.call(&quot;</code> to autocomplete workspace operations, or insert one below.</p>
          <UnifiedAppCodeEditor source={source} selectedServices={draft.services} disabled={disabled} onSource={onSource} />
        </>
      ) : (
        <p className="px-3 py-12 text-center text-sm text-slate-500">Loading template source…</p>
      )}
    </fieldset>
  );
}

/** Projects the live TypeScript source view from raw code edits or synchronized Config metadata. */
function resolveSourceView(
  sourceEdit: { source: string; error: string } | null,
  draft: UnifiedDraft | null,
  name: string,
  version: string,
  ownerTeam: string,
): { source: string; error: string } {
  if (sourceEdit) return sourceEdit;
  if (!draft) return { source: "", error: "" };
  return unifiedAppSourceView(draft.source, unifiedMetadata(draft, name, version, ownerTeam));
}

/** Keeps code and form edits on one reviewed draft aligned with Engine's strict fused/v1 App contract. */
export default function CreateUnifiedApp() {
  const { access } = useCurrentActorAccess();
  const credentialReview = useAppCredentialReview();
  const compiledInput = useRef<{ config: Record<string, unknown>; services: UnifiedDraft["services"]; ownerTeam: string } | null>(null);
  const [params] = useSearchParams();
  const launch = parseLaunchParams(params);
  const [builderTab, setBuilderTab] = useState<UnifiedAppBuilderTab>("config");
  const canCreate = hasWorkspacePermission(access, "app.unified_app.create");
  const [pickerSeed, setPickerSeed] = useState<Record<string, AppServicePin>>({});
  const [selecting, setSelecting] = useState(false);
  const [describing, setDescribing] = useState(false);
  const draftRequest = useRef<AbortController | null>(null);
  const draftRoute = useRef(0);

  // Leaving or resetting this editor cancels late model results without affecting new drafts.
  useEffect(() => {
    draftRoute.current++;
    setBuilderTab("config");
    setDescribing(false);
    return () => { draftRoute.current++; draftRequest.current?.abort(); draftRequest.current = null; };
  }, [launch.templateID, launch.existingAppID, launch.initialName, launch.initialVersion]);

  const initial = initialDraftState(launch);
  const [draft, setDraft] = useState<UnifiedDraft | null>(() => initial.draft);
  const [sourceEdit, setSourceEdit] = useState<{ source: string; error: string } | null>(null);
  const currentDraft = useRef(draft);
  currentDraft.current = draft;
  const [name, setName] = useState(() => initial.name);
  const [version, setVersion] = useState(() => initial.version);
  const [ownerTeam, setOwnerTeam] = useState(() => initial.ownerTeam);
  const [plan, setPlan] = useState<AppPlanResponse | null>(null);
  const [busy, setBusy] = useState(false);
  const [compiling, setCompiling] = useState(false);
  const [progress, setProgress] = useState("");
  const [error, setError] = useState("");
  const [result, setResult] = useState<{ app_id: string; app_family_id: string } | null>(null);

  // Raw code owns its editing buffer; form changes project into `export default app(...)` only when metadata is valid.
  const sourceView = resolveSourceView(sourceEdit, draft, name, version, ownerTeam);
  const lockedControls = busy || describing || selecting;

  // Initializes a ready Fused v1 starter draft or hydrates an optional portable template once creation permission is confirmed.
  useEffect(() => {
    let current = true;
    // Unauthorized callers must never mount template reads or creation state.
    if (!canCreate) return;
    setSourceEdit(null); setPickerSeed({}); setPlan(null); setResult(null); setError("");
    // Blank or successor-version creation starts ready immediately with valid Fused v1 source and zero network calls.
    if (!launch.templateID) {
      setName(launch.initialName); setVersion(launch.initialVersion); setOwnerTeam(launch.initialOwnerTeam);
      setDraft(createStarterDraft(launch.initialName, launch.initialVersion, launch.initialDescription, launch.initialOwnerTeam));
      setBusy(false);
      return;
    }
    setDraft(null); setName(""); setVersion(DEFAULT_APP_VERSION); setOwnerTeam(""); setBusy(true);
    /** Hydrates the selected portable template while ignoring late responses after navigation. */
    async function loadTemplate() {
      try {
        const templates = await listUnifiedTemplates("", 0, [launch.templateID!]);
        if (!templates.items[0]) throw new Error("This template is no longer available.");
        if (!current) return;
        const hydrated = hydrateTemplateState(templates.items[0].template);
        setDraft(hydrated.draft); setPickerSeed(hydrated.draft.services);
        setName(hydrated.name); setVersion(hydrated.version); setOwnerTeam(hydrated.ownerTeam);
      } catch (cause) {
        if (current) setError(String(cause));
      } finally {
        if (current) setBusy(false);
      }
    }
    void loadTemplate();
    return () => { current = false; };
  }, [canCreate, launch.templateID, launch.existingAppID, launch.initialName, launch.initialVersion, launch.initialDescription, launch.initialOwnerTeam]);

  /** Invalidates old plans whenever a newer form or source edit takes ownership. */
  function invalidatePlan(preserveSource = false) {
    if (!preserveSource) setSourceEdit(null);
    compiledInput.current = null; setPlan(null); setError("");
  }

  /** Revises the same source shown in Code while preserving the original draft and exact capabilities on failure. */
  async function revise(goal: string, signal: AbortSignal) {
    if (!draft?.source || lockedControls) throw new Error("Open a ready TypeScript draft before revising the app.");
    if (draftRequest.current) throw new Error("A Unified App draft is already being generated.");
    const baseline = draft, route = draftRoute.current;
    const controller = new AbortController();
    const combined = AbortSignal.any([signal, controller.signal]);
    draftRequest.current = controller; setDescribing(true);
    try {
      combined.throwIfAborted();
      const report: DescribeProgress = (message) => { combined.throwIfAborted(); setProgress(message); };
      const revised = await reviseUnifiedApp(goal, { ...baseline, source: sourceView.source, name, ownerTeam: ownerTeam || undefined }, report);
      combined.throwIfAborted();
      if (route !== draftRoute.current || currentDraft.current !== baseline) throw new Error("The app changed while drafting. Read the current app and retry.");
      setDraft(revised); setPickerSeed(revised.services); invalidatePlan();
      const changed = revised.source !== baseline.source || describeSelectionKey(revised.services) !== describeSelectionKey(baseline.services);
      return { revised: changed, saved: false, explanation: revised.explanation, next: "Read the updated source and selected capabilities, then validate/compile. Do not save or deploy." };
    } finally {
      if (draftRequest.current === controller) { draftRequest.current = null; setDescribing(false); setProgress(""); }
    }
  }

  /** Manual operation changes update picker suggestions while invalidating earlier compilation receipts. */
  function selectOperations(services: Record<string, AppServicePin>) {
    setDraft((previous) => ({ ...(previous ?? createStarterDraft(name, version, "", ownerTeam)), services }));
    invalidatePlan();
  }

  /** Preserves every keystroke and synchronously hydrates valid Fused v1 app(...) header fields back into the form. */
  function updateSource(source: string) {
    if (!draft) return;
    invalidatePlan(true);
    setSourceEdit({ source, error: "" });
    try {
      const next = unifiedAppDraftFromSource(draft, source, readUnifiedAppSourceConfig(source), launch.lockedIdentity);
      setDraft(next.draft); setName(next.name); setVersion(next.version); setOwnerTeam(next.ownerTeam);
    } catch (cause) {
      setDraft({ ...draft, source });
      setSourceEdit({ source, error: `Config could not be synchronized: ${String(cause)}` });
    }
  }

  /** Description edits belong to the new version and invalidate the same reviewed plan as source edits. */
  function updateDescription(description: string) {
    if (!draft) return;
    setDraft({ ...draft, description }); invalidatePlan();
  }

  /** Compiles the strict fused/v1 App config after rejecting unsynchronized metadata. */
  async function compile(allowDependencyChanges = true) {
    if (!draft || lockedControls) return { ok: false, error: "The draft is not ready to compile." };
    setCompiling(true); setBusy(true); setError(""); setProgress("Checking selected services…");
    try {
      if (sourceView.error) throw new Error(sourceView.error);
      const config = unifiedConfig({ ...draft, source: sourceView.source }, name, version, ownerTeam);
      setPlan(await planUnifiedApp(config, draft.services, setProgress, ownerTeam, allowDependencyChanges));
      compiledInput.current = { config, services: draft.services, ownerTeam };
      return { ok: true, compiled: true, deployed: false };
    } catch (cause) {
      setError(String(cause));
      return { ok: false, error: String(cause) };
    } finally {
      setCompiling(false); setBusy(false); setProgress("");
    }
  }

  /** Applies only the exact reviewed plan revision and Engine-computed source hash. */
  async function deploy() {
    if (!plan || !compiledInput.current || lockedControls) return;
    const input = compiledInput.current;
    setBusy(true); setError(""); setProgress("Reviewing credential setup…");
    try {
      const recheck = async () => {
        const fresh = await planUnifiedApp(input.config, input.services, () => {}, input.ownerTeam);
        setPlan(fresh);
        return fresh;
      };
      const approved = await credentialReview.review(plan, recheck);
      if (!approved) return;
      setProgress("Deploying your Unified App…");
      setResult(await applyApp("unified-app", approved));
    } catch (cause) {
      setError(String(cause));
    } finally {
      setBusy(false); setProgress("");
    }
  }

  const agent = useFusedAgent();
  // The active form remains the only source of truth; navigation or draft changes replace its bridge.
  useEffect(() => {
    if (!agent || !draft) return;
    /** Keeps agent editor requests on the only user-visible source view. */
    const setEditorView = (view: "typescript" | "yaml") => {
      if (view !== "typescript") throw new Error("Edit this Unified App in TypeScript.");
      setBuilderTab("code");
    };
    return agent.registerEditor({ services: draft.services, fieldID: "unified-app-source", view: "typescript", configError: sourceView.error, setView: setEditorView, compile: () => compile(false), revise, available: !lockedControls });
  });

  /** Opens source review before attaching the assistant so its existing editor bridge sees the visible TypeScript. */
  function openAssistant() {
    if (draft) setBuilderTab("code");
    agent?.open(draft ? "Help me review and improve this Unified App." : "Help me build a Unified App.");
  }

  if (!canCreate) return <div className="space-y-4"><AppDetailBackLink to="/integrations/apps" /><p className="text-slate-500">App creation access is required.</p></div>;
  if (result) return <CreatedUnifiedApp result={result} name={name} version={version} credentialWarning={credentialReview.warning} />;
  const header = routeHeaderMeta(launch);

  return <div className="mx-auto min-w-0 w-full max-w-5xl space-y-4">
    <PageBackLink to={header.backHref}>{header.backLabel}</PageBackLink>
    <header className="flex flex-wrap items-start justify-between gap-3">
      <div>
        <h1 className="text-xl font-semibold text-slate-900">{header.heading}</h1>
        <p className="mt-1 text-xs text-slate-500">Configure your Fused App, edit its v1 TypeScript code, then validate and deploy.</p>
      </div>
      <Link to="/integrations/unified-apps/templates" className="text-xs font-medium text-[var(--brand-violet)] hover:underline">Browse templates</Link>
    </header>
    {describing && <p role="status" className="flex items-center gap-2 text-sm text-slate-600"><Loader2 className="h-4 w-4 animate-spin" />{progress || "Drafting your Unified App…"}</p>}
    <UnifiedAppBuilderLayout tab={builderTab} onTabChange={setBuilderTab}
      tools={agent && <button type="button" disabled={lockedControls} onClick={openAssistant} className="inline-flex items-center gap-1.5 rounded-md px-2.5 py-1.5 text-xs font-medium text-slate-600 hover:bg-slate-100 disabled:opacity-50"><Sparkles className="h-3.5 w-3.5" aria-hidden="true" />Ask Fused</button>}
      config={<UnifiedAppConfigPanel draft={draft} name={name} version={version} ownerTeam={ownerTeam} lockedIdentity={launch.lockedIdentity} pickerSeed={pickerSeed} sourceError={sourceView.error} lockedControls={lockedControls} pickerDisabled={busy || describing} onName={(value) => { setName(value); invalidatePlan(); }} onVersion={(value) => { setVersion(value); invalidatePlan(); }} onOwnerTeam={(value) => { setOwnerTeam(value); invalidatePlan(); }} onDescription={updateDescription} onSelectOperations={selectOperations} onPendingChange={setSelecting} />}
      code={<UnifiedAppCodePanel draft={draft} source={sourceView.source} disabled={lockedControls} onSource={updateSource} />}
      footer={<UnifiedAppBuilderFooter draft={draft} name={name} version={version} plan={plan} error={error} sourceError={sourceView.error} busy={busy} compiling={compiling} progress={progress} disabled={lockedControls} canManageBucket={credentialReview.canManageBucket} onCompile={() => compile()} onDeploy={deploy} />}
    />
    {credentialReview.dialog}
  </div>;
}

/** Confirms deployment and points operators to the unified Fused runtime endpoint and app detail view. */
function CreatedUnifiedApp({ result, name, version, credentialWarning }: { result: { app_id: string; app_family_id: string }; name: string; version: string; credentialWarning?: ReactNode }) {
  return <div className="mx-auto max-w-3xl space-y-6">
    <PageBackLink to="/integrations/apps">Back to apps</PageBackLink>
    {credentialWarning}
    <section className="overflow-hidden rounded-xl border border-slate-200 bg-white">
      <header className="space-y-4 p-5 sm:p-6">
        <div className="flex items-center gap-2 text-sm font-medium text-emerald-700"><Check className="h-4 w-4" aria-hidden="true" />Your Unified App is ready</div>
        <div className="flex flex-wrap items-center gap-3"><h1 className="text-2xl font-bold text-slate-900">{name}</h1><span className="rounded-md bg-slate-100 px-2 py-1 text-xs font-medium text-slate-600">v{version}</span></div>
        <p className="text-sm text-slate-500">Your app is deployed. Invoke its functions using a workspace execution token through the unified Fused runtime endpoint.</p>
        <AppExecutionEndpoint />
      </header>
      <footer className="flex flex-wrap items-center justify-between gap-4 border-t border-slate-200 bg-slate-50 px-5 py-4 sm:px-6">
        <p className="text-sm text-slate-500">View activity, requests, and versions.</p>
        <Link className={buttonClass} to={`/integrations/unified-apps/${result.app_id}`}>Open app <ArrowRight className="h-4 w-4" aria-hidden="true" /></Link>
      </footer>
    </section>
  </div>;
}

/** All reviewed identity and source fields must be present before compilation. */
function canCompile(name: string, version: string, source: string): boolean { return [name, version, source].every((value) => Boolean(value.trim())); }
