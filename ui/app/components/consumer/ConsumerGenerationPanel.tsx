import type { SDKLanguage } from "~/lib/sdk-languages";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { Select } from "../forms/Select.ts";
import type { FormEvent, ReactNode } from "react";
import { ExecutionTokenField } from "~/components/apps/ExecutionTokenField";
import { ExecutionTokenOption } from "~/components/apps/ExecutionTokenOption";
import { AlertTriangle, Check, Download, Globe2, Server } from "lucide-react";
import { AppOwnerControls } from "~/components/access/AppOwnerControls";
import { McpTransportEndpoints, type McpTransportEndpointData } from "~/components/mcp/McpTransportEndpoints";
import type { AppBuildSelector, AppCreationMode, AppOwningTeam } from "~/lib/app-builder-contract";
import type { ServiceVersion } from "~/lib/api";
import { formatVersion } from "~/lib/format";

// The right-hand "generate" form from the Create-a-consumer page (SDK vs
// MCP server config + submit). Pulled out of routes/integrations.builder.tsx
// verbatim -- same handleGenerate/planAndApplyApp contract, only moved
// so that route isn't carrying this JSX inline alongside the service list.
export interface ConsumerGenerationPanelProps {
  generateExecutionToken: boolean;
  setGenerateExecutionToken: (value: boolean) => void;
  serviceAuthentication?: ReactNode;
  generationMode: AppCreationMode;
  existingApp?: { name: string; bucket?: string; owner: string };
  selectedWorkflowCount?: number;
  selectionError?: string;
  selectionPending?: boolean;
  mcpDescription: string;
  setMcpDescription: (value: string) => void;
  intelligentSearch: boolean;
  setIntelligentSearch: (value: boolean) => void;
  ownerTeams: AppOwningTeam[];
  ownerTeamId: string;
  setOwnerTeamId: (id: string) => void;
  availableBuckets: AppBuildSelector[];
  bucketId: string;
  setBucketId: (id: string) => void;
  onCreateCredential?: () => void;
  sdkName: string;
  setSdkName: (name: string) => void;
  setIsDuplicate: (value: boolean) => void;
  checkDuplicateSDK: () => void;
  totalSelectedWebhooks: number;
  webhookAttachment: string;
  setWebhookAttachment: (value: string) => void;
  appVersion: string;
  setAppVersion: (value: string) => void;
  checkingDuplicate: boolean;
  isDuplicate: boolean;
  language: SDKLanguage;
  setLanguage: (value: SDKLanguage) => void;
  agentCount: number;
  totalSelectedServices: number;
  totalSelected: number;
  unactivatedSelectedServiceIds: string[];
  data: Array<{ service: { id: string; name: string }; serviceVersions: ServiceVersion[] }>;
  versionSelections: Record<string, string>;
  handleServiceAddedToWorkspace: (serviceId: string) => void;
  handleGenerate: (e: FormEvent) => void;
  generating: boolean;
  generateStatus: string;
  sdkDeployment: { id: string; name: string; version: string; token: string } | null;
  sdkTokenCopied: boolean;
  setSdkTokenCopied: (value: boolean) => void;
  mcpDeployment: ({ id: string; token: string } & McpTransportEndpointData) | null;
  mcpTokenCopied: boolean;
  setMcpTokenCopied: (value: boolean) => void;
  AddSelectedServiceToWorkspaceButton: React.ComponentType<{
    serviceId: string;
    serviceName: string;
    versionTag?: string;
    serviceVersionId?: string;
    onAdded: (serviceId: string) => void;
  }>;
}

/** Keep the selection summary visible when browsing a different catalogue or editing the configuration. */
function GenerationModeHeader({ generationMode, totalSelected, agentCount }: ConsumerGenerationPanelProps) {
  const titles = { app: "App details", mcp: "Server details", api: "API details", sdk: "SDK details" };
  // Agent-only drafts count deployments, never the individual skills advertised on their cards.
  const agentsOnly = agentCount > 0 && agentCount === totalSelected;
  // A mixed draft can also contain workflows, events and imported tools.
  const unit = agentsOnly ? (agentCount === 1 ? "agent" : "agents") : (totalSelected === 1 ? "capability" : "capabilities");
  return <div className="flex min-h-[55px] flex-wrap items-center justify-between gap-2 border-b border-slate-200 px-4 py-3">
    <h2 className="text-sm font-semibold text-slate-900">{titles[generationMode]}</h2>
    <span aria-live="polite" className="text-xs font-medium text-[var(--brand-violet-hover)]">
      {/* Avoid an empty counter before any choices have been made. */}
      {totalSelected > 0 && `${totalSelected} ${unit} selected`}
    </span>
  </div>;
}

