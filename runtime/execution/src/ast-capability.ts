import fs from "node:fs";
import path from "node:path";
import ts from "typescript";
import {
  validateAppSlug,
  validateCatalogOperation,
  validateEntryName,
  validateOwnerTeam,
  validateSemver,
} from "./capability-app";

export const CAPABILITY_ALLOWED_IMPORTS: ReadonlySet<string> = new Set([
  "@fused/unified-app",
  "zod",
  "zod/mini",
]);

export interface AnalyzedCapabilityEntry {
  readonly name: string;
  readonly operations: readonly string[];
}

export interface AnalyzedCapabilityApp {
  readonly name: string;
  readonly version: string;
  readonly ownerTeam?: string;
  readonly entries: Readonly<Record<string, AnalyzedCapabilityEntry>>;
}

/** Structured compile-time AST diagnostic carrying source-relative coordinates without leaking host paths. */
export class CapabilityAstError extends Error {
  readonly code: string;
  readonly fileName: string;
  readonly line: number;
  readonly column: number;

  // Preserve structured location metadata alongside a human-readable `file:line:col` message.
  constructor(code: string, fileName: string, line: number, column: number, message: string) {
    super(`${fileName}:${line}:${column}: ${message}`);
    this.name = "CapabilityAstError";
    this.code = code;
    this.fileName = fileName;
    this.line = line;
    this.column = column;
  }
}

interface ImportedBindings {
  readonly appNames: Set<string>;
  readonly useFunctionNames: Set<string>;
  readonly usePiiNames: Set<string>;
  readonly unifiedNamespaces: Set<string>;
}

interface HelperBinding {
  readonly fn: ts.FunctionLikeDeclaration;
  readonly scope: HelperScope;
}

interface HelperScope {
  // `null` values act as lexical shadowing tombstones preventing outer helper lookup.
  readonly helpers: Map<string, HelperBinding | null>;
  readonly parent?: HelperScope;
}

interface BlockIndex {
  // `null` values act as shadowing tombstones when mutable/non-const bindings hide outer consts.
  readonly consts: Map<string, ts.Expression | null>;
  readonly helperFns: Map<string, ts.FunctionLikeDeclaration | null>;
  readonly declaredNames: Set<string>;
}

interface ClientBindings {
  readonly clients: ReadonlySet<string>;
  readonly contexts: ReadonlySet<string>;
  readonly callFns: ReadonlySet<string>;
}

interface MutableClientBindings {
  readonly clients: Set<string>;
  readonly contexts: Set<string>;
  readonly callFns: Set<string>;
}

interface EntryTraceState {
  readonly sourceFile: ts.SourceFile;
  readonly operations: Set<string>;
  readonly visited: Set<string>;
}

type TrackedKind = "client" | "context" | "callFn" | "none";

// Strict value-import allowlist for `@fused/unified-app`: only `app`, `useFunction`, and `usePii` are permitted.
const ALLOWED_UNIFIED_VALUE_IMPORTS = new Set(["app", "useFunction", "usePii"]);
const FORBIDDEN_IDENTIFIERS = new Set([
  "useBucket",
  "useMcp",
  "useSdk",
  "eval",
  "Function",
  "AsyncFunction",
  "GeneratorFunction",
  "__fusedHost",
  "require",
  "fetch",
  "XMLHttpRequest",
  "WebSocket",
  "globalThis",
  "window",
  "self",
  "global",
  "Reflect",
  "Proxy",
]);
const FORBIDDEN_MEMBER_NAMES = new Set([
  "useBucket",
  "useMcp",
  "useSdk",
  "eval",
  "Function",
  "AsyncFunction",
  "GeneratorFunction",
  "__fusedHost",
  "require",
  "constructor",
  "__proto__",
  "prototype",
]);
const ALLOWED_APP_OPTION_KEYS = new Set(["version", "ownerTeam"]);
const ALLOWED_FUNCTION_OPTION_KEYS = new Set(["description", "input", "output", "idempotency", "execute"]);
const VALID_IDEMPOTENCY_LITERALS = new Set(["on", "off", "required"]);
const MAX_CAPABILITY_ENTRIES = 64;

const ASSIGNMENT_OPERATORS = new Set<ts.SyntaxKind>([
  ts.SyntaxKind.EqualsToken,
  ts.SyntaxKind.PlusEqualsToken,
  ts.SyntaxKind.MinusEqualsToken,
  ts.SyntaxKind.AsteriskEqualsToken,
  ts.SyntaxKind.AsteriskAsteriskEqualsToken,
  ts.SyntaxKind.SlashEqualsToken,
  ts.SyntaxKind.PercentEqualsToken,
  ts.SyntaxKind.LessThanLessThanEqualsToken,
  ts.SyntaxKind.GreaterThanGreaterThanEqualsToken,
  ts.SyntaxKind.GreaterThanGreaterThanGreaterThanEqualsToken,
  ts.SyntaxKind.AmpersandEqualsToken,
  ts.SyntaxKind.BarEqualsToken,
  ts.SyntaxKind.CaretEqualsToken,
  ts.SyntaxKind.AmpersandAmpersandEqualsToken,
  ts.SyntaxKind.BarBarEqualsToken,
  ts.SyntaxKind.QuestionQuestionEqualsToken,
]);

// Construct a source-relative AST diagnostic without exposing absolute filesystem directories.
function astError(sourceFile: ts.SourceFile, node: ts.Node, code: string, message: string): CapabilityAstError {
  const pos = sourceFile.getLineAndCharacterOfPosition(node.getStart(sourceFile));
  return new CapabilityAstError(code, path.basename(sourceFile.fileName), pos.line + 1, pos.character + 1, message);
}

// Identify grouping parentheses and TypeScript type-only wrappers that do not alter runtime values.
function isTransparentWrapper(node: ts.Node): boolean {
  return (
    ts.isParenthesizedExpression(node) ||
    ts.isAsExpression(node) ||
    ts.isTypeAssertionExpression(node) ||
    ts.isNonNullExpression(node) ||
    ts.isSatisfiesExpression(node)
  );
}

// Strip transparent grouping and TypeScript assertion wrappers to inspect the underlying expression.
function unwrapExpression(expr: ts.Expression): ts.Expression {
  let current = expr;
  // Unwrap parentheses and type-only assertions because they do not alter runtime values.
  while (isTransparentWrapper(current)) {
    current = (current as ts.ParenthesizedExpression).expression;
  }
  return current;
}

// Climb past transparent wrappers to locate the true enclosing semantic AST parent of an expression.
function climbTransparentWrappers(node: ts.Node): { readonly outer: ts.Node; readonly parent: ts.Node } {
  let outer = node;
  // Parentheses and TS type assertions pass the runtime value unchanged to the enclosing construct.
  while (outer.parent && isTransparentWrapper(outer.parent)) {
    outer = outer.parent;
  }
  return { outer, parent: outer.parent };
}

// Extract a compile-time string literal without allowing template interpolations or runtime expressions.
function extractStaticString(expr: ts.Expression): string | undefined {
  const inner = unwrapExpression(expr);
  // Only literal strings and interpolation-free templates carry a fixed compile-time value.
  if (ts.isStringLiteral(inner) || ts.isNoSubstitutionTemplateLiteral(inner)) {
    return inner.text;
  }
  return undefined;
}

// Extract a static property name from an object member declaration, rejecting computed expressions.
function staticPropertyName(name: ts.PropertyName): string | undefined {
  // Plain identifiers preserve their exact literal property key.
  if (ts.isIdentifier(name)) {
    return name.text;
  }
  // Quoted string and numeric literal keys are also statically known.
  if (ts.isStringLiteral(name) || ts.isNoSubstitutionTemplateLiteral(name) || ts.isNumericLiteral(name)) {
    return name.text;
  }
  return undefined;
}

// Reject syntax parse errors immediately so malformed source cannot confuse static AST checks.
function validateParseDiagnostics(sourceFile: ts.SourceFile): void {
  const diagnostics = (sourceFile as ts.SourceFile & { parseDiagnostics?: readonly ts.Diagnostic[] }).parseDiagnostics;
  // Any syntax error must fail closed before security or structural analysis runs.
  if (diagnostics && diagnostics.length > 0) {
    const first = diagnostics[0];
    // Fall back to line 1, column 1 when a syntax diagnostic carries no token offset.
    const pos =
      first.start !== undefined
        ? sourceFile.getLineAndCharacterOfPosition(first.start)
        : { line: 0, character: 0 };
    throw new CapabilityAstError(
      "syntax_error",
      path.basename(sourceFile.fileName),
      pos.line + 1,
      pos.character + 1,
      ts.flattenDiagnosticMessageText(first.messageText, " "),
    );
  }
}

// Reject triple-slash directives because they bypass module import allowlisting during compilation.
export function validateCapabilityDirectives(sourceFile: ts.SourceFile): void {
  // Any reference directive can expand the compiler's filesystem or ambient-type surface.
  if (
    sourceFile.referencedFiles.length > 0 ||
    sourceFile.typeReferenceDirectives.length > 0 ||
    sourceFile.libReferenceDirectives.length > 0 ||
    sourceFile.hasNoDefaultLib
  ) {
    throw new CapabilityAstError(
      "forbidden_reference_directive",
      path.basename(sourceFile.fileName),
      1,
      1,
      "Capability App source cannot use TypeScript reference directives",
    );
  }
}

// Enforce the strict value-import allowlist (`app`, `useFunction`, `usePii`) on named `@fused/unified-app` imports.
function recordUnifiedNamedImport(sourceFile: ts.SourceFile, spec: ts.ImportSpecifier, bindings: ImportedBindings): void {
  // Type-only specifiers (`import { type FusedFunctionClient }`) emit no runtime binding.
  if (spec.isTypeOnly) {
    return;
  }
  const imported = spec.propertyName ? spec.propertyName.text : spec.name.text;
  // Fail closed on every non-allowlisted runtime export (including retired hooks and internal helpers).
  if (!ALLOWED_UNIFIED_VALUE_IMPORTS.has(imported)) {
    throw astError(
      sourceFile,
      spec,
      "forbidden_api",
      `Import "${imported}" is not permitted from "@fused/unified-app"; only "app", "useFunction", and "usePii" value imports are allowed`,
    );
  }
  // Track local alias of `app` so aliased imports remain statically verifiable.
  if (imported === "app") {
    bindings.appNames.add(spec.name.text);
  }
  // Track local alias of `useFunction` so aliased imports remain statically verifiable.
  if (imported === "useFunction") {
    bindings.useFunctionNames.add(spec.name.text);
  }
  // Track local alias of `usePii` so shadowing and reassignment stay blocked.
  if (imported === "usePii") {
    bindings.usePiiNames.add(spec.name.text);
  }
}

// Record named or namespace bindings imported from `@fused/unified-app` while rejecting default imports.
function recordUnifiedImportBindings(
  sourceFile: ts.SourceFile,
  clause: ts.ImportClause,
  bindings: ImportedBindings,
): void {
  // Type-only import declarations (`import type { ... }`) introduce no runtime values.
  if (clause.isTypeOnly) {
    return;
  }
  // Default imports from `@fused/unified-app` do not exist and are rejected early.
  if (clause.name) {
    throw astError(sourceFile, clause.name, "invalid_import", 'Use named imports from "@fused/unified-app"');
  }
  const named = clause.namedBindings;
  // Namespace imports track the alias so every use can be restricted to `<ns>.app(...)`, `<ns>.useFunction(...)`, or `<ns>.usePii(...)`.
  if (named && ts.isNamespaceImport(named)) {
    bindings.unifiedNamespaces.add(named.name.text);
    return;
  }
  // Named imports are inspected individually against the strict value allowlist.
  if (named && ts.isNamedImports(named)) {
    for (const spec of named.elements) {
      recordUnifiedNamedImport(sourceFile, spec, bindings);
    }
  }
}

