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
  const sourceDigest = JSON.stringify(spec.sourceSetDigest ?? "sha256:0000000000000000000000000000000000000000000000000000000000000000");
  const compilerRev = JSON.stringify(spec.compilerRevision ?? DEFAULT_COMPILER_REVISION);
  return `
import authored from ${JSON.stringify(`./${entryRel}`)};
import { toPublicSchema, executeWithSnapshot } from "@fused/unified-app";
const appDef = authored;
if (!appDef || appDef.kind !== "app" || !appDef.entries || !appDef.exports) {
  throw new Error("Missing default v2 app() export");
}
const runtimeEntries = Object.create(null);
for (const entryId of Object.keys(appDef.entries)) {
  const entry = appDef.entries[entryId];
  runtimeEntries[entryId] = {
    input: entry.input,
    output: entry.output,
    snapshot: entry.snapshot,
    recovery: entry.recovery,
    idempotency: entry.idempotency ?? appDef.idempotency,
    searchable: entry.searchable,
    execute: ({ input }) => executeWithSnapshot(entry, input),
  };
}
const pinnedOperations = ${opsJson};
const prebuiltManifest = ${embeddedManifest};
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
    if (prebuiltManifest) {
      return {
        ...prebuiltManifest,
        entries: prebuiltManifest.entries.map((item) => {
          const rt = runtimeEntries[item.id];
          return rt ? { ...item, inputSchema: toPublicSchema(rt.input), outputSchema: toPublicSchema(rt.output) } : item;
        }),
      };
    }
    const entries = Object.keys(appDef.entries).map((entryId) => {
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
        sourceSpan: { file: ${JSON.stringify(entryRel)}, line: 1, column: 1 },
      };
      if (entry.description !== undefined) rec.description = entry.description;
      if (entry.searchable && entry.searchable.length > 0) rec.searchable = [...entry.searchable];
      if (entry.snapshot) rec.snapshot = true;
      if (entry.recovery) rec.recovery = entry.recovery;
      return rec;
    });
    const delivery = { rest: true, publicContractDigest: ${sourceDigest} };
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
      services: [],
      operations: [],
      apps: [],
      entries,
      exports: { ...appDef.exports },
      triggers: [],
      lifecycle: [],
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
