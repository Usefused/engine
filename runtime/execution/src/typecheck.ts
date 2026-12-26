import ts from "typescript";
import type { SelectedBridge } from "./bridge-bindings";
import type { SelectedOperation } from "./bundle";
import { generateExecutionBindingsDeclaration, type SelectedAppExport } from "./bindings";
import { verifyOperationCalls } from "./verify-operations";
import {
  ALLOWED_PACKAGE_IMPORTS,
  RUNTIME_INDEX_PATH,
  RUNTIME_SERVICES_PATH,
  exportsRetiredFusedConfig,
  hasReferenceDirective,
  normalizeProjectFiles,
  resolveRelativeProjectPath,
  toLogicalPath,
  toVirtualPath,
  VIRTUAL_ROOT,
  type ProjectFiles,
} from "./virtual_fs";

export interface VirtualTypecheckSpec {
  files: ProjectFiles;
  selectedOperations: readonly SelectedOperation[];
  selectedBridges?: readonly SelectedBridge[];
  selectedAppExports?: readonly SelectedAppExport[];
}

// Reject retired v1 metadata and triple-slash reference directives in every project file.
function validateFileDirectives(relPath: string, sourceText: string): void {
  const parsed = ts.createSourceFile(relPath, sourceText, ts.ScriptTarget.ES2022, true);
  // Triple-slash references bypass module resolution, so import allowlisting alone is insufficient.
  if (hasReferenceDirective(parsed)) {
    throw new Error(`${relPath}: Unified App source cannot use TypeScript reference directives`);
  }
  for (const statement of parsed.statements) {
    // Retired v1 metadata declarations must fail clearly before bundling or evaluation.
    if (exportsRetiredFusedConfig(statement)) {
      throw new Error("fusedConfig is no longer supported. Migrate to v2 app(name, { version }, setup).");
    }
  }
}

// Resolve virtual project files, pinned Fused packages, and Zod without reading tenant disk paths.
function createVirtualTypecheckHost(
  normalizedFiles: Record<string, string>,
  declarationsPath: string,
  operationsDts: string,
  options: ts.CompilerOptions,
): ts.CompilerHost {
  const baseHost = ts.createCompilerHost(options);
  const readBase = baseHost.getSourceFile.bind(baseHost);
  const virtualMap = new Map<string, string>();
  for (const [rel, content] of Object.entries(normalizedFiles)) {
    virtualMap.set(toVirtualPath(rel), content);
  }
  // Serve project files and generated @fused/operations declarations strictly from memory.
  baseHost.getSourceFile = (file, language, onError, fresh) => {
    // Generated operation bindings exist only in memory for this compilation.
    if (file === declarationsPath) return ts.createSourceFile(file, operationsDts, ts.ScriptTarget.ES2022, true);
    const virtual = virtualMap.get(file);
    // Project files shadow any host path sharing the virtual prefix.
    if (virtual !== undefined) return ts.createSourceFile(file, virtual, language, true);
    return readBase(file, language, onError, fresh);
  };
  const baseExists = baseHost.fileExists.bind(baseHost);
  // Advertise virtual declarations and project sources alongside stdlib files.
  baseHost.fileExists = (file) => file === declarationsPath || virtualMap.has(file) || baseExists(file);
  const baseRead = baseHost.readFile.bind(baseHost);
  // Read generated declarations and project sources straight from memory before falling back.
  baseHost.readFile = (file) => file === declarationsPath ? operationsDts : (virtualMap.get(file) ?? baseRead(file));
  // Route module resolution through our strict allowlist and virtual file resolver.
  baseHost.resolveModuleNames = (names, containing) =>
    names.map((name) => resolveTypecheckModule(name, containing, normalizedFiles, declarationsPath, options, baseHost));
  return baseHost;
}

const VIRTUAL_PACKAGE_MAP: Readonly<Record<string, ts.Extension>> = {
  "@fused/unified-app": ts.Extension.Ts,
  "@fused/services": ts.Extension.Ts,
  "@fused/operations": ts.Extension.Dts,
};

