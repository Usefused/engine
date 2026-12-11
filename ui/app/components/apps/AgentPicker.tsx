import { useEffect, useState } from "react";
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
  const [browsingAgents, setBrowsingAgents] = useState(false);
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
    <AppSelectionHeader kind="agents" selectedCount={selectedCount} browsing={browsing} onBrowse={setBrowsingAgents} disabled={disabled} />
    {/* The same search surface owns presentation; agent search filters already-authorized catalogue metadata. */}
    {browsing && <AppSelectionSearch query={query} onChange={setQuery} onSearch={/** Local search has no network submission or side effects. */ event => event.preventDefault()} onClear={/** Reset only the filter, preserving the draft. */ () => setQuery("")} label="Search agents" placeholder="Search for an agent…" disabled={disabled} />}
    <div className="space-y-4 pr-2 pb-8">
      {/* Loading, failed reads, and empty results must remain distinct. */}
      {loading && <p role="status" className="py-6 text-sm text-slate-500">Loading agents…</p>}
      {error && <div role="alert" className="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-700">{error}<button type="button" disabled={disabled} onClick={/** Retry catalogue discovery without changing selected aliases. */ () => setAttempt(/** Use the newest request sequence. */ previous => previous + 1)} className="ml-2 font-medium underline">Try again</button></div>}
      {!loading && !error && visible.length === 0 && unavailable.length === 0 && <div className="rounded-xl border border-dashed border-slate-200 bg-white py-12 text-center text-slate-400"><p className="font-medium text-slate-600">{term && browsing ? "No agents match your search." : "No registered agents available."}</p><p className="mt-1 text-sm">Select services or <Link className="underline" to="/integrations/agents">manage registered agents</Link>.</p></div>}
      {visible.map(/** One card represents a whole deployment; its skills remain descriptive. */ agent => {
        const selected = Boolean(selectedAlias(value, { agent: agent.name, environment: agent.environment }));
        // Existing inactive selections can be removed but not newly added.
        const locked = disabled || (agent.status !== "active" && !selected);
        return <AppSelectionCard key={agent.id} name={agent.card.name} reference={`${agent.name} · ${agent.environment} · ${agent.status}`} selectedCount={Number(selected)} expanded={Boolean(expanded[agent.id])} onExpand={/** Disclosure changes presentation only. */ () => setExpanded(/** Each deployment retains its own expansion state. */ previous => ({ ...previous, [agent.id]: !previous[agent.id] }))}>
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 bg-slate-50 px-4 py-4 sm:px-5"><div><span className="text-sm font-semibold text-slate-800">{agent.environment}</span><p className="text-xs text-slate-500">Card {agent.card.version} · Revision {agent.revision}</p></div><Link to={`/integrations/agents/${encodeURIComponent(agent.id)}`} target="_blank" rel="noopener noreferrer" className="text-sm font-medium text-slate-600 hover:underline">View agent</Link></div>
          <div className="bg-white"><SelectionCheckboxRow checked={selected} disabled={locked} onChange={/** Select the whole deployment rather than its individual card skills. */ () => toggle(agent)} label={`Use ${agent.card.name} (${agent.environment})`}><span className="text-sm font-medium text-slate-900">Use agent</span><p className="mt-1 text-xs text-slate-500">{agent.card.description}</p></SelectionCheckboxRow></div>
          <div className="border-t border-slate-100 p-4"><h4 className="text-xs font-semibold text-slate-600">Capabilities</h4><ul className="mt-2 space-y-2">{agent.card.skills.map(/** Card skills explain capability without creating permission toggles. */ skill => <li key={skill.id}><p className="text-sm font-medium text-slate-700">{skill.name}</p><p className="text-xs text-slate-500">{skill.description}</p></li>)}</ul></div>
        </AppSelectionCard>;
      })}
      {/* Removed registrations remain explicitly removable; a failed catalogue read cannot declare them unavailable. */}
      {!loading && !error && unavailable.map(/** Preserve the exact authored alias while offering only a narrowing operation. */ ([alias, ref]) => <div key={alias} className="overflow-hidden rounded-xl border border-slate-200 bg-white"><SelectionCheckboxRow checked disabled={disabled} onChange={/** Removing an unavailable alias never substitutes another target. */ () => remove(alias)} label={`Remove unavailable agent ${ref.agent} (${ref.environment})`}><span className="text-sm font-medium">{ref.agent} · {ref.environment}</span><p className="text-xs text-slate-500">Registration unavailable. Remove this selection or restore access to its registration.</p></SelectionCheckboxRow></div>)}
      <p className="text-xs leading-relaxed text-slate-500">After creation, an access manager must <Link className="underline" to="/integrations/agents">approve this app as a caller</Link> before it can discover or call selected agents.</p>
    </div>
  </div>;
}