const inputClass = "h-10 w-full min-w-0 rounded-lg border border-slate-300 bg-white px-3 text-sm font-normal text-slate-900 placeholder:text-slate-400 focus:border-[var(--brand-violet)] focus:outline-none focus:ring-2 focus:ring-violet-100";

/** Captures the immutable app-family name for every delivery adapter. */
function NameField({ generationMode, sdkName, setSdkName, setIsDuplicate, checkDuplicateSDK }: {
  generationMode: AppCreationMode; sdkName: string; setSdkName: (v: string) => void; setIsDuplicate: (v: boolean) => void; checkDuplicateSDK: () => void;
}) {
  // One-company Engines use simple family names; package-manager scopes add no identity value here.
  const placeholder = generationMode === "app" ? "customer-app" : generationMode === "mcp" ? "customer-support" : generationMode === "api" ? "customer-api" : "customer-sdk";
  // The same immutable family identifier is labelled for the selected delivery method.
  const label = generationMode === "app" ? "App name" : generationMode === "mcp" ? "Server name" : generationMode === "api" ? "API name" : "SDK name";
  return (
    <div className="min-w-0">
      <label htmlFor="app-name" className="mb-1 block text-sm font-medium text-slate-700"><FieldLabel required>{label}</FieldLabel></label>
      <input
        id="app-name"
        type="text"
        required
        placeholder={placeholder}
        value={sdkName}
        onChange={/** A different name invalidates any prior duplicate result. */ e => { setSdkName(e.target.value); setIsDuplicate(false); }}
        // Only package-backed families use the SDK duplicate lookup.
        onBlur={generationMode !== "mcp" ? checkDuplicateSDK : undefined}
        className={inputClass}
      />
    </div>
  );
}

/** Keeps an optional webhook bundle name aligned with the compact identity fields. */
function WebhookBundleField({ totalSelectedWebhooks, webhookAttachment, setWebhookAttachment }: {
  totalSelectedWebhooks: number; webhookAttachment: string; setWebhookAttachment: (v: string) => void;
}) {
  if (totalSelectedWebhooks === 0) return null;
  return (
    <div>
      <label htmlFor="webhook-bundle-name" className="mb-1 block text-sm font-medium text-slate-700"><FieldLabel required>Webhook bundle</FieldLabel></label>
      <input
        id="webhook-bundle-name"
        type="text"
        required
        placeholder="customer-events"
        value={webhookAttachment}
        onChange={(event) => setWebhookAttachment(event.target.value)}
        className="w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-sm"
      />
      <p className="mt-1 text-xs text-slate-500">Name of the team-owned webhook configuration that supplies these events.</p>
    </div>
  );
}

/** Keep the version beside the app name and report collisions across the full row. */
function VersionField({ generationMode, appVersion, setAppVersion, setIsDuplicate, checkDuplicateSDK }: ConsumerGenerationPanelProps) {
  const isSdkKind = generationMode !== "mcp";
  return (
    <div className="min-w-0">
      <label htmlFor="app-version" className="mb-1 block min-h-6 text-sm font-medium text-slate-700">
        <FieldLabel required>Version</FieldLabel>
      </label>
      <input
        id="app-version"
        type="text"
        required
        placeholder="1.0.0"
        value={appVersion}
        onChange={/** A new version may resolve an existing name collision. */ e => { setAppVersion(e.target.value); setIsDuplicate(false); }}
        // MCP family checks are performed by the deployment plan.
        onBlur={isSdkKind ? checkDuplicateSDK : undefined}
        className={inputClass}
      />
    </div>
  );
}

/** Only package delivery needs an output language. */
function LanguageSelector({ generationMode, language, setLanguage }: {
  generationMode: AppCreationMode; language: SDKLanguage; setLanguage: (v: SDKLanguage) => void;
}) {
  // Combined delivery generates the same typed package as an SDK-only App.
  if (generationMode !== "sdk" && generationMode !== "app") return null;
  return (
    <div className="min-w-0">
      <label htmlFor="app-language" className="mb-1 block min-h-6 text-sm font-medium text-slate-700"><FieldLabel>Language</FieldLabel></label>
      <Select
        id="app-language"
        data-track="select_app_language"
        value={language}
        onChange={/** The select contains only supported emitters. */ event => setLanguage(event.target.value as SDKLanguage)}
        className={inputClass}
      >
        <option value="typescript">TypeScript</option>
        <option value="python">Python</option>
        <option value="go">Go</option>
      </Select>
    </div>
  );
}

