export interface UnifiedServicePin {
  service_id: string;
  service_version_id: string;
  version: string;
  operations: string[];
  webhooks?: string[];
}
export interface UnifiedDraft {
  name: string;
  description: string;
  source: string;
  services: Record<string, UnifiedServicePin>;
  ownerTeam?: string;
  webhookAttachment?: string;
  serviceSettings?: Record<string, { service_id: string; config: Record<string, unknown> }>;
  configSettings?: Record<string, unknown>;
}
export interface UnifiedTemplate extends UnifiedDraft {
  schema_version: 1;
  slug: string;
  version: string;
  category: string;
  requirements: string[];
}
export interface UnifiedRelease {
  id: string;
  publisher: string;
  hash: string;
  public: boolean;
  is_owner: boolean;
  template: UnifiedTemplate;
}

/** Carries a user-answerable question independently of network and generation failures. */
export class AppDescriptionClarificationError extends Error {
  /** Keeps a plain-language question available to every creation form. */
  constructor(message: string) { super(message); this.name = "AppDescriptionClarificationError"; }
}

/** Distinguishes revisable source intent while sharing the creation form's question handling. */
export class UnifiedSourceClarificationError extends AppDescriptionClarificationError {
  /** Retains the model's bounded clarification without treating it as a transport retry. */
  constructor(message: string) { super(message); this.name = "UnifiedSourceClarificationError"; }
}

