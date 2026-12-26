import { createHash } from "node:crypto";
import ts from "typescript";
import {
  applyEntryRecoveryFields,
  compareUtf8,
  computePublicContractDigest,
  operationAliases,
  operationIdentifier,
  resolveServiceRefWith,
} from "./aliases";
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
  collectTopLevelFunctions,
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
  approvedEntryCalls?: string[];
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
  entryCalls: Array<{ entryId: string; span: SourceSpan }>;
}

interface AliasScope {
  // Maps local identifier -> runtime root kind ("fused" | "services" | "app:<localId>" | "svc:<key>" | "svcFactory:<key>" | "op:<svc>\0<op>" | "entry:<id>" | "helper:<id>")
  vars: Map<string, string>;
}

interface ProjectIndex {
  files: Record<string, string>;
  program: ts.Program;
  discovery: DiscoverResult;
  resolvedServices: readonly ResolvedServiceContract[];
  helpers: Map<string, HelperDef>;
  exportedHelpers: Map<string, Map<string, string>>; // file -> exportName -> helperId
  serviceFactories: Map<string, string>; // helperId -> serviceKey
  importsByFile: Map<string, Map<string, { target: string; imported: string }>>; // file -> localName -> target
  fusedImportsByFile: Map<string, { fusedNames: Set<string>; servicesNames: Set<string>; nsNames: Set<string> }>;
  useServiceImportsByFile: Map<string, { names: Set<string>; nsNames: Set<string> }>;
  appVarsByFile: Map<string, Map<string, string>>; // file -> localName -> app localId
  serviceVarsByFile: Map<string, Map<string, string>>; // file -> localName -> serviceKey
  entryVarsByFile: Map<string, Map<string, string>>; // file -> localName -> entryId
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

// Index module-level helper functions, imports, service factories, and Fused bindings across all project files.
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
  indexDiscoveredServiceAndEntryVars(discovery, index);
  indexServiceFactoryHelpers(index);
}

// Record local relative imports, @fused/operations aliases, and @fused/services useService bindings for one file.
function indexFileImports(
  sf: ts.SourceFile,
  rel: string,
  files: Record<string, string>,
  index: ProjectIndex,
): void {
  const localImports = new Map<string, { target: string; imported: string }>();
  const fusedInfo = { fusedNames: new Set<string>(), servicesNames: new Set<string>(), nsNames: new Set<string>() };
  const svcPkgInfo = { names: new Set<string>(), nsNames: new Set<string>() };
  for (const stmt of sf.statements) {
    if (!ts.isImportDeclaration(stmt) || !ts.isStringLiteral(stmt.moduleSpecifier) || !stmt.importClause?.namedBindings) continue;
    const spec = stmt.moduleSpecifier.text;
    if (spec === "@fused/operations") {
      recordOpsImport(stmt.importClause.namedBindings, fusedInfo);
      continue;
    }
    if (spec === "@fused/services") {
      recordUseServiceImport(stmt.importClause.namedBindings, svcPkgInfo);
      continue;
    }
    if (spec.startsWith("./") || spec.startsWith("../")) {
      const resolved = resolveRelativeProjectPath(spec, rel, files);
      if (resolved) recordRelativeImport(stmt.importClause.namedBindings, resolved, localImports);
    }
  }
  index.importsByFile.set(rel, localImports);
  index.fusedImportsByFile.set(rel, fusedInfo);
  index.useServiceImportsByFile.set(rel, svcPkgInfo);
}

// Track named or namespace imports of useService from @fused/services for AST service-factory detection.
function recordUseServiceImport(
  bindings: ts.NamedImportBindings,
  info: { names: Set<string>; nsNames: Set<string> },
): void {
  // Namespace imports (`import * as svc from "@fused/services"`) expose `svc.useService(...)`.
  if (ts.isNamespaceImport(bindings)) {
    info.nsNames.add(bindings.name.text);
    return;
  }
  for (const el of bindings.elements) {
    const orig = (el.propertyName ?? el.name).text;
    // Record local aliases importing `useService` so factory scanners recognize renamed imports.
    if (orig === "useService") info.names.add(el.name.text);
  }
}

