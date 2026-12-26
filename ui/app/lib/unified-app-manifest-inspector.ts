export interface ManifestV2AppMetadata {
  name: string;
  version: string;
  ownerRef?: string;
  sourceSetDigest: string;
  compilerRevision: string;
}

export interface ManifestV2ServiceBinding {
  localId: string;
  serviceKey: string;
  serviceId: string;
  serviceVersionId: string;
  contractDigest: string;
  parentServiceRef?: string;
  parentLineage?: string[];
  authPolicy?: Record<string, unknown>;
  defaultHeaders?: Record<string, string>;
  dynamicHeaders?: Record<string, string>;
  bucketRef?: string;
  compiledPolicy?: Record<string, unknown>;
}

export interface ManifestV2OperationPin {
  id: string;
  serviceLocalId: string;
  service: string;
  operation: string;
  stableKey: string;
  serviceId: string;
  serviceVersionId: string;
  endpointId: string;
  protocol: string;
  protocolMeta?: Record<string, unknown>;
  contractDigest: string;
  selectors?: Record<string, unknown>;
  policy?: Record<string, unknown>;
}

export interface ManifestV2AppDependency {
  localId: string;
  name: string;
  targetFamilyId: string;
  versionConstraint: string;
  contractDigest: string;
  calledExports: string[];
}

export interface ManifestV2RecoveryPolicy {
  mode: string;
  maxAttempts: number;
  backoffSeconds: number;
}

export interface ManifestV2SourceSpan {
  file: string;
  line: number;
  column: number;
}

export interface ManifestV2EntryDefinition {
  id: string;
  kind: "function" | "native" | "trigger" | "lifecycle";
  handlerId?: string;
  nativeOperationId?: string;
  inputSchema: Record<string, unknown>;
  outputSchema: Record<string, unknown>;
  description?: string;
  searchable?: string[];
  idempotency: "on" | "off" | "required";
  recovery?: ManifestV2RecoveryPolicy;
  snapshot?: boolean;
  directOperationIds: string[];
  transitiveOperationIds: string[];
  calledAppExports: string[];
  approvedEntryCalls: string[];
  sourceSpan: ManifestV2SourceSpan;
  dataCapabilities?: string[];
}

export interface ManifestV2TriggerBinding {
  id: string;
  kind: "event" | "schedule";
  sourceRef: string;
  eventName?: string;
  scope?: string;
  handlerEntryId: string;
  operationIds: string[];
}

export interface ManifestV2LifecycleBinding {
  phase: "connect" | "webhook_register" | "webhook_remove";
  serviceLocalId: string;
  handlerEntryId: string;
  operationIds: string[];
}

export interface ManifestV2DeliveryConfig {
  rest: boolean;
  mcp?: { enabled: boolean; description?: string };
  sdk?: { languages: string[] };
  publicContractDigest: string;
}

export interface ManifestV2 {
  schemaVersion: 2;
  app: ManifestV2AppMetadata;
  services: ManifestV2ServiceBinding[];
  operations: ManifestV2OperationPin[];
  apps: ManifestV2AppDependency[];
  entries: ManifestV2EntryDefinition[];
  exports: Record<string, string>;
  triggers: ManifestV2TriggerBinding[];
  lifecycle: ManifestV2LifecycleBinding[];
  delivery: ManifestV2DeliveryConfig;
}

export interface ManifestV2SourceFile {
  path: string;
  content: string;
  digest?: string;
}

export interface EffectivePolicyEntry {
  key: "auth" | "defaultHeaders" | "dynamicHeaders" | "retry" | "timeout" | "cache";
  label: string;
  summary: string;
  sourceLayer: string;
}

export interface InspectedService {
  localId: string;
  serviceKey: string;
  serviceId: string;
  serviceVersionId: string;
  contractDigest: string;
  parentServiceRef?: string;
  parentLineage: string[];
  bucketRef?: string;
  defaultHeaders: Array<{ name: string; value: string }>;
  dynamicHeaders: Array<{ name: string; expression: string }>;
  policies: EffectivePolicyEntry[];
  operationCount: number;
}

