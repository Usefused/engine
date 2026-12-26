import { useEffect, useRef, useState, type FormEvent, type KeyboardEvent as ReactKeyboardEvent } from "react";
import { createPortal } from "react-dom";
import { Link } from "@remix-run/react";
import { ChevronDown, ExternalLink, Loader2, Search, UploadCloud } from "lucide-react";
import { api, type ServiceAgentCard, type ServiceAgentCardSkill, type SpecificationImportPlan } from "~/lib/api";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { ImportPlanPreviewCard } from "~/components/ImportPlanPreviewCard";
import { ServiceCatalogHeader, ServiceCatalogOptions } from "~/components/integration-details/ServiceCatalogHeader";
import {
  OperationCodeExample,
  OperationDetailsBody,
  OperationDetailsHeader,
  OperationDetailsPanel,
  OperationSection,
  OperationSummary,
} from "~/components/OperationDetailsParts";
import { handleDrawerKeyboard } from "~/lib/focus-trap";

const inputClass = "w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-100";
const buttonClass = "inline-flex items-center justify-center gap-2 rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-700 disabled:cursor-not-allowed disabled:opacity-50";

export interface ServiceAgentTabProps {
  serviceName: string;
  serviceSlug: string;
  versionName: string;
  card?: ServiceAgentCard | null;
  canManage: boolean;
  canReadAgents: boolean;
  onSaved: () => void | Promise<void>;
}

/** Filters declared A2A skills by name, ID, description, or tag without mutating the card. */
function filterSkills(skills: ServiceAgentCardSkill[], query: string): ServiceAgentCardSkill[] {
  const term = query.trim().toLocaleLowerCase();
  // Preserve full ordering when no search query is entered.
  if (!term) return skills;
  return skills.filter((skill) =>
    [skill.name, skill.id, skill.description, ...(skill.tags ?? [])]
      .join(" ")
      .toLocaleLowerCase()
      .includes(term)
  );
}

