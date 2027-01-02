// Fetches and flattens Fused operation input parameters via an injected Registry contract reader.

import type { AppServicePin } from "./app-describe-contract.ts";
import { scoreServiceMatch, type FusedCallServiceTarget } from "./fused-call-autocomplete.ts";
import { stripOperationSurfaceSuffix } from "./mcp-catalog.ts";
import type {
  FusedCallParamLocation,
  FusedCallParamSuggestion,
  FusedCallParamValueKind,
} from "./fused-call-param-autocomplete.ts";
import type { UnifiedServicePin } from "./unified-app-contract.ts";

interface ContractPageEntry {
  key: string;
  path?: string;
  value?: unknown;
  requires_read?: boolean;
}

interface ContractPagePayload {
  path?: string;
  complete?: boolean;
  kind?: string;
  value?: unknown;
  entries?: ContractPageEntry[];
  next_offset?: number;
}

interface AgentContractsResult {
  page?: ContractPagePayload;
}

export type ContractReader = (
  services: Record<string, AppServicePin>,
  path?: string,
  offset?: number,
) => Promise<AgentContractsResult>;

interface RawOperationParameter {
  name?: string;
  in?: string;
  required?: boolean;
  type?: string;
  description?: string;
}

const MAX_PROPERTY_PAGES = 6;
const MAX_REF_DEPTH = 3;

