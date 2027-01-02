import fs from "node:fs";
import path from "node:path";
import { createHash } from "node:crypto";
import { build, type Plugin } from "esbuild";
import ts from "typescript";
import {
  analyzeCapabilityAppSource,
  CAPABILITY_ALLOWED_IMPORTS,
  validateCapabilityDirectives,
  type AnalyzedCapabilityApp,
} from "./ast-capability";
import {
  parseCapabilityManifest,
  type CapabilityAppManifest,
} from "./capability-app";

export interface CapabilityBundleSpec {
  readonly entryFile: string;
  /** Optional local generated catalog `.d.ts` files (e.g. `fused/generated/index.d.ts`) for static catalog typing. */
  readonly catalogTypeFiles?: readonly string[];
}

export interface CapabilityExecutionBundle {
  readonly code: string;
  readonly bundleDigest: string;
  readonly analysis: AnalyzedCapabilityApp;
}

export type CapabilityManifestEvaluator = (code: string) => Promise<unknown>;

interface ResolvedCatalogFiles {
  readonly files: readonly string[];
  readonly roots: readonly string[];
}

interface ModuleResolutionContext {
  readonly entryReal: string;
  readonly publicFile: string;
  readonly runtimeFile: string;
  readonly servicesStubPath: string;
  readonly catalogRoots: readonly string[];
  readonly options: ts.CompilerOptions;
  readonly host: ts.CompilerHost;
}

const VIRTUAL_ENTRY_SPECIFIER = "@fused/capability-entry";
const VIRTUAL_ENTRY_NAMESPACE = "fused-capability-entry";
const VIRTUAL_ENTRY_FILENAME = "capability-app.ts";
const VIRTUAL_SERVICES_STUB_PATH = ".fused-services-stub.d.ts";
const VIRTUAL_SERVICES_STUB_SOURCE = `
export type NativeOperationCallOptions = Record<string, unknown>;
export interface NativeOperationRef {}
export type ServicePolicy = unknown;
export interface ServiceRef {}
export type UseServiceOptions = Record<string, unknown>;
export interface UsePiiConfig {
  readonly fields?: Record<string, boolean>;
  readonly service?: string;
  readonly mcpOnly?: boolean;
  readonly onFailure?: "block" | "passthrough";
}
export interface AfterHookRef {
  readonly kind: "pii";
}
export declare function usePii(config: UsePiiConfig): AfterHookRef;
export declare function defineServiceSource(slug: string, options?: Record<string, unknown>): Record<string, unknown>;
`;

// Locate the minimal public authoring facade aliased for `@fused/unified-app` in authored capability code.
function capabilityPublicSourcePath(): string {
  return fs.realpathSync(path.resolve(__dirname, "../../src/capability-public.ts"));
}

// Locate the internal capability runtime used exclusively by the synthetic bundle wrapper.
function capabilityRuntimeSourcePath(): string {
  return fs.realpathSync(path.resolve(__dirname, "../../src/capability-app.ts"));
}

// Resolve a filesystem path to its canonical realpath when it exists so symlinks like `/var` match `/private/var`.
function canonicalPath(filePath: string): string {
  const resolved = path.resolve(filePath);
  // Existing files and directories normalize through realpath; virtual files stay resolved.
  if (fs.existsSync(resolved)) {
    return fs.realpathSync(resolved);
  }
  return resolved;
}

// Check whether a canonical file path resides inside one of the authorized catalog declaration directories.
function isInsideCatalogRoots(candidatePath: string, roots: readonly string[]): boolean {
  return roots.some((root) => candidatePath === root || candidatePath.startsWith(root + path.sep));
}

