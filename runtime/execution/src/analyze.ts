import { createHash } from "node:crypto";
import ts from "typescript";
import { applyEntryRecoveryFields, compareUtf8, computePublicContractDigest, operationAliases, operationIdentifier } from "./aliases";
export { computePublicContractDigest };
import { parseGraphQLDocument, type GraphQLDocumentSummary } from "./graphql_ast";
import {
  manifestV2Digest,
  validateManifestV2,
  type ManifestV2,
  type ManifestV2AppDependency,
  type ManifestV2EntryDefinition,
  type ManifestV2LifecycleBinding,
  type ManifestV2OperationPin,
  type ManifestV2ServiceBinding,
  type ManifestV2TriggerBinding,
} from "./manifest_v2";
import { discoverProject, type DiscoverResult, type DiscoveredFunction, type DiscoveredNativeExport, type DiscoveredPolicy, type DiscoveredServiceRef } from "./project";
import {
  DEFAULT_COMPILER_REVISION,
  createVirtualProgram,
  diagAt,
  evalStaticValue,
  findObjectProp,
  resolveRelativeProjectPath,
  spanOf,
  staticPropertyName,
  toLogicalPath,
  toVirtualPath,
  unwrapExpression,
  type CompilerDiagnostic,
  type ProjectFiles,
  type SourceSpan,
} from "./virtual_fs";
import type { SelectedOperation } from "./bundle";

export interface ResolvedOperationContract {
  id: string;
  operation: string;
  stableKey: string;
  endpointId: string;
  protocol: string;
  contractDigest: string;
  protocolMeta?: Record<string, unknown>;
  selectors?: Record<string, unknown>;
  policy?: Record<string, unknown>;
  inputSchema?: Record<string, unknown>;
  outputSchema?: Record<string, unknown>;
}

export interface ResolvedServiceContract {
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
  operations: ResolvedOperationContract[];
}

export interface ResolvedAppContract {
  localId: string;
  name: string;
  targetFamilyId: string;
  versionConstraint: string;
  contractDigest: string;
  exports: Record<string, { inputSchema?: Record<string, unknown>; outputSchema?: Record<string, unknown> }>;
}

export interface AnalyzeRequest {
  files: ProjectFiles;
  entryFile?: string;
  disabledFeatures?: readonly string[];
  compilerRevision?: string;
  resolvedServices: readonly ResolvedServiceContract[];
  resolvedApps?: readonly ResolvedAppContract[];
  schemas?: Readonly<Record<string, { inputSchema: Record<string, unknown>; outputSchema: Record<string, unknown> }>>;
}

export interface OperationTrace {
  target: string;
  reason: string;
  chain: SourceSpan[];
}

export interface EntryAnalysisTrace {
  entryId: string;
  inferredOperationIds: string[];
  explicitUses: string[];
  unusedDeclaredUses: string[];
  directOperationIds: string[];
  transitiveOperationIds: string[];
  calledAppExports: string[];
  operationTraces: OperationTrace[];
  appExportTraces: OperationTrace[];
  graphqlDocuments: Array<GraphQLDocumentSummary & { operationId: string; span: SourceSpan }>;
}

export interface AnalyzeResult {
  discovery: DiscoverResult;
  manifest: ManifestV2;
  manifestDigest: string;
  diagnostics: CompilerDiagnostic[];
  entryTraces: Record<string, EntryAnalysisTrace>;
  admittedOperations: SelectedOperation[];
  admittedAppExports: Array<{ localId: string; exportPath: string }>;
}

interface HelperDef {
  id: string;
  file: string;
  node: ts.FunctionLikeDeclaration;
}

interface CallTargetInfo {
  service: string;
  operation: string;
}

interface RawEffects {
  operations: Array<{ service: string; operation: string; span: SourceSpan; reason: string; gql?: GraphQLDocumentSummary }>;
  dynamicOps: Array<{ span: SourceSpan; reason: string }>;
  appCalls: Array<{ localId: string; exportPath: string; span: SourceSpan; reason: string }>;
  helperCalls: Array<{ helperId: string; span: SourceSpan }>;
}

interface AliasScope {
  // Maps local identifier -> runtime root kind ("fused" | "services" | "userClient" | "app:<localId>" | "svc:<alias>" | "op:<svc>\0<op>" | "helper:<id>")
  vars: Map<string, string>;
}

interface ProjectIndex {
  files: Record<string, string>;
  program: ts.Program;
  helpers: Map<string, HelperDef>;
  exportedHelpers: Map<string, Map<string, string>>; // file -> exportName -> helperId
  importsByFile: Map<string, Map<string, { target: string; imported: string }>>; // file -> localName -> target
  fusedImportsByFile: Map<string, { fusedNames: Set<string>; servicesNames: Set<string>; nsNames: Set<string> }>;
  appVarsByFile: Map<string, Map<string, string>>; // file -> localName -> app localId
  svcAliasToKey: Map<string, string>;
  opAliasToKey: Map<string, Map<string, string>>; // serviceKey -> opAlias -> operationName
  opByPair: Map<string, { op: ResolvedOperationContract; svc: ResolvedServiceContract }>;
  opById: Map<string, { op: ResolvedOperationContract; svc: ResolvedServiceContract }>;
  appByLocalId: Map<string, ResolvedAppContract>;
  diagnostics: CompilerDiagnostic[];
}

const FORBIDDEN_GLOBALS = new Set([
  "require",
  "process",
  "document",
  "window",
  "XMLHttpRequest",
  "WebSocket",
  "Deno",
  "Bun",
]);

// Build lookup maps linking normalized aliases and exact (service, operation) keys to resolved pins.
function buildContractIndex(
  resolvedServices: readonly ResolvedServiceContract[],
  resolvedApps: readonly ResolvedAppContract[],
): Pick<ProjectIndex, "svcAliasToKey" | "opAliasToKey" | "opByPair" | "opById" | "appByLocalId"> {
  const svcKeys = resolvedServices.map((s) => s.serviceKey);
  const svcAliases = operationAliases(svcKeys, true);
  const svcAliasToKey = new Map<string, string>();
  const opAliasToKey = new Map<string, Map<string, string>>();
  const opByPair = new Map<string, { op: ResolvedOperationContract; svc: ResolvedServiceContract }>();
  const opById = new Map<string, { op: ResolvedOperationContract; svc: ResolvedServiceContract }>();
  for (const svc of resolvedServices) {
    svcAliasToKey.set(svcAliases.get(svc.serviceKey)!, svc.serviceKey);
    const opNames = svc.operations.map((o) => o.operation);
    const opAliases = operationAliases(opNames, false);
    const opMap = new Map<string, string>();
    for (const op of svc.operations) {
      opMap.set(opAliases.get(op.operation)!, op.operation);
      opByPair.set(`${svc.serviceKey}\u0000${op.operation}`, { op, svc });
      opById.set(op.id, { op, svc });
    }
    opAliasToKey.set(svc.serviceKey, opMap);
  }
  const appByLocalId = new Map<string, ResolvedAppContract>();
  for (const appDep of resolvedApps) {
    appByLocalId.set(appDep.localId, appDep);
  }
  return { svcAliasToKey, opAliasToKey, opByPair, opById, appByLocalId };
}

// Check if a variable declaration initializes a function expression or arrow function.
function functionLikeInitializer(stmt: ts.VariableDeclaration): ts.FunctionLikeDeclaration | null {
  if (!stmt.initializer) return null;
  const unwrapped = unwrapExpression(stmt.initializer);
  if (ts.isArrowFunction(unwrapped) || ts.isFunctionExpression(unwrapped)) return unwrapped;
  return null;
}

// Index module-level helper functions, imports, and Fused bindings across all project files.
function indexProjectFiles(
  program: ts.Program,
  files: Record<string, string>,
  discovery: DiscoverResult,
  index: ProjectIndex,
): void {
  const appNameToLocal = new Map<string, string>();
  for (const dep of index.appByLocalId.values()) {
    appNameToLocal.set(dep.name, dep.localId);
  }
  for (const rel of Object.keys(files)) {
    const sf = program.getSourceFile(toVirtualPath(rel));
    if (!sf) continue;
    indexFileImports(sf, rel, files, index);
    indexFileHelpers(sf, rel, index);
    indexFileAppVars(rel, discovery, appNameToLocal, index);
  }
}

