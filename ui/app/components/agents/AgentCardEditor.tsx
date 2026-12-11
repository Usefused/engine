import { useId, useRef, useState, type ChangeEvent } from "react";
import { Paperclip } from "lucide-react";
import { TypeScriptEditor } from "~/components/code/TypeScriptEditor";
import {
  convertAgentCard,
  formatAgentCardJSON,
  readAgentCardFile,
  type AgentCardDraft,
  type AgentCardFormat,
} from "~/lib/agent-card-draft";

/** Keep attachments, source editing, and format conversion on one shared code surface. */
export function AgentCardEditor({
  value,
  onChange,
  disabled,
  onReadingChange,
}: {
  value: AgentCardDraft;
  onChange: (draft: AgentCardDraft) => void;
  disabled: boolean;
  onReadingChange: (reading: boolean) => void;
}) {
  const id = useId();
  const fileInput = useRef<HTMLInputElement>(null);
  const [error, setError] = useState("");

  /** Apply a deliberate syntax conversion without replacing a draft that cannot yet be parsed. */
  function changeFormat(format: AgentCardFormat) {
    // Clicking the selected mode must not reformat the user's source or drop YAML comments.
    if (format === value.format) return;
    try {
      onChange(convertAgentCard(value, format));
      setError("");
    } catch (error) {
      // Keep conversion failures next to the unchanged source so users can repair it in place.
      setError(
        error instanceof Error
          ? error.message
          : "Check the Agent Card before changing formats."
      );
    }
  }

  /** Replace only the local draft after a selected attachment has finished reading. */
  async function attach(event: ChangeEvent<HTMLInputElement>) {
    const file = event.currentTarget.files?.[0];
    event.currentTarget.value = "";
    // Canceling the chooser preserves both the draft and the selected syntax.
    if (!file) return;
    onReadingChange(true);
    setError("");
    try {
      onChange(await readAgentCardFile(file));
    } catch (error) {
      // A rejected attachment leaves the last editable draft intact.
      setError(
        error instanceof Error
          ? error.message
          : "Unable to read this Agent Card."
      );
    } finally {
      onReadingChange(false);
    }
  }

  /** Clear stale import or conversion feedback as the user repairs the visible source. */
  function edit(source: string) {
    setError("");
    onChange({ ...value, source });
  }

  return (
    <section className="min-w-0 space-y-2" aria-label="Agent Card">
      <label htmlFor={id} className="block text-sm font-medium text-slate-700">
        Agent Card
      </label>
      <input
        ref={fileInput}
        type="file"
        accept=".json,.yaml,.yml,application/json,application/yaml,text/yaml"
        hidden
        disabled={disabled}
        onChange={attach}
        aria-label="Attach Agent Card"
      />
      <TypeScriptEditor
        id={id}
        value={value.source}
        onChange={edit}
        language={value.format}
        required
        disabled={disabled}
        compact
        label="Agent Card source"
        filename={`agent-card.${value.format}`}
        placeholder="Attach an Agent Card or paste its contents here…"
        // Only JSON needs automatic indentation; YAML paste must retain comments and layout.
        formatPastedSource={
          value.format === "json" ? formatAgentCardJSON : undefined
        }
        describedBy={`${id}-hint ${id}-error`}
        headerActions={
          <>
            <div
              role="group"
              aria-label="Agent Card format"
              className="flex rounded-md border border-slate-200 bg-white p-0.5"
            >
              {(["json", "yaml"] as const).map(
                /** Mode selection changes the single draft instead of opening a second input. */ (
                  format
                ) => (
                  <button
                    key={format}
                    type="button"
                    disabled={disabled}
                    aria-pressed={value.format === format}
                    onClick={
                      /** Convert only after the user's explicit mode choice. */ () =>
                        changeFormat(format)
                    }
                    // Selected mode remains apparent without relying on color alone.
                    className={`rounded px-2 py-1 text-[11px] font-medium focus-visible:outline-slate-950 disabled:opacity-50 ${
                      value.format === format
                        ? "bg-slate-100 text-slate-950 shadow-sm"
                        : "text-slate-500 hover:text-slate-900"
                    }`}
                  >
                    {format.toUpperCase()}
                  </button>
                )
              )}
            </div>
            <button
              type="button"
              disabled={disabled}
              onClick={
                /** Use the native chooser while keeping its bulky input outside the layout. */ () =>
                  fileInput.current?.click()
              }
              className="inline-flex items-center gap-1.5 rounded-md px-2 py-1.5 text-xs font-medium text-slate-600 hover:bg-slate-200 focus-visible:outline-slate-950 disabled:opacity-50"
            >
              <Paperclip className="h-3.5 w-3.5" aria-hidden="true" />
              Attach
            </button>
          </>
        }
      />
      <p id={`${id}-hint`} className="text-xs text-slate-500">
        JSON or YAML · up to 1 MiB
      </p>
      {/* A failed attachment or conversion never clears the draft being reviewed. */}
      {error && (
        <p id={`${id}-error`} role="alert" className="text-xs text-red-700">
          {error}
        </p>
      )}
    </section>
  );
}