// Validate one import declaration against the strict capability allowlist and track Fused bindings.
function inspectImportDeclaration(sourceFile: ts.SourceFile, stmt: ts.ImportDeclaration, bindings: ImportedBindings): void {
  const specifier = extractStaticString(stmt.moduleSpecifier);
  // Every import must resolve to one of the pinned capability runtime or Zod modules.
  if (!specifier || !CAPABILITY_ALLOWED_IMPORTS.has(specifier)) {
    throw astError(sourceFile, stmt.moduleSpecifier, "forbidden_import", `Capability App source cannot import "${specifier ?? "unknown"}"`);
  }
  // Only `@fused/unified-app` provides app and useFunction authoring bindings.
  if (specifier === "@fused/unified-app" && stmt.importClause) {
    recordUnifiedImportBindings(sourceFile, stmt.importClause, bindings);
  }
}

// Collect and validate all module imports before structural or data-flow analysis begins.
function collectImports(sourceFile: ts.SourceFile): ImportedBindings {
  const bindings: ImportedBindings = {
    appNames: new Set<string>(),
    useFunctionNames: new Set<string>(),
    usePiiNames: new Set<string>(),
    unifiedNamespaces: new Set<string>(),
  };
  for (const stmt of sourceFile.statements) {
    // Validate standard ES module import declarations.
    if (ts.isImportDeclaration(stmt)) {
      inspectImportDeclaration(sourceFile, stmt, bindings);
      continue;
    }
    // Reject `export ... from "..."` re-exports so external modules cannot bypass import rules.
    if (ts.isExportDeclaration(stmt) && stmt.moduleSpecifier) {
      throw astError(sourceFile, stmt.moduleSpecifier, "forbidden_import", "Capability App source cannot re-export external modules");
    }
    // Reject CommonJS `import x = require(...)` syntax unconditionally.
    if (ts.isImportEqualsDeclaration(stmt)) {
      throw astError(sourceFile, stmt, "forbidden_import", "Capability App source cannot use import-equals require syntax");
    }
  }
  return bindings;
}

// Determine whether an identifier sits in a non-evaluated member or declaration label position.
function isMemberOrDeclarationLabel(node: ts.Identifier, parent: ts.Node): boolean {
  // Property accesses are checked separately against their receiver and member name.
  if (ts.isPropertyAccessExpression(parent) && parent.name === node) {
    return true;
  }
  // Object property labels and method labels do not read a lexical binding.
  return (ts.isPropertyAssignment(parent) || ts.isMethodDeclaration(parent)) && parent.name === node;
}

// Determine whether an identifier sits in a non-evaluated declaration, type, or alias position.
function isNonValueIdentifierPosition(node: ts.Identifier): boolean {
  const parent = node.parent;
  // Member names and object property labels never evaluate a lexical variable.
  if (isMemberOrDeclarationLabel(node, parent)) {
    return true;
  }
  // Import specifiers are validated by collectImports; type references are erased at compile time.
  if (ts.isImportSpecifier(parent) || ts.isNamespaceImport(parent) || ts.isTypeReferenceNode(parent)) {
    return true;
  }
  // Only the exported alias in `export { local as alias }` is non-evaluated; `export { fetch }` IS evaluated!
  if (ts.isExportSpecifier(parent) && parent.propertyName !== undefined && parent.name === node) {
    return true;
  }
  // Type member signatures and statement labels do not evaluate runtime bindings.
  return ts.isPropertySignature(parent) || ts.isMethodSignature(parent) || ts.isLabeledStatement(parent);
}

// Reject forbidden member accesses (`constructor`, `__proto__`, `prototype`, `eval`, `__fusedHost`, retired hooks).
function checkForbiddenMemberAccess(
  sourceFile: ts.SourceFile,
  node: ts.PropertyAccessExpression | ts.ElementAccessExpression,
  member: string | undefined,
): void {
  // Block prototype/constructor chains, retired hooks, and dynamic execution members in any form.
  if (member && FORBIDDEN_MEMBER_NAMES.has(member)) {
    throw astError(sourceFile, node, "forbidden_api", `Forbidden member access "${member}" is not permitted in a Capability App`);
  }
}

// Verify that every reference to an `import * as u from "@fused/unified-app"` namespace is `u.app(...)`, `u.useFunction(...)`, or `u.usePii(...)`.
function checkUnifiedNamespaceReference(
  sourceFile: ts.SourceFile,
  node: ts.Identifier,
  namespaces: ReadonlySet<string>,
): void {
  // Only check identifiers bound to a `@fused/unified-app` namespace import.
  if (!namespaces.has(node.text)) {
    return;
  }
  const { outer, parent } = climbTransparentWrappers(node);
  // Namespace references must immediately select `.app`, `.useFunction`, or `.usePii` as a direct call target.
  if (!ts.isPropertyAccessExpression(parent) || parent.expression !== outer || !ALLOWED_UNIFIED_VALUE_IMPORTS.has(parent.name.text)) {
    throw astError(sourceFile, node, "forbidden_api", `Namespace "${node.text}" may only access .app(...), .useFunction(...), or .usePii(...)`);
  }
  const callWrap = climbTransparentWrappers(parent);
  // Prevent aliasing `u.app`, `u.useFunction`, or `u.usePii` into dynamic variables or escaping the namespace export.
  if (!ts.isCallExpression(callWrap.parent) || callWrap.parent.expression !== callWrap.outer) {
    throw astError(sourceFile, parent, "forbidden_api", `Namespace "${node.text}.${parent.name.text}" must be invoked directly`);
  }
}

// Inspect one AST node for forbidden statements, dynamic imports, members, identifiers, and namespace escapes.
function inspectForbiddenNode(sourceFile: ts.SourceFile, node: ts.Node, imports: ImportedBindings): void {
  // `with` statements inject arbitrary dynamic scopes and defeat static lexical analysis.
  if (ts.isWithStatement(node)) {
    throw astError(sourceFile, node, "forbidden_syntax", '"with" statements are not permitted in a Capability App');
  }
  // Reject dynamic `import(...)` expressions before they can load arbitrary modules.
  if (ts.isCallExpression(node) && node.expression.kind === ts.SyntaxKind.ImportKeyword) {
    throw astError(sourceFile, node, "forbidden_import", "Dynamic import() is not permitted in a Capability App");
  }
  // Inspect static dot-access expressions for forbidden hooks, globals, or prototype/constructor escapes.
  if (ts.isPropertyAccessExpression(node)) {
    checkForbiddenMemberAccess(sourceFile, node, node.name.text);
    return;
  }
  // Inspect bracketed element accesses for forbidden literal keys (`["constructor"]`, `["__proto__"]`, etc.).
  if (ts.isElementAccessExpression(node)) {
    checkForbiddenMemberAccess(sourceFile, node, extractStaticString(node.argumentExpression));
    return;
  }
  // Inspect standalone value identifier references for forbidden globals/APIs and namespace escapes.
  if (ts.isIdentifier(node) && !isNonValueIdentifierPosition(node)) {
    checkForbiddenIdentifier(sourceFile, node);
    checkUnifiedNamespaceReference(sourceFile, node, imports.unifiedNamespaces);
  }
}

// Reject forbidden bare identifiers (retired hooks, eval/Function, global objects, Reflect/Proxy, fetch) everywhere.
function checkForbiddenIdentifier(sourceFile: ts.SourceFile, node: ts.Identifier): void {
  // Unconditionally block retired hooks, global objects, metaprogramming, eval/Function, and direct network globals.
  if (FORBIDDEN_IDENTIFIERS.has(node.text)) {
    throw astError(sourceFile, node, "forbidden_api", `Forbidden API or global "${node.text}" is not permitted in a Capability App`);
  }
}

// Walk the entire AST once to reject forbidden APIs even inside dead, exported, or top-level code paths.
function validateForbiddenApis(sourceFile: ts.SourceFile, imports: ImportedBindings): void {
  // Recursively inspect every non-type node so forbidden constructs cannot hide inside closures or branches.
  function visit(node: ts.Node): void {
    // Skip import declarations (already validated) and erased TypeScript type nodes.
    if (ts.isImportDeclaration(node) || ts.isTypeNode(node)) {
      return;
    }
    inspectForbiddenNode(sourceFile, node, imports);
    ts.forEachChild(node, visit);
  }
  visit(sourceFile);
}

// Collect all leaf binding identifiers declared by a BindingName (identifier, object pattern, or array pattern).
function collectBindingIdentifiers(name: ts.BindingName, out: Set<string>): void {
  // Simple identifiers introduce a single lexical name.
  if (ts.isIdentifier(name)) {
    out.add(name.text);
    return;
  }
  // Object and array destructuring patterns recursively introduce each nested leaf identifier.
  for (const element of name.elements) {
    // Omit array elisions (holes like `[, x]`) which introduce no binding.
    if (ts.isBindingElement(element)) {
      collectBindingIdentifiers(element.name, out);
    }
  }
}

// Collect all lexical identifier names introduced by a single declaration node (for shadowing checks).
function collectDeclaredIdentifiers(node: ts.Node, out: Set<string>): void {
  // Variable and parameter declarations can use nested destructuring binding patterns.
  if (ts.isVariableDeclaration(node) || ts.isParameter(node)) {
    collectBindingIdentifiers(node.name, out);
    return;
  }
  // Named functions, classes, and enums introduce runtime value bindings into lexical scope.
  if (
    (ts.isFunctionDeclaration(node) ||
      ts.isFunctionExpression(node) ||
      ts.isClassDeclaration(node) ||
      ts.isClassExpression(node) ||
      ts.isEnumDeclaration(node)) &&
    node.name
  ) {
    out.add(node.name.text);
  }
}

// Reject any inner declaration that shadows imported `app`, `useFunction`, `usePii`, or unified namespace identifiers.
function validateNoImportShadowing(sourceFile: ts.SourceFile, protectedNames: ReadonlySet<string>): void {
  // No shadowing check is needed when no protected Fused bindings were imported.
  if (protectedNames.size === 0) {
    return;
  }
  // Walk all runtime declarations while skipping import declarations and type-only declarations.
  function visit(node: ts.Node): void {
    // Type declarations and imports do not create runtime shadowing bindings.
    if (ts.isImportDeclaration(node) || ts.isTypeNode(node) || ts.isInterfaceDeclaration(node) || ts.isTypeAliasDeclaration(node)) {
      return;
    }
    const introduced = new Set<string>();
    collectDeclaredIdentifiers(node, introduced);
    for (const name of introduced) {
      // Shadowing `app`, `useFunction`, `usePii`, or namespace aliases would desync AST and runtime calls.
      if (protectedNames.has(name)) {
        throw astError(sourceFile, node, "forbidden_shadowing", `Cannot shadow imported Fused binding "${name}"`);
      }
    }
    ts.forEachChild(node, visit);
  }
  visit(sourceFile);
}

// Collect all `FunctionDeclaration` names anywhere in the module so they remain strictly immutable.
function collectAllFunctionDeclarationNames(sourceFile: ts.SourceFile): Set<string> {
  const names = new Set<string>();
  // Walk the module so nested helper function declarations cannot be reassigned either.
  function visit(node: ts.Node): void {
    // Every named function declaration must stay immutable to match static helper resolution.
    if (ts.isFunctionDeclaration(node) && node.name) {
      names.add(node.name.text);
    }
    ts.forEachChild(node, visit);
  }
  visit(sourceFile);
  return names;
}

// Collect all identifier names written by an assignment target (including destructuring assignment patterns).
function collectWriteTargetIdentifiers(target: ts.Expression, out: Set<string>): void {
  const inner = unwrapExpression(target);
  // Direct identifier assignment writes directly to the named lexical binding.
  if (ts.isIdentifier(inner)) {
    out.add(inner.text);
    return;
  }
  // Array destructuring assignment `[a, b] = ...` writes each nested element target.
  if (ts.isArrayLiteralExpression(inner)) {
    for (const elem of inner.elements) {
      collectWriteTargetIdentifiers(ts.isSpreadElement(elem) ? elem.expression : elem, out);
    }
    return;
  }
  // Object destructuring assignment `({ a, k: b } = ...)` writes each nested property target.
  if (ts.isObjectLiteralExpression(inner)) {
    collectObjectWriteTargets(inner, out);
  }
}