// Record local relative imports and @fused/operations aliases for one source file.
function indexFileImports(
  sf: ts.SourceFile,
  rel: string,
  files: Record<string, string>,
  index: ProjectIndex,
): void {
  const localImports = new Map<string, { target: string; imported: string }>();
  const fusedInfo = { fusedNames: new Set<string>(), servicesNames: new Set<string>(), nsNames: new Set<string>() };
  for (const stmt of sf.statements) {
    if (!ts.isImportDeclaration(stmt) || !ts.isStringLiteral(stmt.moduleSpecifier) || !stmt.importClause?.namedBindings) continue;
    const spec = stmt.moduleSpecifier.text;
    if (spec === "@fused/operations") {
      recordOpsImport(stmt.importClause.namedBindings, fusedInfo);
      continue;
    }
    if (spec.startsWith("./") || spec.startsWith("../")) {
      const resolved = resolveRelativeProjectPath(spec, rel, files);
      if (resolved) recordRelativeImport(stmt.importClause.namedBindings, resolved, localImports);
    }
  }
  index.importsByFile.set(rel, localImports);
  index.fusedImportsByFile.set(rel, fusedInfo);
}

// Track renamed named/namespace imports from @fused/operations.
function recordOpsImport(
  bindings: ts.NamedImportBindings,
  info: { fusedNames: Set<string>; servicesNames: Set<string>; nsNames: Set<string> },
): void {
  if (ts.isNamespaceImport(bindings)) {
    info.nsNames.add(bindings.name.text);
    return;
  }
  for (const el of bindings.elements) {
    const orig = (el.propertyName ?? el.name).text;
    if (orig === "fused") info.fusedNames.add(el.name.text);
    if (orig === "services") info.servicesNames.add(el.name.text);
  }
}

// Track named and namespace imports pointing to sibling project files.
function recordRelativeImport(
  bindings: ts.NamedImportBindings,
  targetFile: string,
  out: Map<string, { target: string; imported: string }>,
): void {
  if (ts.isNamespaceImport(bindings)) {
    out.set(bindings.name.text, { target: targetFile, imported: "*" });
    return;
  }
  for (const el of bindings.elements) {
    const orig = (el.propertyName ?? el.name).text;
    out.set(el.name.text, { target: targetFile, imported: orig });
  }
}

// Index a single module statement if it defines a named or exported helper function.
function indexStatementHelper(stmt: ts.Statement, rel: string, index: ProjectIndex, exportsMap: Map<string, string>): void {
  if (ts.isFunctionDeclaration(stmt) && stmt.name && stmt.body) {
    const id = `${rel}#${stmt.name.text}`;
    index.helpers.set(id, { id, file: rel, node: stmt });
    if (stmt.modifiers?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword)) exportsMap.set(stmt.name.text, id);
    return;
  }
  if (!ts.isVariableStatement(stmt)) return;
  const isExported = !!stmt.modifiers?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword);
  for (const decl of stmt.declarationList.declarations) {
    if (!ts.isIdentifier(decl.name)) continue;
    const fn = functionLikeInitializer(decl);
    if (!fn) continue;
    const id = `${rel}#${decl.name.text}`;
    index.helpers.set(id, { id, file: rel, node: fn });
    if (isExported) exportsMap.set(decl.name.text, id);
  }
}

// Index top-level and exported helper function declarations inside one project file.
function indexFileHelpers(sf: ts.SourceFile, rel: string, index: ProjectIndex): void {
  const exportsMap = new Map<string, string>();
  for (const stmt of sf.statements) indexStatementHelper(stmt, rel, index, exportsMap);
  index.exportedHelpers.set(rel, exportsMap);
}

// Associate useApp(...) local variable names with their resolved app dependency localId.
function indexFileAppVars(
  rel: string,
  discovery: DiscoverResult,
  appNameToLocal: Map<string, string>,
  index: ProjectIndex,
): void {
  const map = new Map<string, string>();
  for (const appRef of discovery.apps) {
    // Skip app references declared in other files so local variable scopes stay file-isolated.
    if (appRef.span.file !== rel) continue;
    const localId = appNameToLocal.get(appRef.name) ?? appRef.localId;
    if (appRef.localId) map.set(appRef.localId, localId);
  }
  index.appVarsByFile.set(rel, map);
}

// Create the initial variable alias scope for a given file containing imports and app handles.
function initialScopeForFile(rel: string, index: ProjectIndex): AliasScope {
  const vars = new Map<string, string>();
  const fused = index.fusedImportsByFile.get(rel);
  if (fused) {
    for (const n of fused.fusedNames) vars.set(n, "fused");
    for (const n of fused.servicesNames) vars.set(n, "services");
    for (const n of fused.nsNames) vars.set(n, "opsNs");
  }
  const appVars = index.appVarsByFile.get(rel);
  if (appVars) {
    for (const [varName, localId] of appVars) vars.set(varName, `app:${localId}`);
  }
  const imports = index.importsByFile.get(rel);
  if (imports) {
    for (const [localName, info] of imports) {
      const targetExports = index.exportedHelpers.get(info.target);
      const helperId = targetExports?.get(info.imported);
      if (helperId) vars.set(localName, `helper:${helperId}`);
    }
  }
  return { vars };
}

// Clone an alias scope so block-local bindings never bleed into sibling branches.
function cloneScope(scope: AliasScope): AliasScope {
  return { vars: new Map(scope.vars) };
}

// Check whether a chain call wraps a connected-user helper returning a fused-equivalent client.
function isUserBoundFactory(base: { root: string; segments: string[] } | null): boolean {
  if (!base || (base.root !== "fused" && base.root !== "opsNs")) return false;
  const last = base.segments[base.segments.length - 1];
  return last === "forUserRef" || last === "forServiceUserRefs";
}

// Resolve an element access step using a static string literal or marking the chain dynamic.
function extendElementChain(
  base: { root: string; segments: string[]; dynamic: boolean },
  arg: ts.Expression | undefined,
): { root: string; segments: string[]; dynamic: boolean } {
  const keyVal = arg ? evalStaticValue(arg) : { ok: false as const };
  if (keyVal.ok && typeof keyVal.value === "string") {
    return { root: base.root, segments: [...base.segments, keyVal.value], dynamic: base.dynamic };
  }
  return { root: base.root, segments: base.segments, dynamic: true };
}

// Resolve a property/element chain (e.g. f.stripe.getCustomers) against the active alias scope.
function resolveChain(expr: ts.Expression, scope: AliasScope, index: ProjectIndex): { root: string; segments: string[]; dynamic: boolean } | null {
  const unwrapped = unwrapExpression(expr);
  if (ts.isIdentifier(unwrapped)) {
    const bound = scope.vars.get(unwrapped.text);
    return bound ? { root: bound, segments: [], dynamic: false } : null;
  }
  if (ts.isPropertyAccessExpression(unwrapped)) {
    const base = resolveChain(unwrapped.expression, scope, index);
    return base ? { root: base.root, segments: [...base.segments, unwrapped.name.text], dynamic: base.dynamic } : null;
  }
  if (ts.isElementAccessExpression(unwrapped)) {
    const base = resolveChain(unwrapped.expression, scope, index);
    return base ? extendElementChain(base, unwrapped.argumentExpression) : null;
  }
  if (ts.isCallExpression(unwrapped) && isUserBoundFactory(resolveChain(unwrapped.expression, scope, index))) {
    return { root: "fused", segments: [], dynamic: false };
  }
  return null;
}

type MatchedChain = { kind: "op"; service: string; operation: string } | { kind: "fetch" } | { kind: "callApp" } | { kind: "dynamic" } | null;

// Split a null-delimited "service\0operation" key into an exact operation match.
function splitOpKey(key: string | undefined): MatchedChain {
  const sep = key?.indexOf("\u0000") ?? -1;
  if (!key || sep < 0) return null;
  return { kind: "op", service: key.slice(0, sep), operation: key.slice(sep + 1) };
}

// Match a chain rooted at the fused facade object.
function matchFusedRoot(chain: { segments: string[]; dynamic: boolean }, index: ProjectIndex): MatchedChain {
  if (chain.segments.length === 1 && chain.segments[0] === "fetch") return { kind: "fetch" };
  if (chain.segments.length === 1 && chain.segments[0] === "callApp") return { kind: "callApp" };
  if (chain.dynamic) return { kind: "dynamic" };
  if (chain.segments.length !== 2) return null;
  const svcKey = index.svcAliasToKey.get(chain.segments[0]);
  const opName = svcKey ? index.opAliasToKey.get(svcKey)?.get(chain.segments[1]) : undefined;
  return svcKey && opName ? { kind: "op", service: svcKey, operation: opName } : null;
}