type ConsumerGenerationServiceData = Array<{ service: { id: string; name: string }; serviceVersions: ServiceVersion[] }>;

function findServiceData(serviceId: string, data: ConsumerGenerationServiceData) {
  return data.find(d => d.service.id === serviceId);
}

function defaultVersionId(svcData: ConsumerGenerationServiceData[number] | undefined): string {
  if (!svcData) return "";
  const versions = svcData.serviceVersions;
  return versions && versions.length > 0 ? versions[0].id : "";
}

function versionTagFor(svcData: ConsumerGenerationServiceData[number] | undefined, versionId: string): string {
  if (!svcData) return "";
  const match = svcData.serviceVersions.find(v => v.id === versionId);
  return match ? match.name : "";
}

function unactivatedServiceDisplay(
  serviceId: string,
  data: ConsumerGenerationServiceData,
  versionSelections: Record<string, string>
) {
  const svcData = findServiceData(serviceId, data);
  const serviceName = svcData ? svcData.service.name : serviceId;
  const selectedVersionId = versionSelections[serviceId] || defaultVersionId(svcData);
  const versionTag = versionTagFor(svcData, selectedVersionId);
  return { serviceName, selectedVersionId, versionTag };
}

interface UnactivatedServicesWarningProps {
  unactivatedSelectedServiceIds: string[];
  data: ConsumerGenerationServiceData;
  versionSelections: Record<string, string>;
  onAdded: (serviceId: string) => void;
  AddSelectedServiceToWorkspaceButton: ConsumerGenerationPanelProps["AddSelectedServiceToWorkspaceButton"];
}

/** Explains the remaining workspace prerequisite without competing with the primary create action. */
function UnactivatedServicesWarning({ unactivatedSelectedServiceIds, data, versionSelections, onAdded, AddSelectedServiceToWorkspaceButton }: UnactivatedServicesWarningProps) {
  // Hide the prerequisite once every selected dependency is available.
  if (unactivatedSelectedServiceIds.length === 0) return null;
  return (
    <div className="mb-4 rounded-xl border border-slate-200 bg-slate-50 p-4">
      <p className="mb-3 text-sm leading-relaxed text-slate-600">
        {/* Match the prerequisite explanation to the number of pending services. */}
        {unactivatedSelectedServiceIds.length === 1
          ? "This service isn't in your workspace yet. Add it to continue:"
          : "These services aren't in your workspace yet. Add them to continue:"}
      </p>
      <div className="flex flex-wrap gap-2">
        {unactivatedSelectedServiceIds.map(serviceId => {
          const { serviceName, selectedVersionId, versionTag } = unactivatedServiceDisplay(serviceId, data, versionSelections);
          return (
            <AddSelectedServiceToWorkspaceButton
              key={serviceId}
              serviceId={serviceId}
              serviceName={serviceName}
              serviceVersionId={selectedVersionId}
              versionTag={versionTag}
              onAdded={onAdded}
            />
          );
        })}
      </div>
    </div>
  );
}

/** Renders progress and call-to-action copy for the selected delivery adapter. */
function GenerateSubmitButtonContent({ generating, generationMode }: { generating: boolean; generationMode: AppCreationMode }) {
  if (generating) {
    return (
      <>
        <div className="w-5 h-5 border-2 border-white/30 border-t-white rounded-full animate-spin" />
        {generationMode === "mcp" ? "Deploying..." : generationMode === "api" ? "Publishing..." : generationMode === "app" ? "Creating..." : "Generating..."}
      </>
    );
  }
  if (generationMode === "sdk" || generationMode === "app") {
    return (
      <>
        <Download className="h-4 w-4" />
        {generationMode === "app" ? "Create App" : "Create SDK"}
      </>
    );
  }
  // REST publication creates an executable app without implying a package download.
  if (generationMode === "api") {
    return (
      <>
        <Globe2 className="h-4 w-4" />
        Create REST API
      </>
    );
  }
  return (
    <>
      <Server className="h-4 w-4" />
      Create MCP server
    </>
  );
}