// Extract written lexical identifiers from an object destructuring assignment pattern.
function collectObjectWriteTargets(node: ts.ObjectLiteralExpression, out: Set<string>): void {
  for (const prop of node.properties) {
    // Shorthand `{ helper } = obj` writes to the lexical identifier `helper`.
    if (ts.isShorthandPropertyAssignment(prop)) {
      out.add(prop.name.text);
    } else if (ts.isPropertyAssignment(prop)) {
      // Explicit `{ k: helper } = obj` writes to the initializer target expression.
      collectWriteTargetIdentifiers(prop.initializer, out);
    } else if (ts.isSpreadAssignment(prop)) {
      // Rest target `{ ...helper } = obj` writes to the rest expression.
      collectWriteTargetIdentifiers(prop.expression, out);
    }
  }
}

// Extract the left-hand target expression mutated by an assignment, update, or bare loop header.
function extractWrittenTarget(node: ts.Node): ts.Expression | undefined {
  // Simple, compound, and logical assignment operators write to `node.left`.
  if (ts.isBinaryExpression(node) && ASSIGNMENT_OPERATORS.has(node.operatorToken.kind)) {
    return node.left;
  }
  // Prefix and postfix `++`/`--` mutate their operand binding in place.
  if (
    (ts.isPrefixUnaryExpression(node) || ts.isPostfixUnaryExpression(node)) &&
    (node.operator === ts.SyntaxKind.PlusPlusToken || node.operator === ts.SyntaxKind.MinusMinusToken)
  ) {
    return node.operand;
  }
  // `for (helper of items)` and `for (helper in obj)` mutate an outer binding on each iteration.
  if ((ts.isForInStatement(node) || ts.isForOfStatement(node)) && !ts.isVariableDeclarationList(node.initializer)) {
    return node.initializer;
  }
  return undefined;
}

// Reject any write, increment/decrement, or loop mutation targeting immutable function or Fused bindings.
function inspectWriteNode(sourceFile: ts.SourceFile, node: ts.Node, immutableNames: ReadonlySet<string>): void {
  const target = extractWrittenTarget(node);
  // Most AST nodes are non-mutating expressions or statements.
  if (!target) {
    return;
  }
  const written = new Set<string>();
  collectWriteTargetIdentifiers(target, written);
  for (const name of written) {
    // Reassigning a function declaration, Fused import, or exported entry breaks static/runtime parity.
    if (immutableNames.has(name)) {
      throw astError(sourceFile, node, "forbidden_mutation", `Cannot reassign immutable binding "${name}"`);
    }
  }
}

// Walk the entire AST to guarantee no function declaration, imported Fused binding, or entry binding is mutated.
function validateNoForbiddenWrites(sourceFile: ts.SourceFile, immutableNames: ReadonlySet<string>): void {
  // Recursively check every executable expression and loop header in the module.
  function visit(node: ts.Node): void {
    // Type annotations cannot perform runtime writes.
    if (ts.isTypeNode(node)) {
      return;
    }
    inspectWriteNode(sourceFile, node, immutableNames);
    ts.forEachChild(node, visit);
  }
  visit(sourceFile);
}

// Determine whether a call expression targets a named export from `@fused/unified-app`.
function isUnifiedCall(
  expr: ts.Expression,
  directNames: ReadonlySet<string>,
  namespaces: ReadonlySet<string>,
  exportName: string,
): boolean {
  const callee = unwrapExpression(expr);
  // Direct named import call (`app(...)` or `useFunction(...)`).
  if (ts.isIdentifier(callee)) {
    return directNames.has(callee.text);
  }
  // Namespace import call (`unified.app(...)` or `unified.useFunction(...)`).
  if (ts.isPropertyAccessExpression(callee) && ts.isIdentifier(callee.expression)) {
    return namespaces.has(callee.expression.text) && callee.name.text === exportName;
  }
  return false;
}

// Record one `VariableStatement`'s declarations into a block index with shadowing tombstones for non-helpers/mutables.
function indexVariableStatement(stmt: ts.VariableStatement, index: BlockIndex): void {
  const isConst = (stmt.declarationList.flags & ts.NodeFlags.Const) !== 0;
  for (const decl of stmt.declarationList.declarations) {
    const names = new Set<string>();
    collectBindingIdentifiers(decl.name, names);
    for (const name of names) index.declaredNames.add(name);
    // Simple `const x = expr` binds an immutable initializer and optional helper function.
    if (isConst && ts.isIdentifier(decl.name) && decl.initializer) {
      const init = unwrapExpression(decl.initializer);
      index.consts.set(decl.name.text, init);
      // Function-valued consts become verified helpers; non-function consts tombstone outer helpers.
      index.helperFns.set(decl.name.text, ts.isArrowFunction(init) || ts.isFunctionExpression(init) ? init : null);
      continue;
    }
    // Mutable `let`/`var` and destructured bindings shadow outer consts and helpers via `null` tombstones.
    for (const name of names) {
      index.consts.set(name, null);
      index.helperFns.set(name, null);
    }
  }
}

// Index immutable `const` initializers, function declarations, and shadowing tombstones in a statement list.
function indexBlockDeclarations(statements: readonly ts.Statement[]): BlockIndex {
  const index: BlockIndex = {
    consts: new Map<string, ts.Expression | null>(),
    helperFns: new Map<string, ts.FunctionLikeDeclaration | null>(),
    declaredNames: new Set<string>(),
  };
  for (const stmt of statements) {
    // Hoisted function declarations are immutable helpers and shadow any outer const of the same name.
    if (ts.isFunctionDeclaration(stmt) && stmt.name && stmt.body) {
      index.declaredNames.add(stmt.name.text);
      index.helperFns.set(stmt.name.text, stmt);
      index.consts.set(stmt.name.text, null);
      continue;
    }
    // Class and enum declarations shadow outer consts and helpers without providing a traceable helper function.
    if ((ts.isClassDeclaration(stmt) || ts.isEnumDeclaration(stmt)) && stmt.name) {
      index.declaredNames.add(stmt.name.text);
      index.helperFns.set(stmt.name.text, null);
      index.consts.set(stmt.name.text, null);
      continue;
    }
    // Variable statements record either const bindings or shadowing tombstones.
    if (ts.isVariableStatement(stmt)) {
      indexVariableStatement(stmt, index);
    }
  }
  return index;
}

// Tombstone any nested `var` declarations that hoist into module or `setup()` scope.
function applyHoistedVarTombstones(root: ts.Node, index: BlockIndex): void {
  const hoisted = new Set<string>();
  collectHoistedVarNames(root, hoisted);
  for (const name of hoisted) {
    index.declaredNames.add(name);
    index.consts.set(name, null);
    index.helperFns.set(name, null);
  }
}

// Convert a block's indexed helper functions and tombstones into a chained lexical `HelperScope`.
function createHelperScopeFromIndex(index: BlockIndex, parent?: HelperScope): HelperScope {
  const helpers = new Map<string, HelperBinding | null>();
  const scope: HelperScope = { helpers, parent };
  // Bind each helper to its defining lexical scope so helpers never observe a caller's inner locals.
  for (const [name, fn] of index.helperFns) {
    helpers.set(name, fn ? { fn, scope } : null);
  }
  return scope;
}

// Collect all `var`-declared identifiers hoisted within a function, module, or setup body without crossing scope boundaries.
function collectHoistedVarNames(node: ts.Node, out: Set<string>): void {
  // Nested functions, accessors, constructors, and class static blocks own their own `var` hoisting scope.
  if (isExecutableFunction(node) || ts.isClassStaticBlockDeclaration(node)) {
    return;
  }
  // Any `var` declaration inside a nested block hoists across the enclosing function/module body.
  if (ts.isVariableDeclarationList(node) && (node.flags & ts.NodeFlags.BlockScoped) === 0) {
    for (const decl of node.declarations) {
      collectBindingIdentifiers(decl.name, out);
    }
  }
  ts.forEachChild(node, (child) => collectHoistedVarNames(child, out));
}

// Locate the single `export default ...` expression and resolve top-level immutable `const` indirection.
function findDefaultExportAppCall(
  sourceFile: ts.SourceFile,
  topConsts: ReadonlyMap<string, ts.Expression | null>,
  imports: ImportedBindings,
): ts.CallExpression {
  const exports = sourceFile.statements.filter(
    (stmt): stmt is ts.ExportAssignment => ts.isExportAssignment(stmt) && !stmt.isExportEquals,
  );
  // A capability module must expose exactly one `export default app(...)` entry point.
  if (exports.length !== 1) {
    throw astError(sourceFile, exports[1] ?? sourceFile, "missing_default_app", "Capability App must have exactly one default export");
  }
  let target = unwrapExpression(exports[0].expression);
  // Allow `const myApp = app(...); export default myApp;` without permitting mutable bindings.
  if (ts.isIdentifier(target)) {
    const resolved = topConsts.get(target.text);
    // Only dereference when the binding is a real immutable const (not a tombstone).
    if (resolved) {
      target = resolved;
    }
  }
  // Confirm the default export is a direct `app(...)` registration call.
  if (!ts.isCallExpression(target) || !isUnifiedCall(target.expression, imports.appNames, imports.unifiedNamespaces, "app")) {
    throw astError(sourceFile, exports[0], "invalid_default_app", "Capability App default export must call app(name, { version }, setup)");
  }
  return target;
}

// Validate one property inside `app(name, { version, ownerTeam? }, setup)` and reject duplicate or disallowed keys.
function inspectAppOptionProperty(
  sourceFile: ts.SourceFile,
  prop: ts.ObjectLiteralElementLike,
  seenKeys: Set<string>,
): { readonly key: string; readonly value: ts.Expression } {
  // Reject spreads and computed keys because they obscure option validation.
  if (!ts.isPropertyAssignment(prop)) {
    throw astError(sourceFile, prop, "invalid_app_options", "app() options must only contain literal property assignments");
  }
  const key = staticPropertyName(prop.name);
  // Fail closed on retired or unknown options such as `idempotency` or `bucket`.
  if (!key || !ALLOWED_APP_OPTION_KEYS.has(key)) {
    throw astError(sourceFile, prop, "forbidden_app_option", `app() does not allow option "${key ?? "<computed>"}"`);
  }
  // Reject duplicate keys so AST and runtime always agree on exact app metadata.
  if (seenKeys.has(key)) {
    throw astError(sourceFile, prop, "duplicate_option", `app() options contain duplicate key "${key}"`);
  }
  seenKeys.add(key);
  return { key, value: prop.initializer };
}