// Resolve a chain starting from fused/services/opsNs/svc/op aliases to an exact provider call or dynamic flag.
function matchProviderChain(chain: { root: string; segments: string[]; dynamic: boolean }, index: ProjectIndex): MatchedChain {
  if (chain.root === "op") return splitOpKey(chain.segments[0]);
  if (chain.root.startsWith("op:")) return splitOpKey(chain.root.slice(3));
  if (chain.root.startsWith("svc:")) return matchServiceRoot(chain.root.slice(4), chain, index);
  if (chain.root === "opsNs") return matchOpsNamespace(chain, index);
  if (chain.root === "fused") return matchFusedRoot(chain, index);
  if (chain.root === "services") {
    if (chain.dynamic) return { kind: "dynamic" };
    return chain.segments.length === 2 ? { kind: "op", service: chain.segments[0], operation: chain.segments[1] } : null;
  }
  return null;
}

// Match a chain rooted at a pre-bound service alias variable.
function matchServiceRoot(svcKey: string, chain: { segments: string[]; dynamic: boolean }, index: ProjectIndex): MatchedChain {
  if (chain.dynamic) return { kind: "dynamic" };
  const opName = index.opAliasToKey.get(svcKey)?.get(chain.segments[0] ?? "");
  return opName ? { kind: "op", service: svcKey, operation: opName } : null;
}

// Unwrap namespace imports (ops.fused.* or ops.services.*) and delegate matching.
function matchOpsNamespace(chain: { root: string; segments: string[]; dynamic: boolean }, index: ProjectIndex): MatchedChain {
  const head = chain.segments[0];
  if (head === "fused" || head === "services") {
    return matchProviderChain({ ...chain, root: head, segments: chain.segments.slice(1) }, index);
  }
  return null;
}

// Map a chain rooted directly at fused to its alias token.
function fusedRootToken(segments: string[], index: ProjectIndex): string | null {
  if (segments.length === 0) return "fused";
  if (segments.length !== 1) return null;
  if (index.svcAliasToKey.has(segments[0])) return `svc:${index.svcAliasToKey.get(segments[0])}`;
  return segments[0] === "fetch" ? "fusedFetch" : null;
}

// Resolve a chain directly to a binding token for variable alias tracking.
function tokenFromChain(chain: { root: string; segments: string[]; dynamic: boolean }, index: ProjectIndex): string | null {
  if (chain.root === "fused") return fusedRootToken(chain.segments, index);
  const matched = matchProviderChain(chain, index);
  if (matched?.kind === "op") return `op:${matched.service}\u0000${matched.operation}`;
  if (chain.segments.length === 0 && (chain.root.startsWith("app:") || chain.root.startsWith("helper:"))) return chain.root;
  return null;
}

// Compute a binding string for a variable assigned or destructured from an initializer expression.
function resolveBindingToken(expr: ts.Expression, scope: AliasScope, index: ProjectIndex): string | null {
  const unwrapped = unwrapExpression(expr);
  if (ts.isIdentifier(unwrapped)) {
    const helperKey = `${toLogicalPath(unwrapped.getSourceFile().fileName)}#${unwrapped.text}`;
    if (index.helpers.has(helperKey)) return `helper:${helperKey}`;
  }
  const chain = resolveChain(unwrapped, scope, index);
  return chain ? tokenFromChain(chain, index) : null;
}

// Extract a literal GraphQL document from a call's first argument object ({ query: ... }) when present.
function extractGraphQLFromCall(
  call: ts.CallExpression,
  sf: ts.SourceFile,
  diagnostics: CompilerDiagnostic[],
): GraphQLDocumentSummary | undefined {
  // Reuse the object-literal GraphQL extractor so direct calls and fused.fetch share identical parsing/diagnostics.
  return call.arguments[0] ? extractGraphQLFromObject(call.arguments[0], sf, diagnostics) : undefined;
}

// Inspect identifier call expressions for forbidden bare fetch() or eval().
function checkForbiddenCall(sf: ts.SourceFile, node: ts.CallExpression, scope: AliasScope, diagnostics: CompilerDiagnostic[]): void {
  if (node.expression.kind === ts.SyntaxKind.ImportKeyword) {
    diagnostics.push(diagAt(sf, node, "forbidden_dynamic_import", "Dynamic import() is forbidden in v2 apps"));
    return;
  }
  if (!ts.isIdentifier(node.expression)) return;
  const name = node.expression.text;
  if (name === "fetch" && !scope.vars.has("fetch")) {
    diagnostics.push(diagAt(sf, node, "forbidden_fetch", "Arbitrary fetch() is forbidden in v2 apps; use fused.fetch or typed service bindings"));
  }
  if (name === "eval") {
    diagnostics.push(diagAt(sf, node, "forbidden_eval", "eval() is forbidden in v2 apps"));
  }
}

// Return whether a node constructs Function dynamically or accesses globalThis.fetch.
function isForbiddenHostAccess(node: ts.Node): { code: string; message: string } | null {
  if (ts.isNewExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === "Function") {
    return { code: "forbidden_function_constructor", message: "new Function() is forbidden in v2 apps" };
  }
  if (ts.isPropertyAccessExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === "globalThis" && node.name.text === "fetch") {
    return { code: "forbidden_fetch", message: "globalThis.fetch is forbidden in v2 apps" };
  }
  return null;
}

// Record forbidden global effects (bare fetch, eval, new Function, dynamic import, host globals).
function checkForbiddenEffects(sf: ts.SourceFile, node: ts.Node, scope: AliasScope, diagnostics: CompilerDiagnostic[]): void {
  if (ts.isCallExpression(node)) checkForbiddenCall(sf, node, scope, diagnostics);
  const access = isForbiddenHostAccess(node);
  if (access) diagnostics.push(diagAt(sf, node, access.code, access.message));
  if (ts.isIdentifier(node) && FORBIDDEN_GLOBALS.has(node.text) && !scope.vars.has(node.text) && !isPropertyNameNode(node)) {
    diagnostics.push(diagAt(sf, node, "forbidden_host_global", `Host global "${node.text}" is forbidden in v2 apps`));
  }
}

// Distinguish object property names from actual global identifier reads.
function isPropertyNameNode(node: ts.Identifier): boolean {
  const parent = node.parent;
  if (!parent) return false;
  if (ts.isPropertyAccessExpression(parent) && parent.name === node) return true;
  if (ts.isPropertyAssignment(parent) && parent.name === node) return true;
  if (ts.isMethodDeclaration(parent) && parent.name === node) return true;
  return false;
}

// Read a literal string property from an object literal expression if present.
function readLiteralProp(obj: ts.ObjectLiteralExpression, key: string): string | null {
  const init = findObjectProp(obj, key);
  // Missing or non-literal property values cannot prove static operation routing.
  if (!init) return null;
  const val = evalStaticValue(init);
  return val.ok && typeof val.value === "string" ? val.value : null;
}

// Analyze a single fused.fetch({ service, operation }) call expression.
function inspectFusedFetch(
  sf: ts.SourceFile,
  call: ts.CallExpression,
  effects: RawEffects,
  index: ProjectIndex,
): void {
  const arg = call.arguments[0] ? unwrapExpression(call.arguments[0]) : undefined;
  // Spread assignments or non-literal requests can overwrite service/operation dynamically.
  if (!arg || !ts.isObjectLiteralExpression(arg) || arg.properties.some(ts.isSpreadAssignment)) {
    effects.dynamicOps.push({ span: spanOf(sf, call), reason: "dynamic or spread fused.fetch request" });
    return;
  }
  const service = readLiteralProp(arg, "service");
  const operation = readLiteralProp(arg, "operation");
  // Both target fields must resolve to static literals unless bounded by explicit uses: [...].
  if (!service || !operation) {
    effects.dynamicOps.push({ span: spanOf(sf, call), reason: "dynamic service or operation in fused.fetch" });
    return;
  }
  const inputExpr = findObjectProp(arg, "input");
  const gql = inputExpr ? extractGraphQLFromObject(inputExpr, sf, index.diagnostics) : undefined;
  effects.operations.push({ service, operation, span: spanOf(sf, call), reason: "fused.fetch", gql });
}