// Populate per-file service variable bindings and useFunction entry bindings from Pass 1 discovery.
function indexDiscoveredServiceAndEntryVars(discovery: DiscoverResult, index: ProjectIndex): void {
  for (const svcRef of discovery.services) {
    // Skip anonymous useService() calls that were never assigned to a local variable.
    if (!svcRef.localName) continue;
    // Fall back to the raw ref string when a service contract has not yet been resolved.
    const svcKey = resolveNativeServiceKey(svcRef.ref, index.resolvedServices, index) ?? svcRef.ref;
    // Scope the variable strictly to the file where it was bound so private helper vars never leak into entryFile.
    const targetFile = svcRef.boundFile ?? svcRef.span.file;
    if (!index.serviceVarsByFile.has(targetFile)) index.serviceVarsByFile.set(targetFile, new Map());
    index.serviceVarsByFile.get(targetFile)!.set(svcRef.localName, svcKey);
  }
  for (const fn of discovery.functions) {
    // Skip inline export useFunction() declarations that have no local identifier binding.
    if (!fn.localName) continue;
    if (!index.entryVarsByFile.has(fn.span.file)) index.entryVarsByFile.set(fn.span.file, new Map());
    index.entryVarsByFile.get(fn.span.file)!.set(fn.localName, fn.id);
  }
}

// Return whether a call expression's callee matches a named or namespace import of `useService`.
function isDirectUseServiceCallee(callee: ts.Expression, info: { names: Set<string>; nsNames: Set<string> }): boolean {
  // Direct identifier calls match named `import { useService } from "@fused/services"` bindings.
  if (ts.isIdentifier(callee)) return info.names.has(callee.text);
  // Member calls match namespace `import * as svc from "@fused/services"` bindings.
  return ts.isPropertyAccessExpression(callee) && ts.isIdentifier(callee.expression) && info.nsNames.has(callee.expression.text) && callee.name.text === "useService";
}

// Check whether a CallExpression in file `rel` directly invokes `useService(literalRef, ...)` and return its resolved serviceKey.
function extractDirectUseServiceKey(call: ts.CallExpression, rel: string, index: ProjectIndex): string | null {
  const info = index.useServiceImportsByFile.get(rel);
  // Files without @fused/services imports cannot directly invoke useService().
  if (!info || !isDirectUseServiceCallee(unwrapExpression(call.expression), info)) return null;
  const arg = call.arguments[0] ? evalStaticValue(call.arguments[0]) : { ok: false as const };
  // Non-literal service refs cannot resolve statically to a service contract key.
  if (!arg.ok || typeof arg.value !== "string") return null;
  // Strip any inline "@version" suffix before matching resolved service keys.
  const cleanRef = resolveServiceRefWith(arg.value, undefined, () => undefined)?.ref ?? arg.value;
  return resolveNativeServiceKey(cleanRef, index.resolvedServices, index) ?? cleanRef;
}

