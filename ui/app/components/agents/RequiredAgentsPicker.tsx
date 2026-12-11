import { useId, useState } from "react";
import { ChevronDown, Search, X } from "lucide-react";
import type { RegisteredAgent } from "~/lib/api";

type AgentOption = {
  reference: string;
  name: string;
  environment: string;
  description: string;
  status?: RegisteredAgent["status"];
  registered: boolean;
};

/** Keep catalogue identities and unresolved saved dependencies available in the same review list. */
function agentOptions(
  agents: RegisteredAgent[],
  selfID: string | undefined,
  selected: string[]
): AgentOption[] {
  const registered = agents
    .filter(
      /** A deployment cannot declare itself as an outbound dependency. */ (
        agent
      ) => agent.id !== selfID
    )
    .map(
      /** Display names are descriptive; environment and registration name remain the submitted identity. */ (
        agent
      ) => ({
        reference: `${agent.environment}/${agent.name}`,
        name: agent.card.name,
        environment: agent.environment,
        description: agent.card.description,
        status: agent.status,
        registered: true,
      })
    );
  const references = new Set(
    registered.map(
      /** Resolve pending declarations by exact deployment identity. */ (
        agent
      ) => agent.reference
    )
  );
  const pending = selected
    .filter(
      /** A missing catalogue target must remain visible until the user deliberately removes it. */ (
        reference
      ) => !references.has(reference)
    )
    .map(
      /** Saved pending references need a readable fallback without inventing an Agent Card. */ (
        reference
      ) => {
        const [environment, name] = reference.split("/");
        return {
          reference,
          name,
          environment,
          description: "",
          registered: false,
        };
      }
    );
  return [...registered, ...pending];
}

/** Present whole-agent choices with the SDK builder's browse, search, and selected-list pattern. */
export function RequiredAgentsPicker({
  agents,
  value,
  disabled,
}: {
  agents: RegisteredAgent[];
  value?: RegisteredAgent;
  disabled: boolean;
}) {
  const id = useId();
  // Pending declarations survive edits even when their target is not registered yet.
  const [selected, setSelected] = useState(
    (value?.requires_agents ?? []).map(
      /** Keep each exact deployment reference independent of its current display name. */ (
        ref
      ) => `${ref.environment}/${ref.agent}`
    )
  );
  const [browsing, setBrowsing] = useState(selected.length === 0);
  const [query, setQuery] = useState("");
  const options = agentOptions(agents, value?.id, selected);
  // Removing the last selection returns directly to discovery, matching the SDK builder.
  const showCatalogue = browsing || selected.length === 0;
  const rows = options.filter(
    /** Search changes visibility only; hidden selections remain in the submitted dependency list. */ (
      agent
    ) => {
      // Review focuses on selected targets; catalogue mode searches names, identities, and descriptions.
      if (!showCatalogue) return selected.includes(agent.reference);
      return [agent.name, agent.reference, agent.description]
        .join(" ")
        .toLowerCase()
        .includes(query.trim().toLowerCase());
    }
  );

  /** Toggle one declaration without changing any live communication grant. */
  function toggle(reference: string) {
    // Disabled forms and stale list events cannot mutate the registration draft.
    if (
      disabled ||
      !options.some(
        /** Accept only the exact identity represented by a visible choice. */ (
          agent
        ) => agent.reference === reference
      )
    )
      return;
    setSelected(
      /** Functional updates preserve unrelated choices across rapid checkbox changes. */ (
        previous
      ) => {
        // Unchecking a saved pending reference is the only way it leaves the draft.
        if (previous.includes(reference))
          return previous.filter(
            /** Narrow only the chosen dependency. */ (item) =>
              item !== reference
          );
        return [...previous, reference];
      }
    );
  }

  /** Switch between catalogue browsing and a compact review without losing selected targets. */
  function changeView() {
    setBrowsing(!showCatalogue);
    setQuery("");
  }

  return (
    <details className="group border-t border-slate-100 pt-4">
      <summary className="flex cursor-pointer list-none items-center justify-between gap-3 text-sm font-medium text-slate-700 [&::-webkit-details-marker]:hidden">
        <span>Required agents</span>
        <span className="flex items-center gap-2 text-xs font-normal text-slate-400">
          {/* Collapsed sections still show whether this draft declares any dependencies. */}
          {selected.length ? `${selected.length} selected` : "Optional"}
          <ChevronDown
            className="h-4 w-4 transition-transform group-open:rotate-180"
            aria-hidden="true"
          />
        </span>
      </summary>
      <div className="mt-3 space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p id={`${id}-hint`} className="text-xs text-slate-500">
            Agents this deployment calls. Access is approved separately.
          </p>
          {/* A selection enables the same explicit review/browse switch used by the SDK builder. */}
          {selected.length > 0 && (
            <button
              type="button"
              disabled={disabled}
              onClick={changeView}
              className="text-xs font-medium text-[var(--brand-violet)] disabled:opacity-50"
            >
              {showCatalogue ? "Done selecting" : "Add agents"}
            </button>
          )}
        </div>
        <RequiredAgentSearch
          id={id}
          query={query}
          disabled={disabled}
          onQuery={setQuery}
          browsing={showCatalogue}
          hasOptions={options.length > 0}
        />
        <RequiredAgentList
          rows={rows}
          selected={selected}
          disabled={disabled}
          onToggle={toggle}
          searching={showCatalogue && Boolean(query.trim())}
        />
        {selected.map(
          /** Form submission includes reviewed targets even while search hides their rows. */ (
            reference
          ) => (
            <input
              key={reference}
              type="hidden"
              name="dependencies"
              value={reference}
            />
          )
        )}
      </div>
    </details>
  );
}