/** Submits one plan/apply workflow regardless of the chosen delivery adapter. */
function GenerateSubmitButton({ generating, disabled, generationMode }: { generating: boolean; disabled: boolean; generationMode: AppCreationMode }) {
  return (
    <button
      data-track="generate_sdk_or_mcp"
      type="submit"
      disabled={disabled}
      className="flex h-10 w-full items-center justify-center gap-2 rounded-lg bg-slate-950 px-4 text-sm font-medium text-white shadow-sm transition-colors hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-50"
    >
      <GenerateSubmitButtonContent generating={generating} generationMode={generationMode} />
    </button>
  );
}

function GenerationProgress({ generating, generateStatus }: { generating: boolean; generateStatus: string }) {
  if (!generating || !generateStatus) return null;
  return (
    <div className="mt-4 flex items-center justify-center gap-2.5 text-sm text-slate-500 animate-in fade-in slide-in-from-top-2 duration-300">
      <div className="flex gap-1 items-center shrink-0">
        <div className="w-1.5 h-1.5 bg-blue-500/80 rounded-full animate-bounce [animation-delay:-0.3s]" />
        <div className="w-1.5 h-1.5 bg-blue-500/80 rounded-full animate-bounce [animation-delay:-0.15s]" />
        <div className="w-1.5 h-1.5 bg-blue-500/80 rounded-full animate-bounce" />
      </div>
      <span className="text-center leading-snug">{generateStatus}</span>
    </div>
  );
}

/** Reports either generated-package or direct-REST success from SDK-kind plan/apply. */
function SdkDeploymentResult({ generationMode, sdkDeployment, sdkTokenCopied, setSdkTokenCopied }: {
  generationMode: AppCreationMode; sdkDeployment: ConsumerGenerationPanelProps["sdkDeployment"]; sdkTokenCopied: boolean; setSdkTokenCopied: (v: boolean) => void;
}) {
  if (!sdkDeployment) return null;
  const isAPI = generationMode === "api";
  return (
    <div className="mt-4 border-t border-slate-200 pt-4 text-sm text-slate-700">
      <div className="flex items-center gap-2 font-semibold text-slate-900">
        <Check className="h-4 w-4 text-emerald-600" /> {generationMode === "app" ? "App ready: SDK, MCP, and REST" : isAPI ? "REST API ready" : "SDK ready"}
      </div>
      <p className="mt-2 text-xs text-slate-500">{generationMode === "app" ? "The package is downloaded, and the same App ID and token work for REST and MCP." : isAPI ? "The API is published in this Fused workspace." : "The package has been downloaded."}</p>
      {sdkDeployment.token && (
        <ExecutionTokenField token={sdkDeployment.token} copied={sdkTokenCopied} onCopy={() => setSdkTokenCopied(true)} />
      )}
      {sdkDeployment.token ? (
        <p className="mt-2 text-xs text-slate-500">This token is displayed once. Store it securely; the CLI can issue a replacement later.</p>
      ) : (
        <p className="mt-2 text-xs text-slate-500">No new execution token was issued. Existing tokens remain valid; you can create a token later.</p>
      )}
      <a
        href={`/integrations/sdks/${sdkDeployment.id}`}
        className="mt-3 inline-flex text-xs font-medium text-blue-700 hover:underline"
      >
        View {sdkDeployment.name} {formatVersion(sdkDeployment.version)}
      </a>
    </div>
  );
}

/** Shows hosted MCP endpoints while keeping the combined App token in its shared result. */
function McpDeploymentResult({ mcpDeployment, mcpTokenCopied, setMcpTokenCopied, generationMode }: {
  mcpDeployment: ConsumerGenerationPanelProps["mcpDeployment"]; mcpTokenCopied: boolean; setMcpTokenCopied: (v: boolean) => void;
  generationMode: AppCreationMode;
}) {
  if (!mcpDeployment) return null;
  return (
    <div className="mt-4 border-t border-slate-200 pt-4 text-sm text-slate-700">
      <div className="flex items-center gap-2 font-semibold text-slate-900">
        <Check className="h-4 w-4 text-emerald-600" /> MCP server ready
      </div>
      <div className="mt-3">
        <McpTransportEndpoints endpoints={mcpDeployment} />
      </div>
      {generationMode !== "app" && mcpDeployment.token && (
        <ExecutionTokenField token={mcpDeployment.token} copied={mcpTokenCopied} onCopy={() => setMcpTokenCopied(true)} />
      )}
      {/* A skipped initial token must not be described as a secret that was displayed. */}
      {generationMode !== "app" && <p className="mt-2 text-xs text-slate-500">{mcpDeployment.token ? "This token is displayed once. Store it securely." : "No new execution token was issued. You can create a token later."}</p>}
    </div>
  );
}