/** Lightweight Service Details tab displaying A2A Agent Card actions, detail sidebar, and import drawer. */
export default function ServiceAgentTab({
  serviceName,
  serviceSlug,
  versionName,
  card,
  canManage,
  canReadAgents,
  onSaved,
}: ServiceAgentTabProps) {
  const [query, setQuery] = useState("");
  const [selectedSkill, setSelectedSkill] = useState<ServiceAgentCardSkill | null>(null);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [preview, setPreview] = useState<SpecificationImportPlan | null>(null);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");

  // Clear any open skill sidebar when the underlying Agent Card updates or switches versions.
  useEffect(() => {
    setSelectedSkill(null);
  }, [card, versionName]);

  /** Opens the Agent Card import drawer in authoring mode. */
  function openImportDrawer() {
    setPreview(null);
    setError("");
    setDrawerOpen(true);
  }

  /** Closes the Agent Card import drawer when no mutation is in flight. */
  function closeImportDrawer() {
    // Prevent closing mid-request so errors and completion stay visible.
    if (busy) return;
    setDrawerOpen(false);
    setPreview(null);
    setError("");
  }

  /** Plans an Agent Card update through the unified /integrations/import/plan endpoint. */
  async function plan(source: { url?: string; content?: string }) {
    // Reject calls when the service version target is missing.
    if (!serviceSlug || !versionName) {
      setError("Select an enabled service version before importing an Agent Card.");
      return;
    }
    setDrawerOpen(true);
    setBusy("Validating Agent Card");
    setError("");
    setPreview(null);
    try {
      const next = await api.integrations.planImport({
        name: serviceName,
        slug: serviceSlug,
        target_type: "agent",
        destination_version: versionName,
        source_url: source.url,
        source_content: source.content,
      });
      setPreview(next);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "Failed to plan Agent Card import.");
    } finally {
      setBusy("");
    }
  }

  /** Commits the reviewed Agent Card plan and reloads the parent service version. */
  async function apply() {
    // Only a completed preview plan may be applied.
    if (!preview) return;
    setBusy("Saving Agent Card");
    setError("");
    try {
      await api.integrations.applyImport(preview.plan_id, preview.review_hash);
      setPreview(null);
      setDrawerOpen(false);
      await onSaved();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "Failed to apply Agent Card.");
    } finally {
      setBusy("");
    }
  }

  const actions = canManage
    ? [
        {
          label: card ? "Update Agent Card" : "Import Agent Card",
          onSelect: openImportDrawer,
        },
        // Allow refreshing cards served over HTTP loopback in development as well as HTTPS.
        ...(card?.source_url?.startsWith("https://") || card?.source_url?.startsWith("http://")
          ? [{ label: "Refresh from URL", onSelect: () => { void plan({ url: card.source_url }); } }]
          : []),
      ]
    : [];

  const skills = card?.skills ?? [];
  const visible = filterSkills(skills, query);
  const primaryInterface = card?.supportedInterfaces?.find((iface) => iface.protocolBinding === "HTTP+JSON") ?? card?.supportedInterfaces?.[0];

  return (
    <section className="space-y-5" aria-label="Agent capabilities">
      <div className="min-w-0 rounded-xl border border-slate-200 bg-white">
        <ServiceCatalogHeader
          title="Explore agent capabilities"
          description="Browse actions and skills declared by this service's A2A Agent Card."
        >
          {actions.length > 0 && <ServiceCatalogOptions actions={actions} disabled={!!busy || drawerOpen} />}
        </ServiceCatalogHeader>

        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 px-4 py-3 sm:px-5">
          <div className="relative w-full min-w-0 sm:w-auto sm:min-w-[250px] sm:flex-1">
            <Search aria-hidden="true" className="absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400" />
            <input
              aria-label="Search agent capabilities"
              className="w-full rounded-md border border-slate-300 py-1.5 pl-9 pr-8 text-sm focus:border-slate-500 focus:outline-none focus:ring-1 focus:ring-gray-500"
              placeholder="Search skills, IDs, or tags…"
              value={query}
              onChange={(event) => setQuery(event.target.value)}
            />
            {query && (
              <button type="button" aria-label="Clear agent search" className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-600" onClick={() => setQuery("")}>
                ✕
              </button>
            )}
          </div>
          <span role="status" className="text-xs text-slate-400">{visible.length} shown</span>
        </div>

        {/* Metadata strip surfaces interface URL, version, and operational grants link cleanly. */}
        {card && (
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 bg-slate-50/50 px-4 py-2.5 text-xs sm:px-5">
            <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-slate-600">
              {primaryInterface && (
                <span className="break-all">
                  <span className="mr-1.5 text-slate-400">Interface</span>
                  {primaryInterface.url} ({primaryInterface.protocolBinding} {primaryInterface.protocolVersion})
                </span>
              )}
              <span><span className="mr-1.5 text-slate-400">Card</span>{card.version}</span>
              {card.defaultInputModes?.length > 0 && (
                <span><span className="mr-1.5 text-slate-400">Modes</span>{card.defaultInputModes.join(", ")} → {card.defaultOutputModes?.join(", ")}</span>
              )}
            </div>
            {canReadAgents && (
              <Link to="/integrations/agents" className="inline-flex items-center gap-1 font-medium text-slate-700 hover:underline">
                Manage grants & tokens <ExternalLink className="h-3 w-3" aria-hidden="true" />
              </Link>
            )}
          </div>
        )}

        {/* Empty, search-miss, and populated capability states stay visually distinct. */}
        {!card && !drawerOpen && (
          <div className="flex flex-col items-center justify-center gap-3 px-5 py-12 text-center">
            <p className="text-sm text-slate-500">No A2A Agent Card attached to this service version yet.</p>
            {/* Give confirmed owners a direct button to attach an Agent Card without hunting inside Options. */}
            {canManage && (
              <button
                type="button"
                onClick={openImportDrawer}
                className={buttonClass + " cursor-pointer"}
              >
                Import Agent Card
              </button>
            )}
          </div>
        )}

        {card && visible.length === 0 && (
          <p className="p-8 text-center text-sm text-slate-500">
            {query.trim() ? "No matching skills." : "This Agent Card declares no skills."}
          </p>
        )}

        {card && visible.length > 0 && (
          <div className="divide-y divide-slate-100">
            {visible.map((skill) => (
              <button
                key={skill.id}
                type="button"
                onClick={() => setSelectedSkill(skill)}
                className="block w-full px-4 py-4 text-left transition-colors hover:bg-slate-50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-slate-950 sm:px-5 cursor-pointer"
              >
                <span className="flex items-start justify-between gap-3 sm:items-center">
                  <span className="flex min-w-0 flex-wrap items-center gap-2.5">
                    <span className="shrink-0 rounded bg-purple-100 px-1.5 py-0.5 text-[10px] font-bold text-purple-700">SKILL</span>
                    <span className="text-sm font-medium text-slate-900">{skill.name}</span>
                    <code className="break-all text-xs text-slate-400">{skill.id}</code>
                  </span>
                  <ChevronDown aria-hidden="true" className="h-4 w-4 shrink-0 -rotate-90 text-slate-400" />
                </span>
                {skill.description && <span className="mt-1 block text-xs text-slate-500">{skill.description}</span>}
                {skill.tags?.length > 0 && (
                  <span className="mt-2 flex flex-wrap gap-1.5">
                    {skill.tags.map((tag) => (
                      <span key={tag} className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-600">{tag}</span>
                    ))}
                  </span>
                )}
              </button>
            ))}
          </div>
        )}
      </div>

      {/* Inspecting an agent skill opens the same right-hand sidebar used by operations and MCP items. */}
      {card && selectedSkill && (
        <AgentSkillDetails
          skill={selectedSkill}
          card={card}
          onClose={() => setSelectedSkill(null)}
        />
      )}

      {/* Owner imports use the same right-hand slide-over drawer as endpoint and webhook imports. */}
      {drawerOpen && canManage && (
        <AgentImportDrawer
          serviceName={serviceName}
          versionName={versionName}
          hasExistingCard={Boolean(card)}
          initialURL={card?.source_url}
          preview={preview}
          busy={busy}
          error={error}
          onPlan={plan}
          onApply={apply}
          onChangeSource={() => { setPreview(null); setError(""); }}
          onClose={closeImportDrawer}
        />
      )}
    </section>
  );
}

