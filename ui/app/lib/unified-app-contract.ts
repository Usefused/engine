import type { ManifestV2, ManifestV2SourceFile } from "./unified-app-manifest-inspector";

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
  files?: ManifestV2SourceFile[];
  repositoryUrl?: string;
  manifest?: ManifestV2;
  services: Record<string, UnifiedServicePin>;
  webhookAttachment?: string;
  serviceSettings?: Record<string, { service_id: string; config: Record<string, unknown> }>;
  configSettings?: Record<string, unknown>;
}
export interface UnifiedTemplate extends UnifiedDraft {
  schema_version: 2;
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

/** Rejects ambiguous or malformed model output before it enters a reviewable v2 app contract. */
export function decodeUnifiedSource(raw: string): string {
  // Mirror CLI byte bounds so browser and terminal admit the same source envelope.
  if (new TextEncoder().encode(raw).length > 128 * 1024) throw new Error("Unified App draft exceeds the size limit.");
  const draft = JSON.parse(raw);
  // Clarification must preserve the goal for revision, never produce an empty shell.
  if (typeof draft.clarification === "string" && draft.clarification.trim()) throw new UnifiedSourceClarificationError(draft.clarification);
  // Engine remains the compiler authority; this guard checks for a bounded v2 app(...) declaration early.
  if (typeof draft.source !== "string" || new TextEncoder().encode(draft.source).length > 64 * 1024 || !/\bapp\s*\(/.test(draft.source)) {
    throw new Error("The draft must contain bounded app(...) TypeScript source.");
  }
  return draft.source;
}

export interface UnifiedSourceRevision { source: string; explanation: string }

/** Keeps a completed code review separate from both failed generation and source changes requiring approval. */
export function decodeUnifiedSourceRevision(raw: string): UnifiedSourceRevision {
  // A diagnosis shares the source envelope limit and cannot carry unbounded prose.
  if (new TextEncoder().encode(raw).length > 128 * 1024) throw new Error("Unified App review exceeds the size limit.");
  const result = JSON.parse(raw);
  // Reject malformed review envelopes before reading model-controlled properties.
  if (!result || typeof result !== "object" || Array.isArray(result) || typeof result.source !== "string") throw new Error("The review must contain source or an explanation.");
  // Older Registry versions can return source without a review summary.
  const explanation = result.explanation ?? "";
  // Explanations are plain text, not another source or tool protocol.
  if (typeof explanation !== "string" || new TextEncoder().encode(explanation).length > 8 * 1024) throw new Error("The review explanation must contain at most 8 KiB of text.");
  // A genuine question remains actionable rather than being shown as a completed review.
  if (typeof result.clarification === "string" && result.clarification.trim()) throw new UnifiedSourceClarificationError(result.clarification);
  // Every proposed edit must pass the same source checks as an initial draft.
  if (result.source.trim()) return { source: decodeUnifiedSource(raw), explanation: explanation.trim() };
  // An empty response is not a successful review; unchanged source needs an actual finding.
  if (!explanation.trim()) throw new Error("The review must contain source or an explanation.");
  return { source: "", explanation: explanation.trim() };
}

/** Shares current form metadata for the v2 deployment configuration without embedding inline source overrides. */
export function unifiedMetadata(draft: UnifiedDraft, name: string, version: string, bucket: string): Record<string, unknown> {
  // Explicit empty event lists clear earlier settings when the picker removes a trigger.
  const services = Object.fromEntries(Object.entries(draft.services).map(([key, pin]) => [key, { ...unifiedServiceSettings(draft, key), version: pin.version, operations: pin.operations, webhooks: pin.webhooks ?? [] }]));
  const hasEvents = unifiedDraftHasEvents(draft);
  const config: Record<string, unknown> = { ...draft.configSettings, apiVersion: "fused/v2", kind: "unified_app", name: name.trim(), description: draft.description, version: version.trim(), bucket: bucket.trim(), services };
  // The declaration owns metadata only; embedding source would recursively duplicate the file inside itself.
  delete config.source; delete config.source_path; delete config.bundle_digest; delete config.webhook_attachment;
  // Form previews remain available while the author is still choosing a required registration.
  if (hasEvents && draft.webhookAttachment?.trim()) config.webhook_attachment = draft.webhookAttachment.trim();
  return config;
}

/** Includes reviewed source and event scope in the desired state consumed by Unified App planning. */
export function unifiedConfig(draft: UnifiedDraft, name: string, version: string, bucket: string): Record<string, unknown> {
  // User-reviewed identity is required before compilation or service activation.
  if (!name.trim() || !version.trim() || !bucket.trim()) throw new Error("Name, version, and a bucket are required.");
  // A selected event without an applied registration would never reach the hosted worker.
  if (unifiedDraftHasEvents(draft) && !draft.webhookAttachment?.trim()) throw new Error("Choose a webhook registration for the selected events.");
  const files = draft.files?.length ? { files: draft.files } : {};
  const repository = draft.repositoryUrl?.trim() ? { repository_url: draft.repositoryUrl.trim() } : {};
  return { ...unifiedMetadata(draft, name, version, bucket), source: draft.source, ...files, ...repository };
}

/** Decodes published v2 source templates for review before installation. */
export function decodeUnifiedRelease(release: Omit<UnifiedRelease, "template"> & { template: string }): UnifiedRelease {
  const template = JSON.parse(release.template) as UnifiedTemplate;
  // Catalogue content must have exact dependencies and the v2 source schema before installation.
  if (template.schema_version !== 2 || !template.services || !Object.keys(template.services).length || !template.name || !template.slug || !template.version) throw new Error("Unsupported Unified App template.");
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
