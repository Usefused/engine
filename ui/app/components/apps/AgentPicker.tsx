import { useEffect, useState } from "react";
import { ArrowUpRight, LockKeyhole } from "lucide-react";
import { Link } from "@remix-run/react";
import { api, type AgentSelection, type RegisteredAgent } from "~/lib/api";
import { AppSelectionCard, AppSelectionHeader, AppSelectionSearch } from "~/components/apps/AppSelection";
import { SelectionCheckboxRow } from "~/components/SelectionCheckboxRow";

export type AgentPickerProps = {
  value: Record<string, AgentSelection>;
  onChange: (next: Record<string, AgentSelection>) => void;
  disabled: boolean;
};

/** Retain the authored alias for an exact deployment instead of replacing it with a generated name. */
function selectedAlias(value: Record<string, AgentSelection>, agent: AgentSelection) {
  return Object.keys(value).find(/** Environments distinguish deployments with the same registration name. */ alias => value[alias].agent === agent.agent && value[alias].environment === agent.environment);
}

/** Select whole registered deployments through the same searchable disclosure cards as provider services. */
export function AgentPicker({ value, onChange, disabled }: AgentPickerProps) {
  const [agents, setAgents] = useState<RegisteredAgent[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  const [query, setQuery] = useState("");
  const [expanded, setExpanded] = useState<Record<string, boolean>>({});
  // Saved drafts start in review. Fresh drafts keep the full list visible while the user makes multiple choices.
  const [browsingAgents, setBrowsingAgents] = useState(Object.keys(value).length === 0);
  useEffect(/** Catalogue visibility permits draft selection but never creates a runtime caller grant. */ () => {
    let active = true;
    setLoading(true);
    setError("");
    api.agents.list().then(/** Only the latest mounted request owns this catalogue. */ items => {
      // Navigation and retries invalidate older responses.
      if (active) setAgents(items);
    }).catch(/** Failed reads must not appear as an empty registry or erase selected references. */ () => {
      // Obsolete failures cannot replace the current search or review state.
      if (active) setError("Unable to load registered agents.");
    }).finally(/** Finish only the request that still owns the picker. */ () => {
      // A retry has its own loading state.
      if (active) setLoading(false);
    });
    return /** Ignore late results after navigation or a retry. */ () => { active = false; };
  }, [attempt]);

  /** Narrow a selected alias without affecting any other deployment or published app version. */
  function remove(alias: string) {
    // Busy review/apply must not change the document being submitted.
    if (disabled) return;
    const next = { ...value };
    delete next[alias];
    // Once review is empty, future selections should stay in the catalogue.
    if (Object.keys(next).length === 0) setBrowsingAgents(true);
    onChange(next);
  }

  /** Add or remove one deployment while preserving aliases and never writing caller grants. */
  function toggle(agent: RegisteredAgent) {
    // Creation and saved-plan review own an immutable draft while their request is in flight.
    if (disabled) return;
    const existing = selectedAlias(value, { agent: agent.name, environment: agent.environment });
    // Disabled deployments remain removable from a new version of an existing app.
    if (existing) { remove(existing); return; }
    // An inactive registration cannot be newly selected even through a stale UI event.
    if (agent.status !== "active") return;
    const next = { ...value };
    const base = "agent_" + agent.name.replace(/-/g, "_").slice(0, 50);
    let alias = base;
    let index = 2;
    // Distinct environments must never overwrite another selected deployment's alias.
    while (next[alias]) { alias = base + "_" + index; index++; }
    next[alias] = { agent: agent.name, environment: agent.environment };
    onChange(next);
  }

  const selectedCount = Object.keys(value).length;
  // Clearing the last agent returns to discovery, just like clearing all service operations.
  const browsing = browsingAgents || selectedCount === 0;
  const term = query.trim().toLowerCase();
  const visible = agents.filter(/** Review only selected deployments; catalogue search never changes selected scope. */ agent => {
    const selected = Boolean(selectedAlias(value, { agent: agent.name, environment: agent.environment }));
    // Review ignores a previous catalogue search so every selected deployment remains visible.
    if (!browsing) return selected;
    return [agent.name, agent.card.name, agent.card.description, agent.environment].join(" ").toLowerCase().includes(term);
  });
  // Successful catalogue reads can identify removed registrations while retaining a way to narrow the draft.
  const unavailable = Object.entries(value).filter(/** Use exact identity rather than a same-name deployment in another environment. */ ([, ref]) => !agents.some(/** Resolve each selected declaration against the authorized catalogue. */ agent => agent.name === ref.agent && agent.environment === ref.environment));

  return <div className="min-w-0">
    <AppSelectionHeader kind="agents" selectedCount={selectedCount} browsing={browsing} onBrowse={setBrowsingAgents} disabled={disabled}>
      <AppSelectionSearch query={query} onChange={setQuery}
        onSearch={/** Local filtering needs no request. */ event => event.preventDefault()}
        onClear={/** Clear just the catalogue filter. */ () => setQuery("")}
        label="Search agents" placeholder="Search agents" disabled={disabled} />
    </AppSelectionHeader>
    <div className="divide-y divide-slate-100">
      {/* Loading, failed reads, and empty results must remain distinct. */}
      {loading && <p role="status" className="p-6 text-center text-sm text-slate-500">Loading agents…</p>}
      {error && <div role="alert" className="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-700">{error}<button type="button" disabled={disabled} onClick={/** Retry catalogue discovery without changing selected aliases. */ () => setAttempt(/** Use the newest request sequence. */ previous => previous + 1)} className="ml-2 font-medium underline">Try again</button></div>}
      {!loading && !error && visible.length === 0 && unavailable.length === 0 && <div className="px-4 py-10 text-center text-sm text-slate-500"><p className="font-medium text-slate-600">{term && browsing ? "No agents match your search." : "No registered agents available."}</p><p className="mt-1 text-sm">Select services or <Link className="underline" to="/integrations/agents">manage registered agents</Link>.</p></div>}
      {visible.map(/** One card represents a whole deployment; its skills remain descriptive. */ agent => {
        const selected = Boolean(selectedAlias(value, { agent: agent.name, environment: agent.environment }));
        // Existing inactive selections can be removed but not newly added.
        const locked = disabled || (agent.status !== "active" && !selected);
        return <AppSelectionCard key={agent.id} name={agent.card.name}
          reference={`${agent.name} · ${agent.environment} · ${agent.status}`}
          selectedCount={Number(selected)} expanded={Boolean(expanded[agent.id])}
          checkbox={{ label: `Use ${agent.card.name} (${agent.environment})`, checked: selected, disabled: locked,
            onChange: /** Select the whole deployment independently of its descriptive skills. */ () => toggle(agent) }}
          onExpand={/** Inspect the card without changing the draft. */ () => setExpanded(/** Each deployment owns its disclosure state. */ previous => ({ ...previous, [agent.id]: !previous[agent.id] }))}>
          <div className="space-y-3 break-words p-4">
            <p className="text-sm leading-5 text-slate-600">{agent.card.description}</p>
            {/* Keep capability details readable without duplicating the card description or adding permission controls. */}
            {agent.card.skills.length > 0 && <div>
              <h4 className="text-xs font-medium text-slate-500">Capabilities</h4>
              <ul className="mt-1.5 space-y-2">{agent.card.skills.map(/** Skills explain what the agent offers. */ skill =>
                <li key={skill.id} className="text-sm text-slate-800">{skill.name}
                  {/* Some publishers repeat the summary verbatim as their only skill. */}
                  {skill.description && skill.description !== agent.card.description && <p className="text-xs text-slate-500">{skill.description}</p>}
                </li>)}</ul>
            </div>}
            <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-slate-500">
              <span>v{agent.card.version} · Revision {agent.revision}</span>
              <Link to={`/integrations/agents/${encodeURIComponent(agent.id)}`} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 font-medium text-slate-700 hover:underline">
                View agent <ArrowUpRight className="h-3.5 w-3.5" aria-hidden="true" />
              </Link>
            </div>
          </div>
        </AppSelectionCard>;
      })}
      {/* Removed registrations remain explicitly removable; a failed catalogue read cannot declare them unavailable. */}
      {!loading && !error && unavailable.map(/** Preserve the exact authored alias while offering only a narrowing operation. */ ([alias, ref]) => <div key={alias} className="overflow-hidden rounded-xl border border-slate-200 bg-white"><SelectionCheckboxRow checked disabled={disabled} onChange={/** Removing an unavailable alias never substitutes another target. */ () => remove(alias)} label={`Remove unavailable agent ${ref.agent} (${ref.environment})`}><span className="text-sm font-medium">{ref.agent} · {ref.environment}</span><p className="text-xs text-slate-500">Registration unavailable. Remove this selection or restore access to its registration.</p></SelectionCheckboxRow></div>)}
    </div>
    {/* Caller approval is separate from inclusion in the app. Keep that distinction next to the selector. */}
    {selectedCount > 0 && <div className="flex items-start gap-2 border-t border-slate-100 px-4 py-3 text-xs leading-5 text-slate-500">
      <LockKeyhole className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
      <p>An access manager must <Link className="font-medium text-slate-700 underline underline-offset-2" to="/integrations/agents" target="_blank" rel="noopener noreferrer">approve agent access</Link>.</p>
    </div>}
  </div>;
}