// Map one import specifier to a pinned package, virtual declaration, or sibling project file.
function resolveTypecheckModule(
  name: string,
  containing: string,
  normalizedFiles: Record<string, string>,
  declarationsPath: string,
  options: ts.CompilerOptions,
  host: ts.CompilerHost,
): ts.ResolvedModuleFull | undefined {
  const pkgFiles: Record<string, string> = {
    "@fused/unified-app": RUNTIME_INDEX_PATH,
    "@fused/services": RUNTIME_SERVICES_PATH,
    "@fused/operations": declarationsPath,
  };
  // Guard own-property lookup so prototype keys never match a pinned virtual package.
  if (Object.prototype.hasOwnProperty.call(pkgFiles, name)) {
    return { resolvedFileName: pkgFiles[name], extension: VIRTUAL_PACKAGE_MAP[name], isExternalLibraryImport: true };
  }
  const inProject = containing.startsWith(`${VIRTUAL_ROOT}/`);
  // Non-project modules (e.g. Zod internals) resolve via standard TypeScript resolution.
  if (!inProject) return ts.resolveModuleName(name, containing, options, host).resolvedModule;
  // Relative imports inside authored code must stay strictly within the virtual file map.
  if (name.startsWith("./") || name.startsWith("../")) {
    const rel = resolveRelativeProjectPath(name, toLogicalPath(containing), normalizedFiles);
    if (!rel) throw new Error(`Unified App source cannot import ${name}`);
    return { resolvedFileName: toVirtualPath(rel), extension: ts.Extension.Ts, isExternalLibraryImport: false };
  }
  // Reject any external package outside the pinned Fused/Zod allowlist.
  if (!ALLOWED_PACKAGE_IMPORTS.has(name)) throw new Error(`Unified App source cannot import ${name}`);
  return ts.resolveModuleName(name, RUNTIME_INDEX_PATH, options, host).resolvedModule;
}

// Report bounded, logical-path diagnostics without exposing compiler filesystem paths.
function diagnosticText(diagnostic: ts.Diagnostic): string {
  let location = "";
  // Include 1-based logical coordinates only when TypeScript anchors the diagnostic to a file span.
  if (diagnostic.file && diagnostic.start !== undefined) {
    const position = diagnostic.file.getLineAndCharacterOfPosition(diagnostic.start);
    location = `${toLogicalPath(diagnostic.file.fileName)}:${position.line + 1}:${position.character + 1} `;
  }
  return `${location}TS${diagnostic.code}: ${ts.flattenDiagnosticMessageText(diagnostic.messageText, " ")}`;
}

// Type-check a multi-file virtual v2 project using sandboxed lib.es2022 and zero Node globals.
export function validateVirtualExecutionSource(spec: VirtualTypecheckSpec): void {
  const normalizedFiles = normalizeProjectFiles(spec.files);
  const projectPaths: string[] = [];
  for (const [rel, content] of Object.entries(normalizedFiles)) {
    validateFileDirectives(rel, content);
    projectPaths.push(toVirtualPath(rel));
  }
  const declarationsPath = `${VIRTUAL_ROOT}/.fused-operation-types.d.ts`;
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
  const dts = generateExecutionBindingsDeclaration(spec.selectedOperations, spec.selectedBridges ?? [], spec.selectedAppExports ?? []);
  const host = createVirtualTypecheckHost(normalizedFiles, declarationsPath, dts, options);
  const program = ts.createProgram([...projectPaths, declarationsPath], options, host);
  const diagnostics = ts.getPreEmitDiagnostics(program);
  // Cap emitted compiler errors so malformed projects produce readable feedback.
  if (diagnostics.length) {
    throw new Error(`TypeScript validation failed:\n${diagnostics.slice(0, 8).map(diagnosticText).join("\n")}`);
  }
  verifyOperationCalls(program, projectPaths, spec.selectedOperations);
}
