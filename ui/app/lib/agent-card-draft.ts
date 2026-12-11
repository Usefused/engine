import { dump, JSON_SCHEMA, load } from "js-yaml";

export type AgentCardFormat = "json" | "yaml";
export type AgentCardDraft = { source: string; format: AgentCardFormat };

/** Parse either authoring format into the same JSON-compatible Agent Card sent to the registry. */
export function parseAgentCard(draft: AgentCardDraft): Record<string, unknown> {
  let card: unknown;
  try {
    // YAML uses JSON scalar types so identifiers and dates retain their authored meaning.
    card =
      draft.format === "json"
        ? JSON.parse(draft.source)
        : load(draft.source, { schema: JSON_SCHEMA });
  } catch {
    throw new Error(
      `Check the Agent Card ${draft.format.toUpperCase()} syntax.`
    );
  }
  // Cards are documents, never scalar values or lists of unrelated cards.
  if (!card || typeof card !== "object" || Array.isArray(card)) {
    throw new Error("The Agent Card must be a JSON object or YAML mapping.");
  }
  assertJSONValue(card, new Set(), { remaining: 20000 });
  return card as Record<string, unknown>;
}

/** Reject YAML graphs and non-JSON numbers before conversion can lose data or expand aliases indefinitely. */
function assertJSONValue(
  value: unknown,
  ancestors: Set<object>,
  budget: { remaining: number }
): void {
  // Limit expanded aliases and nesting to keep local validation bounded for attached documents.
  if (--budget.remaining < 0 || ancestors.size > 100)
    throw new Error("The Agent Card is too complex to edit.");
  // JSON cannot preserve YAML infinity or NaN values during registration.
  if (typeof value === "number" && !Number.isFinite(value))
    throw new Error("Agent Card numbers must be finite.");
  // Scalars terminate traversal; only containers can introduce cycles.
  if (!value || typeof value !== "object") return;
  // Shared aliases are valid, but recursive aliases cannot be represented by the registry API.
  if (ancestors.has(value))
    throw new Error("The Agent Card cannot contain circular YAML aliases.");
  ancestors.add(value);
  for (const item of Object.values(value))
    assertJSONValue(item, ancestors, budget);
  ancestors.delete(value);
}

/** Switch syntax only after parsing succeeds, allowing callers to retain malformed drafts unchanged. */
export function convertAgentCard(
  draft: AgentCardDraft,
  format: AgentCardFormat
): AgentCardDraft {
  // Empty editors can change modes without manufacturing a placeholder card.
  if (!draft.source.trim()) return { source: "", format };
  const card = parseAgentCard(draft);
  // Both representations retain extension fields and the complete nested card document.
  const source =
    format === "json"
      ? JSON.stringify(card, null, 2)
      : dump(card, { schema: JSON_SCHEMA, noRefs: true, lineWidth: -1 });
  return { source, format };
}

/** Indent valid JSON for readable previews while preserving unfinished source for repair. */
export function formatAgentCardJSON(source: string): string {
  try {
    return JSON.stringify(parseAgentCard({ source, format: "json" }), null, 2);
  } catch {
    // Formatting must never discard or rewrite a draft that has a syntax or document error.
    return source;
  }
}

/** Load attachments into the editor, indenting JSON while retaining authored YAML comments. */
export async function readAgentCardFile(
  file: Pick<File, "name" | "size" | "text">
): Promise<AgentCardDraft> {
  // Reject oversized imports before reading their contents into the editor.
  if (file.size > 1048576)
    throw new Error("Choose an Agent Card no larger than 1 MiB.");
  const extension = file.name.split(".").pop()?.toLowerCase();
  // File types determine the editor mode without guessing from partially written source.
  if (extension !== "json" && extension !== "yaml" && extension !== "yml")
    throw new Error("Choose a JSON or YAML Agent Card.");
  const source = await file.text();
  // JSON responses are often minified; YAML already carries meaningful layout and comments.
  return {
    source: extension === "json" ? formatAgentCardJSON(source) : source,
    format: extension === "json" ? "json" : "yaml",
  };
}