export interface InspectedRestFeature {
  operationId: string;
  service: string;
  operation: string;
  stableKey: string;
  protocol: string;
  method: string;
  path: string;
}

export interface InspectedGraphQLFeature {
  operationId: string;
  service: string;
  operation: string;
  stableKey: string;
  operationType: "query" | "mutation" | "subscription" | "operation";
  rootFields: string[];
}

export interface InspectedToolFeature {
  operationId: string;
  service: string;
  operation: string;
  stableKey: string;
  protocol: string;
  description?: string;
}

export interface InspectedTriggerFeature {
  id: string;
  kind: "event" | "schedule";
  sourceRef: string;
  eventName?: string;
  scope?: string;
  handlerEntryId: string;
  operationKeys: string[];
}

export interface InspectedLifecycleFeature {
  phase: ManifestV2LifecycleBinding["phase"];
  serviceLocalId: string;
  handlerEntryId: string;
  operationKeys: string[];
}

export interface InspectedPublicOperation {
  exportPath: string;
  entryId: string;
  kind: ManifestV2EntryDefinition["kind"];
  description?: string;
  idempotency: ManifestV2EntryDefinition["idempotency"];
  recovery?: ManifestV2RecoveryPolicy;
  snapshot: boolean;
  directOperations: string[];
  transitiveOperations: string[];
  calledAppExports: string[];
  sourceSpan: ManifestV2SourceSpan;
}

export interface InspectedInternalOperation {
  operationId: string;
  service: string;
  operation: string;
  stableKey: string;
  protocol: string;
  usedByEntries: string[];
  usedByTriggers: string[];
  usedByLifecycle: string[];
  exposedDirectly: boolean;
}

export interface InspectedHiddenEntry {
  entryId: string;
  kind: ManifestV2EntryDefinition["kind"];
  description?: string;
  operationKeys: string[];
  sourceSpan: ManifestV2SourceSpan;
}

export interface UnifiedAppInspectorModel {
  app: ManifestV2AppMetadata;
  delivery: ManifestV2DeliveryConfig;
  services: InspectedService[];
  protocolFeatures: {
    rest: InspectedRestFeature[];
    graphql: InspectedGraphQLFeature[];
    mcp: InspectedToolFeature[];
    a2a: InspectedToolFeature[];
    webhooks: InspectedTriggerFeature[];
    schedules: InspectedTriggerFeature[];
    lifecycle: InspectedLifecycleFeature[];
  };
  appDependencies: ManifestV2AppDependency[];
  publicOperations: InspectedPublicOperation[];
  internalOperations: InspectedInternalOperation[];
  hiddenFromDirectCallers: InspectedHiddenEntry[];
  summary: {
    serviceCount: number;
    publicOperationCount: number;
    internalOperationCount: number;
    dependencyCount: number;
    triggerCount: number;
  };
}

export interface DiffItemChange {
  key: string;
  before: string;
  after: string;
}

export interface DiffBucket {
  added: string[];
  removed: string[];
  changed: DiffItemChange[];
}

export interface ManifestV2PlanDiff {
  hasBaseline: boolean;
  publicOperations: DiffBucket;
  internalAccess: DiffBucket;
  backgroundAccess: DiffBucket;
  policy: DiffBucket;
  hiddenFromDirectCallers: DiffBucket;
}

/** Accepts non-null plain JSON objects while rejecting arrays and primitives. */
function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

/** Reads a non-empty string field without coercing arbitrary JSON values. */
function nonEmptyString(value: unknown): string | undefined {
  return typeof value === "string" && value.trim() ? value.trim() : undefined;
}

/** Reads an explicit string array while dropping malformed elements. */
function stringList(value: unknown): string[] {
  // Missing or non-array fields represent empty lists in projected summaries.
  if (!Array.isArray(value)) return [];
  return value.filter((item): item is string => typeof item === "string" && item.trim().length > 0);
}

/** Sorts string maps into deterministic entries so rendering and diffs remain stable. */
function sortedStringPairs(record: Record<string, string> | undefined): Array<{ key: string; value: string }> {
  // Omitted maps produce no entries instead of throwing during enumeration.
  if (!record) return [];
  return Object.keys(record).sort().map((key) => ({ key, value: record[key] }));
}

