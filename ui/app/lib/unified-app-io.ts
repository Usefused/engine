import type { RuntimeBucket } from "./unified-app-runtime-buckets.ts";
import { resolveSchemaPointer, schemaPointerTokens } from "./schema-reference.ts";

export type AppSchema = Record<string, unknown> | boolean;
export type UnifiedAppContract = {
  operation: string;
  input: AppSchema;
  output: AppSchema;
  runtimeBuckets?: RuntimeBucket[];
};

/** Accepts boolean schemas as well as object schemas without inventing an empty contract. */
function isSchema(value: unknown): value is AppSchema {
  return typeof value === "boolean" || (value !== null && typeof value === "object" && !Array.isArray(value));
}

/** Reads an exact contract location without following external references or prototype properties. */
export function readPointer(document: unknown, ...tokens: string[]): unknown {
  return resolveSchemaPointer(document, tokens).value;
}

/** Resolves a local OpenAPI schema reference with cycle detection. */
export function resolveLocalRef(document: unknown, schema: unknown): unknown {
  let value: unknown = schema;
  const visited = new Set<string>();
  while (typeof readPointer(value, "$ref") === "string") {
    const reference = readPointer(value, "$ref") as string;
    const tokens = schemaPointerTokens(reference);
    // Broken, remote, or cyclic envelope references must not appear as a successful empty schema.
    if (!tokens || visited.has(reference) || visited.size >= 32) {
      throw new Error("The app's schema reference could not be resolved.");
    }
    visited.add(reference);
    value = resolveSchemaPointer(document, tokens).value;
  }
  return value;
}

/** Extracts bounded runtime bucket choices when a branch declares dynamic credential selection. */
export function readRuntimeBuckets(request: unknown): RuntimeBucket[] | undefined {
  const ids = readPointer(request, "properties", "bucket_id", "enum");
  // Static versions omit the selector entirely, preserving existing contract consumers.
  if (ids === undefined) return undefined;
  // Reject non-arrays, oversized scopes, or non-string entries before populating bucket selectors.
  if (!Array.isArray(ids) || ids.length > 32 || ids.some((id) => typeof id !== "string")) {
    throw new Error("The runtime bucket scope is invalid.");
  }
  return ids.map((id: string) => {
    const label = readPointer(request, "properties", "bucket_id", "x-fused-bucket-names", id);
    // Opaque IDs remain usable when optional display metadata is unavailable.
    return { id, name: typeof label === "string" ? label : id };
  });
}

/** Reads optional Manifest v2 public export allowlists advertised by the caller or OpenAPI document. */
export function unifiedPublicAllowlist(document: unknown, explicitExports?: string[]): Set<string> | null {
  // Caller-supplied Manifest v2 exports (even empty) are authoritative so zero-export apps fail closed.
  if (explicitExports !== undefined) return new Set(explicitExports);
  const declared = readPointer(document, "x-fused-public-operations");
  // Treat an explicit empty or non-empty allowlist as authoritative when present.
  if (Array.isArray(declared) && declared.every((name) => typeof name === "string" && name.trim().length > 0)) {
    return new Set(declared);
  }
  return null;
}

/** Extracts all public Unified App operations and their schemas from the OpenAPI export. */
export function unifiedAppOperations(document: unknown, publicExports?: string[]): UnifiedAppContract[] {
  const operation = readPointer(document, "paths", "/v1/apps/{app_id}/executions", "post");
  const requestVariants = readPointer(operation, "requestBody", "content", "application/json", "schema", "oneOf");
  const responseVariants = readPointer(operation, "responses", "200", "content", "application/json", "schema", "oneOf");
  // Both request and response unions are required to match every exported public operation unambiguously.
  if (!Array.isArray(requestVariants) || !requestVariants.length || !Array.isArray(responseVariants) || !responseVariants.length) {
    throw new Error("The app's input and output contract is unavailable.");
  }
  const resolvedResponses = responseVariants.map((variant) => resolveLocalRef(document, variant));
  const responseByOperation = new Map<string, unknown>();
  for (const branch of resolvedResponses) {
    const name = readPointer(branch, "properties", "operation", "const");
    // Only index branches with a non-empty discriminator so response lookups never collide.
    if (typeof name === "string" && name) responseByOperation.set(name, branch);
  }
  const allowlist = unifiedPublicAllowlist(document, publicExports);
  const seen = new Set<string>();
  const contracts: UnifiedAppContract[] = [];
  for (const variant of requestVariants) {
    const request = resolveLocalRef(document, variant);
    const name = readPointer(request, "properties", "operation", "const");
    // Every exported contract branch must declare an explicit non-empty operation identifier.
    if (typeof name !== "string" || !name.trim()) {
      throw new Error("The app's input and output contract is unavailable.");
    }
    // Duplicate operation branches make contract selection ambiguous and unsafe to render.
    if (seen.has(name)) {
      throw new Error("The app's input and output contract is ambiguous.");
    }
    seen.add(name);
    // Exclude internal-only entries and anything outside the Manifest v2 public export list.
    if (readPointer(request, "x-fused-visibility") === "internal") continue;
    if (allowlist && !allowlist.has(name)) continue;
    // Single-operation specs may omit an explicit discriminator on the lone response branch, so only fall back positionally when both unions have size 1.
    const response = responseByOperation.get(name) ?? (resolvedResponses.length === 1 && requestVariants.length === 1 ? resolvedResponses[0] : undefined);
    const input = readPointer(request, "properties", "input");
    const output = readPointer(response, "properties", "output");
    // Reject incomplete request/response pairs rather than displaying a fabricated empty schema.
    if (!isSchema(input) || !isSchema(output)) {
      throw new Error("The app's input and output contract is unavailable.");
    }
    const runtimeBuckets = readRuntimeBuckets(request);
    contracts.push({
      operation: name,
      input,
      output,
      ...(runtimeBuckets ? { runtimeBuckets } : {}),
    });
  }
  // Never return an empty public contract silently when exports fail to match.
  if (contracts.length === 0) {
    throw new Error("The app's input and output contract is unavailable.");
  }
  return contracts;
}

/** Extracts one authored public operation contract, selecting by exact name when specified. */
export function unifiedAppContract(document: unknown, operationName?: string, publicExports?: string[]): UnifiedAppContract {
  const operations = unifiedAppOperations(document, publicExports);
  // Explicit operation selection fails closed when that export is missing from the document.
  if (operationName) {
    const match = operations.find((item) => item.operation === operationName);
    if (!match) throw new Error(`The app's contract for operation "${operationName}" is unavailable.`);
    return match;
  }
  // Preserve singular selection semantics when only one public export exists or pick the first listed export.
  return operations[0];
}