// Validate the `{ version, ownerTeam? }` literal passed to `app(...)`, rejecting duplicate, unknown, or non-static keys.
function extractAppOptions(
  sourceFile: ts.SourceFile,
  expr: ts.Expression,
): { readonly version: string; readonly ownerTeam?: string } {
  const options = unwrapExpression(expr);
  // App options must be a static object literal so forbidden keys like `idempotency` cannot hide.
  if (!ts.isObjectLiteralExpression(options)) {
    throw astError(sourceFile, expr, "invalid_app_options", "app() options must be a static object literal with { version }");
  }
  let versionExpr: ts.Expression | undefined;
  let ownerTeamExpr: ts.Expression | undefined;
  const seenKeys = new Set<string>();
  for (const prop of options.properties) {
    const parsed = inspectAppOptionProperty(sourceFile, prop, seenKeys);
    // Capture each allowlisted app metadata expression separately for static literal checks.
    if (parsed.key === "version") {
      versionExpr = parsed.value;
    } else if (parsed.key === "ownerTeam") {
      ownerTeamExpr = parsed.value;
    }
  }
  const rawVersion = versionExpr ? extractStaticString(versionExpr) : undefined;
  // Require a static literal semver version string.
  if (!rawVersion) {
    throw astError(sourceFile, versionExpr ?? options, "invalid_app_version", "app() requires a static string literal semver version");
  }
  const version = runValidatorWithAstError(sourceFile, versionExpr!, "invalid_app_version", () => validateSemver(rawVersion));
  // Omit ownerTeam when not authored so unowned apps stay identical to existing analysis output.
  if (!ownerTeamExpr) {
    return { version };
  }
  const rawOwnerTeam = extractStaticString(ownerTeamExpr);
  // Fail closed when ownerTeam is not a compile-time string literal (blocks runtime indirection and env lookups).
  if (rawOwnerTeam === undefined) {
    throw astError(sourceFile, ownerTeamExpr, "invalid_app_owner_team", "app() ownerTeam must be a static string literal");
  }
  const ownerTeam = runValidatorWithAstError(sourceFile, ownerTeamExpr, "invalid_app_owner_team", () =>
    validateOwnerTeam(rawOwnerTeam),
  );
  return { version, ownerTeam };
}

// Wrap runtime format validators so validation failures retain exact `file:line:col` AST positions.
function runValidatorWithAstError<T>(sourceFile: ts.SourceFile, node: ts.Node, code: string, fn: () => T): T {
  try {
    return fn();
  } catch (error) {
    // Re-attach the exact AST node position so format errors point directly to the offending literal.
    throw astError(sourceFile, node, code, error instanceof Error ? error.message : String(error));
  }
}

// Validate the `setup` callback passed as the third argument of `app(name, { version }, setup)`.
function extractSetupFunction(sourceFile: ts.SourceFile, expr: ts.Expression): ts.ArrowFunction | ts.FunctionExpression {
  const setup = unwrapExpression(expr);
  // Setup must be a direct inline function so exported entries are statically enumerable.
  if (!ts.isArrowFunction(setup) && !ts.isFunctionExpression(setup)) {
    throw astError(sourceFile, expr, "invalid_app_setup", "app() setup argument must be a synchronous function");
  }
  const isAsync = setup.modifiers?.some((mod) => mod.kind === ts.SyntaxKind.AsyncKeyword) ?? false;
  // Async or generator setup callbacks cannot register entries synchronously.
  if (isAsync || setup.asteriskToken || setup.parameters.length > 0) {
    throw astError(sourceFile, setup, "invalid_app_setup", "app() setup function must be synchronous with zero parameters");
  }
  return setup;
}

// Collect direct `return` statements belonging to a setup block without descending into nested functions or static blocks.
function collectDirectReturns(node: ts.Node, found: ts.ReturnStatement[]): void {
  // Never cross into nested functions, accessors, constructors, or class static blocks.
  if (isExecutableFunction(node) || ts.isClassStaticBlockDeclaration(node)) {
    return;
  }
  // Record every direct return statement in the setup body.
  if (ts.isReturnStatement(node)) {
    found.push(node);
    return;
  }
  ts.forEachChild(node, (child) => collectDirectReturns(child, found));
}

// Extract the single unconditional inline return object literal from `app()`'s setup function.
function extractSetupReturnObject(
  sourceFile: ts.SourceFile,
  setup: ts.ArrowFunction | ts.FunctionExpression,
): ts.ObjectLiteralExpression {
  let returned: ts.Expression;
  // Concise arrow functions `() => ({ ... })` return their body expression directly.
  if (!ts.isBlock(setup.body)) {
    returned = setup.body;
  } else {
    const returns: ts.ReturnStatement[] = [];
    for (const stmt of setup.body.statements) {
      collectDirectReturns(stmt, returns);
    }
    // Require one unconditional top-level return so the exported capability set cannot vary at runtime.
    if (returns.length !== 1 || !returns[0].expression || returns[0].parent !== setup.body) {
      throw astError(sourceFile, setup.body, "invalid_app_return", "app() setup must end with a single unconditional return object literal");
    }
    returned = returns[0].expression;
  }
  const target = unwrapExpression(returned);
  // Require a direct inline object literal (no variable indirection) so exports cannot be mutated before return.
  if (!ts.isObjectLiteralExpression(target)) {
    throw astError(sourceFile, returned, "invalid_app_return", "app() setup must directly return an inline object literal of useFunction() exports");
  }
  return target;
}

// Dereference a `const` identifier from setup scope first, respecting `null` shadowing tombstones.
function lookupConstExpression(
  name: string,
  setupConsts: ReadonlyMap<string, ts.Expression | null>,
  topConsts: ReadonlyMap<string, ts.Expression | null>,
): ts.Expression | undefined {
  // A `null` tombstone in setup scope intentionally blocks falling back to a shadowed top-level const.
  if (setupConsts.has(name)) {
    return setupConsts.get(name) ?? undefined;
  }
  return topConsts.get(name) ?? undefined;
}

// Extract the entry key, referenced binding name, and initializer expression from one property in `app()`'s return map.
function extractExportedProperty(
  sourceFile: ts.SourceFile,
  prop: ts.ObjectLiteralElementLike,
  setupConsts: ReadonlyMap<string, ts.Expression | null>,
  topConsts: ReadonlyMap<string, ts.Expression | null>,
): { key: string | undefined; valueExpr: ts.Expression | undefined; refBinding?: string } {
  // Shorthand `{ refundInvoice }` resolves the local const binding of the same name.
  if (ts.isShorthandPropertyAssignment(prop)) {
    const key = prop.name.text;
    return { key, valueExpr: lookupConstExpression(key, setupConsts, topConsts), refBinding: key };
  }
  // Explicit `{ refundInvoice: expr }` allows inline useFunction() or immutable const reference.
  if (ts.isPropertyAssignment(prop)) {
    const key = staticPropertyName(prop.name);
    const unwrapped = unwrapExpression(prop.initializer);
    // Dereference identifier initializers through immutable const bindings while tracking the symbol for mutation checks.
    if (ts.isIdentifier(unwrapped)) {
      return { key, valueExpr: lookupConstExpression(unwrapped.text, setupConsts, topConsts), refBinding: unwrapped.text };
    }
    return { key, valueExpr: unwrapped };
  }
  // Reject spreads, accessors, and raw methods because only useFunction() entries may be exported.
  throw astError(sourceFile, prop, "invalid_entry_export", "app() may only export named useFunction() entries");
}

// Resolve a single exported capability property to its `useFunction({ ... })` call expression.
function resolveExportedEntry(
  sourceFile: ts.SourceFile,
  prop: ts.ObjectLiteralElementLike,
  setupConsts: ReadonlyMap<string, ts.Expression | null>,
  topConsts: ReadonlyMap<string, ts.Expression | null>,
  imports: ImportedBindings,
): { name: string; call: ts.CallExpression; refBinding?: string } {
  const { key, valueExpr, refBinding } = extractExportedProperty(sourceFile, prop, setupConsts, topConsts);
  // Validate key format and reject reserved/prototype keys before registering the entry.
  if (!key) {
    throw astError(sourceFile, prop, "invalid_entry_name", "Capability entry names must be static identifiers");
  }
  const validName = runValidatorWithAstError(sourceFile, prop, "invalid_entry_name", () => validateEntryName(key));
  // Ensure every exported value resolves statically to a `useFunction(...)` call.
  if (!valueExpr || !ts.isCallExpression(valueExpr) || !isUnifiedCall(valueExpr.expression, imports.useFunctionNames, imports.unifiedNamespaces, "useFunction")) {
    throw astError(sourceFile, prop, "invalid_entry_export", `Capability entry "${validName}" must be created with useFunction()`);
  }
  return { name: validName, call: valueExpr, refBinding };
}

// Validate a `useFunction({ ... })` literal, rejecting duplicate/unknown keys, and return its `execute` handler.
function extractExecuteFunction(
  sourceFile: ts.SourceFile,
  call: ts.CallExpression,
  helperScope: HelperScope,
): HelperBinding {
  // `useFunction` takes one static object literal describing schemas, idempotency, and execute.
  if (call.arguments.length !== 1) {
    throw astError(sourceFile, call, "invalid_use_function", "useFunction() requires a single configuration object");
  }
  const config = unwrapExpression(call.arguments[0]);
  // Reject non-literal config expressions so schemas, idempotency, and execute stay statically inspectable.
  if (!ts.isObjectLiteralExpression(config)) {
    throw astError(sourceFile, call.arguments[0], "invalid_use_function", "useFunction() configuration must be an object literal");
  }
  return collectUseFunctionConfig(sourceFile, config, helperScope);
}

// Inspect all properties of `useFunction({ ... })`, enforcing key uniqueness and required fields.
function collectUseFunctionConfig(
  sourceFile: ts.SourceFile,
  config: ts.ObjectLiteralExpression,
  helperScope: HelperScope,
): HelperBinding {
  const seenKeys = new Set<string>();
  let executeBinding: HelperBinding | undefined;
  for (const prop of config.properties) {
    const inspected = inspectUseFunctionProperty(sourceFile, prop, helperScope);
    // Reject duplicate keys like `{ execute: safe, execute: evil }` so AST and runtime never diverge.
    if (seenKeys.has(inspected.key)) {
      throw astError(sourceFile, prop, "duplicate_option", `useFunction() contains duplicate key "${inspected.key}"`);
    }
    seenKeys.add(inspected.key);
    // Capture the concrete execute AST binding for subsequent per-entry operation inference.
    if (inspected.execute) {
      executeBinding = inspected.execute;
    }
  }
  // Every capability must specify input, output, and a statically traceable execute handler.
  if (!seenKeys.has("input") || !seenKeys.has("output") || !executeBinding) {
    throw astError(sourceFile, config, "invalid_use_function", "useFunction() requires input, output, and execute");
  }
  return executeBinding;
}

// Validate a literal `idempotency` mode declared inside `useFunction({ ... })`.
function validateIdempotencyInitializer(sourceFile: ts.SourceFile, expr: ts.Expression): void {
  const mode = extractStaticString(expr);
  // Require one of the three canonical idempotency policies so typos cannot weaken safety.
  if (!mode || !VALID_IDEMPOTENCY_LITERALS.has(mode)) {
    throw astError(sourceFile, expr, "invalid_idempotency", 'idempotency must be "on", "off", or "required"');
  }
}

// Validate a method shorthand inside `useFunction({ ... })`, allowing only `execute(...)`.
function inspectUseFunctionMethod(
  sourceFile: ts.SourceFile,
  prop: ts.MethodDeclaration,
  helperScope: HelperScope,
): { key: string; execute: HelperBinding } {
  const key = staticPropertyName(prop.name);
  // Only `execute` may be written as an object method inside useFunction().
  if (key !== "execute" || !prop.body) {
    throw astError(sourceFile, prop, "invalid_use_function", `Unexpected method "${key ?? "<computed>"}" in useFunction()`);
  }
  return { key, execute: { fn: prop, scope: helperScope } };
}

// Validate a single property inside `useFunction({ ... })` and resolve `execute` if matched.
function inspectUseFunctionProperty(
  sourceFile: ts.SourceFile,
  prop: ts.ObjectLiteralElementLike,
  helperScope: HelperScope,
): { key: string; execute?: HelperBinding } {
  // Method shorthand `async execute(input, { fused }) { ... }` is the primary authoring style.
  if (ts.isMethodDeclaration(prop)) {
    return inspectUseFunctionMethod(sourceFile, prop, helperScope);
  }
  // Reject spreads and getters/setters so hidden options cannot enter the configuration.
  if (!ts.isPropertyAssignment(prop)) {
    throw astError(sourceFile, prop, "invalid_use_function", "useFunction() properties must be static assignments");
  }
  const key = staticPropertyName(prop.name);
  // Fail closed on unknown or removed keys such as `bucket` or `snapshot`.
  if (!key || !ALLOWED_FUNCTION_OPTION_KEYS.has(key)) {
    throw astError(sourceFile, prop, "forbidden_function_option", `useFunction() does not allow option "${key ?? "<computed>"}"`);
  }
  // Validate static idempotency mode when explicitly declared.
  if (key === "idempotency") {
    validateIdempotencyInitializer(sourceFile, prop.initializer);
  }
  // Resolve `execute` arrow, function expression, or local helper reference.
  if (key === "execute") {
    return { key, execute: resolveExecuteProperty(sourceFile, prop.initializer, helperScope) };
  }
  return { key };
}

