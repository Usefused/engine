import { createHash } from "node:crypto";
import path from "node:path";
import ts from "typescript";
import { compareUtf8 } from "./aliases";

export interface SourceSpan {
  file: string;
  line: number;
  column: number;
}

export interface CompilerDiagnostic {
  code: string;
  severity: "error" | "warning";
  message: string;
  span: SourceSpan;
}

export type ProjectFiles = Readonly<Record<string, string>>;

export const ALLOWED_PACKAGE_IMPORTS = new Set([
  "@fused/unified-app",
  "@fused/services",
  "@fused/operations",
  "zod",
  "zod/mini",
]);

export const VIRTUAL_ROOT = "/__fused_project__";
export const DEFAULT_COMPILER_REVISION = "fused-compiler-v2.0.0";
export const RUNTIME_INDEX_PATH = path.resolve(__dirname, "../../src/index.ts");
export const RUNTIME_SERVICES_PATH = path.resolve(__dirname, "../../src/services.ts");
const VIRTUAL_LIB_FILE = "/__fused_lib__/lib.es2022.d.ts";
const VIRTUAL_STUB_PREFIX = "/__fused_pkg__/";

// Normalize a project-relative path to clean POSIX form without leading slashes or traversal segments.
export function normalizeProjectPath(raw: string): string {
  const slashes = raw.replace(/\\/g, "/").replace(/^\/+/, "");
  const parts: string[] = [];
  for (const part of slashes.split("/")) {
    // Skip redundant empty and current-directory segments.
    if (!part || part === ".") continue;
    // Resolve parent-directory segments within the virtual project root while rejecting root escapes.
    if (part === "..") {
      // Disallow climbing above the synthetic project root directory.
      if (parts.length === 0) throw new Error(`Project path cannot escape root: ${raw}`);
      parts.pop();
      continue;
    }
    parts.push(part);
  }
  // Empty normalized paths cannot identify a source file.
  if (parts.length === 0) throw new Error(`Invalid empty project path: ${raw}`);
  return parts.join("/");
}

// Convert a virtual compiler file path back to its stable project-relative POSIX path.
export function toLogicalPath(fileName: string): string {
  // Strip the synthetic virtual root prefix when present.
  if (fileName.startsWith(`${VIRTUAL_ROOT}/`)) {
    return fileName.slice(VIRTUAL_ROOT.length + 1);
  }
  return fileName.replace(/\\/g, "/");
}

// Convert a normalized project-relative path to its virtual compiler path.
export function toVirtualPath(relPath: string): string {
  return `${VIRTUAL_ROOT}/${normalizeProjectPath(relPath)}`;
}

// Compute a deterministic POSIX directory name for a normalized relative path.
function dirnamePosix(relPath: string): string {
  const idx = relPath.lastIndexOf("/");
  return idx < 0 ? "" : relPath.slice(0, idx);
}

// Resolve a relative module specifier against the normalized containing file inside the virtual file map.
export function resolveRelativeProjectPath(
  specifier: string,
  containingRelPath: string,
  files: ProjectFiles,
): string | null {
  const baseDir = dirnamePosix(containingRelPath);
  const raw = baseDir ? `${baseDir}/${specifier}` : specifier;
  let normalized: string;
  try {
    normalized = normalizeProjectPath(raw);
  } catch {
    return null;
  }
  const candidates = [
    normalized,
    `${normalized}.ts`,
    `${normalized}.mts`,
    `${normalized}.tsx`,
    `${normalized}/index.ts`,
  ];
  for (const candidate of candidates) {
    // Match only files explicitly present in the virtual project map.
    if (Object.prototype.hasOwnProperty.call(files, candidate)) return candidate;
  }
  return null;
}

// Normalize every project file key to clean POSIX paths with deterministic ordering.
export function normalizeProjectFiles(rawFiles: ProjectFiles): Record<string, string> {
  const out: Record<string, string> = Object.create(null);
  const keys = Object.keys(rawFiles).sort(compareUtf8);
  for (const key of keys) {
    const normalized = normalizeProjectPath(key);
    // Reject colliding keys such as "./app.ts" and "app.ts" that normalize identically.
    if (Object.prototype.hasOwnProperty.call(out, normalized)) {
      throw new Error(`Duplicate normalized project file path: ${normalized}`);
    }
    out[normalized] = rawFiles[key];
  }
  return out;
}