/** Validates that a candidate payload conforms to the closed Manifest v2 envelope. */
export function parseManifestV2(raw: unknown): ManifestV2 | null {
  // Reject non-objects and non-v2 manifests so legacy documents never render partial security views.
  if (!isRecord(raw) || raw.schemaVersion !== 2) return null;
  // Require app identity metadata so inspector headers and diff baselines remain unambiguous.
  if (!isRecord(raw.app) || !nonEmptyString(raw.app.name) || !nonEmptyString(raw.app.version)) return null;
  // Require explicit collections so downstream projections never mistake malformed fields for empty sets.
  if (!Array.isArray(raw.services) || !Array.isArray(raw.operations) || !Array.isArray(raw.apps)) return null;
  // Require entries, export mappings, and background bindings to keep visibility and access diffs closed.
  if (!Array.isArray(raw.entries) || !isRecord(raw.exports) || !Array.isArray(raw.triggers) || !Array.isArray(raw.lifecycle)) return null;
  // Require delivery metadata so public digest and enabled surfaces stay visible.
  if (!isRecord(raw.delivery) || typeof raw.delivery.rest !== "boolean" || !nonEmptyString(raw.delivery.publicContractDigest)) return null;
  return raw as unknown as ManifestV2;
}

/** Unwraps a nested object config envelope while rejecting non-objects and array configs. */
export function unwrapConfig(payload: unknown): Record<string, unknown> | null {
  // Reject non-objects before reading top-level or nested config fields.
  if (!isRecord(payload)) return null;
  // Only unwrap nested plain objects so malformed array config fields never mask missing data.
  return isRecord(payload.config) ? payload.config : payload;
}

/** Extracts an optional repository URL from a v2 config or source envelope while rejecting array configs. */
export function repositoryUrlFromConfig(payload: unknown): string | undefined {
  const config = unwrapConfig(payload);
  // Ignore non-object payloads so absent metadata never throws or coerces values.
  if (!config) return undefined;
  return nonEmptyString(config.repository_url ?? config.repositoryUrl);
}

/** Extracts and validates a Manifest v2 contract from a source or config envelope, rejecting array configs. */
export function manifestFromPayload(payload: unknown): ManifestV2 | null {
  const config = unwrapConfig(payload);
  // Reject non-objects before reading top-level or nested manifest fields.
  if (!config) return null;
  // Prefer a top-level manifest envelope before falling back to the unwrapped config body.
  return parseManifestV2((payload as Record<string, unknown>).manifest ?? config.manifest);
}

/** Resolves operation IDs to deterministic sorted display keys, optionally deduplicating merged lists. */
function resolveOpKeys(ids: string[], opKeyById: Map<string, string>, dedupe = false): string[] {
  const mapped = ids.map((id) => opKeyById.get(id) ?? id);
  // Deduplicate combined direct and transitive lists before sorting for clean UI and diff output.
  return (dedupe ? [...new Set(mapped)] : mapped).sort();
}

/** Records a consumer label against an operation ID, initializing its set lazily. */
function addConsumer(map: Map<string, Set<string>>, opId: string, label: string): void {
  let bucket = map.get(opId);
  // Initialize the consumer set on first reference so callers avoid repeating lookup boilerplate.
  if (!bucket) {
    bucket = new Set();
    map.set(opId, bucket);
  }
  bucket.add(label);
}

/** Returns deterministically sorted public export paths declared by a Manifest v2 contract. */
export function publicExportNamesFromManifest(manifest: ManifestV2 | null | undefined): string[] {
  // Absent manifests yield an empty list so callers fall back safely without exposing internals.
  if (!manifest) return [];
  return Object.keys(manifest.exports).sort();
}

/** Extracts a policy section's source layer when the compiler records provenance metadata. */
function policySourceLayer(container: Record<string, unknown>, key: string, defaultLayer: string): string {
  const sources = container.sources;
  // Explicit per-field provenance overrides the generic compiled-layer fallback.
  if (isRecord(sources) && nonEmptyString(sources[key])) return sources[key] as string;
  const field = container[key];
  // Nested policy objects may carry their own source or layer attribution directly.
  if (isRecord(field) && nonEmptyString(field.source)) return field.source as string;
  if (isRecord(field) && nonEmptyString(field.layer)) return field.layer as string;
  return nonEmptyString(container.source) ?? nonEmptyString(container.layer) ?? nonEmptyString(container.sourceLayer) ?? defaultLayer;
}

