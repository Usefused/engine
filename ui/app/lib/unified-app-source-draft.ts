import type { UnifiedDraft } from "./unified-app-contract.ts";
import type { FusedAppSourceHeader } from "./unified-app-source-config.ts";

export interface LockedUnifiedAppIdentity {
  name: string;
  ownerTeam?: string;
}

export interface UnifiedAppSourceDraftResult {
  draft: UnifiedDraft;
  name: string;
  version: string;
  ownerTeam: string;
}

const FORBIDDEN_HEADER_KEYS = [
  "source",
  "source_path",
  "bundle_digest",
  "type",
  "bucket",
  "runtime_buckets",
  "services",
  "webhook_attachment",
];

/** Accepts plain records without allowing arrays or null to masquerade as Fused v1 header metadata. */
function record(value: unknown, label: string): Record<string, unknown> {
  // Malformed metadata must leave the last valid form state intact while the source stays editable.
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error(`${label} must be an object.`);
  return value as Record<string, unknown>;
}

/** Checks authored scalar fields without silently coercing invalid types into deployment metadata. */
function text(value: unknown, label: string): string {
  // Explicit strings preserve transient empty inputs while the user edits form or code metadata.
  if (typeof value !== "string") throw new Error(`${label} must be a string.`);
  return value;
}

/** Rejects retired v0 metadata and competing source transport keys before syncing into form state. */
function validateHeaderOwnership(config: Record<string, unknown>): void {
  // Retired bucket, service-map, and transport keys are forbidden in Fused v1 app(...) headers.
  if (FORBIDDEN_HEADER_KEYS.some(/** Reject competing or retired metadata even when empty. */ (key) => Object.hasOwn(config, key))) {
    throw new Error("Fused v1 app(...) metadata must only declare name, version, and optional ownerTeam.");
  }
  // Fixed wire discriminators cannot redirect a Unified App into another deployment kind.
  if ((config.apiVersion !== undefined && config.apiVersion !== "fused/v1") || (config.kind !== undefined && config.kind !== "unified_app")) {
    throw new Error("app metadata must describe a fused/v1 Unified App.");
  }
}

/** Validates portable Fused v1 header identity and enforces immutable family locks when creating a new version. */
function parseHeaderSettings(
  metadata: Record<string, unknown> | FusedAppSourceHeader,
  locked?: LockedUnifiedAppIdentity,
): { name: string; version: string; ownerTeam: string } {
  const config = record(metadata, "app metadata");
  validateHeaderOwnership(config);
  const name = text(config.name, "app name");
  const version = text(config.version, "app version");
  // Optional ownerTeam must be a non-empty string when declared; omission clears team ownership.
  let ownerTeam = "";
  if (config.ownerTeam !== undefined) {
    ownerTeam = text(config.ownerTeam, "app ownerTeam").trim();
    if (!ownerTeam) throw new Error("app ownerTeam must be a non-empty team slug.");
  }
  // An existing app family cannot be renamed while authoring a successor version.
  if (locked && name !== locked.name) {
    throw new Error("The existing app's name cannot change. Create a new app to use a different name.");
  }
  // Preserve immutable team ownership when editing a team-locked app family.
  if (locked?.ownerTeam !== undefined && ownerTeam !== locked.ownerTeam) {
    throw new Error("The existing app's owner team cannot change. Create a new app to use a different owner.");
  }
  return { name, version, ownerTeam };
}

/** Hydrates valid Fused v1 app(...) header edits into draft and form state without altering unrelated fields. */
export function unifiedAppDraftFromSource(
  draft: UnifiedDraft,
  source: string,
  metadata: Record<string, unknown> | FusedAppSourceHeader,
  locked?: LockedUnifiedAppIdentity,
): UnifiedAppSourceDraftResult {
  const { name, version, ownerTeam } = parseHeaderSettings(metadata, locked);
  // Preserve description and any optional picker selections independently from the v1 app(...) header.
  const next: UnifiedDraft = {
    ...draft,
    name,
    source,
    ownerTeam: ownerTeam || undefined,
  };
  return { draft: next, name, version, ownerTeam };
}