// Resolve `execute: <expr>` inside `useFunction()` to a concrete function AST node and its lexical scope.
function resolveExecuteProperty(
  sourceFile: ts.SourceFile,
  expr: ts.Expression,
  helperScope: HelperScope,
): HelperBinding {
  const inner = unwrapExpression(expr);
  // Inline arrow functions and function expressions execute in the setup helper scope.
  if (ts.isArrowFunction(inner) || ts.isFunctionExpression(inner)) {
    return { fn: inner, scope: helperScope };
  }
  // Allow referencing a statically declared local helper function (`execute: handleRefund`).
  if (ts.isIdentifier(inner)) {
    const resolved = lookupHelper(helperScope, inner.text);
    // Return the referenced local helper only when it resolves to an immutable unshadowed function.
    if (resolved) {
      return resolved;
    }
  }
  throw astError(sourceFile, expr, "invalid_execute", "useFunction() execute must be a function or local helper reference");
}

// Look up a statically declared local helper through lexical scopes, stopping on `null` shadowing tombstones.
function lookupHelper(scope: HelperScope | undefined, name: string): HelperBinding | undefined {
  let current = scope;
  // Walk inner-to-outer lexical scopes so inner declarations and tombstones accurately shadow outer helpers.
  while (current) {
    // Stop immediately if this scope declares the name, even when shadowed by a `null` tombstone.
    if (current.helpers.has(name)) {
      return current.helpers.get(name) ?? undefined;
    }
    current = current.parent;
  }
  return undefined;
}

// Create a child `HelperScope` with `null` shadowing tombstones for a set of newly introduced lexical names.
function pushShadowingHelperScope(parent: HelperScope, names: ReadonlySet<string>): HelperScope {
  // Reuse the parent scope directly when no new lexical bindings are introduced.
  if (names.size === 0) {
    return parent;
  }
  const helpers = new Map<string, HelperBinding | null>();
  for (const name of names) {
    helpers.set(name, null);
  }
  return { helpers, parent };
}

// Create an empty mutable binding set for a fresh function frame.
function emptyMutableBindings(): MutableClientBindings {
  return { clients: new Set<string>(), contexts: new Set<string>(), callFns: new Set<string>() };
}

// Clone bindings into a mutable child frame while removing names shadowed by inner declarations.
function cloneBindingsWithout(parent: ClientBindings, shadowed: ReadonlySet<string>): MutableClientBindings {
  const next = emptyMutableBindings();
  // Preserve outer client aliases unless an inner binding shadows the same name.
  for (const name of parent.clients) if (!shadowed.has(name)) next.clients.add(name);
  // Preserve outer context aliases unless shadowed.
  for (const name of parent.contexts) if (!shadowed.has(name)) next.contexts.add(name);
  // Preserve outer call-function aliases unless shadowed.
  for (const name of parent.callFns) if (!shadowed.has(name)) next.callFns.add(name);
  return next;
}

// Remove a single set of shadowed lexical names from a mutable binding frame in place.
function removeShadowedFromBindings(target: MutableClientBindings, shadowed: ReadonlySet<string>): void {
  for (const name of shadowed) {
    target.clients.delete(name);
    target.contexts.delete(name);
    target.callFns.delete(name);
  }
}

// Bind a tracked client/context/callFn kind onto a parameter or `const` destructuring pattern.
function bindTrackedPattern(
  sourceFile: ts.SourceFile,
  pattern: ts.BindingName,
  kind: TrackedKind,
  target: MutableClientBindings,
): void {
  // Untracked values require no capability-client propagation.
  if (kind === "none") {
    return;
  }
  // Direct identifier binding records the exact tracked role.
  if (ts.isIdentifier(pattern)) {
    // Route client, context, and callFn bindings to their respective tracking sets.
    if (kind === "client") {
      target.clients.add(pattern.text);
    } else if (kind === "context") {
      // Context identifiers expose `.fused` when dereferenced later.
      target.contexts.add(pattern.text);
    } else {
      // Remaining tracked kind is a direct `fused.call` function alias.
      target.callFns.add(pattern.text);
    }
    return;
  }
  // Object destructuring is permitted strictly on context (`{ fused }`) and client (`{ call }`), never callFn.
  if (ts.isObjectBindingPattern(pattern) && kind !== "callFn") {
    bindObjectPattern(sourceFile, pattern, kind, target);
    return;
  }
  // Reject array destructuring and destructuring a `callFn` function handle.
  throw astError(sourceFile, pattern, "unsafe_client_binding", "Cannot destructure this Fused capability handle with the given pattern");
}

// Resolve the static non-computed property key read by one element in an object destructuring pattern.
function bindingElementKey(element: ts.BindingElement): string | undefined {
  // Explicit renamed properties `{ fused: client }` must use a static non-computed key.
  if (element.propertyName) {
    return staticPropertyName(element.propertyName);
  }
  // Shorthand bindings `{ fused }` read their identifier name directly.
  return ts.isIdentifier(element.name) ? element.name.text : undefined;
}

// Validate and propagate tracked roles strictly through `{ fused }` on context or `{ call }` on client.
function bindObjectPattern(
  sourceFile: ts.SourceFile,
  pattern: ts.ObjectBindingPattern,
  kind: "client" | "context",
  target: MutableClientBindings,
): void {
  const expectedKey = kind === "context" ? "fused" : "call";
  const childKind: TrackedKind = kind === "context" ? "client" : "callFn";
  for (const element of pattern.elements) {
    // Reject rest elements (`{ ...rest }`) and default initializers (`{ fused = fallback }`) unconditionally.
    if (element.dotDotDotToken || element.initializer) {
      throw astError(sourceFile, element, "unsafe_client_binding", "Tracked Fused destructuring cannot use rest elements or default initializers");
    }
    const key = bindingElementKey(element);
    // Fail closed on computed keys (`{ ["call"]: c }`) and any unexpected property key.
    if (key !== expectedKey) {
      throw astError(
        sourceFile,
        element,
        "unsafe_client_binding",
        `Tracked Fused destructuring only allows static key "${expectedKey}"`,
      );
    }
    bindTrackedPattern(sourceFile, element.name, childKind, target);
  }
}

// Classify a bare identifier against the active frame's client, context, and callFn sets.
function classifyIdentifier(name: string, bindings: ClientBindings): TrackedKind {
  // Client identifiers hold the injected flat-catalog `fused` client.
  if (bindings.clients.has(name)) return "client";
  // Context identifiers hold `{ fused }` execution contexts.
  if (bindings.contexts.has(name)) return "context";
  // Call-function identifiers hold direct aliases of `fused.call`.
  if (bindings.callFns.has(name)) return "callFn";
  return "none";
}

// Classify whether an expression evaluates to the Fused client, execution context, or `fused.call`.
function classifyExpression(expr: ts.Expression, bindings: ClientBindings): TrackedKind {
  const inner = unwrapExpression(expr);
  // Identifiers match tracked local bindings directly.
  if (ts.isIdentifier(inner)) {
    return classifyIdentifier(inner.text, bindings);
  }
  // Member accesses track `ctx.fused` -> client and `fused.call` -> callFn.
  if (ts.isPropertyAccessExpression(inner) || ts.isElementAccessExpression(inner)) {
    return classifyMemberAccess(inner, bindings);
  }
  // Object literal `{ fused }` or `{ fused: client }` constructs a capability context wrapper.
  if (ts.isObjectLiteralExpression(inner)) {
    return classifyObjectLiteral(inner, bindings);
  }
  return "none";
}

// Classify `obj.prop` or `obj["prop"]` relative to tracked context and client handles.
function classifyMemberAccess(
  node: ts.PropertyAccessExpression | ts.ElementAccessExpression,
  bindings: ClientBindings,
): TrackedKind {
  const baseKind = classifyExpression(node.expression, bindings);
  const member = ts.isPropertyAccessExpression(node) ? node.name.text : extractStaticString(node.argumentExpression);
  // Accessing `.fused` on a tracked context produces a tracked client.
  if (baseKind === "context" && member === "fused") {
    return "client";
  }
  // Accessing `.call` on a tracked client produces a tracked catalog call function.
  if (baseKind === "client" && member === "call") {
    return "callFn";
  }
  return "none";
}

// Recognize `{ fused }` object literals passed to helper functions expecting a capability context.
function classifyObjectLiteral(node: ts.ObjectLiteralExpression, bindings: ClientBindings): TrackedKind {
  for (const prop of node.properties) {
    // Shorthand `{ fused }` forwards a tracked client inside a context object.
    if (ts.isShorthandPropertyAssignment(prop) && prop.name.text === "fused" && bindings.clients.has("fused")) {
      return "context";
    }
    // Explicit `{ fused: client }` forwards a tracked client under the standard context key.
    if (ts.isPropertyAssignment(prop) && staticPropertyName(prop.name) === "fused" && classifyExpression(prop.initializer, bindings) === "client") {
      return "context";
    }
  }
  return "none";
}

// Resolve a call expression's callee to a verified immutable local helper or direct inline IIFE.
function resolveVerifiedHelperCallee(call: ts.CallExpression, scope: HelperScope): HelperBinding | undefined {
  const callee = unwrapExpression(call.expression);
  // Identifier callees must resolve to an unshadowed immutable helper function.
  if (ts.isIdentifier(callee)) {
    return lookupHelper(scope, callee.text);
  }
  // Inline IIFE callees (`((f) => ...)(fused)`) execute directly in the active lexical scope.
  if (ts.isArrowFunction(callee) || ts.isFunctionExpression(callee)) {
    return { fn: callee, scope };
  }
  return undefined;
}

// Check whether a `VariableDeclaration` uses an immutable `const` declaration list.
function isConstVariableDeclaration(decl: ts.VariableDeclaration): boolean {
  return ts.isVariableDeclarationList(decl.parent) && (decl.parent.flags & ts.NodeFlags.Const) !== 0;
}

// Check whether `outer` is a direct non-spread positional argument of a `CallExpression`.
function isPositionalHelperArgument(call: ts.CallExpression, outer: ts.Node, scope: HelperScope): boolean {
  // Reject spread elements and verify the callee is an immutable local helper or direct IIFE.
  if (ts.isSpreadElement(outer) || !call.arguments.includes(outer as ts.Expression)) {
    return false;
  }
  return resolveVerifiedHelperCallee(call, scope) !== undefined;
}

// Check whether `parent` selects one exact static member (`outer.key` or `outer["key"]`).
function isStaticMemberSelection(parent: ts.Node, outer: ts.Node, expectedKey: string): boolean {
  // Dot access `outer.key` matches the exact static identifier name.
  if (ts.isPropertyAccessExpression(parent) && parent.expression === outer) {
    return parent.name.text === expectedKey;
  }
  // Bracket access `outer["key"]` matches only an exact static string literal key.
  if (ts.isElementAccessExpression(parent) && parent.expression === outer) {
    return extractStaticString(parent.argumentExpression) === expectedKey;
  }
  return false;
}

// Check whether `parent` wraps a client handle in a standard `{ fused }` or `{ fused: client }` context property.
function isContextWrapperProperty(parent: ts.Node, outer: ts.Node): boolean {
  // Shorthand `{ fused }` forwards the tracked client under the standard context key.
  if (ts.isShorthandPropertyAssignment(parent) && parent.name === outer) {
    return parent.name.text === "fused";
  }
  // Explicit `{ fused: client }` forwards the tracked client under the standard context key.
  if (ts.isPropertyAssignment(parent) && parent.initializer === outer) {
    return staticPropertyName(parent.name) === "fused";
  }
  return false;
}