/** Formats a bounded human-readable summary for a policy section without exposing raw secret material. */
function summarizePolicyValue(value: unknown): string {
  // Absent or empty sections render consistently across inspector and diff views.
  if (value === undefined || value === null) return "none";
  // Render scalar values directly without extra JSON quoting.
  if (typeof value === "string" || typeof value === "number" || typeof value === "boolean") return String(value);
  // Collapse empty arrays to "none" so diffs match omitted policy sections.
  if (Array.isArray(value)) return value.join(", ") || "none";
  // Guard non-record values before enumerating object keys.
  if (!isRecord(value)) return String(value);
  // Omit nested source tags from the value summary because sourceLayer is displayed separately.
  const entries = Object.keys(value)
    .filter((key) => key !== "source" && key !== "layer")
    .sort()
    .map((key) => {
      const inner = value[key];
      const rendered = typeof inner === "object" && inner !== null ? JSON.stringify(inner) : String(inner);
      return `${key}=${rendered}`;
    });
  return entries.join(", ") || "configured";
}

/** Collects effective auth, header, retry, timeout, and cache policy entries with layer attribution. */
function projectServicePolicies(service: ManifestV2ServiceBinding): EffectivePolicyEntry[] {
  const policies: EffectivePolicyEntry[] = [];
  const compiled = isRecord(service.compiledPolicy) ? service.compiledPolicy : {};
  // Auth policy provenance prefers explicit authPolicy metadata over the compiled layer.
  if (service.authPolicy && Object.keys(service.authPolicy).length > 0) {
    const authType = nonEmptyString(service.authPolicy.type) ?? nonEmptyString(service.authPolicy.scheme) ?? summarizePolicyValue(service.authPolicy);
    const authName = nonEmptyString(service.authPolicy.name);
    policies.push({
      key: "auth",
      label: "Auth",
      summary: authName ? `${authType} (${authName})` : authType,
      sourceLayer: policySourceLayer(service.authPolicy, "type", policySourceLayer(compiled, "auth", "service")),
    });
  }
  const defaultHeaderPairs = sortedStringPairs(service.defaultHeaders);
  // Static default headers are shown by name and value because Manifest v2 rejects secrets/protected headers.
  if (defaultHeaderPairs.length > 0) {
    policies.push({
      key: "defaultHeaders",
      label: "Default headers",
      summary: defaultHeaderPairs.map((pair) => `${pair.key}: ${pair.value}`).join(", "),
      sourceLayer: policySourceLayer(compiled, "defaultHeaders", "app"),
    });
  }
  const dynamicHeaderPairs = sortedStringPairs(service.dynamicHeaders);
  // Dynamic headers display binding expressions rather than runtime values.
  if (dynamicHeaderPairs.length > 0) {
    policies.push({
      key: "dynamicHeaders",
      label: "Dynamic headers",
      summary: dynamicHeaderPairs.map((pair) => `${pair.key}: ${pair.value}`).join(", "),
      sourceLayer: policySourceLayer(compiled, "dynamicHeaders", "app"),
    });
  }
  // Project execution resilience knobs in stable operator review order.
  for (const [key, label] of [["retry", "Retry"], ["timeout", "Timeout"], ["cache", "Cache"]] as const) {
    // Only emit policies explicitly materialized in compiledPolicy so defaults are never misstated.
    if (compiled[key] !== undefined && compiled[key] !== null) {
      policies.push({
        key,
        label,
        summary: summarizePolicyValue(compiled[key]),
        sourceLayer: policySourceLayer(compiled, key, "registry"),
      });
    }
  }
  return policies;
}

