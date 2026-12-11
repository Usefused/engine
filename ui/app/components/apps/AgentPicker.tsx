import { useEffect, useState } from "react";
import { Link } from "@remix-run/react";
import { api, type AgentSelection, type RegisteredAgent } from "~/lib/api";

/** Select whole registered agents for a new or existing app without requiring provider operations. */
export function AgentPicker({
  value,
  onChange,
  disabled,
}: {
  value: Record<string, AgentSelection>;
  onChange: (next: Record<string, AgentSelection>) => void;
  disabled: boolean;
}) {
  const [agents, setAgents] = useState<RegisteredAgent[]>([]);
  const [error, setError] = useState("");
  useEffect(
    /** Catalogue visibility permits selection; runtime calls still require a separate app grant. */ () => {
      let active = true;
      api.agents
        .list()
        .then(
          /** Only the current mounted picker owns the loaded catalogue. */ (
            items
          ) => {
            if (active) setAgents(items);
          }
        )
        .catch(
          /** A failed read must remain distinguishable from an empty registry. */ () => {
            if (active) setError("Unable to load registered agents.");
          }
        );
      return /** Ignore responses arriving after navigation. */ () => {
        active = false;
      };
    },
    []
  );
  /** Find the authored alias so disabled selections can still be removed from a new app version. */
  function selectedAlias(agent: RegisteredAgent) {
    return Object.keys(value).find(
      /** Match the exact deployment while retaining the caller's chosen alias. */ (
        alias
      ) =>
        value[alias].agent === agent.name &&
        value[alias].environment === agent.environment
    );
  }

  /** Add or remove an exact deployment reference without writing caller grants. */
  function toggle(agent: RegisteredAgent) {
    const next = { ...value };
    const existing = Object.keys(next).find(
      /** Existing aliases remain stable across card updates. */ (alias) =>
        next[alias].agent === agent.name &&
        next[alias].environment === agent.environment
    );
    // Removing a selection narrows this new app version while retaining earlier version history.
    if (existing) {
      delete next[existing];
      onChange(next);
      return;
    }
    const base = "agent_" + agent.name.replace(/-/g, "_").slice(0, 50);
    let alias = base;
    let index = 2;
    // Distinct environments must never silently overwrite another selected destination's alias.
    while (next[alias]) {
      alias = base + "_" + index;
      index++;
    }
    next[alias] = { agent: agent.name, environment: agent.environment };
    onChange(next);
  }
  return (
    <section className="mb-5 rounded-xl border border-slate-200 bg-white p-5">
      <h2 className="font-semibold">Agents this app can call</h2>
      <p className="mt-1 text-sm text-slate-500">
        Create an app with agents, services, or both. After creation, an access manager
        must approve this app as a caller before it can discover or call an agent.{" "}
        <Link className="underline" to="/integrations/agents">
          Manage agent access
        </Link>
      </p>
      {/* Catalogue failures preserve the existing selected references for review. */}
      {error && (
        <p role="alert" className="mt-3 text-sm text-red-700">
          {error}
        </p>
      )}
      <div className="mt-3 space-y-2">
        {agents.map(
          /** Each checkbox represents a whole deployment rather than individual card skills. */ (
            agent
          ) => (
            <label
              key={agent.id}
              className="flex items-start gap-3 rounded-lg border border-slate-200 p-3 text-sm"
            >
              <input
                type="checkbox"
                disabled={
                  disabled ||
                  (agent.status !== "active" && !selectedAlias(agent))
                }
                checked={Boolean(selectedAlias(agent))}
                onChange={
                  /** Draft changes stay local until the existing plan/apply review. */ () =>
                    toggle(agent)
                }
              />
              <span>
                <strong>{agent.card.name}</strong>
                <span className="ml-2 text-xs text-slate-500">
                  {agent.environment} · {agent.status}
                </span>
                <span className="mt-1 block text-slate-600">
                  {agent.card.description}
                </span>
              </span>
            </label>
          )
        )}
      </div>
    </section>
  );
}