// Check whether `parent` is a `const` variable declaration initialized directly by `outer`.
function isConstInitializerParent(parent: ts.Node, outer: ts.Node): boolean {
  return ts.isVariableDeclaration(parent) && parent.initializer === outer && isConstVariableDeclaration(parent);
}

// Check whether a tracked `client` expression occupies one of its strictly allowlisted parent AST positions.
function isAllowedClientParent(outer: ts.Node, parent: ts.Node, scope: HelperScope): boolean {
  // Allow `fused.call`, `fused["call"]`, or immutable `const` aliasing/destructuring.
  if (isStaticMemberSelection(parent, outer, "call") || isConstInitializerParent(parent, outer)) {
    return true;
  }
  // Allow constructing a standard `{ fused }` or `{ fused: client }` context object wrapper.
  if (isContextWrapperProperty(parent, outer)) {
    return true;
  }
  return ts.isCallExpression(parent) && isPositionalHelperArgument(parent, outer, scope);
}

// Check whether a tracked `context` expression occupies one of its strictly allowlisted parent AST positions.
function isAllowedContextParent(outer: ts.Node, parent: ts.Node, scope: HelperScope): boolean {
  // Allow `ctx.fused`, `ctx["fused"]`, `const` aliasing/destructuring, or verified helper arguments.
  if (isStaticMemberSelection(parent, outer, "fused") || isConstInitializerParent(parent, outer)) {
    return true;
  }
  return ts.isCallExpression(parent) && isPositionalHelperArgument(parent, outer, scope);
}

// Check whether a tracked `callFn` expression occupies one of its strictly allowlisted parent AST positions.
function isAllowedCallFnParent(outer: ts.Node, parent: ts.Node, scope: HelperScope): boolean {
  // Allow direct invocation `fused.call(...)` or `call(...)`.
  if (ts.isCallExpression(parent) && parent.expression === outer) return true;
  // Allow immutable plain-identifier aliasing (`const invoke = fused.call`) with zero destructuring.
  if (isConstInitializerParent(parent, outer) && ts.isIdentifier((parent as ts.VariableDeclaration).name)) return true;
  // Allow direct non-spread positional forwarding to a verified local helper or IIFE.
  return ts.isCallExpression(parent) && isPositionalHelperArgument(parent, outer, scope);
}

// Determine whether an AST node is an executable value expression that could hold a tracked handle.
function isCheckableTrackedExpression(node: ts.Node): node is ts.Expression {
  // Transparent wrappers defer to their inner expression so each tracked value is validated once.
  if (isTransparentWrapper(node)) {
    return false;
  }
  // Only identifiers (in value positions), member accesses, and object literals can classify as tracked.
  if (ts.isIdentifier(node)) {
    return isTrackedValueIdentifierPosition(node);
  }
  return ts.isPropertyAccessExpression(node) || ts.isElementAccessExpression(node) || ts.isObjectLiteralExpression(node);
}

// Check whether `node` is the name label of a function or class declaration/expression.
function isFunctionOrClassName(node: ts.Identifier, parent: ts.Node): boolean {
  // Function and class declarations/expressions name themselves without reading outer variables.
  return (
    (ts.isFunctionDeclaration(parent) || ts.isFunctionExpression(parent) || ts.isClassDeclaration(parent) || ts.isClassExpression(parent)) &&
    parent.name === node
  );
}

// Check whether `node` is the declared name of a variable, parameter, binding element, function, or class.
function isDeclarationSiteName(node: ts.Identifier, parent: ts.Node): boolean {
  // Variable, parameter, and binding-element target identifiers declare bindings rather than reading values.
  if ((ts.isVariableDeclaration(parent) || ts.isParameter(parent) || ts.isBindingElement(parent)) && parent.name === node) {
    return true;
  }
  // Binding element property labels (`{ fused: alias }`) name a property key rather than reading a variable.
  if (ts.isBindingElement(parent) && parent.propertyName === node) {
    return true;
  }
  return isFunctionOrClassName(node, parent);
}

// Confirm an identifier is in an expression-read position rather than a declaration or property-key label.
function isTrackedValueIdentifierPosition(node: ts.Identifier): boolean {
  // Non-value positions and declaration sites never read a runtime tracked handle.
  return !isNonValueIdentifierPosition(node) && !isDeclarationSiteName(node, node.parent);
}

// Enforce the strict parent-position allowlist on every tracked `client`, `context`, or `callFn` expression.
function enforceTrackedParentAllowlist(
  state: EntryTraceState,
  node: ts.Node,
  bindings: ClientBindings,
  scope: HelperScope,
): void {
  // Only check executable expressions that actually evaluate to a tracked capability handle.
  if (!isCheckableTrackedExpression(node)) {
    return;
  }
  const kind = classifyExpression(node, bindings);
  // Untracked expressions require no capability-flow restriction.
  if (kind === "none") {
    return;
  }
  const { outer, parent } = climbTransparentWrappers(node);
  const allowed =
    kind === "client"
      ? isAllowedClientParent(outer, parent, scope)
      : kind === "context"
        ? isAllowedContextParent(outer, parent, scope)
        : isAllowedCallFnParent(outer, parent, scope);
  // Any parent outside the explicit allowlist fails closed immediately.
  if (!allowed) {
    throwTrackedParentError(state.sourceFile, node, parent, outer, kind);
  }
}

// Emit a precise AST diagnostic distinguishing disallowed client member reads from general escapes.
function throwTrackedParentError(
  sourceFile: ts.SourceFile,
  node: ts.Node,
  parent: ts.Node,
  outer: ts.Node,
  kind: "client" | "context" | "callFn",
): never {
  // Member accesses on tracked handles (`fused.fetch`, `fused.call.apply`, `fused[dyn]`) report forbidden_client_member.
  if ((ts.isPropertyAccessExpression(parent) || ts.isElementAccessExpression(parent)) && parent.expression === outer) {
    throw astError(sourceFile, parent, "forbidden_client_member", `Disallowed member access on Fused ${kind} handle`);
  }
  throw astError(sourceFile, node, "unsafe_client_escape", `Fused ${kind} handle cannot escape through this expression`);
}

// Compute a deterministic memoization key for `(functionNode, activeBindings)` to break helper recursion.
function frameMemoKey(fn: ts.FunctionLikeDeclaration, bindings: ClientBindings): string {
  const clients = [...bindings.clients].sort().join(",");
  const contexts = [...bindings.contexts].sort().join(",");
  const callFns = [...bindings.callFns].sort().join(",");
  return `${fn.pos}:${fn.end}|c=${clients}|x=${contexts}|f=${callFns}`;
}

// Infer the literal flat-catalog operation from a `fused.call(...)` invocation and fail closed on dynamic values.
function recordCatalogCall(state: EntryTraceState, call: ts.CallExpression): void {
  // Every `fused.call(...)` must supply at least the flat-catalog operation argument.
  if (call.arguments.length === 0) {
    throw astError(state.sourceFile, call, "dynamic_operation", "fused.call() requires a static flat-catalog operation literal");
  }
  const firstArg = call.arguments[0];
  // Reject spread arguments because they prevent static verification of the operation target.
  if (ts.isSpreadElement(firstArg)) {
    throw astError(state.sourceFile, firstArg, "dynamic_operation", "fused.call() cannot use spread arguments for the operation name");
  }
  const literal = extractStaticString(firstArg);
  // Fail closed with source location when a variable, template interpolation, or expression is passed.
  if (literal === undefined) {
    throw astError(
      state.sourceFile,
      firstArg,
      "dynamic_operation",
      `fused.call() requires a static string literal operation name, got dynamic expression "${firstArg.getText(state.sourceFile)}"`,
    );
  }
  const validOp = runValidatorWithAstError(state.sourceFile, firstArg, "invalid_operation", () => validateCatalogOperation(literal));
  state.operations.add(validOp);
}

// Map positional arguments of a verified helper or IIFE call onto its parameters and trace it transitively.
function traceLocalHelperCall(
  state: EntryTraceState,
  call: ts.CallExpression,
  target: HelperBinding,
  callerBindings: ClientBindings,
): void {
  const argKinds = new Map<number, TrackedKind>();
  for (let index = 0; index < call.arguments.length; index += 1) {
    const arg = call.arguments[index];
    // Skip untracked positional arguments (spread of tracked values is already rejected by parent allowlist).
    if (ts.isSpreadElement(arg)) {
      continue;
    }
    const kind = classifyExpression(arg, callerBindings);
    // Tracked arguments must align with a concrete non-rest parameter without a default initializer.
    if (kind !== "none") {
      const param = target.fn.parameters[index];
      // Reject passing tracked handles to missing, rest, or defaulted helper parameters.
      if (!param || param.dotDotDotToken || param.initializer) {
        throw astError(state.sourceFile, arg, "unsafe_client_escape", "Cannot pass Fused client to variadic, defaulted, or unmatched helper parameter");
      }
      argKinds.set(index, kind);
    }
  }
  analyzeHelperInvocation(state, target, argKinds);
}

// Trace a verified helper or IIFE invocation by walking parameter defaults left-to-right before its body.
function analyzeHelperInvocation(
  state: EntryTraceState,
  target: HelperBinding,
  argKinds: ReadonlyMap<number, TrackedKind>,
): void {
  const calleeBindings = emptyMutableBindings();
  let paramScope = target.scope;
  for (let index = 0; index < target.fn.parameters.length; index += 1) {
    const param = target.fn.parameters[index];
    // Walk default initializers left-to-right under bindings established by earlier parameters.
    walkParameterDefaults(state, param, calleeBindings, paramScope);
    const introduced = new Set<string>();
    collectBindingIdentifiers(param.name, introduced);
    removeShadowedFromBindings(calleeBindings, introduced);
    paramScope = pushShadowingHelperScope(paramScope, introduced);
    const kind = argKinds.get(index) ?? "none";
    // Bind tracked parameter patterns strictly after checking parameter defaults.
    if (kind !== "none") {
      bindTrackedPattern(state.sourceFile, param.name, kind, calleeBindings);
    }
  }
  analyzeFunctionBody(state, target.fn, calleeBindings, paramScope);
}

// Inspect one call expression inside an entry or reachable helper for catalog calls and transitive helpers.
function inspectCallExpression(
  state: EntryTraceState,
  call: ts.CallExpression,
  bindings: ClientBindings,
  helperScope: HelperScope,
): void {
  // Record and validate direct or aliased `fused.call(...)` invocations.
  if (classifyExpression(call.expression, bindings) === "callFn") {
    recordCatalogCall(state, call);
    return;
  }
  // Trace calls to verified immutable local helpers or direct inline IIFEs transitively.
  const target = resolveVerifiedHelperCallee(call, helperScope);
  if (target) {
    traceLocalHelperCall(state, call, target, bindings);
  }
}

// Walk default initializers on a parameter and any nested destructuring elements left-to-right.
function walkParameterDefaults(
  state: EntryTraceState,
  param: ts.ParameterDeclaration,
  bindings: MutableClientBindings,
  scope: HelperScope,
): void {
  // Parameter default expressions execute before the parameter itself enters scope.
  if (param.initializer) {
    walkBodyNode(state, param.initializer, bindings, scope);
  }
  walkBindingPatternDefaults(state, param.name, bindings, scope);
}