/** Classifies a pinned operation into REST/Google Discovery, GraphQL, MCP, or A2A protocol summaries. */
function projectProtocolFeatures(
  operations: ManifestV2OperationPin[],
  triggers: ManifestV2TriggerBinding[],
  lifecycle: ManifestV2LifecycleBinding[],
  opKeyById: Map<string, string>,
): UnifiedAppInspectorModel["protocolFeatures"] {
  const rest: InspectedRestFeature[] = [];
  const graphql: InspectedGraphQLFeature[] = [];
  const mcp: InspectedToolFeature[] = [];
  const a2a: InspectedToolFeature[] = [];
  for (const op of operations) {
    const protocol = op.protocol.toLowerCase();
    const meta = isRecord(op.protocolMeta) ? op.protocolMeta : {};
    // Route each operation into the matching protocol facet without losing unknown extensions.
    if (protocol === "graphql") {
      const rawType = nonEmptyString(meta.operationType)?.toLowerCase();
      // Preserve recognized GraphQL operation kinds; unknown values fall back to the generic label.
      const operationType = rawType === "query" || rawType === "mutation" || rawType === "subscription" ? rawType : "operation";
      const rootFields = stringList(meta.rootFields ?? meta.fields);
      graphql.push({
        operationId: op.id,
        service: op.service,
        operation: op.operation,
        stableKey: op.stableKey,
        operationType,
        // Fall back to the operation name when the compiler omits explicit root field metadata.
        rootFields: rootFields.length > 0 ? rootFields : [op.operation],
      });
    // Group MCP and imported MCP tool pins separately from A2A/agent actions while sharing the projection shape.
    } else if (protocol === "mcp" || protocol === "imported_mcp" || protocol === "a2a" || protocol === "agent") {
      // Imported MCP tools and A2A agent actions use distinct buckets so reviewers see protocol exposure clearly.
      const target = protocol === "mcp" || protocol === "imported_mcp" ? mcp : a2a;
      target.push({
        operationId: op.id,
        service: op.service,
        operation: op.operation,
        stableKey: op.stableKey,
        protocol: op.protocol,
        description: nonEmptyString(meta.description),
      });
    } else {
      // REST, HTTP, and Google Discovery endpoints expose method + path metadata when compiled.
      rest.push({
        operationId: op.id,
        service: op.service,
        operation: op.operation,
        stableKey: op.stableKey,
        protocol: op.protocol,
        method: (nonEmptyString(meta.method) ?? "POST").toUpperCase(),
        path: nonEmptyString(meta.path) ?? nonEmptyString(meta.endpointPath) ?? op.operation,
      });
    }
  }
  /** Projects a webhook or schedule trigger binding with deterministic sorted operation keys. */
  const mapTrigger = (trigger: ManifestV2TriggerBinding): InspectedTriggerFeature => ({
    id: trigger.id,
    kind: trigger.kind,
    sourceRef: trigger.sourceRef,
    eventName: trigger.eventName,
    scope: trigger.scope,
    handlerEntryId: trigger.handlerEntryId,
    operationKeys: resolveOpKeys(trigger.operationIds, opKeyById),
  });
  return {
    rest: rest.sort((left, right) => left.stableKey.localeCompare(right.stableKey)),
    graphql: graphql.sort((left, right) => left.stableKey.localeCompare(right.stableKey)),
    mcp: mcp.sort((left, right) => left.stableKey.localeCompare(right.stableKey)),
    a2a: a2a.sort((left, right) => left.stableKey.localeCompare(right.stableKey)),
    webhooks: triggers.filter((trigger) => trigger.kind === "event").map(mapTrigger).sort((left, right) => left.id.localeCompare(right.id)),
    schedules: triggers.filter((trigger) => trigger.kind === "schedule").map(mapTrigger).sort((left, right) => left.id.localeCompare(right.id)),
    lifecycle: lifecycle.map((item) => ({
      phase: item.phase,
      serviceLocalId: item.serviceLocalId,
      handlerEntryId: item.handlerEntryId,
      operationKeys: resolveOpKeys(item.operationIds, opKeyById),
    })),
  };
}