// Parse a literal GraphQL query field from an input object expression if present.
function extractGraphQLFromObject(
  expr: ts.Expression,
  sf: ts.SourceFile,
  diagnostics: CompilerDiagnostic[],
): GraphQLDocumentSummary | undefined {
  const obj = unwrapExpression(expr);
  // Non-object arguments carry no inline { query } GraphQL document to inspect.
  if (!ts.isObjectLiteralExpression(obj)) return undefined;
  const queryInit = findObjectProp(obj, "query");
  // Calls without a literal query field are ordinary non-GraphQL operations.
  if (!queryInit) return undefined;
  const val = evalStaticValue(queryInit);
  // Dynamic query strings cannot be statically parsed for root field metadata.
  if (!val.ok || typeof val.value !== "string") return undefined;
  try {
    return parseGraphQLDocument(val.value);
  } catch (err) {
    diagnostics.push(diagAt(sf, queryInit, "invalid_graphql_document", err instanceof Error ? err.message : String(err)));
    return undefined;
  }
}

// Resolve one destructured object-binding property against a base fused/service chain.
function bindDestructuredElement(
  el: ts.BindingElement,
  baseChain: { root: string; segments: string[]; dynamic: boolean } | null,
  scope: AliasScope,
  index: ProjectIndex,
): void {
  if (!ts.isIdentifier(el.name)) return;
  const propName = el.propertyName && ts.isIdentifier(el.propertyName) ? el.propertyName.text : el.name.text;
  const token = destructuredToken(baseChain, propName, index);
  scope.vars.set(el.name.text, token ?? "local");
}

// Compute the alias token produced by destructuring one property from a fused or service object.
function destructuredToken(
  baseChain: { root: string; segments: string[]; dynamic: boolean } | null,
  propName: string,
  index: ProjectIndex,
): string | null {
  if (!baseChain) return null;
  if (baseChain.root === "fused" && index.svcAliasToKey.has(propName)) return `svc:${index.svcAliasToKey.get(propName)}`;
  if (baseChain.root === "fused" && propName === "fetch") return "fusedFetch";
  if (baseChain.root.startsWith("svc:")) {
    const svcKey = baseChain.root.slice(4);
    const opName = index.opAliasToKey.get(svcKey)?.get(propName);
    return opName ? `op:${svcKey}\u0000${opName}` : null;
  }
  return null;
}

// Record variable alias or destructuring bindings introduced by a declaration.
function recordVariableBindings(decl: ts.VariableDeclaration, scope: AliasScope, index: ProjectIndex): void {
  if (!decl.initializer) return;
  if (ts.isIdentifier(decl.name)) {
    scope.vars.set(decl.name.text, resolveBindingToken(decl.initializer, scope, index) ?? "local");
    return;
  }
  if (!ts.isObjectBindingPattern(decl.name)) return;
  const baseChain = resolveChain(decl.initializer, scope, index);
  for (const el of decl.name.elements) bindDestructuredElement(el, baseChain, scope, index);
}

// Check whether a node starts a nested function scope that should shadow outer bindings.
function isNestedFunctionNode(node: ts.Node, root: ts.Node): node is ts.FunctionDeclaration | ts.FunctionExpression | ts.ArrowFunction | ts.MethodDeclaration {
  return node !== root && (ts.isFunctionDeclaration(node) || ts.isFunctionExpression(node) || ts.isArrowFunction(node) || ts.isMethodDeclaration(node));
}

// Walk one AST subtree across all branches and callbacks, collecting direct operations, app calls, and helper calls.
function collectEffects(
  sf: ts.SourceFile,
  root: ts.Node,
  initialScope: AliasScope,
  index: ProjectIndex,
): RawEffects {
  const effects: RawEffects = { operations: [], dynamicOps: [], appCalls: [], helperCalls: [] };
  const rel = toLogicalPath(sf.fileName);
  // Traverse statements and expressions while isolating nested block and callback scopes.
  function visit(node: ts.Node, scope: AliasScope): void {
    checkForbiddenEffects(sf, node, scope, index.diagnostics);
    // Block statements introduce a cloned lexical scope so inner bindings cannot leak out.
    if (ts.isBlock(node)) {
      const blockScope = cloneScope(scope);
      for (const stmt of node.statements) visit(stmt, blockScope);
      return;
    }
    // Visit initializers before recording new variable aliases so RHS resolves in the prior scope.
    if (ts.isVariableDeclaration(node)) {
      if (node.initializer) visit(node.initializer, scope);
      recordVariableBindings(node, scope, index);
      return;
    }
    // Nested functions shadow parameter identifiers before inspecting their bodies.
    if (isNestedFunctionNode(node, root)) {
      visitNestedFunction(node, scope, visit);
      return;
    }
    if (ts.isCallExpression(node)) inspectCall(sf, node, rel, scope, effects, index);
    ts.forEachChild(node, (child) => visit(child, scope));
  }
  visit(root, initialScope);
  return effects;
}

// Shadow parameter names in a nested callback scope before traversing its body.
function visitNestedFunction(
  node: ts.FunctionDeclaration | ts.FunctionExpression | ts.ArrowFunction | ts.MethodDeclaration,
  scope: AliasScope,
  visit: (child: ts.Node, inner: AliasScope) => void,
): void {
  const fnScope = cloneScope(scope);
  for (const param of node.parameters) {
    if (ts.isIdentifier(param.name)) fnScope.vars.set(param.name.text, "local");
  }
  if (node.body) visit(node.body, fnScope);
}

// Resolve a bare identifier call against bound fusedFetch or known helper functions.
function inspectIdentifierCall(
  sf: ts.SourceFile,
  call: ts.CallExpression,
  ident: string,
  rel: string,
  scope: AliasScope,
  effects: RawEffects,
  index: ProjectIndex,
): boolean {
  const bound = scope.vars.get(ident);
  if (bound === "fusedFetch") {
    inspectFusedFetch(sf, call, effects, index);
    return true;
  }
  if (bound?.startsWith("helper:")) {
    effects.helperCalls.push({ helperId: bound.slice(7), span: spanOf(sf, call) });
    return true;
  }
  const localId = `${rel}#${ident}`;
  if (index.helpers.has(localId)) {
    effects.helperCalls.push({ helperId: localId, span: spanOf(sf, call) });
    return true;
  }
  return false;
}

// Record a matched provider operation, dynamic target, fetch, or callApp effect.
function recordMatchedCall(
  sf: ts.SourceFile,
  call: ts.CallExpression,
  matched: NonNullable<MatchedChain>,
  effects: RawEffects,
  index: ProjectIndex,
): void {
  if (matched.kind === "dynamic") {
    effects.dynamicOps.push({ span: spanOf(sf, call), reason: "dynamic provider selection" });
    return;
  }
  if (matched.kind === "fetch") {
    inspectFusedFetch(sf, call, effects, index);
    return;
  }
  if (matched.kind === "callApp") {
    const aliasArg = call.arguments[0] ? evalStaticValue(call.arguments[0]) : { ok: false as const };
    if (aliasArg.ok && typeof aliasArg.value === "string") {
      effects.appCalls.push({ localId: aliasArg.value, exportPath: "*", span: spanOf(sf, call), reason: "fused.callApp" });
    }
    return;
  }
  const gql = extractGraphQLFromCall(call, sf, index.diagnostics);
  effects.operations.push({ service: matched.service, operation: matched.operation, span: spanOf(sf, call), reason: "binding", gql });
}

// Inspect one call expression for provider operations, dynamic targets, cross-app calls, or helper invocations.
function inspectCall(
  sf: ts.SourceFile,
  call: ts.CallExpression,
  rel: string,
  scope: AliasScope,
  effects: RawEffects,
  index: ProjectIndex,
): void {
  const expr = unwrapExpression(call.expression);
  if (ts.isIdentifier(expr) && inspectIdentifierCall(sf, call, expr.text, rel, scope, effects, index)) return;
  const chain = resolveChain(expr, scope, index);
  if (!chain) return;
  if (chain.root.startsWith("app:") && chain.segments.length > 0) {
    effects.appCalls.push({ localId: chain.root.slice(4), exportPath: chain.segments.join("."), span: spanOf(sf, call), reason: "useApp" });
    return;
  }
  const matched = matchProviderChain(chain, index);
  if (matched) recordMatchedCall(sf, call, matched, effects, index);
}