// Validate optional generated catalog declaration paths and collect their canonical root directories.
function resolveCatalogTypeFiles(catalogTypeFiles?: readonly string[]): ResolvedCatalogFiles {
  // Absent catalog declarations keep `FusedCatalog` empty while still strictly checking authored code.
  if (!catalogTypeFiles || catalogTypeFiles.length === 0) {
    return { files: [], roots: [] };
  }
  const files: string[] = [];
  const rootSet = new Set<string>();
  for (const file of catalogTypeFiles) {
    const absolute = path.resolve(file);
    // Only regular `.d.ts` declaration files may augment ambient catalog types; directories and scripts are rejected.
    if (!absolute.endsWith(".d.ts") || !fs.existsSync(absolute) || !fs.statSync(absolute).isFile()) {
      throw new Error(`Invalid capability catalog declaration file: ${path.basename(absolute)}`);
    }
    const real = fs.realpathSync(absolute);
    files.push(real);
    rootSet.add(path.dirname(real));
  }
  return { files, roots: [...rootSet] };
}

// Format a TypeScript diagnostic with source-relative coordinates without leaking host filesystem paths.
function formatCapabilityDiagnostic(diagnostic: ts.Diagnostic, entryReal: string): string {
  let location = "";
  // Attach relative filename and line/column when the diagnostic originates in a source file.
  if (diagnostic.file && diagnostic.start !== undefined) {
    const pos = diagnostic.file.getLineAndCharacterOfPosition(diagnostic.start);
    // Anonymize the authored entry path while keeping sibling `.d.ts` basenames readable.
    const label = canonicalPath(diagnostic.file.fileName) === entryReal ? VIRTUAL_ENTRY_FILENAME : path.basename(diagnostic.file.fileName);
    location = `${label}:${pos.line + 1}:${pos.character + 1} `;
  }
  return `${location}TS${diagnostic.code}: ${ts.flattenDiagnosticMessageText(diagnostic.messageText, " ")}`;
}

// Resolve an import originating inside a synced catalog `.d.ts` file under strict directory confinement.
function resolveCatalogDeclarationImport(
  name: string,
  containingReal: string,
  ctx: ModuleResolutionContext,
): ts.ResolvedModuleFull | undefined {
  // Map `@fused/runtime` and `@fused/unified-app` onto the public facade declaring `FusedCatalog`.
  if (name === "@fused/runtime" || name === "@fused/unified-app") {
    return { resolvedFileName: ctx.publicFile, extension: ts.Extension.Ts };
  }
  // Stub `@fused/services` types referenced by synced service `.d.ts` files when compiling standalone.
  if (name === "@fused/services") {
    return { resolvedFileName: ctx.servicesStubPath, extension: ts.Extension.Dts };
  }
  // Allow only relative `.d.ts` imports staying strictly within the supplied catalog directory roots.
  if (name.startsWith("./") || name.startsWith("../")) {
    const resolved = ts.resolveModuleName(name, containingReal, ctx.options, ctx.host).resolvedModule;
    // Verify the resolved target is a `.d.ts` file inside an authorized catalog root.
    if (
      resolved &&
      resolved.resolvedFileName.endsWith(".d.ts") &&
      isInsideCatalogRoots(canonicalPath(resolved.resolvedFileName), ctx.catalogRoots)
    ) {
      return resolved;
    }
  }
  throw new Error(`Catalog declaration cannot import ${name}`);
}

// Resolve module imports strictly for authored capability code, catalog `.d.ts` files, and pinned runtime modules.
function resolveCapabilityModule(
  name: string,
  containing: string,
  ctx: ModuleResolutionContext,
): ts.ResolvedModuleFull | undefined {
  const containingReal = canonicalPath(containing);
  // Authored capability code may only import the minimal public facade and pinned Zod packages.
  if (containingReal === ctx.entryReal) {
    // Reject all non-allowlisted imports before TypeScript can read host files.
    if (!CAPABILITY_ALLOWED_IMPORTS.has(name)) {
      throw new Error(`Capability App source cannot import ${name}`);
    }
    // Pin `@fused/unified-app` to the public authoring facade so internal helpers are inaccessible.
    if (name === "@fused/unified-app") {
      return { resolvedFileName: ctx.publicFile, extension: ts.Extension.Ts };
    }
    return ts.resolveModuleName(name, ctx.runtimeFile, ctx.options, ctx.host).resolvedModule;
  }
  // Confine catalog `.d.ts` imports strictly to Fused modules and relative `.d.ts` files inside catalog roots.
  if (isInsideCatalogRoots(containingReal, ctx.catalogRoots)) {
    return resolveCatalogDeclarationImport(name, containingReal, ctx);
  }
  return ts.resolveModuleName(name, containingReal, ctx.options, ctx.host).resolvedModule;
}

