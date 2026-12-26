import path from "node:path";
import fs from "node:fs";
import { createHash } from "node:crypto";
import { build } from "esbuild";
import type { SelectedBridge } from "./bridge-bindings";
import { isPlainObject, UUID_PATTERN } from "./aliases";
import { generateExecutionBindingsSource, type SelectedAppExport } from "./bindings";
import { MANIFEST_V2_MAX_OPERATIONS, validateManifestV2, type ManifestV2 } from "./manifest_v2";
import { validateVirtualExecutionSource } from "./typecheck";
import {
  ALLOWED_PACKAGE_IMPORTS,
  DEFAULT_COMPILER_REVISION,
  RUNTIME_INDEX_PATH,
  RUNTIME_SERVICES_PATH,
  detectEntryFile,
  normalizeProjectFiles,
  resolveRelativeProjectPath,
  type ProjectFiles,
} from "./virtual_fs";

export interface ExactOperationBinding {
  service: string;
  operation: string;
  serviceId: string;
  serviceVersionId: string;
  endpointId: string;
}

export interface SelectedOperation extends ExactOperationBinding {
  inputSchema?: Record<string, unknown>;
  outputSchema?: Record<string, unknown>;
}

export interface VirtualBundleSpec {
  files: ProjectFiles;
  entryFile?: string;
  selectedBridges?: readonly SelectedBridge[];
  selectedOperations: readonly SelectedOperation[];
  selectedAppExports?: readonly SelectedAppExport[];
  manifest?: ManifestV2;
  sourceSetDigest?: string;
  publicContractDigest?: string;
  compilerRevision?: string;
  skipTypecheck?: boolean;
}

export interface BundleSpec {
  entryFile: string;
  files?: ProjectFiles;
  selectedBridges?: readonly SelectedBridge[];
  selectedOperations: readonly SelectedOperation[];
  selectedAppExports?: readonly SelectedAppExport[];
  manifest?: ManifestV2;
  sourceSetDigest?: string;
  publicContractDigest?: string;
  compilerRevision?: string;
  skipTypecheck?: boolean;
}

export interface ExecutionBundle {
  code: string;
  bundleDigest: string;
}

export type ManifestEvaluator = (code: string) => Promise<unknown>;

const PROJECT_NS = "fused-project";
const OPS_NS = "fused-operation-bindings";

// Validate one exact endpoint and its optional local typing hints before bundling.
function validateSelection(operation: SelectedOperation): void {
  // Incomplete bindings must fail before a bundle can reach Engine apply.
  if (!operation || ![operation.service, operation.operation, operation.serviceId, operation.serviceVersionId, operation.endpointId].every((field) => typeof field === "string" && field.trim().length > 0)) {
    throw new Error("Unified App contains an incomplete selected operation");
  }
  // Engine decodes each target ID as a UUID at its physical dispatch boundary.
  if (![operation.serviceId, operation.serviceVersionId, operation.endpointId].every((identifier) => UUID_PATTERN.test(identifier))) {
    throw new Error("Unified App contains a non-UUID selected operation ID");
  }
  // Reviewed input contracts must preserve the provider parameter object required by Engine.
  if (operation.inputSchema !== undefined && (!isPlainObject(operation.inputSchema) || operation.inputSchema.type !== "object")) {
    throw new Error("Unified App operation input schema must be a JSON object");
  }
  // Output typing may represent any JSON response root, but never executable values.
  if (operation.outputSchema !== undefined && !isPlainObject(operation.outputSchema)) {
    throw new Error("Unified App operation output schema must be a JSON Schema object");
  }
}

// Require every declared author-facing operation key to resolve to one immutable Engine endpoint.
function validateSelections(operations: readonly SelectedOperation[]): void {
  const seen = new Set<string>();
  // Engine admission caps each immutable app version at MANIFEST_V2_MAX_OPERATIONS bound endpoints.
  if (operations.length > MANIFEST_V2_MAX_OPERATIONS) {
    throw new Error(`Unified App supports at most ${MANIFEST_V2_MAX_OPERATIONS} selected operations`);
  }
  for (const operation of operations) {
    validateSelection(operation);
    const key = `${operation.service}\u0000${operation.operation}`;
    // Duplicate author keys would make fused.fetch routing ambiguous.
    if (seen.has(key)) {
      throw new Error(`Unified App selects ${operation.service}.${operation.operation} more than once`);
    }
    seen.add(key);
  }
}