// Find the AST execute handler node matching a discovered useFunction span.
function findFunctionBodyNode(fn: DiscoveredFunction, program: ts.Program): { sf: ts.SourceFile; body: ts.Node } | null {
  const sf = program.getSourceFile(toVirtualPath(fn.span.file));
  // Missing source files cannot provide an AST execute body for effect analysis.
  if (!sf) return null;
  let found: ts.Node | null = null;
  // Locate the exact useFunction() call span and extract its execute property or method node.
  function visit(node: ts.Node): void {
    // Stop descending once the matching function declaration node is captured.
    if (found) return;
    // Reuse matchesSpan so function discovery and callback matching share identical span semantics.
    if (ts.isCallExpression(node) && matchesSpan(sf!, node, fn.span)) {
      const arg = node.arguments[0] ? unwrapExpression(node.arguments[0]) : undefined;
      // Extract the execute handler when present, falling back to the enclosing config object literal.
      if (arg && ts.isObjectLiteralExpression(arg)) {
        const execProp = arg.properties.find((p) => (ts.isPropertyAssignment(p) || ts.isMethodDeclaration(p)) && staticPropertyName(p.name) === "execute");
        found = execProp ?? arg;
      }
    }
    ts.forEachChild(node, visit);
  }
  visit(sf);
  return found ? { sf, body: found } : null;
}

// Check whether a node's starting position matches the expected 1-based source span.
function matchesSpan(sf: ts.SourceFile, node: ts.Node, span: SourceSpan): boolean {
  const sp = spanOf(sf, node);
  return sp.line === span.line && sp.column === span.column;
}

// Return the AST callback body when a node matches a trigger or webhook hook registration span.
function matchCallbackNode(
  node: ts.Node,
  sf: ts.SourceFile,
  span: SourceSpan,
  argIndex: number,
  hookKey: string | null,
): ts.Node | null {
  // Match trigger or connect calls directly by their recorded call-expression start span.
  if (ts.isCallExpression(node)) {
    return matchesSpan(sf, node, span) ? (node.arguments[argIndex] ?? node) : null;
  }
  // Webhook hooks may be written as property assignments or method-shorthand declarations.
  if (!hookKey || (!ts.isPropertyAssignment(node) && !ts.isMethodDeclaration(node))) return null;
  // Require the hook property name to match so sibling hooks never resolve to the wrong callback.
  if (staticPropertyName(node.name) !== hookKey) return null;
  if (!matchesSpan(sf, node, span)) return null;
  return ts.isPropertyAssignment(node) ? node.initializer : node;
}

// Find the AST callback node for a trigger or lifecycle registration at a known span.
function findCallbackNode(span: SourceSpan, argIndex: number, hookKey: string | null, program: ts.Program): { sf: ts.SourceFile; body: ts.Node } | null {
  const sf = program.getSourceFile(toVirtualPath(span.file));
  // Missing source files cannot supply a callback AST node for effect tracing.
  if (!sf) return null;
  let found: ts.Node | null = null;
  // Walk the source file until the exact registration span for this trigger or hook is found.
  function visit(node: ts.Node): void {
    // Stop scanning once the target callback node has been located.
    if (found) return;
    found = matchCallbackNode(node, sf!, span, argIndex, hookKey);
    // Avoid recursing into children after a match is recorded.
    if (found) return;
    ts.forEachChild(node, visit);
  }
  visit(sf);
  return found ? { sf, body: found } : null;
}

interface ExpansionState {
  directOps: Set<string>;
  transitiveOps: Set<string>;
  calledAppExports: Set<string>;
  opTraces: OperationTrace[];
  appTraces: OperationTrace[];
  gqlDocs: EntryAnalysisTrace["graphqlDocuments"];
  visitedHelpers: Set<string>;
}

// Resolve and record direct or transitive provider operation calls discovered in an AST subtree.
function recordRawOperations(
  ops: RawEffects["operations"],
  chain: SourceSpan[],
  isDirect: boolean,
  acc: ExpansionState,
  index: ProjectIndex,
): void {
  for (const opCall of ops) {
    const found = index.opByPair.get(`${opCall.service}\u0000${opCall.operation}`);
    if (!found) {
      index.diagnostics.push({
        code: "unknown_operation",
        severity: "error",
        message: `Service/operation verification failed: ${opCall.service}.${opCall.operation} is not resolved`,
        span: opCall.span,
      });
      continue;
    }
    const id = found.op.id;
    if (isDirect) acc.directOps.add(id);
    acc.transitiveOps.add(id);
    acc.opTraces.push({ target: id, reason: opCall.reason, chain: [...chain, opCall.span] });
    if (opCall.gql) acc.gqlDocs.push({ ...opCall.gql, operationId: id, span: opCall.span });
  }
}

// Enforce that every provable operation falls inside declared uses: [...] when specified.
function verifyUsesUpperBound(
  inferred: string[],
  explicitUses: string[],
  explicitSet: Set<string>,
  opTraces: OperationTrace[],
  sf: ts.SourceFile,
  index: ProjectIndex,
): void {
  if (explicitUses.length === 0) return;
  for (const opId of inferred) {
    if (explicitSet.has(opId)) continue;
    const trace = opTraces.find((t) => t.target === opId);
    index.diagnostics.push({
      code: "operation_outside_uses",
      severity: "error",
      message: `Provable operation "${opId}" is outside declared uses: [...] bound`,
      span: trace?.chain[trace.chain.length - 1] ?? { file: toLogicalPath(sf.fileName), line: 1, column: 1 },
    });
  }
}

// Recursively follow helper calls with cycle detection while accumulating source-span chains.
function expandRawEffects(
  raw: RawEffects,
  chain: SourceSpan[],
  isDirect: boolean,
  explicitUses: string[],
  acc: ExpansionState,
  index: ProjectIndex,
): void {
  recordRawOperations(raw.operations, chain, isDirect, acc, index);
  if (explicitUses.length === 0) {
    for (const dyn of raw.dynamicOps) {
      index.diagnostics.push({ code: "unresolved_dynamic_operation", severity: "error", message: `Unresolved ${dyn.reason}; declare explicit uses: [...] to bound it`, span: dyn.span });
    }
  }
  for (const appCall of raw.appCalls) {
    const expKey = `${appCall.localId}.${appCall.exportPath}`;
    acc.calledAppExports.add(expKey);
    acc.appTraces.push({ target: expKey, reason: appCall.reason, chain: [...chain, appCall.span] });
  }
  expandHelperCalls(raw.helperCalls, chain, explicitUses, acc, index);
}

// Expand each unvisited helper call once to prevent infinite recursion across mutual helpers.
function expandHelperCalls(
  helperCalls: RawEffects["helperCalls"],
  chain: SourceSpan[],
  explicitUses: string[],
  acc: ExpansionState,
  index: ProjectIndex,
): void {
  for (const hc of helperCalls) {
    if (acc.visitedHelpers.has(hc.helperId)) continue;
    acc.visitedHelpers.add(hc.helperId);
    const helper = index.helpers.get(hc.helperId);
    const hsf = helper?.node.body ? index.program.getSourceFile(toVirtualPath(helper.file)) : undefined;
    if (!helper?.node.body || !hsf) continue;
    const hEffects = collectEffects(hsf, helper.node.body, initialScopeForFile(helper.file, index), index);
    expandRawEffects(hEffects, [...chain, hc.span], false, explicitUses, acc, index);
  }
}

// Transitively expand helper calls with cycle detection while preserving source-span chains.
function expandEntryEffects(
  entryId: string,
  sf: ts.SourceFile,
  body: ts.Node,
  explicitUses: string[],
  index: ProjectIndex,
): EntryAnalysisTrace {
  const acc: ExpansionState = {
    directOps: new Set(),
    transitiveOps: new Set(),
    calledAppExports: new Set(),
    opTraces: [],
    appTraces: [],
    gqlDocs: [],
    visitedHelpers: new Set(),
  };
  const rootEffects = collectEffects(sf, body, initialScopeForFile(toLogicalPath(sf.fileName), index), index);
  expandRawEffects(rootEffects, [], true, explicitUses, acc, index);
  const inferred = [...acc.transitiveOps].sort(compareUtf8);
  const explicitSet = new Set(resolveExplicitUses(explicitUses, index, sf));
  verifyUsesUpperBound(inferred, explicitUses, explicitSet, acc.opTraces, sf, index);
  return {
    entryId,
    inferredOperationIds: inferred,
    explicitUses: [...explicitSet].sort(compareUtf8),
    unusedDeclaredUses: [...explicitSet].filter((id) => !acc.transitiveOps.has(id)).sort(compareUtf8),
    directOperationIds: [...acc.directOps].sort(compareUtf8),
    transitiveOperationIds: [...new Set([...inferred, ...explicitSet])].sort(compareUtf8),
    calledAppExports: [...acc.calledAppExports].sort(compareUtf8),
    operationTraces: acc.opTraces,
    appExportTraces: acc.appTraces,
    graphqlDocuments: acc.gqlDocs,
  };
}