// Construct a confined TypeScript CompilerHost that never loads ambient host globals or arbitrary modules.
function createCapabilityTypecheckHost(
  entryReal: string,
  entrySourceText: string,
  publicFile: string,
  runtimeFile: string,
  servicesStubPath: string,
  catalogRoots: readonly string[],
  options: ts.CompilerOptions,
): ts.CompilerHost {
  const host = ts.createCompilerHost(options);
  const readSource = host.getSourceFile.bind(host);
  const ctx: ModuleResolutionContext = {
    entryReal,
    publicFile,
    runtimeFile,
    servicesStubPath,
    catalogRoots,
    options,
    host,
  };
  // Serve the minimal `@fused/services` stub, exact entry snapshot, and directive-checked catalog `.d.ts` files.
  host.getSourceFile = (file, language, onError, fresh) => {
    // Provide the virtual `@fused/services` declaration stub when synced catalog types reference it.
    if (file === servicesStubPath) {
      return ts.createSourceFile(file, VIRTUAL_SERVICES_STUB_SOURCE, ts.ScriptTarget.ES2022, true);
    }
    // Reuse the canonical entry snapshot so typecheck cannot diverge from AST analysis via TOCTOU.
    if (canonicalPath(file) === entryReal) {
      return ts.createSourceFile(file, entrySourceText, ts.ScriptTarget.ES2022, true);
    }
    const sourceFile = readSource(file, language, onError, fresh);
    // Reject triple-slash directives inside root or transitive catalog `.d.ts` files so they cannot escape confinement.
    if (sourceFile && isInsideCatalogRoots(canonicalPath(file), catalogRoots)) {
      validateCapabilityDirectives(sourceFile);
    }
    return sourceFile;
  };
  // Route every module lookup through the strict capability allowlist and catalog confinement rules.
  host.resolveModuleNames = (names, containing) =>
    names.map((name) => resolveCapabilityModule(name, containing, ctx));
  return host;
}

// Run strict TypeScript validation against a Capability App entry and optional synced catalog `.d.ts` files.
export function validateCapabilityTypecheck(
  entryFile: string,
  catalogTypeFiles?: readonly string[],
  entrySourceText?: string,
): void {
  const resolvedPath = path.resolve(entryFile);
  // Fail before realpath or directive checks when the entry file is missing.
  if (!fs.existsSync(resolvedPath) || !fs.statSync(resolvedPath).isFile()) {
    throw new Error(`Capability App source file not found: ${path.basename(resolvedPath)}`);
  }
  const entryReal = fs.realpathSync(resolvedPath);
  const sourceText = entrySourceText ?? fs.readFileSync(entryReal, "utf8");
  // Reject triple-slash directives even when validateCapabilityTypecheck is called directly.
  validateCapabilityDirectives(ts.createSourceFile(entryReal, sourceText, ts.ScriptTarget.ES2022, true));
  const publicFile = capabilityPublicSourcePath();
  const runtimeFile = capabilityRuntimeSourcePath();
  const catalog = resolveCatalogTypeFiles(catalogTypeFiles);
  const servicesStubPath = path.join(path.dirname(entryReal), VIRTUAL_SERVICES_STUB_PATH);
  const options: ts.CompilerOptions = {
    noEmit: true,
    strict: true,
    skipLibCheck: true,
    types: [],
    lib: ["lib.es2022.d.ts"],
    target: ts.ScriptTarget.ES2022,
    module: ts.ModuleKind.ESNext,
    moduleResolution: ts.ModuleResolutionKind.Bundler,
  };
  const host = createCapabilityTypecheckHost(entryReal, sourceText, publicFile, runtimeFile, servicesStubPath, catalog.roots, options);
  const program = ts.createProgram([entryReal, ...catalog.files], options, host);
  const diagnostics = ts.getPreEmitDiagnostics(program);
  // Any static type error must abort compilation before an immutable bundle is emitted.
  if (diagnostics.length > 0) {
    const rendered = diagnostics.slice(0, 8).map((diag) => formatCapabilityDiagnostic(diag, entryReal)).join("\n");
    throw new Error(`TypeScript validation failed:\n${rendered}`);
  }
}