// Compute a deterministic SHA-256 digest over all normalized project files and contents.
export function computeSourceSetDigest(files: ProjectFiles): string {
  const hash = createHash("sha256");
  const keys = Object.keys(files).sort(compareUtf8);
  for (const key of keys) {
    const content = files[key];
    // Length-prefix using UTF-8 byte lengths (matching Go's len) so multi-byte boundaries never collide.
    const keyBytes = Buffer.byteLength(key, "utf8");
    const contentBytes = Buffer.byteLength(content, "utf8");
    hash.update(`${keyBytes}:${key}\n${contentBytes}:${content}\n`, "utf8");
  }
  return `sha256:${hash.digest("hex")}`;
}

// Return a 1-based SourceSpan using logical project-relative file coordinates.
export function spanOf(source: ts.SourceFile, node: ts.Node): SourceSpan {
  const pos = source.getLineAndCharacterOfPosition(node.getStart(source));
  return {
    file: toLogicalPath(source.fileName),
    line: pos.line + 1,
    column: pos.character + 1,
  };
}

// Construct a CompilerDiagnostic tied to a concrete AST node span.
export function diagAt(
  source: ts.SourceFile,
  node: ts.Node,
  code: string,
  message: string,
  severity: "error" | "warning" = "error",
): CompilerDiagnostic {
  return { code, severity, message, span: spanOf(source, node) };
}

// Choose the canonical entry file from a normalized virtual project map.
export function detectEntryFile(files: ProjectFiles, explicit?: string): string {
  // Prefer an explicit entry path when provided by the caller.
  if (explicit !== undefined) {
    const normalized = normalizeProjectPath(explicit);
    // Explicit entry files must exist inside the supplied virtual file set.
    if (!Object.prototype.hasOwnProperty.call(files, normalized)) {
      throw new Error(`Entry file "${normalized}" not found in project files`);
    }
    return normalized;
  }
  const defaults = ["app.ts", "service.ts", "src/app.ts", "src/service.ts", "index.ts", "src/index.ts"];
  for (const candidate of defaults) {
    // Select the first standard entry convention present in the project.
    if (Object.prototype.hasOwnProperty.call(files, candidate)) return candidate;
  }
  const keys = Object.keys(files).sort(compareUtf8);
  // Fall back to the first sorted file only when a single-file project is passed.
  if (keys.length === 1) return keys[0];
  throw new Error("Could not determine project entryFile; specify entryFile explicitly");
}

// Evaluate only pure static TypeScript literal expressions without executing author code.
export function evalStaticValue(node: ts.Expression): { ok: true; value: unknown } | { ok: false } {
  const unwrapped = unwrapExpression(node);
  // String, numeric, boolean, and null literals evaluate directly.
  if (ts.isStringLiteral(unwrapped) || ts.isNoSubstitutionTemplateLiteral(unwrapped)) {
    return { ok: true, value: unwrapped.text };
  }
  // Numeric, boolean, and null keywords map directly to JSON primitive values.
  if (ts.isNumericLiteral(unwrapped)) return { ok: true, value: Number(unwrapped.text) };
  if (unwrapped.kind === ts.SyntaxKind.TrueKeyword) return { ok: true, value: true };
  if (unwrapped.kind === ts.SyntaxKind.FalseKeyword) return { ok: true, value: false };
  if (unwrapped.kind === ts.SyntaxKind.NullKeyword) return { ok: true, value: null };
  return evalStaticComposite(unwrapped);
}

// Strip transparent TypeScript type assertions and parentheses to inspect underlying literals.
export function unwrapExpression(node: ts.Expression): ts.Expression {
  let current = node;
  while (
    ts.isParenthesizedExpression(current) ||
    ts.isAsExpression(current) ||
    ts.isSatisfiesExpression(current) ||
    ts.isTypeAssertionExpression(current) ||
    ts.isNonNullExpression(current)
  ) {
    current = current.expression;
  }
  return current;
}

// Evaluate unary numeric literals, arrays, and plain object literals statically.
function evalStaticComposite(node: ts.Expression): { ok: true; value: unknown } | { ok: false } {
  // Handle negative numeric literals such as -1 or -5.
  if (ts.isPrefixUnaryExpression(node) && node.operator === ts.SyntaxKind.MinusToken && ts.isNumericLiteral(node.operand)) {
    return { ok: true, value: -Number(node.operand.text) };
  }
  // Arrays succeed only when every element is itself a static literal (no spreads).
  if (ts.isArrayLiteralExpression(node)) {
    const items: unknown[] = [];
    for (const el of node.elements) {
      const res = evalStaticValue(el);
      // Bail out on the first dynamic element so partial arrays never masquerade as static literals.
      if (!res.ok) return res;
      items.push(res.value);
    }
    return { ok: true, value: items };
  }
  // Object literals succeed only when every property has a static key and static value.
  if (ts.isObjectLiteralExpression(node)) return evalStaticObject(node);
  return { ok: false };
}

