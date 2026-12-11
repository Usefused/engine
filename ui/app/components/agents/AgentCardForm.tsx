import { useState, type FormEvent } from "react";
import type { RegisteredAgent } from "~/lib/api";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { AgentCardEditor } from "~/components/agents/AgentCardEditor";
import { RequiredAgentsPicker } from "~/components/agents/RequiredAgentsPicker";
import { AgentDeploymentFields } from "~/components/agents/AgentDeploymentFields";
import { catalogueActionClassName } from "~/components/layout/CataloguePageHeader";
import { agentUpstream } from "~/lib/agent-deployment";
import { parseAgentCard, type AgentCardDraft } from "~/lib/agent-card-draft";

const field = "mt-1 min-h-11 w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm";

/** Review one editable card while keeping optional dependencies and deployment metadata compact. */
export function AgentCardForm({
  agents,
  value,
  busy,
  onSave,
}: {
  agents: RegisteredAgent[];
  value?: RegisteredAgent;
  busy: boolean;
  onSave: (input: Record<string, unknown>) => Promise<void>;
}) {
  // Existing registrations start with their complete saved document; new drafts start empty.
  const [card, setCard] = useState<AgentCardDraft>({
    source: value ? JSON.stringify(value.card, null, 2) : "",
    format: "json",
  });
  const [reading, setReading] = useState(false);
  const [error, setError] = useState("");
  /** Convert the reviewed form into one optimistic management request. */
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    // An attachment must finish loading before the reviewed document can be registered.
    if (busy || reading) return;
    setError("");
    const data = new FormData(event.currentTarget);
    try {
      const input: Record<string, unknown> = {
        name: data.get("name"),
        environment: data.get("environment"),
        owner: data.get("owner"),
        card: parseAgentCard(card),
        accept_binding_change: data.get("accept") === "on",
        requires_agents: data.getAll("dependencies").map(
          /** Selector values retain the exact registered name and environment. */ (
            raw
          ) => {
            const [environment, agent] = String(raw).split("/");
            return { agent, environment };
          }
        ),
      };
      // Send the explicit reviewed binding, including intentional removal of an old origin credential.
      input.upstream = agentUpstream(data, card);
      await onSave(input);
    } catch (error) {
      // Syntax errors identify the active editor mode without discarding any form fields.
      setError(
        error instanceof Error
          ? error.message
          : "Check the Agent Card and registration fields."
      );
    }
  }
  return (
    <form
      onSubmit={submit}
      className="max-w-3xl space-y-5 rounded-xl border border-slate-200 bg-white p-5"
    >
      {/* Updates preserve identity; creation starts a new independent registration. */}
      <h2 className="font-semibold">
        {value ? "Update registration" : "Register agent"}
      </h2>
      <fieldset disabled={busy || reading} className="min-w-0 space-y-5">
        <div className="grid gap-3 sm:grid-cols-2">
          <label className="text-sm">
            <FieldLabel required>Registration name</FieldLabel>
            <input
              required
              name="name"
              defaultValue={value?.name}
              pattern="[a-z][a-z0-9_-]{0,63}"
              className={field}
            />
          </label>
          <label className="text-sm">
            <FieldLabel required>Environment</FieldLabel>
            <input
              required
              name="environment"
              defaultValue={value?.environment ?? "production"}
              className={field}
            />
          </label>
        </div>
        <AgentCardEditor
          value={card}
          disabled={busy || reading}
          onReadingChange={setReading}
          onChange={
            /** Imported and typed content update the same draft and clear outdated submit feedback. */ (
              draft
            ) => {
              setCard(draft);
              setError("");
            }
          }
        />
        <RequiredAgentsPicker
          agents={agents}
          value={value}
          disabled={busy || reading}
        />
        <AgentDeploymentFields
          draft={card}
          value={value}
          disabled={busy || reading}
        />
      </fieldset>
      {/* Parsing failures keep the user's draft intact for correction. */}
      {error && (
        <p role="alert" className="text-sm text-red-700">
          {error}
        </p>
      )}
      {/* Reading and saving both lock submission so only the visible, settled draft is sent. */}
      <button disabled={busy || reading} className={catalogueActionClassName}>
        {value ? "Save new revision" : "Register agent"}
      </button>
    </form>
  );
}