// Extract the plain `{ [entryName]: operations[] }` mapping sealed into the bundle wrapper.
function buildEntryOperationsMap(analysis: AnalyzedCapabilityApp): Record<string, readonly string[]> {
  const map: Record<string, readonly string[]> = {};
  for (const [entryName, entry] of Object.entries(analysis.entries)) {
    map[entryName] = entry.operations;
  }
  return map;
}

// Generate the synthetic QuickJS entry module attaching `FusedCapabilityApp` and lazy `FusedExecutionManifest`.
function renderCapabilityEntryWrapper(
  runtimeFile: string,
  analysis: AnalyzedCapabilityApp,
): string {
  const operationsJson = JSON.stringify(buildEntryOperationsMap(analysis));
  // Omit the 5th ownerTeam argument when undefined so bundles without ownerTeam stay byte-for-byte identical.
  const ownerTeamArg = analysis.ownerTeam !== undefined ? `, ${JSON.stringify(analysis.ownerTeam)}` : "";
  return `
import authored from ${JSON.stringify(VIRTUAL_ENTRY_SPECIFIER)};
import { assertCapabilityApp, invokeCapabilityEntry, toCapabilityManifest } from ${JSON.stringify(runtimeFile)};
const capabilityApp = assertCapabilityApp(authored, ${JSON.stringify(analysis.name)}, ${JSON.stringify(analysis.version)}, ${operationsJson}${ownerTeamArg});
const entryOperations = ${operationsJson};
globalThis.FusedCapabilityApp = Object.freeze({
  kind: "capability_app",
  name: capabilityApp.name,
  version: capabilityApp.version,
  entryNames: Object.freeze(Object.keys(capabilityApp.entries)),
  // Validate input/output through entry Zod schemas and inject a host-backed flat-catalog client.
  invoke: (entryName, inputJson) => invokeCapabilityEntry(capabilityApp, entryName, inputJson),
});
// Construct JSON Schemas lazily so hot-path executions skip schema export while inspection reads FusedExecutionManifest.
Object.defineProperty(globalThis, "FusedExecutionManifest", {
  configurable: true,
  enumerable: true,
  get() {
    return toCapabilityManifest(capabilityApp, entryOperations);
  },
});
`;
}

// Normalize inline source-map paths so equivalent source yields one deterministic SHA-256 bundle digest.
function stableCapabilitySourceMap(code: string): string {
  const virtualSource = `${VIRTUAL_ENTRY_NAMESPACE}:${VIRTUAL_ENTRY_FILENAME}`;
  return code.replace(/(sourceMappingURL=data:application\/json;base64,)([^\s]+)/, (_match, prefix: string, encoded: string) => {
    const map = JSON.parse(Buffer.from(encoded, "base64").toString("utf8")) as { sources: string[] };
    map.sources = map.sources.map((source: string, index: number) =>
      // Preserve one canonical authored filename while anonymizing runtime package paths.
      source === virtualSource ? VIRTUAL_ENTRY_FILENAME : `fused-runtime/${index}/${path.basename(source)}`,
    );
    return prefix + Buffer.from(JSON.stringify(map)).toString("base64");
  });
}