/** Escapes one segment per RFC 6901 JSON Pointer syntax (`~` -> `~0`, `/` -> `~1`). */
function escapeJsonPointerSegment(segment: string): string {
  return segment.replace(/~/g, "~0").replace(/\//g, "~1");
}

/** Splits a `<service>[/mcp|/a2a]:<operation>` call target into its base service selector and operation identifier. */
export function splitCallIdTarget(callId: string): { serviceToken: string; operationName: string } | null {
  const colonIndex = callId.indexOf(":");
  // Reject malformed call IDs missing a service prefix or operation name.
  if (colonIndex <= 0 || colonIndex >= callId.length - 1) return null;
  const { baseTarget: serviceToken } = stripOperationSurfaceSuffix(callId.slice(0, colonIndex));
  const operationName = callId.slice(colonIndex + 1).trim();
  if (!serviceToken || !operationName) return null;
  return { serviceToken, operationName };
}

/** Finds an optional Config-pinned version override matching a workspace service target. */
function findPinnedVersion(
  target: FusedCallServiceTarget,
  selectedServices?: Record<string, UnifiedServicePin>,
): string | undefined {
  // Skip lookup when no Config service pins are present.
  if (!selectedServices) return undefined;
  const pin = Object.values(selectedServices).find((item) => item.service_id === target.serviceId && item.version?.trim());
  return pin?.version.trim();
}

/** Resolves the concrete serviceId, version, and operationName for a `<service>:<operation>` call ID. */
export function resolveCallOperationTarget(
  callId: string,
  workspaceServices: FusedCallServiceTarget[],
  selectedServices?: Record<string, UnifiedServicePin>,
): { serviceId: string; serviceSlug: string; version: string; operationName: string } | null {
  const parsed = splitCallIdTarget(callId);
  if (!parsed) return null;
  // Reuse scoreServiceMatch === 100 for exact bare or provider-scoped matching; require a unique hit.
  const matches = workspaceServices.filter((target) => scoreServiceMatch(target, parsed.serviceToken) === 100);
  if (matches.length !== 1) return null;
  const target = matches[0];
  const version = findPinnedVersion(target, selectedServices) || target.version;
  if (!target.serviceId || !version) return null;
  return { serviceId: target.serviceId, serviceSlug: target.serviceSlug, version, operationName: parsed.operationName };
}

/** Maps an OpenAPI/JSON Schema type string into our normalized placeholder value category. */
function classifyValueKind(typeName: string): FusedCallParamValueKind {
  switch (typeName.toLowerCase()) {
    case "number":
    case "integer":
      return "number";
    case "boolean":
      return "boolean";
    case "array":
      return "array";
    case "object":
      return "object";
    case "string":
      return "string";
    default:
      return "unknown";
  }
}

/** Formats a concise union hint from a small JSON Schema enum array. */
function formatEnumHint(values: unknown[]): { type: string; valueKind: FusedCallParamValueKind } {
  const preview = values.slice(0, 4).map((item) => JSON.stringify(item)).join(" | ");
  const suffix = values.length > 4 ? " | …" : "";
  const first = values[0];
  const valueKind: FusedCallParamValueKind =
    typeof first === "number" ? "number" : typeof first === "boolean" ? "boolean" : typeof first === "string" ? "string" : "unknown";
  return { type: `${preview}${suffix}`, valueKind };
}

/** Checks whether an unknown runtime value is a non-null plain object record. */
function isRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

/** Extracts the primary scalar type string from a JSON Schema `type` value (handling nullable type arrays). */
function primarySchemaType(raw: unknown): string | null {
  if (typeof raw === "string") return raw;
  // Unwrap OpenAPI 3.1 nullable type unions like `["string", "null"]`.
  if (Array.isArray(raw)) {
    const nonNull = raw.find((entry) => entry !== "null") ?? raw[0];
    return typeof nonNull === "string" ? nonNull : null;
  }
  return null;
}

/** Formats an array schema's concise display label (`string[]` when scalar items are declared). */
function formatArrayTypeLabel(schema: Record<string, unknown>): string {
  const itemType = isRecord(schema.items) ? primarySchemaType(schema.items.type) : null;
  // Annotate scalar element types without overflowing the badge for complex nested item objects.
  return itemType ? `${itemType}[]` : "array";
}

/** Derives a concise display type and placeholder kind from a JSON Schema node. */
function summarizeJsonSchemaNode(node: unknown): {
  type: string;
  valueKind: FusedCallParamValueKind;
  description?: string;
} {
  // Missing or non-object schemas fall back to an unknown string-editable placeholder.
  if (!isRecord(node)) return { type: "unknown", valueKind: "unknown" };
  const description = typeof node.description === "string" ? node.description.trim() || undefined : undefined;
  // Enum lists provide more actionable completion hints than a bare `string`.
  if (Array.isArray(node.enum) && node.enum.length > 0) {
    return { ...formatEnumHint(node.enum), description };
  }
  const rawType = primarySchemaType(node.type);
  if (rawType) {
    const kind = classifyValueKind(rawType);
    const label = kind === "array" ? formatArrayTypeLabel(node) : rawType;
    return { type: label, valueKind: kind, description };
  }
  // Treat schemas with explicit `properties` as objects even when `type: "object"` was omitted.
  if (isRecord(node.properties)) return { type: "object", valueKind: "object", description };
  return { type: "unknown", valueKind: "unknown", description };
}

/** Normalizes an OpenAPI parameter `in` field into one of our supported badge locations. */
function normalizeParamLocation(raw?: string): FusedCallParamLocation {
  switch ((raw ?? "").toLowerCase()) {
    case "path":
      return "path";
    case "header":
      return "header";
    case "cookie":
      return "cookie";
    case "body":
      return "body";
    default:
      return "query";
  }
}

/** Converts OpenAPI path/query/header/cookie parameters into flat param suggestions. */
function extractDeclaredParameters(parameters: unknown): FusedCallParamSuggestion[] {
  // Operations without path/query/header parameters return an empty array cleanly.
  if (!Array.isArray(parameters)) return [];
  const result: FusedCallParamSuggestion[] = [];
  for (const raw of parameters as RawOperationParameter[]) {
    const name = raw?.name?.trim();
    if (!name) continue;
    const rawType = raw.type?.trim() || "string";
    result.push({
      name,
      type: rawType,
      valueKind: classifyValueKind(rawType),
      required: Boolean(raw.required),
      location: normalizeParamLocation(raw.in),
      description: raw.description?.trim() || undefined,
    });
  }
  return result;
}

/** Selects the primary request representation using default_media_type, JSON/form preference, then first entry. */
function pickPrimaryRepresentation(content: Record<string, unknown>): Record<string, unknown> | null {
  const reps = Array.isArray(content.representations) ? content.representations : [];
  if (reps.length === 0) return null;
  const defaultMedia = typeof content.default_media_type === "string" ? content.default_media_type.trim().toLowerCase() : "";
  // Prefer the Registry-declared default media type first.
  if (defaultMedia) {
    const exact = reps.find(
      (item) => item && typeof item === "object" && String((item as Record<string, unknown>).media_type ?? "").trim().toLowerCase() === defaultMedia,
    );
    if (exact && typeof exact === "object") return exact as Record<string, unknown>;
  }
  const first = reps[0];
  return first && typeof first === "object" ? (first as Record<string, unknown>) : null;
}

/** Extracts `raw` or `projection` from one schema wrapper record when present. */
function unwrapSchemaContract(wrapper: unknown): Record<string, unknown> | null {
  if (!isRecord(wrapper)) return null;
  const candidate = wrapper.raw ?? wrapper.projection;
  return isRecord(candidate) ? candidate : null;
}

/** Unwraps `{ raw, projection }` schema wrappers on a request representation into a plain JSON Schema object. */
function representationJsonSchema(rep: Record<string, unknown>): Record<string, unknown> | null {
  const direct = unwrapSchemaContract(rep.schema);
  if (direct) return direct;
  const item = unwrapSchemaContract(rep.item_schema);
  // Item-stream representations accept an array of item schemas.
  return item ? { type: "array", items: item } : null;
}

/** Extracts a component or `$defs` schema name from a local JSON Pointer `$ref`. */
function parseLocalRefName(ref: unknown): { kind: "components" | "defs"; name: string } | null {
  if (typeof ref !== "string") return null;
  const compPrefix = "#/components/schemas/";
  if (ref.startsWith(compPrefix)) return { kind: "components", name: decodeURIComponent(ref.slice(compPrefix.length)) };
  const defsPrefix = "#/$defs/";
  if (ref.startsWith(defsPrefix)) return { kind: "defs", name: decodeURIComponent(ref.slice(defsPrefix.length)) };
  return null;
}

/** Resolves a local `$ref` against inline `$defs` or preloaded component schemas with a cycle-safe depth cap. */
function resolveInlineSchemaRef(
  schema: Record<string, unknown>,
  localDefs: Record<string, unknown>,
  componentSchemas: Record<string, unknown>,
  depth = 0,
): Record<string, unknown> {
  if (depth >= MAX_REF_DEPTH) return schema;
  const ref = parseLocalRefName(schema.$ref);
  if (!ref) return schema;
  const target = ref.kind === "defs" ? localDefs[ref.name] : componentSchemas[ref.name];
  if (!target || typeof target !== "object" || Array.isArray(target)) return schema;
  return resolveInlineSchemaRef(target as Record<string, unknown>, localDefs, componentSchemas, depth + 1);
}

/** Adds non-blank string entries from a JSON Schema `required` field into targetSet. */
function addRequiredKeys(rawRequired: unknown, targetSet: Set<string>): void {
  if (!Array.isArray(rawRequired)) return;
  for (const key of rawRequired) {
    if (typeof key === "string" && key.trim()) targetSet.add(key.trim());
  }
}

/** Collects flattened property schemas and required keys from an object schema (including simple `allOf` branches). */
function collectObjectSchemaProperties(
  schema: Record<string, unknown>,
  localDefs: Record<string, unknown>,
  componentSchemas: Record<string, unknown>,
  depth = 0,
): { properties: Record<string, unknown>; required: Set<string>; isObject: boolean } {
  const resolved = resolveInlineSchemaRef(schema, localDefs, componentSchemas, depth);
  const properties: Record<string, unknown> = {};
  const required = new Set<string>();
  let isObject = resolved.type === "object" || isRecord(resolved.properties);

  // Copy direct declared properties and required key names from the resolved object schema.
  if (isRecord(resolved.properties)) Object.assign(properties, resolved.properties);
  addRequiredKeys(resolved.required, required);
  // Merge composed `allOf` object branches so inherited OpenAPI request fields appear in autocomplete.
  if (Array.isArray(resolved.allOf) && depth < MAX_REF_DEPTH) {
    for (const branch of resolved.allOf) {
      if (!isRecord(branch)) continue;
      const sub = collectObjectSchemaProperties(branch, localDefs, componentSchemas, depth + 1);
      if (sub.isObject) isObject = true;
      Object.assign(properties, sub.properties);
      for (const reqKey of sub.required) required.add(reqKey);
    }
  }
  return { properties, required, isObject };
}

/** Builds one body parameter suggestion from a property name, schema node, and required flag. */
function buildBodyParamSuggestion(name: string, schema: unknown, required: boolean): FusedCallParamSuggestion {
  const info = summarizeJsonSchemaNode(schema);
  return { name, type: info.type, valueKind: info.valueKind, required, location: "body", description: info.description };
}

/** Maps a plain JSON Schema `properties` dictionary into flat body parameter suggestions. */
function mapPropertyRecordToSuggestions(
  properties: Record<string, unknown>,
  requiredSet: Set<string>,
  bodyRequired: boolean,
): FusedCallParamSuggestion[] {
  return Object.entries(properties).map(([propName, propSchema]) =>
    buildBodyParamSuggestion(propName, propSchema, bodyRequired && requiredSet.has(propName)),
  );
}

/** Extracts flat body parameter suggestions from a complete `request_content` contract matching Fused runtime flattening. */
function extractBodyParametersFromComplete(
  content: Record<string, unknown>,
  componentSchemas: Record<string, unknown>,
): FusedCallParamSuggestion[] {
  const rep = pickPrimaryRepresentation(content);
  if (!rep) return [];
  const bodyRequired = Boolean(content.required);
  const payloadParam = typeof content.payload_parameter === "string" ? content.payload_parameter.trim() : "";
  const rawSchema = representationJsonSchema(rep);

  // Explicitly named payload parameters always wrap the entire body under payloadParam.
  if (payloadParam) {
    const wrapped = buildBodyParamSuggestion(payloadParam, rawSchema, bodyRequired);
    return [{ ...wrapped, type: wrapped.type === "unknown" ? "object" : wrapped.type, valueKind: wrapped.valueKind === "unknown" ? "object" : wrapped.valueKind }];
  }
  if (!rawSchema) return [];

  const localDefs = isRecord(rawSchema.$defs) ? rawSchema.$defs : {};
  const collected = collectObjectSchemaProperties(rawSchema, localDefs, componentSchemas);
  // Flatten object request bodies directly into top-level operation parameters (never wrapped under `body`).
  if (collected.isObject) {
    return mapPropertyRecordToSuggestions(collected.properties, collected.required, bodyRequired);
  }
  // Wrap non-object bodies (arrays or primitives) under the canonical `body` key.
  return [buildBodyParamSuggestion("body", rawSchema, bodyRequired)];
}

/** Merges parameter-list and request-body suggestions while keeping richer metadata and required flags on overlap. */
function mergeParamSuggestions(
  declared: FusedCallParamSuggestion[],
  body: FusedCallParamSuggestion[],
): FusedCallParamSuggestion[] {
  const byName = new Map<string, FusedCallParamSuggestion>();
  // Insert body properties first so explicit path/query params retain their location while sharing richer descriptions.
  for (const item of body) byName.set(item.name, item);
  for (const item of declared) {
    const existing = byName.get(item.name);
    if (!existing) {
      byName.set(item.name, item);
      continue;
    }
    byName.set(item.name, {
      ...existing,
      location: item.location,
      required: existing.required || item.required,
      description: item.description || existing.description,
    });
  }
  return [...byName.values()];
}

/** Pure helper extracting flat Fused input parameters from decoded `parameters`, `request_content`, and component schemas. */
export function extractParamsFromOperationContract(
  parameters: unknown,
  requestContent: unknown,
  componentSchemas: Record<string, unknown> = {},
): FusedCallParamSuggestion[] {
  const declared = extractDeclaredParameters(parameters);
  const body = isRecord(requestContent) ? extractBodyParametersFromComplete(requestContent, componentSchemas) : [];
  return mergeParamSuggestions(declared, body);
}

/** Reads one JSON Pointer path via `agentOperationContracts`, returning null if that optional path does not exist. */
async function readContractPathSafe(
  readContracts: ContractReader,
  pin: Record<string, AppServicePin>,
  path: string,
  offset = 0,
): Promise<ContractPagePayload | null> {
  try {
    const response = await readContracts(pin, path, offset);
    return response?.page ?? null;
  } catch {
    // Missing optional paths (e.g. `required` or `projection`) degrade cleanly without aborting parameter completion.
    return null;
  }
}

/** Collects all entries across bounded paginated pages of a large object/array contract node. */
async function readPaginatedEntries(
  readContracts: ContractReader,
  pin: Record<string, AppServicePin>,
  path: string,
  firstPage?: ContractPagePayload | null,
): Promise<{ completeValue?: unknown; entries: ContractPageEntry[] }> {
  let page = firstPage ?? (await readContractPathSafe(readContracts, pin, path, 0));
  if (!page) return { entries: [] };
  // Small nodes return their complete value inline on page 0.
  if (page.complete) return { completeValue: page.value, entries: [] };
  const entries: ContractPageEntry[] = [...(page.entries ?? [])];
  let pagesRead = 1;
  while (typeof page.next_offset === "number" && pagesRead < MAX_PROPERTY_PAGES) {
    const next = await readContractPathSafe(readContracts, pin, path, page.next_offset);
    if (!next || !next.entries?.length) break;
    entries.push(...next.entries);
    page = next;
    pagesRead++;
  }
  return { entries };
}

/** Reads a possibly paginated `parameters` array from `/0/parameters`. */
async function loadDeclaredParameters(
  readContracts: ContractReader,
  pin: Record<string, AppServicePin>,
): Promise<FusedCallParamSuggestion[]> {
  const { completeValue, entries } = await readPaginatedEntries(readContracts, pin, "/0/parameters");
  if (completeValue !== undefined) return extractDeclaredParameters(completeValue);
  const inlineValues = entries.map((entry) => entry.value).filter((item) => item !== undefined);
  return extractDeclaredParameters(inlineValues);
}

/** Reads a `required` string list from either an inline entry or its dedicated JSON pointer. */
async function loadRequiredKeySet(
  readContracts: ContractReader,
  pin: Record<string, AppServicePin>,
  entry?: ContractPageEntry,
): Promise<Set<string>> {
  const set = new Set<string>();
  if (!entry) return set;
  let value = entry.value;
  // Fetch the required array explicitly when it exceeded the 256-byte inline child budget.
  if (value === undefined && entry.path) {
    const page = await readContractPathSafe(readContracts, pin, entry.path, 0);
    value = page?.complete ? page.value : undefined;
  }
  addRequiredKeys(value, set);
  return set;
}

/** Extracts body parameters from a paginated (>8 KB) JSON Schema object node by paging its `properties` entries. */
async function loadPaginatedObjectSchemaParams(
  readContracts: ContractReader,
  pin: Record<string, AppServicePin>,
  schemaPath: string,
  schemaEntries: ContractPageEntry[],
  bodyRequired: boolean,
  depth = 0,
): Promise<FusedCallParamSuggestion[]> {
  const refEntry = schemaEntries.find((entry) => entry.key === "$ref");
  const ref = refEntry && depth < MAX_REF_DEPTH ? parseLocalRefName(refEntry.value) : null;
  // Follow component `$ref` links when the root request schema delegates to `#/components/schemas/...`.
  if (ref?.kind === "components") {
    return loadSchemaNodeParamsAtPath(readContracts, pin, `/0/components/schemas/${escapeJsonPointerSegment(ref.name)}`, bodyRequired, depth + 1);
  }
  const propsEntry = schemaEntries.find((entry) => entry.key === "properties");
  if (!propsEntry) return [];
  const requiredSet = await loadRequiredKeySet(readContracts, pin, schemaEntries.find((entry) => entry.key === "required"));
  // Use inline small `properties` directly when it fits within the 256-byte child budget.
  if (isRecord(propsEntry.value)) return mapPropertyRecordToSuggestions(propsEntry.value, requiredSet, bodyRequired);
  const { completeValue, entries } = await readPaginatedEntries(readContracts, pin, propsEntry.path || `${schemaPath}/properties`);
  if (isRecord(completeValue)) return mapPropertyRecordToSuggestions(completeValue, requiredSet, bodyRequired);
  return entries.map((entry) => buildBodyParamSuggestion(entry.key, entry.value, bodyRequired && requiredSet.has(entry.key)));
}

/** Loads body parameter suggestions from a JSON Schema node located at `schemaPath`, handling both complete and paginated nodes. */
async function loadSchemaNodeParamsAtPath(
  readContracts: ContractReader,
  pin: Record<string, AppServicePin>,
  schemaPath: string,
  bodyRequired: boolean,
  depth = 0,
): Promise<FusedCallParamSuggestion[]> {
  const { completeValue, entries } = await readPaginatedEntries(readContracts, pin, schemaPath);
  if (isRecord(completeValue)) {
    const ref = parseLocalRefName(completeValue.$ref);
    // Resolve `#/components/schemas/...` refs from the same authorized contract snapshot.
    if (ref?.kind === "components" && depth < MAX_REF_DEPTH) {
      return loadSchemaNodeParamsAtPath(readContracts, pin, `/0/components/schemas/${escapeJsonPointerSegment(ref.name)}`, bodyRequired, depth + 1);
    }
    return extractBodyParametersFromComplete({ required: bodyRequired, representations: [{ schema: { raw: completeValue } }] }, {});
  }
  return loadPaginatedObjectSchemaParams(readContracts, pin, schemaPath, entries, bodyRequired, depth);
}

/** Resolves a complete `request_content` object, delegating component `$ref` targets to `loadSchemaNodeParamsAtPath`. */
async function loadCompleteBodyParameters(
  readContracts: ContractReader,
  pin: Record<string, AppServicePin>,
  content: Record<string, unknown>,
): Promise<FusedCallParamSuggestion[]> {
  const rep = pickPrimaryRepresentation(content);
  const rawSchema = rep ? representationJsonSchema(rep) : null;
  const ref = rawSchema ? parseLocalRefName(rawSchema.$ref) : null;
  // Delegate `#/components/schemas/...` targets (both inline and >8 KB) through the unified schema loader.
  if (ref?.kind === "components" && !String(content.payload_parameter ?? "").trim()) {
    return loadSchemaNodeParamsAtPath(readContracts, pin, `/0/components/schemas/${escapeJsonPointerSegment(ref.name)}`, Boolean(content.required));
  }
  return extractBodyParametersFromComplete(content, {});
}

/** Loads body parameter suggestions from `/0/request_content`, handling both small inline and >8 KB paginated contracts. */
async function loadBodyParameters(
  readContracts: ContractReader,
  pin: Record<string, AppServicePin>,
): Promise<FusedCallParamSuggestion[]> {
  const firstPage = await readContractPathSafe(readContracts, pin, "/0/request_content", 0);
  if (!firstPage) return [];
  if (firstPage.complete) {
    return isRecord(firstPage.value) ? loadCompleteBodyParameters(readContracts, pin, firstPage.value) : [];
  }
  // Paginated (>8 KB) `request_content`: inspect top-level metadata and descend into the primary representation's schema.
  const entries = firstPage.entries ?? [];
  const bodyRequired = Boolean(entries.find((entry) => entry.key === "required")?.value);
  const payloadParam = String(entries.find((entry) => entry.key === "payload_parameter")?.value ?? "").trim();
  if (payloadParam) {
    return [{ name: payloadParam, type: "object", valueKind: "object", required: bodyRequired, location: "body" }];
  }
  const rawParams = await loadSchemaNodeParamsAtPath(readContracts, pin, "/0/request_content/representations/0/schema/raw", bodyRequired);
  // Fall back to bounded `projection` when `raw` is absent on the representation.
  return rawParams.length > 0
    ? rawParams
    : loadSchemaNodeParamsAtPath(readContracts, pin, "/0/request_content/representations/0/schema/projection", bodyRequired);
}

/** Loads and merges flat Fused input parameter suggestions for one `<service>:<operation>` target. */
export async function loadFusedCallOperationParams(
  callId: string,
  workspaceServices: FusedCallServiceTarget[],
  selectedServices: Record<string, UnifiedServicePin> | undefined,
  readContracts: ContractReader,
): Promise<FusedCallParamSuggestion[]> {
  const target = resolveCallOperationTarget(callId, workspaceServices, selectedServices);
  // Unmatched or ambiguous targets fail closed without issuing invalid Registry queries.
  if (!target) return [];
  const pin: Record<string, AppServicePin> = {
    [target.serviceSlug]: {
      service_id: target.serviceId,
      service_version_id: "",
      version: target.version,
      operations: [target.operationName],
    },
  };
  const [declared, body] = await Promise.all([
    loadDeclaredParameters(readContracts, pin),
    loadBodyParameters(readContracts, pin),
  ]);
  return mergeParamSuggestions(declared, body);
}