/** Renders the shared creation controls while adapting delivery-specific fields and outcomes. */
export function ConsumerGenerationPanel(props: ConsumerGenerationPanelProps) {
  const {
    generationMode,
    totalSelectedWebhooks,
    webhookAttachment,
    setWebhookAttachment,
    totalSelectedServices,
    unactivatedSelectedServiceIds,
    data,
    versionSelections,
    handleServiceAddedToWorkspace,
    handleGenerate,
    generating,
    generateStatus,
    sdkDeployment,
    sdkTokenCopied,
    setSdkTokenCopied,
    mcpDeployment,
    mcpTokenCopied,
    setMcpTokenCopied,
    AddSelectedServiceToWorkspaceButton,
  } = props;

  // Pending or conflicting workflow selections cannot submit an older capability set.
  const submitDisabled = generationSubmitDisabled(props);

  return (
    <section className="min-w-0 overflow-hidden rounded-xl border border-slate-200 bg-white shadow-sm">
        <GenerationModeHeader {...props} />
        <form
          onSubmit={handleGenerate}
          className="@container space-y-4 p-4"
          toolname="generate_sdk"
          tooldescription="Create a generated SDK, direct REST API, or MCP server from selected agents and operations. Requires name and version."
        >
          <GenerationIdentity props={props} />
          {props.serviceAuthentication}
          <WebhookBundleField totalSelectedWebhooks={totalSelectedWebhooks} webhookAttachment={webhookAttachment} setWebhookAttachment={setWebhookAttachment} />
          {/* Successors inherit family settings. Group optional creation choices below the identity fields. */}
          {!props.existingApp && <div className="space-y-3 border-t border-slate-100 pt-4">
            <ExecutionTokenOption inline checked={props.generateExecutionToken} onChange={props.setGenerateExecutionToken} disabled={generating || props.selectionPending} />
            {/* Only MCP delivery can opt into remote search. Explain what is sent before enabling it. */}
            {(generationMode === "mcp" || generationMode === "app") && <IntelligentSearchField {...props} />}
          </div>}
          <div>
            {/* Workflow methods and the physical service limit are independent of agent scope. */}
            {!!props.selectedWorkflowCount && <p className="mb-3 text-xs text-slate-500">{props.selectedWorkflowCount} selected {/* Match the singular label when only one workflow is chosen. */}workflow{props.selectedWorkflowCount === 1 ? "" : "s"}. Required service versions will be enabled when you create the app.</p>}
            {totalSelectedServices > 10 && <p role="alert" className="mb-3 text-sm text-rose-700">Select up to 10 services. You have selected {totalSelectedServices}.</p>}
            <UnactivatedServicesWarning
              unactivatedSelectedServiceIds={unactivatedSelectedServiceIds}
              data={data}
              versionSelections={versionSelections}
              onAdded={handleServiceAddedToWorkspace}
              AddSelectedServiceToWorkspaceButton={AddSelectedServiceToWorkspaceButton}
            />

            <GenerateSubmitButton generating={generating} disabled={submitDisabled} generationMode={generationMode} />

            <GenerationProgress generating={generating} generateStatus={generateStatus} />

            <SdkDeploymentResult generationMode={generationMode} sdkDeployment={sdkDeployment} sdkTokenCopied={sdkTokenCopied} setSdkTokenCopied={setSdkTokenCopied} />

            <McpDeploymentResult generationMode={generationMode} mcpDeployment={mcpDeployment} mcpTokenCopied={mcpTokenCopied} setMcpTokenCopied={setMcpTokenCopied} />
          </div>
        </form>
    </section>
  );
}