/** Right-hand detail sidebar for inspecting a single A2A skill, matching EndpointDetailsSidebar. */
function AgentSkillDetails({
  skill,
  card,
  onClose,
}: {
  skill: ServiceAgentCardSkill;
  card: ServiceAgentCard;
  onClose: () => void;
}) {
  const primaryInterface = card.supportedInterfaces?.find((iface) => iface.protocolBinding === "HTTP+JSON") ?? card.supportedInterfaces?.[0];
  const inputModes = card.defaultInputModes ?? [];
  const outputModes = card.defaultOutputModes ?? [];

  return createPortal(
    <OperationDetailsPanel
      label={`Agent skill ${skill.name}`}
      onClose={onClose}
      header={
        <OperationDetailsHeader
          badge="SKILL"
          badgeClass="bg-purple-100 text-purple-700"
          identity={skill.id}
          copyLabel="Copy Skill ID"
          closeLabel="Close skill details"
          kind={primaryInterface ? `A2A ${primaryInterface.protocolVersion}` : "A2A"}
          kindClass="bg-slate-50 text-slate-500 border-slate-200"
          onClose={onClose}
        />
      }
    >
      <OperationDetailsBody>
        <OperationSummary title={skill.name} description={skill.description} />

        {skill.tags?.length > 0 && (
          <OperationSection title="Tags">
            <div className="flex flex-wrap gap-1.5">
              {skill.tags.map((tag) => (
                <span key={tag} className="rounded-md border border-slate-200 bg-slate-50 px-2 py-1 text-xs font-medium text-slate-700">
                  {tag}
                </span>
              ))}
            </div>
          </OperationSection>
        )}

        {(inputModes.length > 0 || outputModes.length > 0) && (
          <OperationSection title="Supported modes">
            <dl className="grid grid-cols-1 gap-3 rounded-xl border border-slate-200 bg-slate-50/50 p-4 text-xs sm:grid-cols-2">
              <div>
                <dt className="font-medium text-slate-500">Input modes</dt>
                <dd className="mt-1 font-mono text-slate-800">{inputModes.join(", ") || "—"}</dd>
              </div>
              <div>
                <dt className="font-medium text-slate-500">Output modes</dt>
                <dd className="mt-1 font-mono text-slate-800">{outputModes.join(", ") || "—"}</dd>
              </div>
            </dl>
          </OperationSection>
        )}

        {/* Service-level Agent Card metadata lives in Service configuration; keep this panel focused on the skill itself. */}
        <OperationCodeExample
          label="Skill definition"
          language="JSON"
          code={JSON.stringify(skill, null, 2)}
          copyLabel="Copy skill JSON"
        />
      </OperationDetailsBody>
    </OperationDetailsPanel>,
    document.body
  );
}