// Resolve explicit uses entries formatted as operation IDs or "service.operation" strings.
function resolveExplicitUses(uses: string[], index: ProjectIndex, sf: ts.SourceFile): string[] {
  const ids: string[] = [];
  for (const item of uses) {
    if (index.opById.has(item)) {
      ids.push(item);
      continue;
    }
    const dot = item.lastIndexOf(".");
    if (dot > 0) {
      const pair = `${item.slice(0, dot)}\u0000${item.slice(dot + 1)}`;
      const found = index.opByPair.get(pair);
      if (found) {
        ids.push(found.op.id);
        continue;
      }
    }
    index.diagnostics.push({
      code: "unknown_declared_use",
      severity: "error",
      message: `Declared use "${item}" does not match any resolved operation`,
      span: { file: toLogicalPath(sf.fileName), line: 1, column: 1 },
    });
  }
  return ids;
}

// Find a resolved service matching an exact serviceKey or declared localId.
function findResolvedService(
  resolvedServices: readonly ResolvedServiceContract[],
  ref: string,
): ResolvedServiceContract | undefined {
  return resolvedServices.find((s) => s.serviceKey === ref || s.localId === ref);
}

// Resolve a discovered native export target against exact service/operation keys or normalized aliases.
function resolveNativeOperation(
  nat: DiscoveredNativeExport,
  resolvedServices: readonly ResolvedServiceContract[],
  index: ProjectIndex,
): { op: ResolvedOperationContract; svc: ResolvedServiceContract } | null {
  const exact = index.opByPair.get(`${nat.serviceRef}\u0000${nat.operation}`);
  // Prefer an exact (serviceRef, operation) pair match before attempting alias resolution.
  if (exact) return exact;
  const svcKey = resolveNativeServiceKey(nat.serviceRef, resolvedServices, index);
  // Return null when the service ref cannot be matched to any resolved service contract.
  if (!svcKey) return null;
  const exactBySvc = index.opByPair.get(`${svcKey}\u0000${nat.operation}`);
  // Prefer an exact provider operation name once the service key is resolved.
  if (exactBySvc) return exactBySvc;
  const opName = index.opAliasToKey.get(svcKey)?.get(nat.operation);
  // Fall back to the normalized camelCase operation alias exposed on ServiceRef handles.
  return opName ? (index.opByPair.get(`${svcKey}\u0000${opName}`) ?? null) : null;
}

// Extract the trailing slug segment from a scoped service key (e.g. "@public/jira" -> "jira").
function serviceKeySlug(serviceKey: string): string {
  return serviceKey.slice(serviceKey.lastIndexOf("/") + 1);
}

// Match a native export's service ref by alias, localId, exact serviceKey, or slug suffix.
function resolveNativeServiceKey(
  serviceRef: string,
  resolvedServices: readonly ResolvedServiceContract[],
  index: ProjectIndex,
): string | null {
  const byAlias = index.svcAliasToKey.get(serviceRef);
  // Prefer the deterministic alias map so collisions match Registry naming.
  if (byAlias) return byAlias;
  const byId = findResolvedService(resolvedServices, serviceRef);
  // Match exact serviceKey or localId declarations before falling back to slug suffixes.
  if (byId) return byId.serviceKey;
  const slugMatch = resolvedServices.find((s) => serviceKeySlug(s.serviceKey) === serviceRef);
  // Allow bare slug references (e.g. "jira" for "@public/jira") when unambiguous.
  if (slugMatch) return slugMatch.serviceKey;
  // Last resort: match the normalized identifier alias form of the service ref.
  return index.svcAliasToKey.get(operationIdentifier(serviceRef, "service")) ?? null;
}

// Convert resolved native service operation exports into Manifest v2 kind: "native" entries and traces.
function analyzeNativeEntries(
  discovery: DiscoverResult,
  request: AnalyzeRequest,
  index: ProjectIndex,
  entries: ManifestV2EntryDefinition[],
  entryTraces: Record<string, EntryAnalysisTrace>,
  usedOpIds: Set<string>,
): void {
  for (const nat of discovery.nativeExports) {
    const found = resolveNativeOperation(nat, request.resolvedServices, index);
    // Reject unresolved native exports loudly so Manifest v2 never emits dangling nativeOperationId pins.
    if (!found) {
      index.diagnostics.push({
        code: "unknown_operation",
        severity: "error",
        message: `Service/operation verification failed: ${nat.serviceRef}.${nat.operation} is not resolved`,
        span: nat.span,
      });
      continue;
    }
    const opId = found.op.id;
    usedOpIds.add(opId);
    entryTraces[nat.id] = {
      ...emptyTrace(nat.id),
      inferredOperationIds: [opId],
      directOperationIds: [opId],
      transitiveOperationIds: [opId],
      operationTraces: [{ target: opId, reason: "native_export", chain: [nat.span] }],
    };
    entries.push(toManifestNativeEntry(nat, found.op, request, discovery));
  }
}

// Build one Manifest v2 entry record for an exported native service operation.
function toManifestNativeEntry(
  nat: DiscoveredNativeExport,
  op: ResolvedOperationContract,
  request: AnalyzeRequest,
  discovery: DiscoverResult,
): ManifestV2EntryDefinition {
  const override = request.schemas?.[nat.id];
  return {
    id: nat.id,
    kind: "native",
    nativeOperationId: op.id,
    // Prefer caller-supplied schemas, then resolved operation contracts, then a generic object schema.
    inputSchema: override?.inputSchema ?? op.inputSchema ?? { type: "object" },
    outputSchema: override?.outputSchema ?? op.outputSchema ?? { type: "object" },
    idempotency: discovery.identity?.idempotency ?? "on",
    snapshot: false,
    directOperationIds: [op.id],
    transitiveOperationIds: [op.id],
    calledAppExports: [],
    approvedEntryCalls: [],
    sourceSpan: nat.span,
  };
}

// Build Manifest v2 entry records and traces for all discovered useFunction declarations.
function analyzeFunctionEntries(
  discovery: DiscoverResult,
  request: AnalyzeRequest,
  index: ProjectIndex,
  entryTraces: Record<string, EntryAnalysisTrace>,
  usedOpIds: Set<string>,
  usedAppExports: Map<string, Set<string>>,
): ManifestV2EntryDefinition[] {
  const entries: ManifestV2EntryDefinition[] = [];
  for (const fn of discovery.functions) {
    const loc = findFunctionBodyNode(fn, index.program);
    const trace = loc ? expandEntryEffects(fn.id, loc.sf, loc.body, fn.uses ?? [], index) : emptyTrace(fn.id);
    entryTraces[fn.id] = trace;
    for (const opId of trace.transitiveOperationIds) usedOpIds.add(opId);
    recordAppExports(trace.calledAppExports, usedAppExports);
    entries.push(toManifestFunctionEntry(fn, trace, request, discovery));
  }
  return entries;
}

