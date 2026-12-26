import { readPointer, readRuntimeBuckets, resolveLocalRef, unifiedPublicAllowlist } from "./unified-app-io.ts";
import type { RuntimeBucket } from "./unified-app-runtime-buckets.ts";

export type TryOperation = { name: string; input: Record<string, unknown> | boolean; buckets: RuntimeBucket[]; selector: boolean };
export type TryRequirement = { service_id: string; service: string; bucket_id: string; bucket_name: string; auth_name: string; auth_type: string; credentials: "ready" | "missing" | "unknown" | "managed"; connection: "not_required" | "user_required" | "ready" | "missing" | "reconnect_required" | "unknown" };
export type TryReadiness = { requirements: TryRequirement[]; runtime_buckets: RuntimeBucket[]; note?: string };

/** Keeps component references rooted in the exported document without rewriting authored local definitions. */
function inputSchema(document: unknown, input: unknown): TryOperation["input"] {
  // Boolean contracts are valid JSON Schema and must retain their exact meaning.
  if (typeof input === "boolean") return input;
  // Absent or malformed input contracts must not become permissive empty schemas.
  if (!input || typeof input !== "object" || Array.isArray(input)) throw new Error("The operation input schema is unavailable.");
  return { ...input, components: readPointer(document, "components") };
}

/** Derives the operation picker and forms from the exact immutable execution contract. */
export function appTryOperations(document: unknown, appID: string, unified: boolean, publicExports?: string[]): TryOperation[] {
  // Refuse stale or foreign schemas before offering an executable payload.
  if (readPointer(document, "x-fused-app-id") !== appID) throw new Error("The app version changed. Reopen Try to load its current contract.");
  const request = readPointer(document, "paths", "/v1/apps/{app_id}/executions", "post", "requestBody", "content", "application/json", "schema");
  const variants = readPointer(request, "oneOf");
  // The Engine export always identifies callable requests through explicit variants.
  if (!Array.isArray(variants) || variants.length === 0) throw new Error("No callable operations are available.");
  const parsed = variants.map(/** Projects only runtime envelope controls, preserving the input contract and visibility tag. */ (variant) => {
    const branch = resolveLocalRef(document, variant);
    const name = readPointer(branch, "properties", "operation", "const");
    // Each form must identify an exact operation, never infer one from payload shape.
    if (typeof name !== "string" || !name) throw new Error("The operation identity is unavailable.");
    const buckets = readRuntimeBuckets(branch) ?? [];
    const internal = readPointer(branch, "x-fused-visibility") === "internal";
    return {
      operation: { name, input: inputSchema(document, readPointer(branch, "properties", "input")), buckets, selector: readPointer(branch, "properties", "selector") !== undefined } satisfies TryOperation,
      internal,
    };
  });
  const allowlist = unified ? unifiedPublicAllowlist(document, publicExports) : null;
  // Unified Apps expose their Manifest v2 public exports while hiding internal provider operations.
  const selected = unified
    ? parsed
      .filter(/** Filter out internal-only entries and anything outside the public export allowlist. */ entry => !entry.internal && (!allowlist || allowlist.has(entry.operation.name)))
      .map(/** Drop internal visibility tags once filtering has enforced the public boundary. */ entry => entry.operation)
    : parsed.map(/** Physical APIs retain every declared operation branch. */ entry => entry.operation);
  // Empty or duplicate operation identities cannot safely select a request form.
  if (!selected.length || new Set(selected.map(/** Key uniqueness on runtime name so two branches cannot bind to the same form. */ operation => operation.name)).size !== selected.length) throw new Error("The operation contract is missing or ambiguous.");
  return selected;
}

/** Builds one runtime request while keeping routing controls outside the authored input. */
export function appTryRequest(operation: TryOperation, input: unknown, bucketID: string, versionID: string, unified: boolean, selector: Record<string, string>) {
  // A stale UI selection must never broaden the deployed bucket scope.
  if (bucketID && !operation.buckets.some(/** Matches only an advertised immutable bucket identity. */ bucket => bucket.id === bucketID)) throw new Error("Choose a permitted bucket.");
  // Omitted routing controls preserve configured defaults; authored calls pin their displayed version.
  return { operation: operation.name, input, ...(bucketID ? { bucket_id: bucketID } : {}), ...(unified ? { expected_app_id: versionID } : {}), ...(operation.selector && Object.values(selector).some(Boolean) ? { selector: Object.fromEntries(Object.entries(selector).filter(/** Blank optional selectors must not override configured routing. */ ([, value]) => value !== "")) } : {}) };
}