// Identify top-level helper functions that construct and return a `useService(...)` handle (e.g. `export function useJira()`).
function indexServiceFactoryHelpers(index: ProjectIndex): void {
  for (const [helperId, helper] of index.helpers.entries()) {
    let matchedKey: string | null = null;
    // Scan the helper body for direct `useService(...)` calls establishing its returned service handle.
    function visit(node: ts.Node): void {
      // Stop traversing once the helper's primary useService() target is identified.
      if (matchedKey) return;
      if (ts.isCallExpression(node)) {
        matchedKey = extractDirectUseServiceKey(node, helper.file, index);
        if (matchedKey) return;
      }
      ts.forEachChild(node, visit);
    }
    if (helper.node.body) visit(helper.node.body);
    // Register helpers containing a static useService() call as service factories in Pass 2.
    if (matchedKey) index.serviceFactories.set(helperId, matchedKey);
  }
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

// Index top-level and exported helper function declarations inside one project file.
function indexFileHelpers(sf: ts.SourceFile, rel: string, index: ProjectIndex): void {
  const exportsMap = new Map<string, string>();
  for (const fn of collectTopLevelFunctions(sf, rel)) {
    index.helpers.set(fn.id, { id: fn.id, file: rel, node: fn.node });
    // Expose exported top-level helpers so cross-file relative imports resolve helper call graphs.
    if (fn.isExported) exportsMap.set(fn.name, fn.id);
  }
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

// Seed outer `setup()` variable aliases and destructuring (such as `const { getIssue } = jira`) into the file's base scope.
function seedSetupBlockBindings(rel: string, scope: AliasScope, index: ProjectIndex): void {
  const rootSpan = index.discovery.identity?.span;
  // Only the file hosting the root app()/service() declaration has an outer setup() lexical block.
  if (!rootSpan || rootSpan.file !== rel) return;
  const sf = index.program.getSourceFile(toVirtualPath(rel));
  if (!sf) return;
  let setupBlock: ts.Block | null = null;
  // Locate the root declaration call by its Pass 1 span and extract its setup callback block.
  function findSetup(node: ts.Node): void {
    if (setupBlock) return;
    if (ts.isCallExpression(node) && matchesSpan(sf!, node, rootSpan!)) {
      const fn = node.arguments[2] ? unwrapExpression(node.arguments[2]) : undefined;
      if (fn && (ts.isArrowFunction(fn) || ts.isFunctionExpression(fn)) && ts.isBlock(fn.body)) {
        setupBlock = fn.body;
      }
      return;
    }
    ts.forEachChild(node, findSetup);
  }
  findSetup(sf);
  if (!setupBlock) return;
  for (const stmt of (setupBlock as ts.Block).statements) {
    if (!ts.isVariableStatement(stmt)) continue;
    for (const decl of stmt.declarationList.declarations) {
      // Preserve pre-seeded service, app, and function entry bindings so setup initializers never clobber them.
      if (ts.isIdentifier(decl.name) && scope.vars.has(decl.name.text)) continue;
      recordVariableBindings(decl, scope, index);
    }
  }
}

// Seed imported and same-file helper/service-factory bindings into a file's initial alias scope.
function seedFileHelperBindings(rel: string, vars: Map<string, string>, index: ProjectIndex): void {
  const imports = index.importsByFile.get(rel);
  if (imports) {
    for (const [localName, info] of imports) {
      const helperId = index.exportedHelpers.get(info.target)?.get(info.imported);
      // Skip non-function relative imports such as type aliases or plain constants.
      if (!helperId) continue;
      const factorySvc = index.serviceFactories.get(helperId);
      // Tag imported service factories distinctly so `const jira = useJira()` binds `svc:<key>` rather than tracing `.use()` setup.
      vars.set(localName, factorySvc ? `svcFactory:${factorySvc}` : `helper:${helperId}`);
    }
  }
  for (const [helperId, svcKey] of index.serviceFactories.entries()) {
    // Bind local service factory declarations (e.g. `function useJira()`) inside their defining file.
    if (helperId.startsWith(`${rel}#`)) vars.set(helperId.slice(rel.length + 1), `svcFactory:${svcKey}`);
  }
}

// Copy a single prefix-tagged identifier map into the active scope map.
function seedPrefixedVars(source: Map<string, string> | undefined, prefix: string, vars: Map<string, string>): void {
  // Files with zero declarations of this category leave the scope map untouched.
  if (!source) return;
  for (const [varName, target] of source) vars.set(varName, `${prefix}${target}`);
}

// Create the initial variable alias scope for a given file containing imports, services, apps, entries, and setup aliases.
function initialScopeForFile(rel: string, index: ProjectIndex): AliasScope {
  const vars = new Map<string, string>();
  const fused = index.fusedImportsByFile.get(rel);
  if (fused) {
    for (const n of fused.fusedNames) vars.set(n, "fused");
    for (const n of fused.servicesNames) vars.set(n, "services");
    for (const n of fused.nsNames) vars.set(n, "opsNs");
  }
  seedPrefixedVars(index.appVarsByFile.get(rel), "app:", vars);
  seedPrefixedVars(index.serviceVarsByFile.get(rel), "svc:", vars);
  seedPrefixedVars(index.entryVarsByFile.get(rel), "entry:", vars);
  seedFileHelperBindings(rel, vars, index);
  const scope: AliasScope = { vars };
  seedSetupBlockBindings(rel, scope, index);
  return scope;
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

// Resolve a call expression in a property/element chain (connected-user wrapper, service factory, or direct useService).
function resolveCallChainRoot(
  call: ts.CallExpression,
  scope: AliasScope,
  index: ProjectIndex,
): { root: string; segments: string[]; dynamic: boolean } | null {
  const calleeChain = resolveChain(call.expression, scope, index);
  // Connected-user wrappers return a fused-equivalent facade.
  if (isUserBoundFactory(calleeChain)) return { root: "fused", segments: [], dynamic: false };
  // Service factory helpers (e.g. `useJira()`) evaluate to their underlying service handle.
  if (calleeChain && calleeChain.segments.length === 0 && calleeChain.root.startsWith("svcFactory:")) {
    return { root: `svc:${calleeChain.root.slice(11)}`, segments: [], dynamic: false };
  }
  const directSvc = extractDirectUseServiceKey(call, toLogicalPath(call.getSourceFile().fileName), index);
  // Inline `useService("jira").getIssue(...)` chains root directly at the resolved service key.
  return directSvc ? { root: `svc:${directSvc}`, segments: [], dynamic: false } : null;
}

// Resolve a property/element chain (e.g. jira.getIssue or f.stripe.getCustomers) against the active alias scope.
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
  if (ts.isCallExpression(unwrapped)) return resolveCallChainRoot(unwrapped, scope, index);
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

// Resolve a service operation segment to its exact provider operation name (exact match, alias match, or raw fallback).
function resolveServiceOperationName(svcKey: string, segment: string, index: ProjectIndex): string {
  // Exact provider operation names take priority over normalized camelCase aliases.
  if (index.opByPair.has(`${svcKey}\u0000${segment}`)) return segment;
  // Fall back to the camelCase operation alias map or preserve the raw segment for unknown_operation diagnostics.
  return index.opAliasToKey.get(svcKey)?.get(segment) ?? segment;
}

// Match a chain rooted at a pre-bound useService or fused service alias variable.
function matchServiceRoot(svcKey: string, chain: { segments: string[]; dynamic: boolean }, index: ProjectIndex): MatchedChain {
  // Dynamic bracket indexing on a service handle requires explicit `uses: [...]` upper bounds.
  if (chain.dynamic) return { kind: "dynamic" };
  // Ignore `.use(...policies)` setup chaining on service operations; only direct `svc.op(...)` invokes the provider.
  if (chain.segments.length !== 1) return null;
  const seg = chain.segments[0];
  // Empty segment names cannot address a provider operation.
  return seg ? { kind: "op", service: svcKey, operation: resolveServiceOperationName(svcKey, seg, index) } : null;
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

// Parse an `app:<localId>` or `app:<localId>:<prefix>` alias token into its attachment localId and prior path segments.
function parseAppAliasToken(rootToken: string): { localId: string; prior: string[] } {
  const rest = rootToken.slice(4);
  const colon = rest.indexOf(":");
  // Tokens without a trailing colon carry only the root app localId with zero accumulated export segments.
  const localId = colon < 0 ? rest : rest.slice(0, colon);
  const prior = colon < 0 ? [] : rest.slice(colon + 1).split(".");
  return { localId, prior };
}

// Combine an `app:<localId>` or `app:<localId>:<prefix>` root token with trailing member segments.
function buildAppAliasToken(rootToken: string, segments: readonly string[]): string {
  // Preserve the existing token unchanged when zero additional member segments are appended.
  if (segments.length === 0) return rootToken;
  const { localId, prior } = parseAppAliasToken(rootToken);
  return `app:${localId}:${[...prior, ...segments].join(".")}`;
}

// Unpack an `app:<localId>` or `app:<localId>:<prefix>` token and call segments into `(localId, exportPath)`.
function unpackAppCallTarget(rootToken: string, segments: readonly string[]): { localId: string; exportPath: string } | null {
  const { localId, prior } = parseAppAliasToken(rootToken);
  const all = [...prior, ...segments];
  // Bare root app identifiers with zero export segments cannot target a public export callable.
  return all.length > 0 ? { localId, exportPath: all.join(".") } : null;
}

// Resolve a chain directly to a binding token for variable alias tracking.
function tokenFromChain(chain: { root: string; segments: string[]; dynamic: boolean }, index: ProjectIndex): string | null {
  // Delegate `fused` root member chains to the facade token mapper.
  if (chain.root === "fused") return fusedRootToken(chain.segments, index);
  // Accumulate static nested namespace segments on `useApp` variables (e.g. `const users = dir.users`).
  if (chain.root.startsWith("app:") && !chain.dynamic) return buildAppAliasToken(chain.root, chain.segments);
  // Preserve direct variable aliases (`const j = jira`, `const fn = escalate`) verbatim.
  if (chain.segments.length === 0 && (chain.root.startsWith("svc:") || chain.root.startsWith("entry:") || chain.root.startsWith("helper:") || chain.root.startsWith("svcFactory:"))) {
    return chain.root;
  }
  const matched = matchProviderChain(chain, index);
  // Bind single-operation aliases (`const getIssue = jira.getIssue`) to their resolved provider pair.
  if (matched?.kind === "op") return `op:${matched.service}\u0000${matched.operation}`;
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

// Compute the alias token produced by destructuring one property from a fused, service, or useApp object.
function destructuredToken(
  baseChain: { root: string; segments: string[]; dynamic: boolean } | null,
  propName: string,
  index: ProjectIndex,
): string | null {
  // Dynamic or unresolved chains cannot yield static operation or export tokens.
  if (!baseChain || baseChain.dynamic) return null;
  // Destructuring a service alias from `fused` (`const { jira } = fused`) yields a service root token.
  if (baseChain.root === "fused" && index.svcAliasToKey.has(propName)) return `svc:${index.svcAliasToKey.get(propName)}`;
  // Destructuring `fetch` from `fused` (`const { fetch } = fused`) preserves static fetch analysis.
  if (baseChain.root === "fused" && propName === "fetch") return "fusedFetch";
  // Destructuring from a `useApp` handle or sub-namespace extends its dotted export path token.
  if (baseChain.root.startsWith("app:")) return buildAppAliasToken(baseChain.root, [...baseChain.segments, propName]);
  // Destructuring from a `useService` handle (`const { getIssue } = jira`) binds a callable operation token.
  if (baseChain.root.startsWith("svc:") && baseChain.segments.length === 0) {
    const svcKey = baseChain.root.slice(4);
    return `op:${svcKey}\u0000${resolveServiceOperationName(svcKey, propName, index)}`;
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
  const effects: RawEffects = { operations: [], dynamicOps: [], appCalls: [], helperCalls: [], entryCalls: [] };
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

// Resolve a bare identifier call against bound fusedFetch, sibling useFunction entries, or helper functions.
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
  // Route aliased `fused.fetch` calls through static `{ service, operation }` inspection.
  if (bound === "fusedFetch") {
    inspectFusedFetch(sf, call, effects, index);
    return true;
  }
  // Record direct intra-app calls to sibling `useFunction(...)` handles (`await escalate(...)`).
  if (bound?.startsWith("entry:")) {
    effects.entryCalls.push({ entryId: bound.slice(6), span: spanOf(sf, call) });
    return true;
  }
  // Service factory invocations (`useJira()`) return handles without executing provider operations on their own.
  if (bound?.startsWith("svcFactory:")) return true;
  // Queue imported or local helper functions for transitive call-graph expansion.
  if (bound?.startsWith("helper:")) {
    effects.helperCalls.push({ helperId: bound.slice(7), span: spanOf(sf, call) });
    return true;
  }
  const localId = `${rel}#${ident}`;
  // Skip same-file service factory definitions so their `.use(...)` setup body is not treated as runtime effects.
  if (index.serviceFactories.has(localId)) return true;
  // Fall back to same-file top-level helper declarations not explicitly pre-bound in `scope.vars`.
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

// Return whether a resolved member chain invokes a sibling useFunction entry or its `.execute(...)` method.
function isEntryInvocationChain(chain: { root: string; segments: string[] }): boolean {
  // Reject chains not rooted at a discovered useFunction entry variable.
  if (!chain.root.startsWith("entry:")) return false;
  // Match both direct callable invocation `escalate(input)` and explicit `escalate.execute(ctx)`.
  return chain.segments.length === 0 || (chain.segments.length === 1 && chain.segments[0] === "execute");
}

// Inspect one call expression for provider operations, dynamic targets, cross-app calls, sibling entries, or helpers.
function inspectCall(
  sf: ts.SourceFile,
  call: ts.CallExpression,
  rel: string,
  scope: AliasScope,
  effects: RawEffects,
  index: ProjectIndex,
): void {
  const expr = unwrapExpression(call.expression);
  // Handle bare identifier calls (`escalate(...)`, `helper(...)`, `fetch(...)`) before member chain resolution.
  if (ts.isIdentifier(expr) && inspectIdentifierCall(sf, call, expr.text, rel, scope, effects, index)) return;
  const chain = resolveChain(expr, scope, index);
  // Ignore calls on ordinary local variables unrelated to Fused handles.
  if (!chain) return;
  // Record intra-app sibling useFunction calls (including `<fn>.execute(...)`).
  if (isEntryInvocationChain(chain)) {
    effects.entryCalls.push({ entryId: chain.root.slice(6), span: spanOf(sf, call) });
    return;
  }
  // Record direct and nested `useApp` export invocations (`directory.users.lookup(...)`).
  if (chain.root.startsWith("app:")) {
    const appTarget = unpackAppCallTarget(chain.root, chain.segments);
    if (appTarget) effects.appCalls.push({ ...appTarget, span: spanOf(sf, call), reason: "useApp" });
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
  entryCalls: Set<string>;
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
  for (const ec of raw.entryCalls) {
    acc.entryCalls.add(ec.entryId);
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
    entryCalls: new Set(),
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
    approvedEntryCalls: [...acc.entryCalls].sort(compareUtf8),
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

// Apply recovery and snapshot fields to a Manifest v2 function entry, downgrading implicit stepRecovery for useApp callers.
function applyFunctionEntryRecovery(fn: DiscoveredFunction, trace: EntryAnalysisTrace, entry: ManifestV2EntryDefinition): void {
  // Nested app calls are ineligible for implicit automatic step recovery, so downgrade defaulted entries
  // while preserving explicit author stepRecovery: true / snapshot: true for plan-time rejection.
  if (!fn.stepRecoveryExplicit && trace.calledAppExports.length > 0 && fn.stepRecovery === true) {
    applyEntryRecoveryFields(entry, {
      stepRecovery: false,
      snapshot: false,
      recovery: fn.recoveryExplicit ? fn.recovery : undefined,
    });
    return;
  }
  // Share recovery/snapshot emission rules with the runtime bundle fallback entry builder.
  applyEntryRecoveryFields(entry, fn);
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
    approvedEntryCalls: [...(trace.approvedEntryCalls ?? [])],
    sourceSpan: fn.span,
  };
  if (fn.description !== undefined) entry.description = fn.description;
  if (fn.searchable.length > 0) entry.searchable = fn.searchable;
  applyFunctionEntryRecovery(fn, trace, entry);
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
    approvedEntryCalls: [...(trace.approvedEntryCalls ?? [])],
    sourceSpan: span,
  };
}

// Perform 3-color DFS over approvedEntryCalls, reporting cyclic edges with source-span diagnostics.
function findEntryCallCycles(
  entriesById: Map<string, ManifestV2EntryDefinition>,
  index: ProjectIndex,
): boolean {
  const color = new Map<string, number>();
  let foundCycle = false;
  // Visit one entry subgraph and detect back-edges onto active ancestors (color === 1).
  function dfs(entryId: string): void {
    color.set(entryId, 1);
    const entry = entriesById.get(entryId);
    for (const calleeId of entry?.approvedEntryCalls ?? []) {
      const state = color.get(calleeId) ?? 0;
      // Back-edges to a gray (in-stack) node indicate an illegal intra-app entry recursion cycle.
      if (state === 1) {
        foundCycle = true;
        index.diagnostics.push({
          code: "entry_call_cycle",
          severity: "error",
          message: `Cyclic intra-app entry call detected from "${entryId}" to "${calleeId}"`,
          span: entry?.sourceSpan ?? { file: index.discovery.entryFile, line: 1, column: 1 },
        });
      } else if (state === 0 && entriesById.has(calleeId)) {
        // Recurse only into unvisited entries that exist in the manifest table.
        dfs(calleeId);
      }
    }
    color.set(entryId, 2);
  }
  for (const id of entriesById.keys()) {
    // Launch DFS from each unvisited root entry so disconnected components are checked too.
    if ((color.get(id) ?? 0) === 0) dfs(id);
  }
  return foundCycle;
}

// Re-apply implicit stepRecovery downgrade and explicit uses bounds after propagating callee operations/app exports.
function finalizePropagatedFunctionEntry(
  entry: ManifestV2EntryDefinition,
  trace: EntryAnalysisTrace,
  fnById: Map<string, DiscoveredFunction>,
  index: ProjectIndex,
): void {
  const fn = fnById.get(entry.id);
  // Trigger and lifecycle entries have no DiscoveredFunction metadata or stepRecovery defaults to adjust.
  if (!fn) return;
  // Enforce explicit uses: [...] upper bounds over operations inherited from sibling useFunction() callees.
  if (trace.explicitUses.length > 0) {
    const sf = index.program.getSourceFile(toVirtualPath(fn.span.file));
    if (sf) verifyUsesUpperBound(trace.inferredOperationIds, fn.uses ?? [], new Set(trace.explicitUses), trace.operationTraces, sf, index);
  }
  // Downgrade implicit stepRecovery when a called sibling entry transitively invokes a cross-app useApp export.
  if (!fn.stepRecoveryExplicit && entry.calledAppExports.length > 0 && entry.stepRecovery === true) {
    delete entry.recovery;
    applyEntryRecoveryFields(entry, {
      stepRecovery: false,
      snapshot: false,
      // Retain explicit author recovery blocks while clearing auto-defaulted stepRecovery policy.
      recovery: fn.recoveryExplicit ? fn.recovery : undefined,
    });
  }
}

// Propagate transitive operations and cross-app exports across acyclic approvedEntryCalls edges.
function propagateApprovedEntryCalls(
  entries: ManifestV2EntryDefinition[],
  triggers: ManifestV2TriggerBinding[],
  lifecycle: ManifestV2LifecycleBinding[],
  entryTraces: Record<string, EntryAnalysisTrace>,
  discovery: DiscoverResult,
  index: ProjectIndex,
  usedOpIds: Set<string>,
  usedAppExports: Map<string, Set<string>>,
): void {
  const entriesById = new Map(entries.map((e) => [e.id, e]));
  // Stop transitive expansion if approvedEntryCalls contains a cycle so recursion never diverges.
  if (findEntryCallCycles(entriesById, index)) return;
  const fnById = new Map(discovery.functions.map((f) => [f.id, f]));
  const done = new Set<string>();
  // Expand each callee first (post-order) before unioning its transitive sets into the caller.
  function expand(entryId: string): void {
    // Memoize completed nodes so shared DAG callees are expanded only once.
    if (done.has(entryId)) return;
    done.add(entryId);
    const entry = entriesById.get(entryId);
    const trace = entryTraces[entryId];
    // Ignore dangling entry IDs lacking a manifest record or trace.
    if (!entry || !trace) return;
    const inferredSet = new Set(trace.inferredOperationIds);
    const transSet = new Set(trace.transitiveOperationIds);
    const appSet = new Set(trace.calledAppExports);
    for (const calleeId of entry.approvedEntryCalls) {
      expand(calleeId);
      const calleeTrace = entryTraces[calleeId];
      // Skip unresolved callees that produced no analysis trace.
      if (!calleeTrace) continue;
      for (const opId of calleeTrace.transitiveOperationIds) { inferredSet.add(opId); transSet.add(opId); }
      for (const appExp of calleeTrace.calledAppExports) appSet.add(appExp);
    }
    trace.inferredOperationIds = [...inferredSet].sort(compareUtf8);
    trace.transitiveOperationIds = [...transSet].sort(compareUtf8);
    trace.unusedDeclaredUses = trace.explicitUses.filter((id) => !inferredSet.has(id));
    trace.calledAppExports = [...appSet].sort(compareUtf8);
    entry.transitiveOperationIds = trace.transitiveOperationIds;
    entry.calledAppExports = trace.calledAppExports;
    for (const opId of trace.transitiveOperationIds) usedOpIds.add(opId);
    recordAppExports(trace.calledAppExports, usedAppExports);
    finalizePropagatedFunctionEntry(entry, trace, fnById, index);
  }
  for (const entry of entries) expand(entry.id);
  // Synchronize trigger and lifecycle binding operationIds with their expanded handler traces.
  for (const trg of triggers) trg.operationIds = entryTraces[trg.handlerEntryId]?.transitiveOperationIds ?? trg.operationIds;
  for (const lc of lifecycle) lc.operationIds = entryTraces[lc.handlerEntryId]?.transitiveOperationIds ?? lc.operationIds;
}

// Build Manifest v2 operation pins and admitted binding list from the analyzed operation ID union.
function buildOperationPins(
  usedOpIds: Set<string>,
  entryTraces: Record<string, EntryAnalysisTrace>,
  discovery: DiscoverResult,
  index: ProjectIndex,
): { operations: ManifestV2OperationPin[]; admittedOperations: SelectedOperation[] } {
  const gqlByOp = collectGraphQLSummaries(entryTraces);
  const operations: ManifestV2OperationPin[] = [];
  const admittedOperations: SelectedOperation[] = [];
  for (const opId of [...usedOpIds].sort(compareUtf8)) {
    const found = index.opById.get(opId);
    if (!found) continue;
    operations.push(toOperationPin(found.op, found.svc, gqlByOp.get(opId), discovery, index));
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

// Normalize a clearedBy operation reference against a service's camelCase alias map when available.
function normalizeClearedByNames(rawDeps: readonly string[], svc: ResolvedServiceContract, index: ProjectIndex): string[] {
  const aliasMap = index.opAliasToKey.get(svc.serviceKey);
  return rawDeps.map((dep) => {
    // Preserve exact provider operation names when already matching an endpoint on this service.
    if (index.opByPair.has(`${svc.serviceKey}\u0000${dep}`)) return dep;
    // Translate camelCase handle aliases (e.g. editIssue -> EditIssue) when mapped on this service.
    return aliasMap?.get(dep) ?? dep;
  });
}

// Look up per-operation `.use(...)` policies declared on either the exact operation name or its camelCase alias.
function findOperationOverridePolicies(
  inlineSvc: DiscoveredServiceRef | undefined,
  op: ResolvedOperationContract,
  svc: ResolvedServiceContract,
): DiscoveredPolicy[] | undefined {
  const opMap = inlineSvc?.operationPolicies;
  // Services without any `.use(...)` calls carry no per-operation policy overrides.
  if (!opMap) return undefined;
  // Prefer exact provider operation key match first.
  if (Object.prototype.hasOwnProperty.call(opMap, op.operation)) return opMap[op.operation];
  const alias = operationAliases(svc.operations.map((o) => o.operation), false).get(op.operation);
  // Fall back to the camelCase operation handle property name (e.g. jira.getIssue.use(...) for GetIssue).
  return alias && Object.prototype.hasOwnProperty.call(opMap, alias) ? opMap[alias] : undefined;
}

// Apply one DiscoveredPolicy entry onto a mutable compiled operation policy map.
function applySingleOperationPolicy(
  out: Record<string, unknown>,
  pol: DiscoveredPolicy,
  svc: ResolvedServiceContract,
  index: ProjectIndex,
): void {
  // Serialize each policy category into its Manifest v2 operation.policy shape, overwriting lower-precedence defaults.
  if (pol.category === "cache" && pol.ttlMs !== undefined) {
    out.cache = {
      ...serializeCompiledCachePolicy(pol),
      clearedBy: normalizeClearedByNames(pol.invalidationDeps ?? [], svc, index),
    };
  } else if (pol.category === "timeout" && pol.durationMs !== undefined) {
    out.timeoutMs = pol.durationMs;
  } else if (pol.category === "retry" && pol.attempts !== undefined) {
    out.retry = { attempts: pol.attempts };
  }
}

// Apply ordered policy layers (app defaults -> service inline -> operation .use()) onto a compiled operation policy object.
function applyOperationPolicyLayers(
  base: Record<string, unknown>,
  layers: ReadonlyArray<readonly DiscoveredPolicy[] | undefined>,
  svc: ResolvedServiceContract,
  index: ProjectIndex,
): Record<string, unknown> {
  const out: Record<string, unknown> = { ...base };
  for (const layer of layers) {
    // Skip omitted policy layers while preserving precedence from general to specific.
    if (!layer) continue;
    for (const pol of layer) applySingleOperationPolicy(out, pol, svc, index);
  }
  return out;
}

// Compute the effective per-operation compiled policy when `.use(...)` overrides or explicit op.policy exist.
function resolveOperationPinPolicy(
  op: ResolvedOperationContract,
  svc: ResolvedServiceContract,
  discovery: DiscoverResult,
  index: ProjectIndex,
): Record<string, unknown> | undefined {
  const inlineSvc = findDiscoveredService(discovery, svc);
  const opOverrides = findOperationOverridePolicies(inlineSvc, op, svc);
  // Omit per-operation policy objects when neither op.policy nor `.use(...)` overrides were declared.
  if (!opOverrides || opOverrides.length === 0) return op.policy;
  const seed: Record<string, unknown> = { ...(svc.compiledPolicy ?? {}), ...(op.policy ?? {}) };
  return applyOperationPolicyLayers(seed, [discovery.policies, inlineSvc?.policies, opOverrides], svc, index);
}

// Build a single Manifest v2 operation pin preserving optional protocol metadata, selectors, and merged per-op policy.
function toOperationPin(
  op: ResolvedOperationContract,
  svc: ResolvedServiceContract,
  docs: GraphQLDocumentSummary[] | undefined,
  discovery: DiscoverResult,
  index: ProjectIndex,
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
  // Attach protocolMeta or static GraphQL document summaries only when present.
  if (op.protocolMeta || docs) pin.protocolMeta = { ...(op.protocolMeta ?? {}), ...(docs ? { graphqlDocuments: docs } : {}) };
  // Preserve optional runtime selector metadata only when specified on the resolved contract.
  if (op.selectors) pin.selectors = op.selectors;
  const mergedPolicy = resolveOperationPinPolicy(op, svc, discovery, index);
  // Emit per-operation policy only when `.use(...)` overrides or contract policies exist.
  if (mergedPolicy) pin.policy = mergedPolicy;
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
  const index: ProjectIndex = {
    files: normalizedFiles,
    program,
    discovery,
    resolvedServices: request.resolvedServices,
    helpers: new Map(),
    exportedHelpers: new Map(),
    serviceFactories: new Map(),
    importsByFile: new Map(),
    fusedImportsByFile: new Map(),
    useServiceImportsByFile: new Map(),
    appVarsByFile: new Map(),
    serviceVarsByFile: new Map(),
    entryVarsByFile: new Map(),
    ...contracts,
    diagnostics: [...discovery.diagnostics],
  };
  indexProjectFiles(program, normalizedFiles, discovery, index);
  const entryTraces: Record<string, EntryAnalysisTrace> = {};
  const usedOpIds = new Set<string>();
  const usedAppExports = new Map<string, Set<string>>();
  const entries = analyzeFunctionEntries(discovery, request, index, entryTraces, usedOpIds, usedAppExports);
  analyzeNativeEntries(discovery, request, index, entries, entryTraces, usedOpIds);
  const triggers = analyzeTriggerEntries(discovery, index, entries, entryTraces, usedOpIds);
  const lifecycle = analyzeLifecycleEntries(discovery, request, index, entries, entryTraces, usedOpIds);
  propagateApprovedEntryCalls(entries, triggers, lifecycle, entryTraces, discovery, index, usedOpIds, usedAppExports);
  const { operations, admittedOperations } = buildOperationPins(usedOpIds, entryTraces, discovery, index);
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
    approvedEntryCalls: [],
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