/** Projects a validated Manifest v2 contract into the structured Services & Features Used inspector model. */
export function projectManifestV2Inspector(manifest: ManifestV2): UnifiedAppInspectorModel {
  const opById = new Map(manifest.operations.map((op) => [op.id, op]));
  const opKeyById = new Map(manifest.operations.map((op) => [op.id, op.stableKey || `${op.service}.${op.operation}`]));
  const entryById = new Map(manifest.entries.map((entry) => [entry.id, entry]));
  const exportedEntryIds = new Set(Object.values(manifest.exports));
  const opCountByService = new Map<string, number>();
  for (const op of manifest.operations) {
    opCountByService.set(op.serviceLocalId, (opCountByService.get(op.serviceLocalId) ?? 0) + 1);
  }
  const services: InspectedService[] = manifest.services
    .map((service) => ({
      localId: service.localId,
      serviceKey: service.serviceKey,
      serviceId: service.serviceId,
      serviceVersionId: service.serviceVersionId,
      contractDigest: service.contractDigest,
      parentServiceRef: service.parentServiceRef,
      parentLineage: [...(service.parentLineage ?? [])],
      bucketRef: service.bucketRef,
      defaultHeaders: sortedStringPairs(service.defaultHeaders).map((pair) => ({ name: pair.key, value: pair.value })),
      dynamicHeaders: sortedStringPairs(service.dynamicHeaders).map((pair) => ({ name: pair.key, expression: pair.value })),
      policies: projectServicePolicies(service),
      operationCount: opCountByService.get(service.localId) ?? 0,
    }))
    .sort((left, right) => left.localId.localeCompare(right.localId));

  // Map public export paths to their compiled entry contracts and transitive operation sets.
  const publicOperations: InspectedPublicOperation[] = Object.keys(manifest.exports)
    .sort()
    .map((exportPath) => {
      const entryId = manifest.exports[exportPath];
      const entry = entryById.get(entryId);
      const directOperations = resolveOpKeys(entry?.directOperationIds ?? [], opKeyById);
      const transitiveOperations = resolveOpKeys(entry?.transitiveOperationIds ?? [], opKeyById);
      return {
        exportPath,
        entryId,
        kind: entry?.kind ?? "function",
        description: entry?.description,
        idempotency: entry?.idempotency ?? "off",
        recovery: entry?.recovery,
        snapshot: Boolean(entry?.snapshot),
        directOperations,
        transitiveOperations,
        calledAppExports: [...(entry?.calledAppExports ?? [])].sort(),
        sourceSpan: entry?.sourceSpan ?? { file: "unknown", line: 1, column: 1 },
      };
    });

  // Track which entries, triggers, and lifecycle hooks consume each internal provider operation.
  const entryConsumers = new Map<string, Set<string>>();
  const triggerConsumers = new Map<string, Set<string>>();
  const lifecycleConsumers = new Map<string, Set<string>>();
  for (const entry of manifest.entries) {
    for (const opId of [...entry.directOperationIds, ...entry.transitiveOperationIds]) {
      addConsumer(entryConsumers, opId, entry.id);
    }
  }
  for (const trigger of manifest.triggers) {
    for (const opId of trigger.operationIds) {
      addConsumer(triggerConsumers, opId, trigger.id);
    }
  }
  for (const item of manifest.lifecycle) {
    for (const opId of item.operationIds) {
      addConsumer(lifecycleConsumers, opId, `${item.phase}:${item.serviceLocalId}`);
    }
  }

  // Operations pinned inside the bundle stay internal unless a native exported entry exposes them directly.
  const directlyExposedOpIds = new Set(
    manifest.entries
      .filter((entry) => exportedEntryIds.has(entry.id) && entry.kind === "native" && entry.nativeOperationId)
      .map((entry) => entry.nativeOperationId!),
  );
  const internalOperations: InspectedInternalOperation[] = [...opById.values()]
    .map((op) => ({
      operationId: op.id,
      service: op.service,
      operation: op.operation,
      stableKey: op.stableKey || `${op.service}.${op.operation}`,
      protocol: op.protocol,
      usedByEntries: [...(entryConsumers.get(op.id) ?? [])].sort(),
      usedByTriggers: [...(triggerConsumers.get(op.id) ?? [])].sort(),
      usedByLifecycle: [...(lifecycleConsumers.get(op.id) ?? [])].sort(),
      exposedDirectly: directlyExposedOpIds.has(op.id),
    }))
    .sort((left, right) => left.stableKey.localeCompare(right.stableKey));

  // Non-exported entries remain callable only internally or via background triggers/lifecycle hooks.
  const hiddenFromDirectCallers: InspectedHiddenEntry[] = manifest.entries
    .filter((entry) => !exportedEntryIds.has(entry.id))
    .map((entry) => ({
      entryId: entry.id,
      kind: entry.kind,
      description: entry.description,
      operationKeys: resolveOpKeys([...entry.directOperationIds, ...entry.transitiveOperationIds], opKeyById, true),
      sourceSpan: entry.sourceSpan,
    }))
    .sort((left, right) => left.entryId.localeCompare(right.entryId));

  return {
    app: manifest.app,
    delivery: manifest.delivery,
    services,
    protocolFeatures: projectProtocolFeatures(manifest.operations, manifest.triggers, manifest.lifecycle, opKeyById),
    appDependencies: [...manifest.apps].sort((left, right) => left.localId.localeCompare(right.localId)),
    publicOperations,
    internalOperations,
    hiddenFromDirectCallers,
    summary: {
      serviceCount: services.length,
      publicOperationCount: publicOperations.length,
      internalOperationCount: internalOperations.filter((item) => !item.exposedDirectly).length,
      dependencyCount: manifest.apps.length,
      triggerCount: manifest.triggers.length + manifest.lifecycle.length,
    },
  };
}