// Evaluate a plain object literal with zero spreads or dynamic computed keys.
function evalStaticObject(node: ts.ObjectLiteralExpression): { ok: true; value: Record<string, unknown> } | { ok: false } {
  const out: Record<string, unknown> = Object.create(null);
  for (const prop of node.properties) {
    // Reject spreads, getters, methods, and shorthands so extracted config stays purely literal.
    if (!ts.isPropertyAssignment(prop)) return { ok: false };
    const key = staticPropertyName(prop.name);
    // Computed keys cannot be resolved without executing author code.
    if (key === null) return { ok: false };
    const val = evalStaticValue(prop.initializer);
    // Any dynamic value rejects the entire object literal so config stays deterministic.
    if (!val.ok) return { ok: false };
    out[key] = val.value;
  }
  return { ok: true, value: out };
}

// Extract a static property name string from an identifier, string literal, or numeric literal key.
export function staticPropertyName(name: ts.PropertyName): string | null {
  // Identifier keys represent ordinary unquoted object property names.
  if (ts.isIdentifier(name)) return name.text;
  // String and plain template literal keys represent quoted static property names.
  if (ts.isStringLiteral(name) || ts.isNoSubstitutionTemplateLiteral(name)) return name.text;
  // Numeric literal keys serialize identically to their source token text for simple indices.
  if (ts.isNumericLiteral(name)) return name.text;
  return null;
}

// Find a named static property initializer inside an object literal expression.
export function findObjectProp(obj: ts.ObjectLiteralExpression, key: string): ts.Expression | undefined {
  for (const prop of obj.properties) {
    // Only explicit property assignments carry a static initializer expression to inspect.
    if (ts.isPropertyAssignment(prop) && staticPropertyName(prop.name) === key) {
      return prop.initializer;
    }
  }
  return undefined;
}

// Return whether a source file contains any triple-slash directive forbidden in isolated builds.
export function hasReferenceDirective(source: ts.SourceFile): boolean {
  return source.referencedFiles.length > 0 || source.typeReferenceDirectives.length > 0 || source.libReferenceDirectives.length > 0 || source.hasNoDefaultLib;
}

export interface CollectedTopLevelFunction {
  id: string;
  name: string;
  isExported: boolean;
  node: ts.FunctionLikeDeclaration;
  declNode: ts.Node;
}

// Extract an arrow or function-expression initializer from a variable declaration when present.
function extractVarFunctionLike(decl: ts.VariableDeclaration): ts.FunctionLikeDeclaration | null {
  const init = decl.initializer ? unwrapExpression(decl.initializer) : undefined;
  // Only identifier-bound arrow or function expressions establish callable module-level helpers.
  if (!ts.isIdentifier(decl.name) || !init) return null;
  return ts.isArrowFunction(init) || ts.isFunctionExpression(init) ? init : null;
}

// Collect top-level named function and function-valued variable declarations inside one virtual source file.
export function collectTopLevelFunctions(sf: ts.SourceFile, rel: string): CollectedTopLevelFunction[] {
  const out: CollectedTopLevelFunction[] = [];
  for (const stmt of sf.statements) {
    const isExported = !!ts.canHaveModifiers(stmt) && !!ts.getModifiers(stmt)?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword);
    // Standard `function foo() {}` declarations carry their body directly on the statement node.
    if (ts.isFunctionDeclaration(stmt) && stmt.name && stmt.body) {
      out.push({ id: `${rel}#${stmt.name.text}`, name: stmt.name.text, isExported, node: stmt, declNode: stmt });
      continue;
    }
    // Skip non-variable statements that cannot declare top-level arrow or function-expression helpers.
    if (!ts.isVariableStatement(stmt)) continue;
    for (const decl of stmt.declarationList.declarations) {
      const fn = extractVarFunctionLike(decl);
      // Record only declarations initialized to static arrow or function expressions.
      if (fn && ts.isIdentifier(decl.name)) {
        out.push({ id: `${rel}#${decl.name.text}`, name: decl.name.text, isExported, node: fn, declNode: decl });
      }
    }
  }
  return out;
}