/** Collects identity only for new apps; extensions retain Engine-owned family metadata. */
function GenerationIdentity({ props }: { props: ConsumerGenerationPanelProps }) {
  const existing = props.existingApp;
  return <div className="space-y-3">
    {/* Keep the version close to the name it qualifies, even on compact side-by-side layouts. */}
    <div className="grid min-w-0 gap-3 @min-[16rem]:grid-cols-[minmax(0,1fr)_6rem] @min-[26rem]:grid-cols-[minmax(0,1fr)_8rem]">
      {/* Existing apps retain family identity and credentials while accepting a new version. */}
      {existing ? <dl className="min-w-0 text-sm">
        <dt className="text-xs text-slate-500">App</dt><dd className="break-words font-medium text-slate-900">{existing.name}</dd>
        {/* Agent-only families can omit the provider binding entirely. */}
        {existing.bucket && <><dt className="mt-2 text-xs text-slate-500">Credentials</dt><dd className="break-words text-slate-700">{existing.bucket}</dd></>}
      </dl> : <NameField {...props} />}
      <VersionField {...props} />
    </div>
    {/* Duplicate feedback spans the panel rather than wrapping inside the narrow version field. */}
    {props.generationMode !== "mcp" && props.checkingDuplicate && <p role="status" className="text-xs text-slate-500">Checking version…</p>}
    {props.generationMode !== "mcp" && props.isDuplicate && <p className="flex items-start gap-2 rounded-lg bg-amber-50 p-3 text-xs text-amber-800">
      <AlertTriangle aria-hidden="true" className="h-4 w-4 shrink-0" />
      An app with this name and version already exists. Fused will preserve its immutable delivery mode and scope.
    </p>}
    {/* Only a new family chooses its description, language and ownership. */}
    {!existing && <>
      {/* A description is required for MCP discovery. */}
      {(props.generationMode === "mcp" || props.generationMode === "app") && <McpDescriptionField {...props} />}
      <LanguageSelector {...props} />
      {/* Team ownership is independent of the selected services' credential route. */}
      <AppOwnerControls needsBucket={props.totalSelectedServices > 0} ownerTeams={props.ownerTeams} ownerTeamId={props.ownerTeamId} buckets={props.availableBuckets} bucketId={props.bucketId} onOwnerTeamChange={props.setOwnerTeamId} onBucketChange={props.setBucketId} onCreateCredential={props.onCreateCredential} />
    </>}
  </div>;
}

/** One shared gate prevents pending, empty, or conflicting capability selections from being submitted. */
function generationSubmitDisabled(props: ConsumerGenerationPanelProps) {
  // Agents bring their own origin authentication. Services still need the owner's authorized bucket.
  const missingBucket = props.totalSelectedServices > 0 && !props.bucketId;
  return [props.selectionError, props.selectionPending, props.generating, props.totalSelected === 0, !props.sdkName.trim(), missingBucket, props.totalSelectedServices > 10, props.unactivatedSelectedServiceIds.length > 0].some(Boolean);
}

/** Names the authored description for the delivery the user is creating. */
function McpDescriptionField(props: ConsumerGenerationPanelProps) {
  // A combined App has one user-facing identity, while MCP-only creation describes its server.
  const isApp = props.generationMode === "app";
  return <div>
    <label className="block text-sm font-medium text-slate-700"><FieldLabel required>{isApp ? "App description" : "Server description"}</FieldLabel>
      {/* Preserve a description for MCP discovery in both creation modes. */}
      <textarea required rows={2} maxLength={1024} value={props.mcpDescription} onChange={/** Keep the text used for discovery in the shared draft. */ event => props.setMcpDescription(event.target.value)}
        placeholder="What can people do with it?"
        className="mt-1 block w-full resize-y rounded-lg border border-slate-300 px-3 py-2 text-sm font-normal placeholder:text-slate-400 focus:border-[var(--brand-violet)] focus:outline-none focus:ring-2 focus:ring-violet-100" />
    </label>
  </div>;
}

/** Shows optional intelligent search processing consent beside the final creation action. */
function IntelligentSearchField(props: ConsumerGenerationPanelProps) {
  return <div className="flex items-start gap-2.5">
    <input id="app-intelligent-search" type="checkbox" checked={props.intelligentSearch}
      onChange={/** Only this opt-in enables remote search in the app config. */ event => props.setIntelligentSearch(event.target.checked)}
      aria-describedby="intelligent-search-disclosure" className="mt-0.5 h-4 w-4 shrink-0 accent-[var(--brand-violet)]" />
    <div>
      <label htmlFor="app-intelligent-search" className="block cursor-pointer text-sm font-medium text-slate-900">Intelligent search</label>
      <p id="intelligent-search-disclosure" className="mt-0.5 text-xs leading-4 text-slate-500">Fused sends search intent, operation names and descriptions to AI providers.</p>
    </div>
  </div>;
}