// Load a single entry file or its relative sibling TypeScript files into a virtual project map.
function loadProjectFilesFromEntry(entryFile: string): { files: Record<string, string>; entryRel: string } {
  const resolved = path.resolve(entryFile);
  const rootDir = path.dirname(resolved);
  const entryRel = path.basename(resolved);
  const files: Record<string, string> = Object.create(null);
  const queue = [entryRel];
  const seen = new Set<string>();
  while (queue.length > 0) {
    const rel = queue.shift()!;
    // Skip files already visited to break cyclic relative import graphs.
    if (seen.has(rel)) continue;
    seen.add(rel);
    const abs = path.join(rootDir, rel);
    // Ignore missing optional imports here; typecheck/bundler will surface concrete diagnostics.
    if (!fs.existsSync(abs)) continue;
    const text = fs.readFileSync(abs, "utf8");
    files[rel] = text;
    // Discover relative imports conservatively so multi-file disk entries bundle cleanly.
    const matches = text.matchAll(/(?:import|export)\s+(?:[^"']*?\s+from\s+)?["'](\.[^"']+)["']/g);
    for (const match of matches) {
      const target = resolveDiskRelative(rootDir, rel, match[1]);
      // Queue each newly discovered sibling module once.
      if (target && !seen.has(target)) queue.push(target);
    }
  }
  return { files, entryRel };
}

// Resolve a relative specifier on disk while staying strictly inside the project root directory.
function resolveDiskRelative(rootDir: string, fromRel: string, spec: string): string | null {
  const base = path.posix.join(path.posix.dirname(fromRel), spec);
  for (const candidate of [base, `${base}.ts`, `${base}.mts`, `${base}/index.ts`]) {
    const abs = path.resolve(rootDir, candidate);
    // Prevent symlink or traversal escapes outside the app directory.
    if (!abs.startsWith(rootDir + path.sep)) continue;
    // Accept only concrete regular files so directories cannot masquerade as modules.
    if (fs.existsSync(abs) && fs.statSync(abs).isFile()) return candidate.replace(/\\/g, "/");
  }
  return null;
}

// Build the synthetic v2 entry wrapper exposing FusedUnifiedApp and lazy Manifest v2 getter.
function syntheticV2Entry(entryRel: string, spec: VirtualBundleSpec): string {
  const embeddedManifest = spec.manifest ? JSON.stringify(spec.manifest) : "null";
  const opsJson = JSON.stringify(spec.selectedOperations.map(({ service, operation, serviceId, serviceVersionId, endpointId }) => ({
    service,
    operation,
    serviceId,
    serviceVersionId,
    endpointId,
  })));
  const zeroDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000";
  const sourceDigest = JSON.stringify(spec.sourceSetDigest ?? zeroDigest);
  // Keep explicit fallback digest distinct from sourceSetDigest; when absent, compute over emitted entries.
  const explicitPublicContractDigest = JSON.stringify(spec.publicContractDigest ?? null);
  const compilerRev = JSON.stringify(spec.compilerRevision ?? DEFAULT_COMPILER_REVISION);
  const entryRelJson = JSON.stringify(entryRel);
  return `
import authored from ${JSON.stringify(`./${entryRel}`)};
import { toPublicSchema, executeWithSnapshot, computePublicContractDigest, applyEntryRecoveryFields, configureRuntimeBindings, withActiveHandler } from "@fused/unified-app";
const appDef = authored;
if (!appDef || appDef.kind !== "app" || !appDef.entries || !appDef.exports) {
  throw new Error("Missing default v2 app() export");
}
const pinnedOperations = ${opsJson};
const prebuiltManifest = ${embeddedManifest};
configureRuntimeBindings({ pinnedOperations, manifest: prebuiltManifest });
// Index prebuilt manifest entries by ID so runtime recovery settings align with Pass 2 analysis.
const prebuiltById = Object.create(null);
if (prebuiltManifest && Array.isArray(prebuiltManifest.entries)) {
  for (const item of prebuiltManifest.entries) {
    // Guard against malformed entries lacking string IDs before indexing.
    if (item && typeof item.id === "string") prebuiltById[item.id] = item;
  }
}
const runtimeEntries = Object.create(null);
// Register one authored useFunction descriptor into runtimeEntries while honoring prebuilt manifest overrides.
function registerRuntimeFunctionEntry(entryId, entry) {
  const analyzed = prebuiltById[entryId];
  // Align runtime recovery and snapshot flags with the analyzed manifest so implicit downgrades
  // (e.g., for nested useApp calls) take effect during execution rather than using raw defaults.
  const effectiveSnapshot = analyzed && analyzed.snapshot !== undefined ? analyzed.snapshot : entry.snapshot;
  const effectiveStepRecovery = analyzed && analyzed.stepRecovery !== undefined ? analyzed.stepRecovery : entry.stepRecovery;
  // When an analyzed manifest entry exists, preserve its recovery presence (including intentional omission).
  const effectiveRecovery = analyzed ? analyzed.recovery : entry.recovery;
  runtimeEntries[entryId] = {
    input: entry.input,
    output: entry.output,
    snapshot: effectiveSnapshot,
    stepRecovery: effectiveStepRecovery,
    recovery: effectiveRecovery,
    idempotency: entry.idempotency ?? appDef.idempotency,
    searchable: entry.searchable,
    execute: ({ input }) => executeWithSnapshot({ ...entry, snapshot: effectiveSnapshot }, input),
  };
}
for (const entryId of Object.keys(appDef.entries)) {
  const entry = appDef.entries[entryId];
  // Only authored function entries carry executable handlers; native operations dispatch through pinned bindings.
  if (!entry || entry.kind !== "function") continue;
  registerRuntimeFunctionEntry(entryId, entry);
}
// Bind unexported private useFunction() entries in declaration order when prebuiltManifest lists them.
if (prebuiltManifest && Array.isArray(prebuiltManifest.entries)) {
  // Normalize optional privateFunctions so older or empty app descriptors default to zero private entries.
  const privateFns = Array.isArray(appDef.privateFunctions) ? appDef.privateFunctions : [];
  const unmatchedFnIds = [];
  for (const item of prebuiltManifest.entries) {
    // Collect manifest function entries that were not bound via public appDef.entries exports.
    if (item && item.kind === "function" && !runtimeEntries[item.id]) {
      unmatchedFnIds.push(item.id);
    }
  }
  // Fail closed if compile-time unexported function entries ever diverge from runtime setup() declarations.
  if (unmatchedFnIds.length !== privateFns.length) {
    throw new Error(
      "Unexported useFunction() count mismatch between manifest (" + unmatchedFnIds.length + ") and runtime setup (" + privateFns.length + ")",
    );
  }
  for (let i = 0; i < unmatchedFnIds.length; i++) {
    registerRuntimeFunctionEntry(unmatchedFnIds[i], privateFns[i]);
  }
}
const fallbackSourceSpan = { file: ${entryRelJson}, line: 1, column: 1 };
const explicitPublicContractDigest = ${explicitPublicContractDigest};
const zeroDigest = ${JSON.stringify(zeroDigest)};
// Resolve an authored native entry's service/operation declaration to its pinned Engine binding.
function findPinnedOp(service, operation) {
  const lowerOp = operation.toLowerCase();
  const exact = pinnedOperations.find((op) => op.service === service && op.operation === operation);
  // Prefer an exact match before falling back so similarly named operations across services do not collide.
  if (exact) return exact;
  // Allow short service slugs and case-insensitive operation names for authored references; return null if unpinned.
  return pinnedOperations.find((op) => {
    const slug = op.service.slice(op.service.lastIndexOf("/") + 1);
    return (op.service === service || slug === service) && op.operation.toLowerCase() === lowerOp;
  }) ?? null;
}
// Resolve an authored service reference or short slug to any matching pinned operation metadata.
function findPinnedService(serviceRef) {
  const exact = pinnedOperations.find((op) => op.service === serviceRef);
  // Prefer an exact serviceKey match before matching short slugs so similarly named services do not collide.
  if (exact) return exact;
  return pinnedOperations.find((op) => {
    const slug = op.service.slice(op.service.lastIndexOf("/") + 1);
    return slug === serviceRef;
  }) ?? null;
}
// Emit each pinned service once into the fallback services table and return its deterministic local ID.
function ensureFallbackService(services, svcByKey, pinned) {
  let svcLocalId = svcByKey.get(pinned.service);
  // Reuse the assigned local ID when another operation or lifecycle hook targets the same pinned service.
  if (!svcLocalId) {
    svcLocalId = "svc_" + (svcByKey.size + 1);
    svcByKey.set(pinned.service, svcLocalId);
    services.push({
      localId: svcLocalId,
      serviceKey: pinned.service,
      serviceId: pinned.serviceId,
      serviceVersionId: pinned.serviceVersionId,
      contractDigest: zeroDigest,
    });
  }
  return svcLocalId;
}
// Build Manifest v2 native entry records and populate deduplicated fallback service/operation tables.
function buildFallbackNativeEntries(services, operations, svcByKey = new Map()) {
  const opByPair = new Map();
  // Default to an empty map when the authored app declares no native entries.
  const nativeMap = appDef.nativeEntries || {};
  return Object.keys(nativeMap).map((entryId) => {
    const nat = nativeMap[entryId];
    const rec = {
      id: entryId,
      kind: "native",
      inputSchema: { type: "object" },
      outputSchema: { type: "object" },
      idempotency: appDef.idempotency,
      snapshot: false,
      directOperationIds: [],
      transitiveOperationIds: [],
      calledAppExports: [],
      approvedEntryCalls: [],
      sourceSpan: fallbackSourceSpan,
    };
    const pinned = findPinnedOp(nat.service, nat.operation);
    // Leave unpinned native entries unbound so downstream manifest validation surfaces the missing target explicitly.
    if (!pinned) return rec;
    const svcLocalId = ensureFallbackService(services, svcByKey, pinned);
    const pair = pinned.service + "\\u0000" + pinned.operation;
    let opId = opByPair.get(pair);
    // Deduplicate operations per NUL-delimited service/operation pair so multiple entries reuse one op ID.
    if (!opId) {
      opId = "op_" + (opByPair.size + 1);
      opByPair.set(pair, opId);
      operations.push({
        id: opId,
        serviceLocalId: svcLocalId,
        service: pinned.service,
        operation: pinned.operation,
        stableKey: pinned.service + ":" + pinned.operation,
        serviceId: pinned.serviceId,
        serviceVersionId: pinned.serviceVersionId,
        endpointId: pinned.endpointId,
        protocol: "http",
        contractDigest: zeroDigest,
      });
    }
    rec.nativeOperationId = opId;
    rec.directOperationIds = [opId];
    rec.transitiveOperationIds = [opId];
    return rec;
  });
}
// Register native metadata entries in runtimeEntries so QuickJS inspection verifies every
// manifest export target without binding executable JS handlers for native passthrough ops.
const nativeRuntimeSource = prebuiltManifest ? prebuiltManifest.entries : buildFallbackNativeEntries([], []);
for (const item of nativeRuntimeSource) {
  // Include only native entries carrying a bound operation ID matching executionappvm inspection rules.
  if (item && item.kind === "native" && typeof item.nativeOperationId === "string" && item.nativeOperationId.length > 0) {
    runtimeEntries[item.id] = {
      kind: "native",
      nativeOperationId: item.nativeOperationId,
    };
  }
}
// Pass-through schema adapters satisfy executionappvm/qjswasm inspect+invoke rules for hook entries.
const passThroughSchema = { parse: (v) => v };
const triggerEntriesMap = appDef.triggerEntries || {};
for (const entryId of Object.keys(triggerEntriesMap)) {
  const trg = triggerEntriesMap[entryId];
  // Register only valid trigger descriptors backed by a callable handler.
  if (!trg || trg.kind !== "trigger" || typeof trg.handler !== "function") continue;
  runtimeEntries[entryId] = {
    kind: "trigger",
    input: passThroughSchema,
    output: passThroughSchema,
    execute: async ({ input }) => withActiveHandler(() => trg.handler(input)),
  };
}
const lifecycleEntriesMap = appDef.lifecycleEntries || {};
for (const entryId of Object.keys(lifecycleEntriesMap)) {
  const lc = lifecycleEntriesMap[entryId];
  // Register only valid lifecycle descriptors backed by a callable handler.
  if (!lc || lc.kind !== "lifecycle" || typeof lc.handler !== "function") continue;
  const isConnect = lc.phase === "connect";
  runtimeEntries[entryId] = {
    kind: "lifecycle",
    input: passThroughSchema,
    output: passThroughSchema,
    // useConnect handlers receive an account view exposing reject(reason) for structured rejections.
    execute: isConnect
      ? async ({ input }) => withActiveHandler(() => {
          // Coerce non-object connect payloads to an empty object before attaching the reject helper.
          const base = input && typeof input === "object" && !Array.isArray(input) ? input : {};
          const account = { ...base, reject: (reason) => ({ rejected: true, reason: String(reason ?? "") }) };
          return lc.handler(account);
        })
      : async ({ input }) => withActiveHandler(() => lc.handler(input)),
  };
}
// Build Manifest v2 entries and bindings for trigger/lifecycle hooks in the no-manifest fallback path.
function buildFallbackHookArtifacts(services, svcByKey) {
  const hookEntries = [];
  const triggers = [];
  const lifecycle = [];
  for (const entryId of Object.keys(triggerEntriesMap)) {
    const trg = triggerEntriesMap[entryId];
    // Skip malformed or non-trigger descriptors so fallback manifest entries match runtime registration.
    if (!trg || trg.kind !== "trigger") continue;
    hookEntries.push({
      id: entryId,
      kind: "trigger",
      handlerId: entryId,
      inputSchema: { type: "object" },
      outputSchema: { type: "object" },
      idempotency: appDef.idempotency,
      directOperationIds: [],
      transitiveOperationIds: [],
      calledAppExports: [],
      approvedEntryCalls: [],
      sourceSpan: fallbackSourceSpan,
    });
    triggers.push({
      id: trg.id,
      kind: "event",
      sourceRef: trg.service,
      eventName: trg.eventName,
      handlerEntryId: entryId,
      operationIds: [],
    });
  }
  for (const entryId of Object.keys(lifecycleEntriesMap)) {
    const lc = lifecycleEntriesMap[entryId];
    // Skip malformed or non-lifecycle descriptors so fallback manifest entries match runtime registration.
    if (!lc || lc.kind !== "lifecycle") continue;
    let svcLocalId = svcByKey.get(lc.service);
    // Reuse an already-bound fallback service or materialize one from pinnedOperations.
    if (!svcLocalId) {
      const svcMatch = services.find((s) => s.serviceKey === lc.service || s.localId === lc.service);
      // Prefer an exact service entry already present before falling back to slug lookup in pinnedOperations.
      if (svcMatch) {
        svcLocalId = svcMatch.localId;
      } else {
        const pinnedSvc = findPinnedService(lc.service);
        // Fail loudly when a fallback lifecycle hook targets a service with no pinned operation metadata.
        if (!pinnedSvc) {
          throw new Error("Lifecycle hook references unpinned service: " + lc.service);
        }
        svcLocalId = ensureFallbackService(services, svcByKey, pinnedSvc);
      }
    }
    hookEntries.push({
      id: entryId,
      kind: "lifecycle",
      handlerId: entryId,
      inputSchema: { type: "object" },
      outputSchema: { type: "object" },
      idempotency: appDef.idempotency,
      directOperationIds: [],
      transitiveOperationIds: [],
      calledAppExports: [],
      approvedEntryCalls: [],
      sourceSpan: fallbackSourceSpan,
    });
    lifecycle.push({
      phase: lc.phase,
      serviceLocalId: svcLocalId,
      handlerEntryId: entryId,
      operationIds: [],
    });
  }
  return { hookEntries, triggers, lifecycle };
}
globalThis.FusedUnifiedApp = {
  name: appDef.name,
  version: appDef.version,
  entries: runtimeEntries,
  exports: appDef.exports,
  selectedOperations: pinnedOperations,
};
Object.defineProperty(globalThis, "FusedExecutionManifest", {
  configurable: true,
  enumerable: true,
  get() {
    // When a prebuilt manifest is embedded, refresh function entry schemas from live runtime definitions
    // so Zod refinements stay aligned with the bundle, and recompute the public contract digest to match.
    if (prebuiltManifest) {
      const entries = prebuiltManifest.entries.map((item) => {
        const rt = runtimeEntries[item.id];
        // Leave non-function (native, trigger, lifecycle) entries untouched because only function entries carry Zod schemas.
        return rt && rt.kind !== "native" && rt.kind !== "trigger" && rt.kind !== "lifecycle" && rt.input && rt.output
          ? { ...item, inputSchema: toPublicSchema(rt.input), outputSchema: toPublicSchema(rt.output) }
          : item;
      });
      return {
        ...prebuiltManifest,
        entries,
        delivery: {
          ...prebuiltManifest.delivery,
          publicContractDigest: computePublicContractDigest(prebuiltManifest.exports, entries),
        },
      };
    }
    const services = [];
    const operations = [];
    const svcByKey = new Map();
    const fnEntries = Object.keys(appDef.entries).map((entryId) => {
      const entry = appDef.entries[entryId];
      const rec = {
        id: entryId,
        kind: "function",
        handlerId: entryId,
        inputSchema: toPublicSchema(entry.input),
        outputSchema: toPublicSchema(entry.output),
        idempotency: entry.idempotency ?? appDef.idempotency,
        directOperationIds: [],
        transitiveOperationIds: [],
        calledAppExports: [],
        approvedEntryCalls: [],
        sourceSpan: fallbackSourceSpan,
      };
      if (entry.description !== undefined) rec.description = entry.description;
      if (entry.searchable && entry.searchable.length > 0) rec.searchable = [...entry.searchable];
      // Share recovery/snapshot emission rules with Pass 2 so fallback manifests stay aligned.
      applyEntryRecoveryFields(rec, entry);
      return rec;
    });
    const nativeEntries = buildFallbackNativeEntries(services, operations, svcByKey);
    const { hookEntries, triggers, lifecycle } = buildFallbackHookArtifacts(services, svcByKey);
    const entries = [...fnEntries, ...nativeEntries, ...hookEntries];
    const exportsObj = { ...appDef.exports };
    const delivery = {
      rest: true,
      publicContractDigest: explicitPublicContractDigest ?? computePublicContractDigest(exportsObj, entries),
    };
    if (appDef.delivery?.mcp) delivery.mcp = appDef.delivery.mcp;
    if (appDef.delivery?.sdk) delivery.sdk = appDef.delivery.sdk;
    return {
      schemaVersion: 2,
      app: {
        name: appDef.name,
        version: appDef.version,
        ...(appDef.team ? { ownerRef: appDef.team } : {}),
        sourceSetDigest: ${sourceDigest},
        compilerRevision: ${compilerRev},
      },
      services,
      operations,
      apps: [],
      entries,
      exports: exportsObj,
      triggers,
      lifecycle,
      delivery,
    };
  },
});
`;
}

const VIRTUAL_BUNDLE_PACKAGES: Readonly<Record<string, (idx: string, svc: string) => import("esbuild").OnResolveResult>> = {
  "@fused/unified-app": (idx) => ({ path: idx }),
  "@fused/services": (_idx, svc) => ({ path: svc }),
  "@fused/operations": () => ({ path: "@fused/operations", namespace: OPS_NS }),
};

// Resolve one module import originating from the synthetic entry or a virtual project file.
function resolveVirtualImport(
  args: import("esbuild").OnResolveArgs,
  normalizedFiles: Record<string, string>,
  runtimeIndex: string,
  runtimeServices: string,
): import("esbuild").OnResolveResult | undefined {
  // Synthetic entry and project files follow strict allowlisting and virtual resolution.
  const isEntry = args.importer === "fused-execution-entry.ts" || path.basename(args.importer) === "fused-execution-entry.ts";
  // Leave non-project transitive dependency resolution (e.g. inside Zod) to esbuild.
  if (!(args.namespace === PROJECT_NS || (args.namespace === "file" && isEntry))) return undefined;
  // Guard own-property lookup so prototype keys never resolve to virtual packages.
  const virtualPkg = Object.prototype.hasOwnProperty.call(VIRTUAL_BUNDLE_PACKAGES, args.path) ? VIRTUAL_BUNDLE_PACKAGES[args.path] : undefined;
  if (virtualPkg) return virtualPkg(runtimeIndex, runtimeServices);
  // Relative imports are constrained strictly to the normalized virtual project map.
  if (args.path.startsWith("./") || args.path.startsWith("../")) {
    return resolveProjectRelativeImport(args, normalizedFiles);
  }
  // Only pinned Zod modules remain eligible after Fused virtual modules.
  if (ALLOWED_PACKAGE_IMPORTS.has(args.path)) return undefined;
  return { errors: [{ text: `Unified App source cannot import ${args.path}` }] };
}

// Resolve a relative specifier strictly inside the normalized virtual project map.
function resolveProjectRelativeImport(
  args: import("esbuild").OnResolveArgs,
  normalizedFiles: Record<string, string>,
): import("esbuild").OnResolveResult {
  // Only relative imports from inside the virtual namespace carry a project-relative base path.
  const fromRel = args.namespace === PROJECT_NS && args.importer.startsWith(`${PROJECT_NS}/`)
    ? args.importer.slice(PROJECT_NS.length + 1)
    : "app.ts";
  const resolved = resolveRelativeProjectPath(args.path, fromRel, normalizedFiles);
  // Fail bundling when a relative specifier escapes or misses the virtual project map.
  if (!resolved) return { errors: [{ text: `Unified App source cannot import ${args.path}` }] };
  return { path: `${PROJECT_NS}/${resolved}`, namespace: PROJECT_NS };
}

// Create the virtual esbuild plugin serving all project files and generated @fused/operations bindings.
function createVirtualProjectPlugin(
  normalizedFiles: Record<string, string>,
  bindingSource: string,
  runtimeIndex: string,
  runtimeServices: string,
) {
  return {
    name: "fused-virtual-project",
    // Resolve project files strictly inside memory and map Fused packages to pinned modules.
    setup(builder: import("esbuild").PluginBuild) {
      builder.onResolve({ filter: /.*/ }, (args) =>
        resolveVirtualImport(args, normalizedFiles, runtimeIndex, runtimeServices));
      // Serve virtual project files straight from the normalized map without touching disk.
      builder.onLoad({ filter: /.*/, namespace: PROJECT_NS }, (args) => {
        const rel = args.path.startsWith(`${PROJECT_NS}/`) ? args.path.slice(PROJECT_NS.length + 1) : args.path;
        return { contents: normalizedFiles[rel], loader: "ts" };
      });
      // Serve generated @fused/operations runtime wrappers from memory.
      builder.onLoad({ filter: /.*/, namespace: OPS_NS }, () => ({
        contents: bindingSource,
        loader: "ts",
        resolveDir: path.resolve(__dirname, "../.."),
      }));
    },
  };
}

// Type-check and bundle a virtual multi-file v2 project deterministically across directories.
export async function buildVirtualExecutionBundle(spec: VirtualBundleSpec): Promise<ExecutionBundle> {
  validateSelections(spec.selectedOperations);
  const normalizedFiles = normalizeProjectFiles(spec.files);
  const entryRel = detectEntryFile(normalizedFiles, spec.entryFile);
  // Skip sandboxed typecheck only when the caller explicitly ran it in an earlier step.
  if (!spec.skipTypecheck) {
    validateVirtualExecutionSource({
      files: normalizedFiles,
      selectedOperations: spec.selectedOperations,
      selectedBridges: spec.selectedBridges,
      selectedAppExports: spec.selectedAppExports,
    });
  }
  const packageRoot = path.resolve(__dirname, "../..");
  const bindingSource = generateExecutionBindingsSource(
    spec.selectedOperations,
    spec.selectedBridges ?? [],
    spec.selectedAppExports ?? [],
  );
  const source = syntheticV2Entry(entryRel, spec);
  const result = await build({
    stdin: { contents: source, resolveDir: packageRoot, sourcefile: "fused-execution-entry.ts", loader: "ts" },
    bundle: true,
    write: false,
    format: "iife",
    platform: "neutral",
    target: "es2020",
    minify: true,
    treeShaking: true,
    sourcemap: "inline",
    sourcesContent: false,
    alias: {
      "@fused/unified-app": RUNTIME_INDEX_PATH,
      "@fused/services": RUNTIME_SERVICES_PATH,
      "zod/v4/core": path.join(path.dirname(require.resolve("zod/mini")), "../v4/core/index.js"),
      "zod/mini": path.join(path.dirname(require.resolve("zod/mini")), "index.js"),
      "zod": path.join(path.dirname(require.resolve("zod")), "index.js"),
    },
    plugins: [createVirtualProjectPlugin(normalizedFiles, bindingSource, RUNTIME_INDEX_PATH, RUNTIME_SERVICES_PATH)],
    logLevel: "silent",
    legalComments: "none",
  });
  // An immutable version owns exactly one executable JavaScript bundle.
  if (result.outputFiles.length !== 1) {
    throw new Error("Unified App bundler did not produce a single script");
  }
  const code = stableSourceMap(result.outputFiles[0].text, normalizedFiles);
  const bundleDigest = "sha256:" + createHash("sha256").update(code, "utf8").digest("hex");
  return { code, bundleDigest };
}

// Type-check and bundle a v2 Unified App from disk entryFile or an explicit virtual file map.
export async function buildExecutionBundle(spec: BundleSpec): Promise<ExecutionBundle> {
  // Reuse explicit virtual file maps directly; otherwise discover sibling modules from disk once.
  const { files, entryRel } = spec.files
    ? { files: spec.files, entryRel: spec.entryFile }
    : loadProjectFilesFromEntry(spec.entryFile);
  return buildVirtualExecutionBundle({
    ...spec,
    files,
    entryFile: entryRel,
  });
}

// Validate a Manifest v2 produced by a confined build worker before persistence.
export async function inspectExecutionBundle(code: string, evaluator: ManifestEvaluator): Promise<ManifestV2> {
  return validateManifestV2(await evaluator(code));
}

// Normalize source-map paths to stable logical IDs so identical source produces identical bytes across directories.
function stableSourceMap(code: string, normalizedFiles: Record<string, string>): string {
  const projectKeys = new Set(Object.keys(normalizedFiles));
  return code.replace(/(sourceMappingURL=data:application\/json;base64,)([^\s]+)/, (_match, prefix: string, encoded: string) => {
    const map = JSON.parse(Buffer.from(encoded, "base64").toString("utf8"));
    map.sources = map.sources.map((source: string, index: number) => {
      // Strip synthetic virtual namespace prefixes so source maps stay identical across hosts.
      if (source.startsWith(`${PROJECT_NS}:${PROJECT_NS}/`)) {
        return `fused-project/${source.slice(`${PROJECT_NS}:${PROJECT_NS}/`.length)}`;
      }
      if (source.startsWith(`${PROJECT_NS}/`)) {
        return `fused-project/${source.slice(PROJECT_NS.length + 1)}`;
      }
      // Keep direct project-relative keys under the canonical fused-project root.
      if (projectKeys.has(source)) return `fused-project/${source}`;
      return `fused-runtime/${index}/${path.basename(source)}`;
    });
    return prefix + Buffer.from(JSON.stringify(map)).toString("base64");
  });
}