/** Compares two keyed signature maps into deterministic added, removed, and changed buckets. */
function diffSignatureMap(before: Map<string, string>, after: Map<string, string>): DiffBucket {
  const added: string[] = [];
  const removed: string[] = [];
  const changed: DiffItemChange[] = [];
  const keys = [...new Set([...before.keys(), ...after.keys()])].sort();
  for (const key of keys) {
    const prev = before.get(key);
    const next = after.get(key);
    // Distinguish brand-new capabilities, removals, and modified scopes explicitly for operator review.
    if (prev === undefined && next !== undefined) added.push(key);
    else if (prev !== undefined && next === undefined) removed.push(key);
    else if (prev !== undefined && next !== undefined && prev !== next) changed.push({ key, before: prev, after: next });
  }
  return { added, removed, changed };
}

/** Captures policy signatures across services and entries so resilience or auth changes always appear in diffs. */
function policySignatures(model: UnifiedAppInspectorModel): Map<string, string> {
  const map = new Map<string, string>();
  for (const service of model.services) {
    for (const policy of service.policies) {
      map.set(`${service.localId}.${policy.key}`, `${policy.summary} [${policy.sourceLayer}]`);
    }
    // Track explicit bucket bindings so credential-scope shifts appear in policy diffs.
    if (service.bucketRef) map.set(`${service.localId}.bucket`, service.bucketRef);
  }
  for (const pub of model.publicOperations) {
    // Serialize entry recovery policy into a stable signature so retry/backoff changes surface in diffs.
    const recovery = pub.recovery ? `${pub.recovery.mode}(${pub.recovery.maxAttempts}x/${pub.recovery.backoffSeconds}s)` : "none";
    map.set(`entry:${pub.exportPath}`, `idempotency=${pub.idempotency}, snapshot=${pub.snapshot}, recovery=${recovery}`);
  }
  return map;
}

/** Projects public export contracts into stable diff signatures covering kind, operations, and app dependencies. */
function publicSignatures(model: UnifiedAppInspectorModel | null): Map<string, string> {
  return new Map(
    (model?.publicOperations ?? []).map((item) => [
      item.exportPath,
      `${item.kind} | ops=${item.transitiveOperations.join(",") || "none"} | apps=${item.calledAppExports.join(",") || "none"}`,
    ]),
  );
}

/** Projects non-exported internal operations into stable diff signatures keyed by operation identity. */
function internalSignatures(model: UnifiedAppInspectorModel | null): Map<string, string> {
  return new Map(
    (model?.internalOperations ?? [])
      .filter((item) => !item.exposedDirectly)
      .map((item) => [item.stableKey, item.protocol]),
  );
}

