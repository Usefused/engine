import { useId, useState } from "react";
import { ChevronDown, X } from "lucide-react";
import { Select } from "~/components/forms/Select";
import type { RegisteredAgent } from "~/lib/api";

/** Declare outbound agent dependencies with a compact picker, independently from access grants. */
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
  // Pending references survive edits even when their target is not registered yet.
  const [selected, setSelected] = useState(
    (value?.requires_agents ?? []).map(
      /** Keep environment and registration name together as one exact deployment reference. */ (
        ref
      ) => `${ref.environment}/${ref.agent}`
    )
  );
  const available = agents.filter(
    /** A registration cannot depend on itself, and selected targets should not appear twice. */ (
      agent
    ) =>
      agent.id !== value?.id &&
      !selected.includes(`${agent.environment}/${agent.name}`)
  );

  /** Add only a current catalogue option without granting communication access. */
  function add(reference: string) {
    // Placeholder changes and stale dropdown events cannot introduce an unknown dependency.
    if (
      !available.some(
        /** Compare exact deployment identities, not display names. */ (
          agent
        ) => `${agent.environment}/${agent.name}` === reference
      )
    )
      return;
    setSelected([...selected, reference]);
  }

  /** Remove a declaration while leaving live caller grants to the access management flow. */
  function remove(reference: string) {
    setSelected(
      selected.filter(
        /** Preserve all unrelated dependencies. */ (item) => item !== reference
      )
    );
  }

  return (
    <details className="group border-t border-slate-100 pt-4">
      <summary className="flex cursor-pointer list-none items-center justify-between gap-3 text-sm font-medium text-slate-700 [&::-webkit-details-marker]:hidden">
        <span>Required agents</span>
        <span className="flex items-center gap-2 text-xs font-normal text-slate-400">
          {/* The summary stays compact while making existing declarations visible. */}
          {selected.length ? `${selected.length} selected` : "Optional"}
          <ChevronDown
            className="h-4 w-4 transition-transform group-open:rotate-180"
            aria-hidden="true"
          />
        </span>
      </summary>
      <div className="mt-3 space-y-3">
        <p id={`${id}-hint`} className="text-xs text-slate-500">
          Agents this deployment calls. Access is approved separately.
        </p>
        {/* No empty listbox is shown when the registry has no eligible choices. */}
        {available.length > 0 ? (
          <Select
            searchable
            density="compact"
            aria-label="Add required agent"
            aria-describedby={`${id}-hint`}
            searchPlaceholder="Search agents…"
            value=""
            disabled={disabled}
            onChange={
              /** The dropdown adds one exact target while existing selections remain removable. */ (
                event
              ) => add(event.target.value)
            }
            className="w-full"
          >
            <option value="">Select an agent…</option>
            {available.map(
              /** Show readable card names while submitting stable deployment identities. */ (
                agent
              ) => (
                <option
                  key={agent.id}
                  value={`${agent.environment}/${agent.name}`}
                >
                  {agent.card.name} · {agent.environment}
                </option>
              )
            )}
          </Select>
        ) : (
          <p className="text-xs text-slate-500">
            {selected.length
              ? "No more agents available."
              : "No other agents registered yet."}
          </p>
        )}
        <div className="flex flex-wrap gap-2">
          {selected.map(
            /** Retain each declared target in both the visible chip and native form payload. */ (
              reference
            ) => (
              <span
                key={reference}
                className="inline-flex items-center gap-2 rounded-md border border-slate-200 bg-slate-50 py-1 pl-2.5 pr-1 text-xs text-slate-700"
              >
                <input type="hidden" name="dependencies" value={reference} />
                {reference}
                <button
                  type="button"
                  aria-label={`Remove ${reference}`}
                  disabled={disabled}
                  onClick={
                    /** Removing the chip only updates the draft. */ () =>
                      remove(reference)
                  }
                  className="rounded p-1 text-slate-400 hover:bg-slate-200 hover:text-slate-700 focus-visible:outline-slate-950 disabled:opacity-50"
                >
                  <X className="h-3 w-3" aria-hidden="true" />
                </button>
              </span>
            )
          )}
        </div>
      </div>
    </details>
  );
}