// Convert one analyzed function and its optional pre-extracted schemas into a Manifest v2 entry.
function toManifestFunctionEntry(
  fn: DiscoveredFunction,
  trace: EntryAnalysisTrace,
  request: AnalyzeRequest,
  discovery: DiscoverResult,
): ManifestV2EntryDefinition {
  const schemas = request.schemas?.[fn.id] ?? { inputSchema: { type: "object" }, outputSchema: { type: "object" } };
  const entry: ManifestV2EntryDefinition = {
    id: fn.id,
    kind: "function",
    handlerId: fn.id,
    inputSchema: schemas.inputSchema,
    outputSchema: schemas.outputSchema,
    idempotency: fn.idempotency ?? discovery.identity?.idempotency ?? "on",
    directOperationIds: trace.directOperationIds,
    transitiveOperationIds: trace.transitiveOperationIds,
    calledAppExports: trace.calledAppExports,
    approvedEntryCalls: [],
    sourceSpan: fn.span,
  };
  if (fn.description !== undefined) entry.description = fn.description;
  if (fn.searchable.length > 0) entry.searchable = fn.searchable;
  // Nested app calls are ineligible for implicit automatic step recovery, so downgrade defaulted entries
  // while preserving explicit author stepRecovery: true / snapshot: true for plan-time rejection.
  if (!fn.stepRecoveryExplicit && trace.calledAppExports.length > 0 && fn.stepRecovery === true) {
    // Retain an authored recovery policy if supplied, omitting only the auto-synthesized default policy.
    const downgraded = {
      stepRecovery: false,
      snapshot: false,
      recovery: fn.recoveryExplicit ? fn.recovery : undefined,
    };
    applyEntryRecoveryFields(entry, downgraded);
    return entry;
  }
  // Share recovery/snapshot emission rules with the runtime bundle fallback entry builder.
  applyEntryRecoveryFields(entry, fn);
  return entry;
}

// Analyze all discovered useEvent trigger handlers and emit their Manifest v2 bindings.
function analyzeTriggerEntries(
  discovery: DiscoverResult,
  index: ProjectIndex,
  entries: ManifestV2EntryDefinition[],
  entryTraces: Record<string, EntryAnalysisTrace>,
  usedOpIds: Set<string>,
): ManifestV2TriggerBinding[] {
  const triggers: ManifestV2TriggerBinding[] = [];
  for (const trg of discovery.triggers) {
    const entryId = `entry_${trg.id}`;
    // Use the recorded callback index (2 for 3-arg form, 3 for 4-arg { id } options form).
    const loc = findCallbackNode(trg.span, trg.callbackArgIndex, null, index.program);
    const trace = loc ? expandEntryEffects(entryId, loc.sf, loc.body, [], index) : emptyTrace(entryId);
    entryTraces[entryId] = trace;
    for (const opId of trace.transitiveOperationIds) usedOpIds.add(opId);
    entries.push(toManifestHookEntry(entryId, "trigger", trace, trg.span, discovery));
    triggers.push({ id: trg.id, kind: "event", sourceRef: trg.serviceRef, eventName: trg.eventName, handlerEntryId: entryId, operationIds: trace.transitiveOperationIds });
  }
  return triggers;
}

// Analyze all discovered useConnect/useWebhook lifecycle handlers and emit their Manifest v2 bindings.
function analyzeLifecycleEntries(
  discovery: DiscoverResult,
  request: AnalyzeRequest,
  index: ProjectIndex,
  entries: ManifestV2EntryDefinition[],
  entryTraces: Record<string, EntryAnalysisTrace>,
  usedOpIds: Set<string>,
): ManifestV2LifecycleBinding[] {
  const lifecycle: ManifestV2LifecycleBinding[] = [];
  for (const lc of discovery.lifecycle) {
    const svcMatch = findResolvedService(request.resolvedServices, lc.serviceRef);
    const entryId = `entry_lc_${lc.phase}_${lifecycle.length + 1}`;
    // Locate the connect callback directly at arg 1, or the matching register/remove webhook hook property.
    const loc = lc.phase === "connect"
      ? findCallbackNode(lc.span, 1, null, index.program)
      : findCallbackNode(lc.span, 0, lc.phase === "webhook_register" ? "register" : "remove", index.program);
    const trace = loc ? expandEntryEffects(entryId, loc.sf, loc.body, [], index) : emptyTrace(entryId);
    entryTraces[entryId] = trace;
    for (const opId of trace.transitiveOperationIds) usedOpIds.add(opId);
    entries.push(toManifestHookEntry(entryId, "lifecycle", trace, lc.span, discovery));
    lifecycle.push({ phase: lc.phase, serviceLocalId: svcMatch?.localId ?? lc.serviceRef, handlerEntryId: entryId, operationIds: trace.transitiveOperationIds });
  }
  return lifecycle;
}

// Build a trigger or lifecycle Manifest v2 entry record from an analyzed hook trace.
function toManifestHookEntry(
  entryId: string,
  kind: "trigger" | "lifecycle",
  trace: EntryAnalysisTrace,
  span: SourceSpan,
  discovery: DiscoverResult,
): ManifestV2EntryDefinition {
  return {
    id: entryId,
    kind,
    handlerId: entryId,
    inputSchema: { type: "object" },
    outputSchema: { type: "object" },
    idempotency: discovery.identity?.idempotency ?? "on",
    directOperationIds: trace.directOperationIds,
    transitiveOperationIds: trace.transitiveOperationIds,
    calledAppExports: trace.calledAppExports,
    approvedEntryCalls: [],
    sourceSpan: span,
  };
}

// Build Manifest v2 operation pins and admitted binding list from the analyzed operation ID union.
function buildOperationPins(
  usedOpIds: Set<string>,
  entryTraces: Record<string, EntryAnalysisTrace>,
  index: ProjectIndex,
): { operations: ManifestV2OperationPin[]; admittedOperations: SelectedOperation[] } {
  const gqlByOp = collectGraphQLSummaries(entryTraces);
  const operations: ManifestV2OperationPin[] = [];
  const admittedOperations: SelectedOperation[] = [];
  for (const opId of [...usedOpIds].sort(compareUtf8)) {
    const found = index.opById.get(opId);
    if (!found) continue;
    operations.push(toOperationPin(found.op, found.svc, gqlByOp.get(opId)));
    admittedOperations.push({
      service: found.svc.serviceKey,
      operation: found.op.operation,
      serviceId: found.svc.serviceId,
      serviceVersionId: found.svc.serviceVersionId,
      endpointId: found.op.endpointId,
      inputSchema: found.op.inputSchema,
      outputSchema: found.op.outputSchema,
    });
  }
  return { operations, admittedOperations };
}

// Group parsed GraphQL document summaries by resolved operation ID.
function collectGraphQLSummaries(entryTraces: Record<string, EntryAnalysisTrace>): Map<string, GraphQLDocumentSummary[]> {
  const gqlByOp = new Map<string, GraphQLDocumentSummary[]>();
  for (const trace of Object.values(entryTraces)) {
    for (const doc of trace.graphqlDocuments) {
      if (!gqlByOp.has(doc.operationId)) gqlByOp.set(doc.operationId, []);
      gqlByOp.get(doc.operationId)!.push({ operationKind: doc.operationKind, operationName: doc.operationName, rootFields: doc.rootFields });
    }
  }
  return gqlByOp;
}

// Build a single Manifest v2 operation pin preserving optional protocol metadata and selectors.
function toOperationPin(
  op: ResolvedOperationContract,
  svc: ResolvedServiceContract,
  docs: GraphQLDocumentSummary[] | undefined,
): ManifestV2OperationPin {
  const pin: ManifestV2OperationPin = {
    id: op.id,
    serviceLocalId: svc.localId,
    service: svc.serviceKey,
    operation: op.operation,
    stableKey: op.stableKey,
    serviceId: svc.serviceId,
    serviceVersionId: svc.serviceVersionId,
    endpointId: op.endpointId,
    protocol: op.protocol,
    contractDigest: op.contractDigest,
  };
  if (op.protocolMeta || docs) pin.protocolMeta = { ...(op.protocolMeta ?? {}), ...(docs ? { graphqlDocuments: docs } : {}) };
  if (op.selectors) pin.selectors = op.selectors;
  if (op.policy) pin.policy = op.policy;
  return pin;
}

// Match a resolved service contract back to its Pass 1 useService declaration for inline policy overrides.
function findDiscoveredService(
  discovery: DiscoverResult,
  svc: ResolvedServiceContract,
): DiscoveredServiceRef | undefined {
  // Prefer localName equality so multiple aliases of the same service keep distinct inline policies.
  const byLocal = discovery.services.find((d) => d.localName === svc.localId);
  if (byLocal) return byLocal;
  // Fall back to exact serviceKey ref matching only when unambiguous across anonymous declarations.
  const byRef = discovery.services.filter((d) => d.ref === svc.serviceKey);
  if (byRef.length > 0) return byRef.length === 1 ? byRef[0] : undefined;
  // Allow an unambiguous bare slug reference (e.g. "jira" for "@public/jira").
  const slug = serviceKeySlug(svc.serviceKey);
  const slugMatches = slug ? discovery.services.filter((d) => d.ref === slug) : [];
  return slugMatches.length === 1 ? slugMatches[0] : undefined;
}