/** Captures background webhook, schedule, and lifecycle hook access into comparable diff signatures. */
function backgroundEntries(model: UnifiedAppInspectorModel | null): Map<string, string> {
  const map = new Map<string, string>();
  // Initial deployments have no prior background triggers to subtract.
  if (!model) return map;
  for (const trigger of [...model.protocolFeatures.webhooks, ...model.protocolFeatures.schedules]) {
    map.set(`${trigger.kind}:${trigger.id}`, `${trigger.sourceRef} -> ${trigger.handlerEntryId} (${trigger.operationKeys.join(",") || "none"})`);
  }
  for (const item of model.protocolFeatures.lifecycle) {
    map.set(`lifecycle:${item.phase}:${item.serviceLocalId}`, `${item.handlerEntryId} (${item.operationKeys.join(",") || "none"})`);
  }
  return map;
}

/** Projects entries hidden from direct callers into stable diff signatures showing kind and accessed ops. */
function hiddenSignatures(model: UnifiedAppInspectorModel | null): Map<string, string> {
  return new Map(
    (model?.hiddenFromDirectCallers ?? []).map((item) => [
      item.entryId,
      `${item.kind} (${item.operationKeys.join(",") || "none"})`,
    ]),
  );
}

/** Computes a structured plan diff comparing a candidate Manifest v2 against the promoted version. */
export function diffManifestV2(previous: ManifestV2 | null, next: ManifestV2): ManifestV2PlanDiff {
  const nextModel = projectManifestV2Inspector(next);
  const prevModel = previous ? projectManifestV2Inspector(previous) : null;

  return {
    hasBaseline: prevModel !== null,
    publicOperations: diffSignatureMap(publicSignatures(prevModel), publicSignatures(nextModel)),
    internalAccess: diffSignatureMap(internalSignatures(prevModel), internalSignatures(nextModel)),
    backgroundAccess: diffSignatureMap(backgroundEntries(prevModel), backgroundEntries(nextModel)),
    policy: diffSignatureMap(prevModel ? policySignatures(prevModel) : new Map(), policySignatures(nextModel)),
    hiddenFromDirectCallers: diffSignatureMap(hiddenSignatures(prevModel), hiddenSignatures(nextModel)),
  };
}

/** Reports whether any category of a Manifest v2 plan diff contains additions, removals, or modifications. */
export function hasManifestV2DiffChanges(diff: ManifestV2PlanDiff): boolean {
  return [diff.publicOperations, diff.internalAccess, diff.backgroundAccess, diff.policy, diff.hiddenFromDirectCallers].some(
    (bucket) => bucket.added.length > 0 || bucket.removed.length > 0 || bucket.changed.length > 0,
  );
}

/** Extracts read-only source files from a v2 config or plan payload without fabricating missing code. */
export function sourceFilesFromConfig(config: unknown): ManifestV2SourceFile[] {
  const unwrapped = unwrapConfig(config);
  // Missing or non-object payloads provide no viewable source files.
  if (!unwrapped) return [];
  const rawList = unwrapped.files ?? unwrapped.sources ?? unwrapped.source_files;
  // Accept ordered or unordered file arrays from v2 plans and normalize sorting by path.
  if (Array.isArray(rawList)) {
    return rawList
      .filter((item): item is Record<string, unknown> => isRecord(item) && Boolean(nonEmptyString(item.path)) && typeof item.content === "string")
      .map((item) => ({
        path: item.path as string,
        content: item.content as string,
        digest: nonEmptyString(item.digest),
      }))
      .sort((left, right) => left.path.localeCompare(right.path));
  }
  // Support keyed path->content records emitted by multi-file CLI bundles.
  if (isRecord(rawList)) {
    return Object.keys(rawList)
      .sort()
      .filter((path) => typeof rawList[path] === "string")
      .map((path) => ({ path, content: rawList[path] as string }));
  }
  // Fall back to a single read-only entry file when legacy single-source payloads are inspected.
  if (typeof unwrapped.source === "string" && unwrapped.source.trim()) {
    return [{ path: "app.ts", content: unwrapped.source }];
  }
  return [];
}