// Walk default initializers inside nested object/array destructuring patterns left-to-right.
function walkBindingPatternDefaults(
  state: EntryTraceState,
  pattern: ts.BindingName,
  bindings: MutableClientBindings,
  scope: HelperScope,
): void {
  // Leaf identifiers carry no nested default expressions.
  if (ts.isIdentifier(pattern)) {
    return;
  }
  for (const element of pattern.elements) {
    // Skip elisions in array patterns (`[, x]`).
    if (!ts.isBindingElement(element)) {
      continue;
    }
    // Computed property names in destructuring patterns can evaluate arbitrary calls at runtime.
    if (element.propertyName && ts.isComputedPropertyName(element.propertyName)) {
      walkBodyNode(state, element.propertyName.expression, bindings, scope);
    }
    // Nested default expressions can invoke `fused.call(...)` or attempt client escapes.
    if (element.initializer) {
      walkBodyNode(state, element.initializer, bindings, scope);
    }
    walkBindingPatternDefaults(state, element.name, bindings, scope);
  }
}

// Track `const` aliases of `fused`, `ctx`, or `fused.call` within the current block's lexical bindings.
function inspectVariableDeclaration(
  state: EntryTraceState,
  decl: ts.VariableDeclaration,
  bindings: MutableClientBindings,
): void {
  // Declarations without initializers cannot alias a tracked handle.
  if (!decl.initializer) {
    return;
  }
  const kind = classifyExpression(decl.initializer, bindings);
  // Untracked initializers require no binding propagation.
  if (kind === "none") {
    return;
  }
  // Non-const tracked assignments are already rejected by the parent allowlist, double-checked here.
  if (!isConstVariableDeclaration(decl)) {
    throw astError(state.sourceFile, decl, "unsafe_client_escape", "Fused client aliases must use const declarations");
  }
  bindTrackedPattern(state.sourceFile, decl.name, kind, bindings);
}

// Walk a nested closure's parameter defaults left-to-right, applying lexical shadowing before its body.
function analyzeNestedClosure(
  state: EntryTraceState,
  fn: ts.FunctionLikeDeclaration,
  parentBindings: ClientBindings,
  parentScope: HelperScope,
): void {
  const closureBindings = cloneBindingsWithout(parentBindings, new Set<string>());
  let closureScope = parentScope;
  // Parameters are evaluated left-to-right; earlier defaults still see outer bindings shadowed by later params.
  for (const param of fn.parameters) {
    walkParameterDefaults(state, param, closureBindings, closureScope);
    const introduced = new Set<string>();
    collectBindingIdentifiers(param.name, introduced);
    removeShadowedFromBindings(closureBindings, introduced);
    closureScope = pushShadowingHelperScope(closureScope, introduced);
  }
  analyzeFunctionBody(state, fn, closureBindings, closureScope);
}

// Attempt to pre-bind one direct `const` declaration and report whether any new tracked handle was added.
function tryPrebindConstDeclaration(
  state: EntryTraceState,
  decl: ts.VariableDeclaration,
  bindings: MutableClientBindings,
): boolean {
  // Declarations without initializers cannot alias a tracked capability handle.
  if (!decl.initializer) {
    return false;
  }
  const kind = classifyExpression(decl.initializer, bindings);
  // Untracked initializers add no new tracked bindings during this fixed-point pass.
  if (kind === "none") {
    return false;
  }
  const before = bindings.clients.size + bindings.contexts.size + bindings.callFns.size;
  bindTrackedPattern(state.sourceFile, decl.name, kind, bindings);
  const after = bindings.clients.size + bindings.contexts.size + bindings.callFns.size;
  return after > before;
}

// Run fixed-point propagation over direct `const` declarations so earlier closures see later block-scoped aliases.
function prebindBlockConstAliases(
  state: EntryTraceState,
  statements: readonly ts.Statement[],
  bindings: MutableClientBindings,
): void {
  let changed = true;
  // Iterate until chained `const` aliases (`const a = fused; const b = a;`) reach a fixed point.
  while (changed) {
    changed = false;
    for (const stmt of statements) {
      // Only direct `const` statements can introduce immutable tracked aliases within this block.
      if (!ts.isVariableStatement(stmt) || (stmt.declarationList.flags & ts.NodeFlags.Const) === 0) {
        continue;
      }
      for (const decl of stmt.declarationList.declarations) {
        changed = tryPrebindConstDeclaration(state, decl, bindings) || changed;
      }
    }
  }
}

// Analyze a function's body with hoisted `var` tombstones, two-pass `const` alias pre-binding, and cycle detection.
function analyzeFunctionBody(
  state: EntryTraceState,
  fn: ts.FunctionLikeDeclaration,
  bindings: MutableClientBindings,
  parentHelpers: HelperScope,
): void {
  // Declarations without executable bodies cannot invoke operations.
  if (!fn.body) {
    return;
  }
  const memoKey = frameMemoKey(fn, bindings);
  // Break direct or mutual helper recursion once the same binding signature has been traced.
  if (state.visited.has(memoKey)) {
    return;
  }
  state.visited.add(memoKey);
  const hoistedVars = new Set<string>();
  collectHoistedVarNames(fn.body, hoistedVars);
  const bodyBindings = cloneBindingsWithout(bindings, hoistedVars);
  let bodyScope = pushShadowingHelperScope(parentHelpers, hoistedVars);
  // Block bodies introduce block declarations and pre-bind `const` aliases before walking closures/statements.
  if (ts.isBlock(fn.body)) {
    const blockIndex = indexBlockDeclarations(fn.body.statements);
    bodyScope = createHelperScopeFromIndex(blockIndex, bodyScope);
    removeShadowedFromBindings(bodyBindings, blockIndex.declaredNames);
    prebindBlockConstAliases(state, fn.body.statements, bodyBindings);
    for (const stmt of fn.body.statements) {
      walkBodyNode(state, stmt, bodyBindings, bodyScope);
    }
    return;
  }
  walkBodyNode(state, fn.body, bodyBindings, bodyScope);
}

// Narrow an AST node to an executable function, method, accessor, or constructor with a body.
function isExecutableFunction(node: ts.Node): node is ts.FunctionLikeDeclaration {
  return (
    ts.isArrowFunction(node) ||
    ts.isFunctionExpression(node) ||
    ts.isFunctionDeclaration(node) ||
    ts.isMethodDeclaration(node) ||
    ts.isGetAccessorDeclaration(node) ||
    ts.isSetAccessorDeclaration(node) ||
    ts.isConstructorDeclaration(node)
  );
}

// Push a child lexical scope and child bindings for a nested `{ ... }` block with two-pass `const` alias pre-binding.
function walkScopedStatementList(
  state: EntryTraceState,
  statements: readonly ts.Statement[],
  parentBindings: ClientBindings,
  parentScope: HelperScope,
): void {
  const index = indexBlockDeclarations(statements);
  const childScope = createHelperScopeFromIndex(index, parentScope);
  const childBindings = cloneBindingsWithout(parentBindings, index.declaredNames);
  prebindBlockConstAliases(state, statements, childBindings);
  for (const stmt of statements) {
    walkBodyNode(state, stmt, childBindings, childScope);
  }
}

// Push a child lexical scope for `for`, `for..in`, `for..of`, or `catch` declarations so loop/catch vars shadow properly.
function walkScopedHeaderNode(
  state: EntryTraceState,
  node: ts.ForStatement | ts.ForInStatement | ts.ForOfStatement | ts.CatchClause,
  parentBindings: ClientBindings,
  parentScope: HelperScope,
): void {
  const introduced = new Set<string>();
  // Collect lexical bindings declared in the catch header or loop initializer list.
  if (ts.isCatchClause(node) && node.variableDeclaration) {
    collectBindingIdentifiers(node.variableDeclaration.name, introduced);
  } else if (!ts.isCatchClause(node) && node.initializer && ts.isVariableDeclarationList(node.initializer)) {
    // Loop header declarations (`for (const x of ...)`) shadow outer helpers and tracked bindings inside the loop.
    for (const decl of node.initializer.declarations) collectBindingIdentifiers(decl.name, introduced);
  }
  const childScope = pushShadowingHelperScope(parentScope, introduced);
  const childBindings = cloneBindingsWithout(parentBindings, introduced);
  ts.forEachChild(node, (child) => walkBodyNode(state, child, childBindings, childScope));
}

// Analyze a `switch` statement with one shared lexical block across all `case`/`default` clauses.
function walkSwitchStatement(
  state: EntryTraceState,
  node: ts.SwitchStatement,
  parentBindings: MutableClientBindings,
  parentScope: HelperScope,
): void {
  // Discriminant expression evaluates in the outer scope before entering the switch case block.
  walkBodyNode(state, node.expression, parentBindings, parentScope);
  const allStatements: ts.Statement[] = [];
  for (const clause of node.caseBlock.clauses) {
    for (const stmt of clause.statements) {
      allStatements.push(stmt);
    }
  }
  const index = indexBlockDeclarations(allStatements);
  const sharedScope = createHelperScopeFromIndex(index, parentScope);
  const sharedBindings = cloneBindingsWithout(parentBindings, index.declaredNames);
  // Pre-bind `const` aliases across all clauses so fallthrough and forward closures stay tracked.
  prebindBlockConstAliases(state, allStatements, sharedBindings);
  for (const clause of node.caseBlock.clauses) {
    // Each `case expr:` evaluates inside the switch block's shared lexical environment.
    if (ts.isCaseClause(clause)) {
      walkBodyNode(state, clause.expression, sharedBindings, sharedScope);
    }
    for (const stmt of clause.statements) {
      walkBodyNode(state, stmt, sharedBindings, sharedScope);
    }
  }
}

// Analyze a class `static { ... }` block with its own hoisted `var` boundary and lexical scope.
function walkClassStaticBlock(
  state: EntryTraceState,
  node: ts.ClassStaticBlockDeclaration,
  parentBindings: ClientBindings,
  parentScope: HelperScope,
): void {
  const hoisted = new Set<string>();
  collectHoistedVarNames(node.body, hoisted);
  const staticScope = pushShadowingHelperScope(parentScope, hoisted);
  const staticBindings = cloneBindingsWithout(parentBindings, hoisted);
  walkScopedStatementList(state, node.body.statements, staticBindings, staticScope);
}

// Handle scoped statements (`Block`, `Switch`, `ClassStaticBlock`, `For*`, `Catch`) that push child lexical frames.
function tryWalkScopedStatement(
  state: EntryTraceState,
  node: ts.Node,
  bindings: MutableClientBindings,
  scope: HelperScope,
): boolean {
  // Nested blocks isolate `const`/`let`/`function`/`class` bindings from surrounding statements.
  if (ts.isBlock(node)) {
    walkScopedStatementList(state, node.statements, bindings, scope);
    return true;
  }
  // Switch clauses share a single block scope, enabling fallthrough aliases across cases.
  if (ts.isSwitchStatement(node)) {
    walkSwitchStatement(state, node, bindings, scope);
    return true;
  }
  // Class static blocks own an isolated `var`-hoisting and lexical block boundary.
  if (ts.isClassStaticBlockDeclaration(node)) {
    walkClassStaticBlock(state, node, bindings, scope);
    return true;
  }
  // Loops and catch clauses isolate their header variable bindings from outer scopes.
  if (ts.isForStatement(node) || ts.isForInStatement(node) || ts.isForOfStatement(node) || ts.isCatchClause(node)) {
    walkScopedHeaderNode(state, node, bindings, scope);
    return true;
  }
  return false;
}