// Build an esbuild virtual-entry and import-allowlist plugin restricting authored code to pinned modules.
function createCapabilityImportPlugin(sourceText: string, resolveDir: string): Plugin {
  return {
    name: "fused-capability-imports",
    // Load the pre-analyzed source under a canonical virtual filename so digests never depend on host paths.
    setup(builder) {
      builder.onResolve({ filter: /^@fused\/capability-entry$/ }, () => ({
        path: VIRTUAL_ENTRY_FILENAME,
        namespace: VIRTUAL_ENTRY_NAMESPACE,
      }));
      builder.onResolve({ filter: /.*/, namespace: VIRTUAL_ENTRY_NAMESPACE }, (args) => {
        // Reject any arbitrary package or local path import from authored capability code.
        if (!CAPABILITY_ALLOWED_IMPORTS.has(args.path)) {
          return { errors: [{ text: `Capability App source cannot import ${args.path}` }] };
        }
        return undefined;
      });
      builder.onLoad({ filter: /.*/, namespace: VIRTUAL_ENTRY_NAMESPACE }, () => ({
        contents: sourceText,
        loader: "ts",
        resolveDir,
      }));
    },
  };
}

// Statically analyze, type-check, and bundle a Fused v1 Capability App into a deterministic QuickJS IIFE.
export async function buildCapabilityBundle(spec: CapabilityBundleSpec): Promise<CapabilityExecutionBundle> {
  const entryFile = path.resolve(spec.entryFile);
  // Fail before reading or AST checks if the entry source does not exist or is not a file.
  if (!fs.existsSync(entryFile) || !fs.statSync(entryFile).isFile()) {
    throw new Error(`Capability App source file not found: ${path.basename(entryFile)}`);
  }
  const entryReal = fs.realpathSync(entryFile);
  // Read source once so AST analysis, typecheck, and bundling operate on the exact same bytes.
  const sourceText = fs.readFileSync(entryReal, "utf8");
  const analysis = analyzeCapabilityAppSource(sourceText, entryReal);
  validateCapabilityTypecheck(entryReal, spec.catalogTypeFiles, sourceText);
  const publicFile = capabilityPublicSourcePath();
  const runtimeFile = capabilityRuntimeSourcePath();
  const wrapperSource = renderCapabilityEntryWrapper(runtimeFile, analysis);
  const result = await build({
    stdin: { contents: wrapperSource, resolveDir: path.dirname(entryReal), sourcefile: "fused-capability-entry.ts", loader: "ts" },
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
      // Alias `@fused/unified-app` strictly to the public facade exposing only `app`, `useFunction`, and `usePii`.
      "@fused/unified-app": publicFile,
      "zod/v4/core": path.join(path.dirname(require.resolve("zod/mini")), "../v4/core/index.js"),
      "zod/mini": path.join(path.dirname(require.resolve("zod/mini")), "index.js"),
      "zod": path.join(path.dirname(require.resolve("zod")), "index.js"),
    },
    plugins: [createCapabilityImportPlugin(sourceText, path.dirname(entryReal))],
    logLevel: "silent",
    legalComments: "none",
  });
  // An immutable capability version must emit exactly one executable JavaScript artifact.
  if (result.outputFiles.length !== 1) {
    throw new Error("Capability App bundler did not produce a single script");
  }
  const code = stableCapabilitySourceMap(result.outputFiles[0].text);
  const bundleDigest = "sha256:" + createHash("sha256").update(code, "utf8").digest("hex");
  return Object.freeze({ code, bundleDigest, analysis });
}

// Delegate top-level manifest evaluation to an isolated worker and validate the v1 capability manifest.
export async function inspectCapabilityBundle(
  code: string,
  evaluator: CapabilityManifestEvaluator,
): Promise<CapabilityAppManifest> {
  return parseCapabilityManifest(await evaluator(code));
}
