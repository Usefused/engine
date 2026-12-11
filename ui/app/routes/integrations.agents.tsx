import { useEffect, useState } from "react";
import { useNavigate, type MetaFunction } from "@remix-run/react";
import { Bot, Plus, RefreshCw } from "lucide-react";
import { api, type RegisteredAgent } from "~/lib/api";
import { WorkspacePermissionGate, useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { IntegrationSourceTabs } from "~/components/layout/IntegrationSourceTabs";
import { CataloguePageHeader, catalogueActionClassName, catalogueSecondaryActionClassName } from "~/components/layout/CataloguePageHeader";
import { IntegrationCatalogueCard, IntegrationCatalogueGrid, IntegrationDescription } from "~/components/layout/IntegrationCatalogueCard";
import { ServiceIcon } from "~/components/ServiceIcon";
import { AgentCardForm } from "~/components/agents/AgentCardForm";
import { useToast } from "~/components/Toast";

/** Name the agent catalogue independently from each registration's detail page. */
export const meta: MetaFunction = () => [{ title: "Agents - Fused" }];

/** Keep private catalogue entries behind the same permission as directly opened details. */
export default function AgentsPage() {
  return <><IntegrationSourceTabs /><WorkspacePermissionGate permission="agent.read" area="registered agents"><AgentRegistry /></WorkspacePermissionGate></>;
}

/** Present agents as navigable integration cards and send new registrations to their own detail page. */
function AgentRegistry() {
  const navigate = useNavigate();
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const canManage = hasWorkspacePermission(access, "agent.manage");
  const [agents, setAgents] = useState<RegisteredAgent[]>([]);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [revision, setRevision] = useState(0);
  const [creating, setCreating] = useState(false);

  useEffect(/** Ignore catalogue responses owned by a previous page or refresh. */ () => {
    let active = true;
    setLoading(true);
    setError("");
    api.agents.list().then(/** Publish only the latest requested catalogue. */ values => {
      // Navigation must not replace another view's data.
      if (active) setAgents(values);
    }).catch(/** Failed reads remain distinct from an empty registry. */ () => {
      // The current request alone owns visible errors.
      if (active) setError("Unable to load registered agents. Refresh to try again.");
    }).finally(/** Finish loading only while this request is still owned. */ () => {
      // A newer refresh owns its own loading state.
      if (active) setLoading(false);
    });
    return /** Detach outstanding requests when leaving the catalogue. */ () => { active = false; };
  }, [revision]);

  /** Registration creates one identity and immediately opens its canonical detail URL. */
  async function save(input: Record<string, unknown>) {
    // Stale or repeated form submissions cannot create duplicate registrations.
    if (!canManage || busy) return;
    setBusy(true);
    setError("");
    try {
      const saved = await api.agents.create(input);
      toast.success("Agent registered.");
      navigate(`/integrations/agents/${encodeURIComponent(saved.id)}`);
    } catch (error) {
      // Preserve the draft while exposing actionable server errors.
      setError(error instanceof Error ? error.message : "Unable to register this agent.");
    } finally {
      setBusy(false);
    }
  }

  return <div className="min-w-0 space-y-6">
    <CataloguePageHeader title="Agents" icon={Bot} description="Register agents hosted anywhere and control which agents and apps can call them." actions={<div className="flex items-center gap-2">
      <button type="button" disabled={loading || busy} className={catalogueSecondaryActionClassName} onClick={/** Reload catalogue metadata without changing access. */ () => setRevision(/** Refreshes use the latest state. */ value => value + 1)}><RefreshCw className="h-4 w-4" aria-hidden="true" />Refresh</button>
      {/* Only registration managers may open or submit the shared card form. */}
      {canManage && <button type="button" disabled={busy} className={catalogueActionClassName} onClick={/** Keep creation explicit and reversible without changing a saved agent. */ () => setCreating(/** Toggle the local draft only. */ value => !value)}><Plus className="h-4 w-4" aria-hidden="true" />{creating ? "Cancel registration" : "Register agent"}</button>}
    </div>} />
    {/* Failures retain the existing catalogue and any unsaved registration draft. */}
    {error && <p role="alert" className="rounded-lg bg-red-50 p-3 text-sm text-red-700">{error}</p>}
    {creating && canManage && <AgentCardForm agents={agents} busy={busy} onSave={save} />}
    <section aria-label="Registered agents">
      {/* Loading and an empty catalogue must remain distinct. */}
      {loading && <p role="status" className="text-sm text-slate-500">Loading agents…</p>}
      {!loading && !error && agents.length === 0 && <p className="rounded-xl border border-slate-200 bg-white p-5 text-sm text-slate-500">Register an Agent Card to bring your first agent into Fused.</p>}
      <IntegrationCatalogueGrid>{agents.map(/** Stable agent identity owns both its React key and native detail link. */ agent => <IntegrationCatalogueCard key={agent.id} href={`/integrations/agents/${encodeURIComponent(agent.id)}`} title={agent.card.name} icon={<ServiceIcon name={agent.card.name} />} identity={<p className="mt-1 text-xs text-slate-500">{agent.environment} · Revision {agent.revision}</p>} badges={<span className="rounded-md bg-slate-100 px-2 py-0.5 text-[10px] font-medium text-slate-600">{agent.status}</span>}>
        <IntegrationDescription description={agent.card.description} />
        <p className="mt-4 text-xs text-slate-500">Capabilities: {agent.card.skills.length} · Card {agent.card.version}</p>
      </IntegrationCatalogueCard>)}</IntegrationCatalogueGrid>
    </section>
  </div>;
}