/** Rejects ambiguous, retired, or malformed model output before it enters a reviewable Fused v1 app config. */
export function decodeUnifiedSource(raw: string): string {
  // Mirror CLI byte bounds so browser and terminal admit the same source envelope.
  if (new TextEncoder().encode(raw).length > 128 * 1024) throw new Error("Unified App draft exceeds the size limit.");
  const draft = JSON.parse(raw);
  // Clarification must preserve the goal for revision, never produce an empty shell.
  if (typeof draft.clarification === "string" && draft.clarification.trim()) throw new UnifiedSourceClarificationError(draft.clarification);
  // Reject missing or oversized source before running structural checks.
  if (typeof draft.source !== "string" || new TextEncoder().encode(draft.source).length > 64 * 1024) {
    throw new Error('The draft must contain bounded Fused v1 TypeScript source using app(...) and useFunction(...).');
  }
  // Reject retired v0 buildUnifiedApp source fail-closed so legacy drafts cannot bypass v1 validation.
  if (/\bbuildUnifiedApp\b/.test(draft.source)) {
    throw new Error('Retired buildUnifiedApp source is no longer supported. Use export default app("<name>", { version: "1.0.0" }, () => { ... }) with useFunction(...) from "@fused/unified-app".');
  }
  // Engine remains the compiler authority; this guard rejects incomplete non-v1 model responses early.
  if (!/\bapp\s*(?:<[^;]*>\s*)?\(/.test(draft.source) || !/\buseFunction\s*(?:<[^;]*>\s*)?\(/.test(draft.source)) {
    throw new Error('The draft must contain bounded Fused v1 TypeScript source using app(...) and useFunction(...).');
  }
  return draft.source;
}

export interface UnifiedSourceRevision { source: string; explanation: string }

/** Parses and bounds a raw JSON review envelope before validating its source or explanation fields. */
function parseReviewEnvelope(raw: string): { source: string; explanation: string; clarification?: unknown } {
  // A diagnosis shares the source envelope limit and cannot carry unbounded prose.
  if (new TextEncoder().encode(raw).length > 128 * 1024) throw new Error("Unified App review exceeds the size limit.");
  const result = JSON.parse(raw);
  // Reject malformed review envelopes before reading model-controlled properties.
  if (!result || typeof result !== "object" || Array.isArray(result) || typeof result.source !== "string") {
    throw new Error("The review must contain source or an explanation.");
  }
  const explanation = result.explanation ?? "";
  // Explanations are plain text, not another source or tool protocol.
  if (typeof explanation !== "string" || new TextEncoder().encode(explanation).length > 8 * 1024) {
    throw new Error("The review explanation must contain at most 8 KiB of text.");
  }
  return { source: result.source, explanation, clarification: result.clarification };
}

/** Keeps a completed code review separate from both failed generation and source changes requiring approval. */
export function decodeUnifiedSourceRevision(raw: string): UnifiedSourceRevision {
  const result = parseReviewEnvelope(raw);
  // A genuine question remains actionable rather than being shown as a completed review.
  if (typeof result.clarification === "string" && result.clarification.trim()) {
    throw new UnifiedSourceClarificationError(result.clarification);
  }
  // Every proposed edit must pass the same Fused v1 source checks as an initial draft.
  if (result.source.trim()) return { source: decodeUnifiedSource(raw), explanation: result.explanation.trim() };
  // An empty response is not a successful review; unchanged source needs an actual finding.
  if (!result.explanation.trim()) throw new Error("The review must contain source or an explanation.");
  return { source: "", explanation: result.explanation.trim() };
}

/** Projects current form identity fields for synchronization with the Fused v1 app(...) header. */
export function unifiedMetadata(draft: UnifiedDraft, name: string, version: string, ownerTeam = ""): Record<string, unknown> {
  const metadata: Record<string, unknown> = {
    name: name.trim(),
    version: version.trim(),
  };
  // Prefer explicit form ownerTeam while preserving draft ownership when non-empty; omit blank ownership cleanly.
  const resolvedOwner = (ownerTeam || draft.ownerTeam || "").trim();
  if (resolvedOwner) metadata.ownerTeam = resolvedOwner;
  return metadata;
}

/** Builds the strict fused/v1 App config document accepted by POST /unified-app-config/plan. */
export function unifiedConfig(draft: UnifiedDraft, name: string, version: string, ownerTeam = ""): Record<string, unknown> {
  // User-reviewed identity and TypeScript source are required before compilation.
  if (!name.trim() || !version.trim()) throw new Error("Name and version are required.");
  if (!draft.source.trim()) throw new Error("Unified App source is required.");
  const doc: Record<string, unknown> = {
    apiVersion: "fused/v1",
    kind: "unified_app",
    name: name.trim(),
    version: version.trim(),
    source: draft.source,
  };
  // Omit empty optional fields so Engine's strict JSON decoder receives only explicit values.
  if (draft.description?.trim()) doc.description = draft.description.trim();
  const resolvedOwner = (ownerTeam || draft.ownerTeam || "").trim();
  if (resolvedOwner) doc.owner_team = resolvedOwner;
  return doc;
}

/** Decodes published source templates for review before installation. */
export function decodeUnifiedRelease(release: Omit<UnifiedRelease, "template"> & { template: string }): UnifiedRelease {
  const template = JSON.parse(release.template) as UnifiedTemplate;
  // Catalogue content must have exact dependencies and the supported source schema before installation.
  if (template.schema_version !== 1 || !template.services || !Object.keys(template.services).length || !template.name || !template.slug || !template.version) throw new Error("Unsupported Unified App template.");
  decodeUnifiedSource(JSON.stringify({ source: template.source }));
  // Requirements are optional authoring metadata, but presentation always consumes a list.
  template.requirements = template.requirements ?? [];
  // Reject malformed dependency pins before activation receives a partial template.
  if (!Array.isArray(template.requirements) || Object.values(template.services).some(invalidServicePin)) throw new Error("Invalid Unified App template dependencies.");
  return { ...release, template };
}

/** Each portable service dependency requires exact identity and an explicit operation allowlist. */
function invalidServicePin(pin: UnifiedServicePin): boolean { return !pin?.service_id || !pin.service_version_id || !pin.version || !Array.isArray(pin.operations) || !pin.operations.length; }

/** Keeps credential routing attached to a provider identity when the operation picker replaces its pins. */
export function unifiedServiceSettings(draft: UnifiedDraft, key: string): Record<string, unknown> {
  const saved = draft.serviceSettings?.[key];
  // Reusing an alias for another provider must not inherit its credential or injection settings.
  return saved?.service_id === draft.services[key]?.service_id ? saved?.config ?? {} : {};
}

/** Includes YAML-authored all-event selections when checking registration requirements. */
export function unifiedDraftHasEvents(draft: UnifiedDraft): boolean {
  return Object.entries(draft.services).some(([key, pin]) => Boolean(pin.webhooks?.length) || unifiedServiceSettings(draft, key).webhooks_select_all === true);
}