// Convert a discovered cache policy into the canonical compiledPolicy.cache object without undefined keys.
function serializeCompiledCachePolicy(policy: DiscoveredPolicy): Record<string, unknown> {
  return {
    ttlMs: policy.ttlMs,
    // Omit staleMs when unset so Manifest v2 validation never sees explicit undefined values.
    ...(policy.staleMs !== undefined ? { staleMs: policy.staleMs } : {}),
    scope: policy.scope ?? "global",
    key: [...(policy.key ?? [])],
    // clearedBy is invalidation-only metadata and never enters usedOpIds or admittedOperations.
    clearedBy: [...(policy.invalidationDeps ?? [])],
  };
}

// Resolve the effective cache policy for a service binding (inline useService overrides top-level cache()).
function compiledCachePolicyForService(
  svc: ResolvedServiceContract,
  discovery: DiscoverResult,
): Record<string, unknown> | undefined {
  const inlineSvc = findDiscoveredService(discovery, svc);
  const inlineCache = inlineSvc?.policies.find((p) => p.category === "cache");
  // Inline layer policies override app/service top-level cache declarations.
  const effective = inlineCache ?? discovery.policies.find((p) => p.category === "cache");
  // Keep caching disabled unless a valid cache policy with ttlMs applies to this service.
  if (!effective || effective.ttlMs === undefined) return undefined;
  return serializeCompiledCachePolicy(effective);
}

// Combine existing compiled service policy fields with an optional resolved cache policy.
function mergeCompiledPolicy(
  existing: Record<string, unknown> | undefined,
  cachePolicy: Record<string, unknown> | undefined,
): Record<string, unknown> | undefined {
  // Attach cache only when declared so services without caching keep compiledPolicy untouched.
  if (cachePolicy) return { ...(existing ?? {}), cache: cachePolicy };
  return existing;
}

// Convert resolved service contracts into Manifest v2 service bindings preserving optional policy fields.
function buildServiceBindings(
  resolvedServices: readonly ResolvedServiceContract[],
  discovery: DiscoverResult,
): ManifestV2ServiceBinding[] {
  return resolvedServices.map((s) => {
    const binding: ManifestV2ServiceBinding = {
      localId: s.localId,
      serviceKey: s.serviceKey,
      serviceId: s.serviceId,
      serviceVersionId: s.serviceVersionId,
      contractDigest: s.contractDigest,
    };
    if (s.parentServiceRef) binding.parentServiceRef = s.parentServiceRef;
    if (s.parentLineage) binding.parentLineage = s.parentLineage;
    if (s.authPolicy) binding.authPolicy = s.authPolicy;
    if (s.defaultHeaders) binding.defaultHeaders = s.defaultHeaders;
    if (s.dynamicHeaders) binding.dynamicHeaders = s.dynamicHeaders;
    if (s.bucketRef) binding.bucketRef = s.bucketRef;
    const compiledPolicy = mergeCompiledPolicy(s.compiledPolicy, compiledCachePolicyForService(s, discovery));
    // Preserve compiledPolicy only when present so Manifest v2 stays free of undefined fields.
    if (compiledPolicy) binding.compiledPolicy = compiledPolicy;
    return binding;
  });
}

// Build Manifest v2 cross-app dependency records and admitted export bindings.
function buildAppDependencies(
  resolvedApps: readonly ResolvedAppContract[],
  usedAppExports: Map<string, Set<string>>,
): { apps: ManifestV2AppDependency[]; admittedAppExports: Array<{ localId: string; exportPath: string }> } {
  const apps: ManifestV2AppDependency[] = [];
  const admittedAppExports: Array<{ localId: string; exportPath: string }> = [];
  for (const dep of resolvedApps) {
    const called = [...(usedAppExports.get(dep.localId) ?? [])].sort(compareUtf8);
    for (const exp of called) admittedAppExports.push({ localId: dep.localId, exportPath: exp });
    apps.push({ localId: dep.localId, name: dep.name, targetFamilyId: dep.targetFamilyId, versionConstraint: dep.versionConstraint, contractDigest: dep.contractDigest, calledExports: called });
  }
  return { apps, admittedAppExports };
}

// Build the Manifest v2 delivery section with its canonical public contract digest.
function buildDeliverySection(
  discovery: DiscoverResult,
  entries: ManifestV2EntryDefinition[],
): ManifestV2["delivery"] {
  const deliveryBase: Omit<ManifestV2["delivery"], "publicContractDigest"> = { rest: true };
  if (discovery.delivery.mcp) deliveryBase.mcp = discovery.delivery.mcp;
  if (discovery.delivery.sdk) deliveryBase.sdk = discovery.delivery.sdk;
  return { ...deliveryBase, publicContractDigest: computePublicContractDigest(discovery.exports, entries) };
}

// Pass 2: Resolve contracts, run full TS AST call-graph analysis, emit Manifest v2 + source-span traces.
export function analyzeProject(request: AnalyzeRequest): AnalyzeResult {
  const discovery = discoverProject({ files: request.files, entryFile: request.entryFile, disabledFeatures: request.disabledFeatures });
  const { program, normalizedFiles } = createVirtualProgram(request.files);
  const contracts = buildContractIndex(request.resolvedServices, request.resolvedApps ?? []);
  const index: ProjectIndex = { files: normalizedFiles, program, helpers: new Map(), exportedHelpers: new Map(), importsByFile: new Map(), fusedImportsByFile: new Map(), appVarsByFile: new Map(), ...contracts, diagnostics: [...discovery.diagnostics] };
  indexProjectFiles(program, normalizedFiles, discovery, index);
  const entryTraces: Record<string, EntryAnalysisTrace> = {};
  const usedOpIds = new Set<string>();
  const usedAppExports = new Map<string, Set<string>>();
  const entries = analyzeFunctionEntries(discovery, request, index, entryTraces, usedOpIds, usedAppExports);
  analyzeNativeEntries(discovery, request, index, entries, entryTraces, usedOpIds);
  const triggers = analyzeTriggerEntries(discovery, index, entries, entryTraces, usedOpIds);
  const lifecycle = analyzeLifecycleEntries(discovery, request, index, entries, entryTraces, usedOpIds);
  const { operations, admittedOperations } = buildOperationPins(usedOpIds, entryTraces, index);
  const { apps, admittedAppExports } = buildAppDependencies(request.resolvedApps ?? [], usedAppExports);
  const manifest: ManifestV2 = {
    schemaVersion: 2,
    app: {
      name: discovery.identity?.name ?? "unnamed-app",
      version: discovery.identity?.version ?? "0.0.0",
      ...(discovery.identity?.team ? { ownerRef: discovery.identity.team } : {}),
      sourceSetDigest: discovery.sourceSetDigest,
      compilerRevision: request.compilerRevision ?? DEFAULT_COMPILER_REVISION,
    },
    services: buildServiceBindings(request.resolvedServices, discovery),
    operations,
    apps,
    entries,
    exports: { ...discovery.exports },
    triggers,
    lifecycle,
    delivery: buildDeliverySection(discovery, entries),
  };
  const hasErrors = index.diagnostics.some((d) => d.severity === "error");
  // Skip Manifest v2 validation when earlier compiler passes already recorded errors.
  if (!hasErrors) validateManifestV2(manifest);
  const manifestDigest = hasErrors ? "" : manifestV2Digest(manifest);
  return { discovery, manifest, manifestDigest, diagnostics: index.diagnostics, entryTraces, admittedOperations, admittedAppExports };
}

// Create an empty analysis trace when an AST callback node cannot be matched.
function emptyTrace(entryId: string): EntryAnalysisTrace {
  return {
    entryId,
    inferredOperationIds: [],
    explicitUses: [],
    unusedDeclaredUses: [],
    directOperationIds: [],
    transitiveOperationIds: [],
    calledAppExports: [],
    operationTraces: [],
    appExportTraces: [],
    graphqlDocuments: [],
  };
}

// Group "<localId>.<exportPath>" references by target app localId.
function recordAppExports(refs: string[], target: Map<string, Set<string>>): void {
  for (const ref of refs) {
    const dot = ref.indexOf(".");
    if (dot <= 0) continue;
    const localId = ref.slice(0, dot);
    const exp = ref.slice(dot + 1);
    if (!target.has(localId)) target.set(localId, new Set());
    target.get(localId)!.add(exp);
  }
}