/** Share the SDK catalogue search layout without adding a nested form inside registration. */
function RequiredAgentSearch({
  id,
  query,
  disabled,
  onQuery,
  browsing,
  hasOptions,
}: {
  id: string;
  query: string;
  disabled: boolean;
  onQuery: (query: string) => void;
  browsing: boolean;
  hasOptions: boolean;
}) {
  // Selected-only review and empty catalogues have no searchable choices to expose.
  if (!browsing || !hasOptions) return null;
  return (
    <div className="relative">
      <Search
        className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-slate-400"
        aria-hidden="true"
      />
      <input
        type="search"
        aria-label="Search required agents"
        aria-describedby={`${id}-hint`}
        placeholder="Search agents…"
        value={query}
        disabled={disabled}
        onKeyDown={
          /** Catalogue search must not submit the enclosing agent registration form. */ (
            event
          ) => {
            // Filtering is immediate, so Enter has no separate search action to run.
            if (event.key === "Enter") event.preventDefault();
          }
        }
        onChange={
          /** Filter the displayed catalogue without touching selected deployment references. */ (
            event
          ) => onQuery(event.target.value)
        }
        className="w-full rounded-xl border border-slate-200 bg-white py-2.5 pl-9 pr-9 text-sm shadow-sm focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-500/20"
      />
      {/* Clearing search restores the catalogue and leaves all checkbox selections intact. */}
      {query && (
        <button
          type="button"
          aria-label="Clear agent search"
          disabled={disabled}
          onClick={
            /** Restore all eligible catalogue rows after a search. */ () =>
              onQuery("")
          }
          className="absolute right-3 top-1/2 -translate-y-1/2 rounded text-slate-400 hover:text-slate-600 focus-visible:outline-slate-950"
        >
          <X className="h-4 w-4" aria-hidden="true" />
        </button>
      )}
    </div>
  );
}

/** Render selectable cards with readable agent identity and environment, using native checkbox semantics. */
function RequiredAgentList({
  rows,
  selected,
  disabled,
  onToggle,
  searching,
}: {
  rows: AgentOption[];
  selected: string[];
  disabled: boolean;
  onToggle: (reference: string) => void;
  searching: boolean;
}) {
  // Distinguish an empty registry from a search that temporarily hides otherwise available agents.
  if (!rows.length)
    return (
      <p
        role="status"
        className="rounded-xl border border-dashed border-slate-200 px-4 py-6 text-center text-sm text-slate-500"
      >
        {searching
          ? "No agents match your search."
          : "No other agents registered yet."}
      </p>
    );
  return (
    <ul
      aria-label="Agent choices"
      className="max-h-80 space-y-2 overflow-y-auto p-0.5"
    >
      {rows.map(
        /** Each row selects a whole agent; descriptive card skills do not become permission checkboxes. */ (
          agent
        ) => (
          <li
            key={agent.reference}
            className="min-w-0 overflow-hidden rounded-xl border border-slate-200 bg-white shadow-sm"
          >
            <label className="flex cursor-pointer items-start gap-3 p-4 transition-colors hover:bg-slate-50 has-[:disabled]:cursor-default">
              <input
                type="checkbox"
                aria-label={`${agent.name} (${agent.reference})`}
                checked={selected.includes(agent.reference)}
                disabled={disabled}
                onChange={
                  /** Change only the exact deployment represented by this row. */ () =>
                    onToggle(agent.reference)
                }
                className="mt-0.5 h-4 w-4 shrink-0 rounded border-slate-300 accent-[var(--brand-violet)]"
              />
              <span className="min-w-0 flex-1">
                <span className="flex flex-wrap items-center gap-2">
                  <span className="min-w-0 break-words text-sm font-semibold text-slate-900">
                    {agent.name}
                  </span>
                  <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-500">
                    {agent.environment}
                  </span>
                  {/* Saved declarations remain removable even before their target is registered. */}
                  {!agent.registered && (
                    <span className="text-xs text-slate-400">
                      Not registered
                    </span>
                  )}
                  {/* Disabled deployments can be declared, but their lifecycle remains visible during selection. */}
                  {agent.status === "disabled" && (
                    <span className="text-xs text-slate-400">Disabled</span>
                  )}
                </span>
                <span className="mt-1 block truncate text-xs text-slate-400">
                  {agent.reference}
                </span>
                {/* Cards without descriptions stay compact rather than showing filler content. */}
                {agent.description && (
                  <span className="mt-1 block line-clamp-2 text-sm text-slate-500">
                    {agent.description}
                  </span>
                )}
              </span>
            </label>
          </li>
        )
      )}
    </ul>
  );
}