// Recursively traverse statements, branches, expressions, and inline callbacks inside one function body.
function walkBodyNode(
  state: EntryTraceState,
  node: ts.Node,
  bindings: MutableClientBindings,
  scope: HelperScope,
): void {
  // Skip erased TypeScript type annotations so type queries do not trigger runtime checks.
  if (ts.isTypeNode(node)) {
    return;
  }
  // Descend into nested closures with left-to-right parameter default evaluation and lexical shadowing.
  if (isExecutableFunction(node)) {
    analyzeNestedClosure(state, node, bindings, scope);
    return;
  }
  // Push child lexical scopes on blocks, switch clauses, loops, and catch clauses.
  if (tryWalkScopedStatement(state, node, bindings, scope)) {
    return;
  }
  // Reject bare `arguments` references because `arguments[1]` bypasses parameter tracking.
  if (ts.isIdentifier(node) && node.text === "arguments" && isTrackedValueIdentifierPosition(node)) {
    throw astError(state.sourceFile, node, "unsafe_client_escape", 'Use named parameters instead of "arguments" in capability handlers');
  }
  // Enforce the strict parent-position allowlist on every tracked client/context/callFn expression.
  enforceTrackedParentAllowlist(state, node, bindings, scope);
  // Propagate `const` client/context/callFn aliases within this block's lexical frame.
  if (ts.isVariableDeclaration(node)) {
    inspectVariableDeclaration(state, node, bindings);
  }
  // Inspect every call expression for catalog operations and transitive local helper calls.
  if (ts.isCallExpression(node)) {
    inspectCallExpression(state, node, bindings, scope);
  }
  ts.forEachChild(node, (child) => walkBodyNode(state, child, bindings, scope));
}

// Infer the isolated, sorted set of flat-catalog operations reachable from one entry's `execute` handler.
function inferEntryOperations(sourceFile: ts.SourceFile, executeBinding: HelperBinding): readonly string[] {
  const executeFn = executeBinding.fn;
  // Capability execute handlers accept at most `(input, context)`; extra parameters cannot hide default calls.
  if (executeFn.parameters.length > 2) {
    throw astError(sourceFile, executeFn.parameters[2], "invalid_execute", "useFunction() execute accepts at most 2 parameters: (input, context)");
  }
  const state: EntryTraceState = {
    sourceFile,
    operations: new Set<string>(),
    visited: new Set<string>(),
  };
  const initialBindings = emptyMutableBindings();
  let paramScope = executeBinding.scope;
  // Walk param 0 (`input`) defaults first before binding param 1 (`context`).
  if (executeFn.parameters[0]) {
    const param0 = executeFn.parameters[0];
    walkParameterDefaults(state, param0, initialBindings, paramScope);
    const param0Names = new Set<string>();
    collectBindingIdentifiers(param0.name, param0Names);
    paramScope = pushShadowingHelperScope(paramScope, param0Names);
  }
  // Bind param 1 (`{ fused }` or `ctx`) strictly without rest syntax or default initializers.
  if (executeFn.parameters[1]) {
    const param1 = executeFn.parameters[1];
    // Reject rest syntax and default initializers on the capability context parameter.
    if (param1.dotDotDotToken || param1.initializer) {
      throw astError(sourceFile, param1, "unsafe_client_binding", "execute() context parameter cannot use rest syntax or default initializers");
    }
    const param1Names = new Set<string>();
    collectBindingIdentifiers(param1.name, param1Names);
    paramScope = pushShadowingHelperScope(paramScope, param1Names);
    bindTrackedPattern(sourceFile, param1.name, "context", initialBindings);
  }
  analyzeFunctionBody(state, executeFn, initialBindings, paramScope);
  return Object.freeze([...state.operations].sort());
}

// Extract and validate all exported capability entries from `setup()` and return their resolved execute handlers.
function resolveExportedEntryBindings(
  sourceFile: ts.SourceFile,
  returnObject: ts.ObjectLiteralExpression,
  setupConsts: ReadonlyMap<string, ts.Expression | null>,
  topConsts: ReadonlyMap<string, ts.Expression | null>,
  helperScope: HelperScope,
  imports: ImportedBindings,
): { readonly entries: Map<string, HelperBinding>; readonly exportedBindings: Set<string> } {
  const entries = new Map<string, HelperBinding>();
  const exportedBindings = new Set<string>();
  for (const prop of returnObject.properties) {
    const resolved = resolveExportedEntry(sourceFile, prop, setupConsts, topConsts, imports);
    // Reject duplicate keys in the returned capability map before manifest generation.
    if (entries.has(resolved.name)) {
      throw astError(sourceFile, prop, "duplicate_entry", `Duplicate capability entry "${resolved.name}"`);
    }
    // Track referenced entry variables so write validation guarantees they are never reassigned.
    if (resolved.refBinding) {
      exportedBindings.add(resolved.refBinding);
    }
    entries.set(resolved.name, extractExecuteFunction(sourceFile, resolved.call, helperScope));
  }
  // Require at least one exported capability and stay within Engine's per-app ceiling.
  if (entries.size === 0 || entries.size > MAX_CAPABILITY_ENTRIES) {
    throw astError(sourceFile, returnObject, "invalid_entry_count", `app() must export between 1 and ${MAX_CAPABILITY_ENTRIES} capability entries`);
  }
  return { entries, exportedBindings };
}

// Validate module-wide shadowing and write-immutability invariants before per-entry operation inference.
function validateModuleImmutability(
  sourceFile: ts.SourceFile,
  imports: ImportedBindings,
  exportedBindings: ReadonlySet<string>,
): void {
  const protectedImports = new Set<string>([
    ...imports.appNames,
    ...imports.useFunctionNames,
    ...imports.usePiiNames,
    ...imports.unifiedNamespaces,
  ]);
  validateNoImportShadowing(sourceFile, protectedImports);
  const immutableNames = collectAllFunctionDeclarationNames(sourceFile);
  for (const name of protectedImports) immutableNames.add(name);
  for (const name of exportedBindings) immutableNames.add(name);
  validateNoForbiddenWrites(sourceFile, immutableNames);
}

// Statically analyze a Fused v1 Capability App TypeScript source string without executing any authored code.
export function analyzeCapabilityAppSource(sourceText: string, fileName = "capability-app.ts"): AnalyzedCapabilityApp {
  const sourceFile = ts.createSourceFile(fileName, sourceText, ts.ScriptTarget.ES2022, true);
  validateParseDiagnostics(sourceFile);
  validateCapabilityDirectives(sourceFile);
  const imports = collectImports(sourceFile);
  validateForbiddenApis(sourceFile, imports);
  const topIndex = indexBlockDeclarations(sourceFile.statements);
  applyHoistedVarTombstones(sourceFile, topIndex);
  const appCall = findDefaultExportAppCall(sourceFile, topIndex.consts, imports);
  // Require exact 3-argument `app(name, { version }, setup)` call signature.
  if (appCall.arguments.length !== 3) {
    throw astError(sourceFile, appCall, "invalid_app_call", "app() requires exactly 3 arguments: (name, { version }, setup)");
  }
  const rawName = extractStaticString(appCall.arguments[0]);
  // App slug must be a compile-time string literal so catalog addressing is fixed before deployment.
  if (!rawName) {
    throw astError(sourceFile, appCall.arguments[0], "invalid_app_name", "app() name must be a static string literal");
  }
  const name = runValidatorWithAstError(sourceFile, appCall.arguments[0], "invalid_app_name", () => validateAppSlug(rawName));
  const { version, ownerTeam } = extractAppOptions(sourceFile, appCall.arguments[1]);
  const setupFn = extractSetupFunction(sourceFile, appCall.arguments[2]);
  // Concise arrow setups (`() => ({ ... })`) have no block statements or hoisted `var`s.
  const setupIndex: BlockIndex = ts.isBlock(setupFn.body)
    ? indexBlockDeclarations(setupFn.body.statements)
    : { consts: new Map<string, ts.Expression | null>(), helperFns: new Map<string, ts.FunctionLikeDeclaration | null>(), declaredNames: new Set<string>() };
  // Apply hoisted `var` tombstones for block-bodied `setup()` callbacks so nested `var` shadows outer helpers/consts.
  if (ts.isBlock(setupFn.body)) {
    applyHoistedVarTombstones(setupFn.body, setupIndex);
  }
  const topScope = createHelperScopeFromIndex(topIndex);
  const helperScope = createHelperScopeFromIndex(setupIndex, topScope);
  const returnObject = extractSetupReturnObject(sourceFile, setupFn);
  const resolved = resolveExportedEntryBindings(sourceFile, returnObject, setupIndex.consts, topIndex.consts, helperScope, imports);
  validateModuleImmutability(sourceFile, imports, resolved.exportedBindings);
  const entries: Record<string, AnalyzedCapabilityEntry> = {};
  // Infer each exported entry's flat-catalog operations in total isolation.
  for (const [entryName, executeBinding] of resolved.entries) {
    entries[entryName] = Object.freeze({ name: entryName, operations: inferEntryOperations(sourceFile, executeBinding) });
  }
  // Omit ownerTeam when absent so AnalyzedCapabilityApp stays identical for unowned apps.
  const ownerTeamField = ownerTeam !== undefined ? { ownerTeam } : {};
  return Object.freeze({ name, version, ...ownerTeamField, entries: Object.freeze(entries) });
}

// Read and statically analyze a Capability App TypeScript file without executing authored code.
export function analyzeCapabilityAppFile(entryFile: string): AnalyzedCapabilityApp {
  const resolved = path.resolve(entryFile);
  // Missing source files must fail cleanly before compilation or bundling begins.
  if (!fs.existsSync(resolved)) {
    throw new Error(`Capability App source file not found: ${path.basename(resolved)}`);
  }
  return analyzeCapabilityAppSource(fs.readFileSync(resolved, "utf8"), resolved);
}

// Check whether one import statement imports the runtime `app` value or a namespace from `@fused/unified-app`.
function isCapabilityAppImport(stmt: ts.Statement): { hasApp: boolean; namespace?: string } {
  // Only value import declarations from `@fused/unified-app` can register a Capability App.
  if (!ts.isImportDeclaration(stmt) || stmt.importClause?.isTypeOnly) {
    return { hasApp: false };
  }
  const spec = extractStaticString(stmt.moduleSpecifier);
  const named = stmt.importClause?.namedBindings;
  // Ignore non-Fused imports and side-effect imports.
  if (spec !== "@fused/unified-app" || !named) {
    return { hasApp: false };
  }
  // Namespace imports (`import * as u from "@fused/unified-app"`) require checking `<ns>.app(...)`.
  if (ts.isNamespaceImport(named)) {
    return { hasApp: false, namespace: named.name.text };
  }
  // Ignore type-only specifiers (`import { type app }`) when detecting runtime `app(...)` usage.
  const hasApp = named.elements.some(
    (el) => !el.isTypeOnly && (el.propertyName ? el.propertyName.text : el.name.text) === "app",
  );
  return { hasApp };
}

// Statically detect whether TypeScript source text authors a Fused v1 Capability App (`app(...)`).
export function isCapabilityAppSourceText(sourceText: string, fileName = "app.ts"): boolean {
  const sourceFile = ts.createSourceFile(fileName, sourceText, ts.ScriptTarget.ES2022, true);
  const namespaces = new Set<string>();
  for (const stmt of sourceFile.statements) {
    const inspected = isCapabilityAppImport(stmt);
    // A runtime named `app` import from `@fused/unified-app` unambiguously identifies a v1 Capability App.
    if (inspected.hasApp) {
      return true;
    }
    // Record namespace imports so we can detect `export default <ns>.app(...)` next.
    if (inspected.namespace) {
      namespaces.add(inspected.namespace);
    }
  }
  // Without a namespace import, no capability app registration is present.
  if (namespaces.size === 0) {
    return false;
  }
  // Detect `export default <ns>.app(...)` when authored via namespace import.
  return sourceFile.statements.some(
    (stmt) =>
      ts.isExportAssignment(stmt) &&
      !stmt.isExportEquals &&
      ts.isCallExpression(unwrapExpression(stmt.expression)) &&
      isUnifiedCall((unwrapExpression(stmt.expression) as ts.CallExpression).expression, new Set<string>(), namespaces, "app"),
  );
}

// Statically detect whether a TypeScript source file authors a Fused v1 Capability App.
export function isCapabilityAppFile(entryFile: string): boolean {
  const resolved = path.resolve(entryFile);
  // Non-existent files cannot be auto-detected as capability apps.
  if (!fs.existsSync(resolved)) {
    return false;
  }
  return isCapabilityAppSourceText(fs.readFileSync(resolved, "utf8"), resolved);
}