// Return the declaration node when a statement exports the retired v1 fusedConfig binding.
export function exportsRetiredFusedConfig(stmt: ts.Statement): ts.VariableDeclaration | undefined {
  // Retired fusedConfig was always exported as a named variable declaration.
  if (!ts.isVariableStatement(stmt)) return undefined;
  // Ignore unexported local variables that merely reuse the identifier name.
  if (!stmt.modifiers?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword)) return undefined;
  return stmt.declarationList.declarations.find((d) => ts.isIdentifier(d.name) && d.name.text === "fusedConfig");
}

// Build a zero-disk, zero-network virtual ts.Program for Pass 1 discovery and Pass 2 AST analysis.
export function createVirtualProgram(files: ProjectFiles): {
  program: ts.Program;
  normalizedFiles: Record<string, string>;
} {
  const normalizedFiles = normalizeProjectFiles(files);
  const virtualMap = new Map<string, string>();
  const rootNames: string[] = [];
  for (const [rel, content] of Object.entries(normalizedFiles)) {
    const vPath = toVirtualPath(rel);
    virtualMap.set(vPath, content);
    rootNames.push(vPath);
  }
  const host = buildZeroDiskHost(normalizedFiles, virtualMap);
  const options: ts.CompilerOptions = {
    noEmit: true,
    strict: true,
    skipLibCheck: true,
    types: [],
    noLib: true,
    target: ts.ScriptTarget.ES2022,
    module: ts.ModuleKind.ESNext,
    moduleResolution: ts.ModuleResolutionKind.Bundler,
  };
  return { program: ts.createProgram(rootNames, options, host), normalizedFiles };
}

// Construct a strict virtual CompilerHost that refuses all disk, symlink, and npm lookups.
function buildZeroDiskHost(
  normalizedFiles: Record<string, string>,
  virtualMap: Map<string, string>,
): ts.CompilerHost {
  const stubCache = new Map<string, ts.SourceFile>();
  // Return an in-memory source file from the project map or empty module stubs only.
  const getSourceFile = (fileName: string, languageVersion: ts.ScriptTarget): ts.SourceFile | undefined => {
    const content = virtualMap.get(fileName);
    // Serve project sources, an empty synthetic lib, and inert allowlisted module stubs purely from memory.
    if (content !== undefined) return ts.createSourceFile(fileName, content, languageVersion, true);
    if (fileName === VIRTUAL_LIB_FILE) return ts.createSourceFile(fileName, "", languageVersion, true);
    if (fileName.startsWith(VIRTUAL_STUB_PREFIX)) {
      // Cache empty module stubs so repeated imports share one AST node.
      if (!stubCache.has(fileName)) stubCache.set(fileName, ts.createSourceFile(fileName, "export {};\n", languageVersion, true));
      return stubCache.get(fileName);
    }
    return undefined;
  };
  return {
    getSourceFile,
    getDefaultLibFileName: () => VIRTUAL_LIB_FILE,
    writeFile: () => undefined,
    getCurrentDirectory: () => VIRTUAL_ROOT,
    getCanonicalFileName: (f) => f,
    useCaseSensitiveFileNames: () => true,
    getNewLine: () => "\n",
    fileExists: (f) => virtualMap.has(f) || f === VIRTUAL_LIB_FILE || f.startsWith(VIRTUAL_STUB_PREFIX),
    readFile: (f) => virtualMap.get(f),
    directoryExists: (d) => d === VIRTUAL_ROOT || d.startsWith(`${VIRTUAL_ROOT}/`),
    getDirectories: () => [],
    resolveModuleNames: (names, containing) =>
      names.map((name) => resolveVirtualModule(name, containing, normalizedFiles)),
  };
}

// Resolve imports strictly within the virtual project map or the Fused/Zod allowlist.
function resolveVirtualModule(
  name: string,
  containing: string,
  normalizedFiles: Record<string, string>,
): ts.ResolvedModuleFull | undefined {
  // Relative imports may only hit files inside the caller-supplied project map.
  if (name.startsWith("./") || name.startsWith("../")) {
    const rel = resolveRelativeProjectPath(name, toLogicalPath(containing), normalizedFiles);
    // Unresolved relative imports remain undefined so callers emit a clean diagnostic.
    if (!rel) return undefined;
    return { resolvedFileName: toVirtualPath(rel), extension: ts.Extension.Ts, isExternalLibraryImport: false };
  }
  // Allowlisted virtual packages resolve to inert in-memory stubs during Pass 1/2 AST analysis.
  if (ALLOWED_PACKAGE_IMPORTS.has(name)) {
    return { resolvedFileName: `${VIRTUAL_STUB_PREFIX}${name}.d.ts`, extension: ts.Extension.Dts, isExternalLibraryImport: true };
  }
  return undefined;
}