/** Right-hand slide-over drawer for importing or updating an A2A Agent Card, matching ServiceEndpointImport. */
function AgentImportDrawer({
  serviceName,
  versionName,
  hasExistingCard,
  initialURL,
  preview,
  busy,
  error,
  onPlan,
  onApply,
  onChangeSource,
  onClose,
}: {
  serviceName: string;
  versionName: string;
  hasExistingCard: boolean;
  initialURL?: string;
  preview: SpecificationImportPlan | null;
  busy: string;
  error: string;
  onPlan: (source: { url?: string; content?: string }) => Promise<void>;
  onApply: () => Promise<void>;
  onChangeSource: () => void;
  onClose: () => void;
}) {
  const [mode, setMode] = useState<"url" | "text">("url");
  const [url, setURL] = useState(initialURL ?? "");
  const [content, setContent] = useState("");
  const [fileName, setFileName] = useState("");
  const [localError, setLocalError] = useState("");
  const panel = useRef<HTMLElement>(null);

  // Move focus into the drawer on open and restore the trigger on dismissal.
  useEffect(() => {
    const previous = document.activeElement as HTMLElement | null;
    panel.current?.focus();
    return () => previous?.focus();
  }, []);

  /** Submits the active URL or content mode to Registry plan validation. */
  function submit(event: FormEvent) {
    event.preventDefault();
    setLocalError("");
    // Route URL submissions separately from uploaded/pasted Agent Card documents.
    if (mode === "url") {
      // Ignore empty URL submissions rather than issuing a failing plan request.
      if (!url.trim()) return;
      void onPlan({ url: url.trim() });
      return;
    }
    // Surface an inline prompt when submitting upload/paste mode with no Agent Card content.
    if (!content.trim()) {
      setLocalError("Upload a file or paste an Agent Card.");
      return;
    }
    void onPlan({ content: content.trim() });
  }

  /** Traps keyboard navigation and handles Escape dismissal cleanly. */
  function handleKeyDown(event: ReactKeyboardEvent<HTMLElement>) {
    handleDrawerKeyboard(event, panel.current, onClose, {
      selector: 'button:not(:disabled), input:not(:disabled), textarea:not(:disabled), [tabindex="0"]',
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
        aria-labelledby="agent-import-title"
        className="fixed inset-y-0 right-0 z-50 flex w-full max-w-2xl flex-col overflow-y-auto bg-white p-6 shadow-xl outline-none"
      >
        <header className="mb-6 flex items-start justify-between gap-4">
          <div>
            <h2 id="agent-import-title" className="text-lg font-semibold text-slate-900">
              {hasExistingCard ? "Update Agent Card" : "Import Agent Card"}
            </h2>
            <p className="mt-1 text-sm text-slate-500">{serviceName} · {versionName}</p>
          </div>
          <button type="button" aria-label="Close Agent Card import" disabled={!!busy} onClick={onClose} className="rounded-full p-1.5 text-slate-400 hover:bg-slate-100 hover:text-slate-600 cursor-pointer disabled:opacity-50">
            ✕
          </button>
        </header>

        <p className="mb-5 text-sm text-slate-600">
          Attach or update an A2A 1.0 Agent Card for this service version. Existing endpoints, webhooks, and MCP catalogs remain untouched.
        </p>

        {(error || localError) && (
          <p role="alert" className="mb-4 rounded-md bg-red-50 p-3 text-sm text-red-700">{error || localError}</p>
        )}

        {busy && (
          <p role="status" className="mb-4 flex items-center gap-2 text-sm text-slate-500">
            <Loader2 size={16} className="animate-spin" />{busy}…
          </p>
        )}

        {preview ? (
          <div className="space-y-5">
            <ImportPlanPreviewCard plan={preview} />
            <div className="flex items-center gap-3">
              <button type="button" disabled={!!busy} onClick={() => { void onApply(); }} className={buttonClass + " cursor-pointer"}>
                {hasExistingCard ? "Save changes" : "Import Agent Card"}
              </button>
              <button type="button" disabled={!!busy} onClick={onChangeSource} className="text-sm text-slate-600 hover:text-slate-900 cursor-pointer">
                Change source
              </button>
            </div>
          </div>
        ) : (
          <form className="space-y-4" onSubmit={submit}>
            <div className="flex w-fit rounded-lg bg-slate-100 p-1 text-xs">
              <button type="button" onClick={() => setMode("url")} className={`rounded-md px-3 py-1 font-medium cursor-pointer ${mode === "url" ? "bg-white text-slate-900 shadow-sm" : "text-slate-600"}`}>
                Provide URL
              </button>
              <button type="button" onClick={() => setMode("text")} className={`rounded-md px-3 py-1 font-medium cursor-pointer ${mode === "text" ? "bg-white text-slate-900 shadow-sm" : "text-slate-600"}`}>
                Upload / Paste
              </button>
            </div>

            {mode === "url" ? (
              <label className="block space-y-1 text-xs font-medium text-slate-700">
                <FieldLabel required>Agent Card URL</FieldLabel>
                <input
                  className={inputClass}
                  required
                  type="url"
                  pattern="https?://.*"
                  placeholder="https://agent.example.com/.well-known/agent-card.json"
                  value={url}
                  disabled={!!busy}
                  onChange={(e) => setURL(e.target.value)}
                />
              </label>
            ) : (
              <div className="space-y-3">
                <div className="relative rounded-xl border-2 border-dashed border-slate-300 bg-white p-5 text-center hover:bg-slate-50">
                  <input
                    type="file"
                    accept=".json,.yaml,.yml"
                    className="absolute inset-0 h-full w-full cursor-pointer opacity-0"
                    onChange={(e) => {
                      const file = e.target.files?.[0];
                      // Ignore file-picker cancellation events that carry no selected file.
                      if (!file) return;
                      // Cap client-side file reads at 1MB to prevent oversized uploads from freezing the drawer.
                      if (file.size > 1024 * 1024) {
                        setLocalError("Agent Card must be smaller than 1MB.");
                        return;
                      }
                      setLocalError("");
                      setFileName(file.name);
                      const reader = new FileReader();
                      reader.onload = (ev) => setContent(String(ev.target?.result ?? ""));
                      reader.readAsText(file);
                    }}
                  />
                  <UploadCloud className="mx-auto h-5 w-5 text-slate-400" />
                  <p className="mt-1 text-xs text-slate-600">{fileName ? `Loaded ${fileName}` : "Upload JSON or YAML Agent Card"}</p>
                </div>
                <textarea
                  rows={8}
                  value={content}
                  disabled={!!busy}
                  onChange={(e) => { setContent(e.target.value); setFileName(""); }}
                  placeholder='{"name": "Support Agent", "version": "1.0.0", ...}'
                  className={`${inputClass} font-mono text-xs`}
                />
              </div>
            )}

            <div className="flex items-center gap-3 pt-2">
              <button className={buttonClass + " cursor-pointer"} disabled={!!busy} type="submit">Preview Agent Card</button>
              <button type="button" disabled={!!busy} onClick={onClose} className="text-sm text-slate-500 cursor-pointer">Cancel</button>
            </div>
          </form>
        )}
      </section>
    </div>,
    document.body
  );
}
