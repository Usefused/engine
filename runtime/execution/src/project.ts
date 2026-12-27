import ts from "typescript";
import {
  DEFAULT_RECOVERY_BACKOFF_SECONDS,
  DEFAULT_RECOVERY_MAX_ATTEMPTS,
  DEFAULT_STEP_RECOVERY_POLICY,
  IDEMPOTENCY_MODES,
  MAX_SEARCHABLE_PATHS,
  SINGLE_SEGMENT_PATTERN,
  assertNonEmptyString,
  exportEntryId,
  hasDottedPrefixCollision,
  isNonEmptyString,
  isPlainObject,
  normalizeAppLocalId,
  resolveAppRefWith,
  resolveServiceRefWith,
  resolveStepRecoveryFlag,
  validateExportReservationWith,
  validateExportSegmentWith,
  validateRecoveryFields,
  validateSdkLanguagesWith,
  validateSearchablePathsWith,
} from "./aliases";
import {
  lowerServiceSourceAuth,
  lowerUseServiceAuth,
  splitAndValidateHeaders,
  type CanonicalAuthConfig,
  type CanonicalSecurityRequirement,
  type LoweredAuthPolicy,
  type LoweredServiceAuthPolicy,
} from "./auth_headers";
import {
  CUSTOM_WEBHOOK_VERIFIER_MESSAGE,
  MAX_CACHE_TTL_MS,
  MAX_TIMEOUT_MS,
  SERVICE_REF_OWN_KEYS,
  SERVICE_REF_RESERVED_KEYS,
  isValidTriggerId,
  normalizeServiceSourceFrom,
  parseDurationMs,
  serviceSourceAttachField,
  serviceSourceKinds,
  validateCacheScope,
  validateRetryAttempts,
  validateStringList,
  type LifecyclePhase,
  type NormalizedServiceSourceFrom,
  type ServiceSourceKind,
} from "./services";
import {
  ALLOWED_PACKAGE_IMPORTS,
  collectTopLevelFunctions,
  computeSourceSetDigest,
  createVirtualProgram,
  detectEntryFile,
  diagAt,
  evalStaticValue,
  exportsRetiredFusedConfig,
  findObjectProp,
  hasReferenceDirective,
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

export interface DiscoverRequest {
  files: ProjectFiles;
  entryFile?: string;
  disabledFeatures?: readonly string[];
}

export interface DiscoveredIdentity {
  name: string;
  version: string;
  team?: string;
  idempotency?: "on" | "off" | "required";
  description?: string;
  span: SourceSpan;
}

export interface DiscoveredPolicy {
  category: "cache" | "retry" | "timeout";
  ttlMs?: number;
  /** Additional stale-while-revalidate window in ms after ttlMs (total max age = ttlMs + staleMs). */
  staleMs?: number;
  attempts?: number;
  durationMs?: number;
  scope?: string;
  key?: string[];
  /** Invalidation references only; never grants execution authority. */
  invalidationDeps?: string[];
  span: SourceSpan;
}

export interface DiscoveredServiceSource {
  name: string;
  fromKind: ServiceSourceKind;
  location: string;
  // Additional A2A/MCP surfaces attached onto the primary contract's version via multi-surface `from`.
  attach?: readonly Readonly<{ kind: ServiceSourceKind; location: string }>[];
  authPolicy?: LoweredAuthPolicy;
  authConfigs?: CanonicalAuthConfig[];
  securityRequirements?: CanonicalSecurityRequirement[];
  defaultHeaders?: Record<string, string>;
  dynamicHeaders?: Record<string, string>;
  span: SourceSpan;
}

export interface DiscoveredServiceRef {
  localName?: string;
  boundFile?: string;
  ref: string;
  parentRef?: string;
  version?: string;
  bucket?: string;
  authPolicy?: LoweredServiceAuthPolicy;
  defaultHeaders?: Record<string, string>;
  dynamicHeaders?: Record<string, string>;
  policies: DiscoveredPolicy[];
  operationPolicies?: Record<string, DiscoveredPolicy[]>;
  span: SourceSpan;
}

export interface DiscoveredAppRef {
  localId: string;
  name: string;
  version?: string;
  team?: string;
  span: SourceSpan;
}

export interface DiscoveredFunction {
  id: string;
  localName?: string;
  description?: string;
  searchable: string[];
  idempotency?: "on" | "off" | "required";
  recovery?: { mode: "manual" | "automatic"; maxAttempts: number; backoffSeconds: number };
  snapshot: boolean;
  stepRecovery?: boolean;
  /** True when the author explicitly specified stepRecovery or snapshot: true. */
  stepRecoveryExplicit?: boolean;
  /** True when the author supplied an explicit recovery policy object. */
  recoveryExplicit?: boolean;
  uses?: string[];
  span: SourceSpan;
}

export interface DiscoveredNativeExport {
  id: string;
  exportPath: string;
  serviceRef: string;
  operation: string;
  fromFused?: boolean;
  span: SourceSpan;
}

export interface DiscoveredTrigger {
  id: string;
  serviceRef: string;
  eventName: string;
  /** Argument index of the handler callback (2 for 3-arg form, 3 for 4-arg options form). */
  callbackArgIndex: number;
  span: SourceSpan;
}

export interface DiscoveredLifecycle {
  phase: LifecyclePhase;
  serviceRef: string;
  span: SourceSpan;
}

export interface DiscoveredDelivery {
  rest: true;
  mcp?: { enabled: true; description: string };
  sdk?: { languages: string[] };
}

export interface DiscoverResult {
  entryFile: string;
  kind: "app" | "service" | "unknown";
  identity?: DiscoveredIdentity;
  sourceSetDigest: string;
  imports: Record<string, string[]>;
  serviceSources: DiscoveredServiceSource[];
  services: DiscoveredServiceRef[];
  apps: DiscoveredAppRef[];
  buckets: Array<{ localName?: string; name: string; span: SourceSpan }>;
  delivery: DiscoveredDelivery;
  functions: DiscoveredFunction[];
  nativeExports: DiscoveredNativeExport[];
  exports: Record<string, string>;
  triggers: DiscoveredTrigger[];
  lifecycle: DiscoveredLifecycle[];
  policies: DiscoveredPolicy[];
  diagnostics: CompilerDiagnostic[];
}

interface FactoryFunctionRecord {
  id: string;
  file: string;
  source: ts.SourceFile;
  node: ts.FunctionLikeDeclaration;
  bindings: ImportBindingMap;
}

interface ImportBindingMap {
  // Maps local identifier -> { pkg, imported }
  named: Map<string, { pkg: string; imported: string }>;
  // Maps local namespace identifier -> pkg
  namespaces: Map<string, string>;
  // Maps local identifier -> { targetFile, imported }
  relative: Map<string, { targetFile: string; imported: string }>;
}

interface DiscoveryState {
  files: Record<string, string>;
  entryFile: string;
  disabledFeatures: Set<string>;
  diagnostics: CompilerDiagnostic[];
  imports: Record<string, string[]>;
  serviceSources: DiscoveredServiceSource[];
  services: DiscoveredServiceRef[];
  serviceVarRefs: Map<string, string>;
  serviceEntryByVar: Map<string, DiscoveredServiceRef>;
  nativeOpByVar: Map<string, { entry: DiscoveredServiceRef; operation: string }>;
  opPolicyLayers: WeakMap<DiscoveredServiceRef, Map<string, Set<string>>>;
  factories: Map<string, FactoryFunctionRecord>;
  exportedFactories: Map<string, Map<string, string>>;
  expandingFactories: Set<string>;
  activeLayerKey: string;
  inAppSetup: boolean;
  lastCreatedService?: DiscoveredServiceRef;
  apps: DiscoveredAppRef[];
  buckets: Array<{ localName?: string; name: string; span: SourceSpan }>;
  delivery: DiscoveredDelivery;
  functions: DiscoveredFunction[];
  nativeExports: DiscoveredNativeExport[];
  fnByVar: Map<string, DiscoveredFunction>;
  fnCounter: number;
  exports: Record<string, string>;
  triggers: DiscoveredTrigger[];
  lifecycle: DiscoveredLifecycle[];
  policies: DiscoveredPolicy[];
  seenPolicyCategories: Set<string>;
  inlinePolicyCalls: Set<ts.CallExpression>;
  kind: "app" | "service" | "unknown";
  identity?: DiscoveredIdentity;
}

// Collect import bindings and reject disallowed packages or missing local modules.
function collectFileImports(source: ts.SourceFile, state: DiscoveryState): ImportBindingMap {
  const rel = toLogicalPath(source.fileName);
  const bindings: ImportBindingMap = { named: new Map(), namespaces: new Map(), relative: new Map() };
  const list: string[] = [];
  for (const stmt of source.statements) {
    // Only static import declarations contribute to the virtual dependency and alias maps.
    if (!ts.isImportDeclaration(stmt) || !ts.isStringLiteral(stmt.moduleSpecifier)) continue;
    const spec = stmt.moduleSpecifier.text;
    list.push(spec);
    const resolvedRel = checkImportAllowed(source, stmt, spec, rel, state);
    if (resolvedRel) recordRelativeImportClause(stmt.importClause, resolvedRel, bindings);
    else recordImportClause(stmt.importClause, spec, bindings);
  }
  state.imports[rel] = list;
  return bindings;
}

// Verify one import specifier resolves inside the project map or the Fused/Zod allowlist.
function checkImportAllowed(
  source: ts.SourceFile,
  stmt: ts.ImportDeclaration,
  spec: string,
  rel: string,
  state: DiscoveryState,
): string | null {
  // Relative imports must resolve inside the virtual file set to avoid host filesystem leaks.
  if (spec.startsWith("./") || spec.startsWith("../")) {
    const resolved = resolveRelativeProjectPath(spec, rel, state.files);
    if (!resolved) {
      state.diagnostics.push(diagAt(source, stmt.moduleSpecifier, "missing_import", `Cannot resolve relative import "${spec}"`));
    }
    return resolved;
  }
  // External imports outside the pinned Fused/Zod packages are forbidden in isolated compilation.
  if (!ALLOWED_PACKAGE_IMPORTS.has(spec)) {
    state.diagnostics.push(diagAt(source, stmt.moduleSpecifier, "disallowed_import", `Unified App source cannot import ${spec}`));
  }
  return null;
}

// Record relative named imports so shared service factory calls (e.g. useJira()) resolve across files.
function recordRelativeImportClause(
  clause: ts.ImportClause | undefined,
  targetFile: string,
  bindings: ImportBindingMap,
): void {
  // Side-effect-only or namespace relative imports do not bind direct factory identifiers.
  if (!clause?.namedBindings || !ts.isNamedImports(clause.namedBindings)) return;
  for (const el of clause.namedBindings.elements) {
    const imported = (el.propertyName ?? el.name).text;
    bindings.relative.set(el.name.text, { targetFile, imported });
  }
}

// Record named and namespace import aliases so calls stay recognized when renamed.
function recordImportClause(
  clause: ts.ImportClause | undefined,
  pkg: string,
  bindings: ImportBindingMap,
): void {
  // Side-effect-only or default-only imports carry no named or namespace bindings to alias.
  if (!clause?.namedBindings) return;
  // Namespace imports alias the entire module object (e.g. import * as fusedSvc from "@fused/services").
  if (ts.isNamespaceImport(clause.namedBindings)) {
    bindings.namespaces.set(clause.namedBindings.name.text, pkg);
    return;
  }
  for (const el of clause.namedBindings.elements) {
    const imported = (el.propertyName ?? el.name).text;
    bindings.named.set(el.name.text, { pkg, imported });
  }
}

// Resolve a call callee back to its canonical (pkg, exportName) when it targets Fused APIs.
function resolveFusedCallee(
  callee: ts.Expression,
  bindings: ImportBindingMap,
): { pkg: string; name: string } | null {
  const expr = unwrapExpression(callee);
  // Direct identifier calls resolve via named imports (e.g. useFunction(...)).
  if (ts.isIdentifier(expr)) {
    const found = bindings.named.get(expr.text);
    return found ? { pkg: found.pkg, name: found.imported } : null;
  }
  // Member calls resolve via namespace imports (e.g. svc.useService(...)).
  if (ts.isPropertyAccessExpression(expr) && ts.isIdentifier(expr.expression)) {
    const pkg = bindings.namespaces.get(expr.expression.text);
    return pkg ? { pkg, name: expr.name.text } : null;
  }
  return null;
}

// Reject triple-slash reference directives and retired v1 exports before semantic discovery.
function checkDisallowedSyntax(source: ts.SourceFile, state: DiscoveryState): void {
  // Reference directives bypass import allowlists and expand ambient or filesystem scope.
  if (hasReferenceDirective(source)) {
    state.diagnostics.push(diagAt(source, source, "reference_directive", "Unified App source cannot use TypeScript reference directives"));
  }
  for (const stmt of source.statements) {
    const decl = exportsRetiredFusedConfig(stmt);
    // Retired fusedConfig exports must fail with a clear migration diagnostic.
    if (decl) state.diagnostics.push(diagAt(source, decl, "retired_fused_config", "fusedConfig is no longer supported; migrate to v2 app()/service() authoring"));
  }
}

// Return whether a node is a process.env property access.
function isProcessEnvAccess(node: ts.Node): boolean {
  return ts.isPropertyAccessExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === "process" && node.name.text === "env";
}

// Return whether a node is a Date.now() or Math.random() call.
function nondeterministicCallTarget(node: ts.Node): string | null {
  if (!ts.isCallExpression(node) || !ts.isPropertyAccessExpression(node.expression) || !ts.isIdentifier(node.expression.expression)) return null;
  const target = `${node.expression.expression.text}.${node.expression.name.text}`;
  return target === "Date.now" || target === "Math.random" ? target : null;
}

// Detect a single non-deterministic expression inside a static declaration subtree.
function nondeterministicReason(node: ts.Node): string | null {
  // Host env vars break deterministic compilation across machines and builds.
  if (isProcessEnvAccess(node)) return "Environment variables (process.env) cannot be used in declarations";
  const callTarget = nondeterministicCallTarget(node);
  // Time and randomness calls change output per compilation pass and violate reproducibility.
  if (callTarget) return `${callTarget}() cannot be used in declarations`;
  // Constructing a live Date reads wall-clock time during static declaration discovery.
  if (ts.isNewExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === "Date") {
    return "new Date() cannot be used in declarations";
  }
  return null;
}

// Reject non-deterministic host expressions inside setup/declaration config objects.
function checkDeterministicExpr(source: ts.SourceFile, root: ts.Node, state: DiscoveryState): void {
  // Walk only declaration arguments so runtime execute() logic is not restricted here.
  function visit(node: ts.Node): void {
    const reason = nondeterministicReason(node);
    if (reason) state.diagnostics.push(diagAt(source, node, "nondeterministic_declaration", reason));
    ts.forEachChild(node, visit);
  }
  visit(root);
}

// Find the enclosing variable name when a call initializes a const/let declaration.
function enclosingVarName(node: ts.Node): string | undefined {
  const parent = node.parent;
  if (parent && ts.isVariableDeclaration(parent) && ts.isIdentifier(parent.name)) {
    return parent.name.text;
  }
  return undefined;
}

// Evaluate a static string argument or emit a diagnostic explaining why a literal is required.
function expectStaticString(
  source: ts.SourceFile,
  expr: ts.Expression | undefined,
  label: string,
  state: DiscoveryState,
): string | null {
  // Missing arguments fail with a clear diagnostic tied to the call source.
  if (!expr) {
    state.diagnostics.push(diagAt(source, source, "missing_argument", `${label} requires a string literal`));
    return null;
  }
  const res = evalStaticValue(expr);
  // Require non-empty string literals so identity cannot depend on runtime state.
  if (!res.ok || !isNonEmptyString(res.value)) {
    state.diagnostics.push(diagAt(source, expr, "non_literal_argument", `${label} must be a non-empty string literal`));
    return null;
  }
  return res.value;
}

// Extract and validate static auth and headers options attached to a defineServiceSource or useService object literal.
function extractAuthAndHeaders(
  source: ts.SourceFile,
  obj: ts.ObjectLiteralExpression,
  state: DiscoveryState,
  authContext: "serviceSource",
): { authPolicy?: LoweredAuthPolicy; defaultHeaders?: Record<string, string>; dynamicHeaders?: Record<string, string> };
function extractAuthAndHeaders(
  source: ts.SourceFile,
  obj: ts.ObjectLiteralExpression,
  state: DiscoveryState,
  authContext: "useService",
): { authPolicy?: LoweredServiceAuthPolicy; defaultHeaders?: Record<string, string>; dynamicHeaders?: Record<string, string> };
function extractAuthAndHeaders(
  source: ts.SourceFile,
  obj: ts.ObjectLiteralExpression,
  state: DiscoveryState,
  authContext: "serviceSource" | "useService",
): { authPolicy?: LoweredServiceAuthPolicy; defaultHeaders?: Record<string, string>; dynamicHeaders?: Record<string, string> } {
  const out: { authPolicy?: LoweredServiceAuthPolicy; defaultHeaders?: Record<string, string>; dynamicHeaders?: Record<string, string> } = {};
  const authProp = findObjectProp(obj, "auth");
  const secProp = findObjectProp(obj, "security");
  // Lower declared auth schemes using strict source-definition rules or useService scheme-selector rules.
  if (authProp) {
    const authVal = evalStaticValue(authProp);
    // Evaluate optional security matrix only when explicitly declared on the options object.
    const secVal = secProp ? evalStaticValue(secProp) : { ok: true as const, value: undefined };
    // Non-literal auth configs cannot be lowered deterministically at compile time.
    if (!authVal.ok || !secVal.ok) {
      state.diagnostics.push(diagAt(source, authProp, "non_literal_auth", "auth and security declarations must be static literals"));
    } else {
      applyLoweredAuth(source, authProp, authVal.value, secVal.value, authContext, out, state);
    }
  }
  const headersProp = findObjectProp(obj, "headers");
  // Validate and partition literal static headers vs templated dynamic headers.
  if (headersProp) {
    extractHeadersProperty(source, headersProp, out, state);
  }
  return out;
}

// Lower auth using strict defineServiceSource rules or useService scheme-selector rules, recording diagnostics on errors.
function applyLoweredAuth(
  source: ts.SourceFile,
  node: ts.Node,
  authVal: unknown,
  secVal: unknown,
  authContext: "serviceSource" | "useService",
  out: { authPolicy?: LoweredServiceAuthPolicy },
  state: DiscoveryState,
): void {
  try {
    // Keep defineServiceSource strict (requiring full flows/apiKey metadata) while letting useService select existing contract schemes.
    out.authPolicy = authContext === "useService"
      ? lowerUseServiceAuth(authVal, secVal)
      : lowerServiceSourceAuth(authVal, secVal);
  } catch (err) {
    // Convert validation throws into source-anchored invalid_auth diagnostics for deterministic planning errors.
    state.diagnostics.push(diagAt(source, node, "invalid_auth", err instanceof Error ? err.message : String(err)));
  }
}

// Extract literal header entries including symbolic bucket template references like bucket.values.x.
function extractHeadersProperty(
  source: ts.SourceFile,
  headersExpr: ts.Expression,
  out: { defaultHeaders?: Record<string, string>; dynamicHeaders?: Record<string, string> },
  state: DiscoveryState,
): void {
  const unwrapped = unwrapExpression(headersExpr);
  // Require an object literal so every header key can be audited at compile time.
  if (!ts.isObjectLiteralExpression(unwrapped)) {
    state.diagnostics.push(diagAt(source, headersExpr, "non_literal_headers", "headers must be a static object literal"));
    return;
  }
  const raw: Record<string, string> = Object.create(null);
  for (const prop of unwrapped.properties) {
    // Reject spreads and computed methods because static auditing cannot inspect dynamic headers.
    if (!ts.isPropertyAssignment(prop)) {
      state.diagnostics.push(diagAt(source, prop, "non_literal_headers", "headers entries must be literal key/value pairs"));
      return;
    }
    const key = staticPropertyName(prop.name);
    const val = evalHeaderValue(prop.initializer);
    // Non-static header keys or values cannot be screened for smuggling or CR/LF.
    if (key === null || val === null) {
      state.diagnostics.push(diagAt(source, prop, "non_literal_headers", "headers keys and values must be static literals or ${bucket.*} templates"));
      return;
    }
    raw[key] = val;
  }
  const split = splitAndValidateHeaders(raw);
  for (const err of split.errors) {
    state.diagnostics.push(diagAt(source, headersExpr, err.code, err.message));
  }
  if (Object.keys(split.defaultHeaders).length > 0) out.defaultHeaders = split.defaultHeaders;
  if (Object.keys(split.dynamicHeaders).length > 0) out.dynamicHeaders = split.dynamicHeaders;
}

// Evaluate a header value allowing plain string literals and symbolic bucket.values/secrets member expressions.
function evalHeaderValue(expr: ts.Expression): string | null {
  const unwrapped = unwrapExpression(expr);
  if (ts.isStringLiteral(unwrapped) || ts.isNoSubstitutionTemplateLiteral(unwrapped)) return unwrapped.text;
  // Support direct member references like bucket.values.tenant or bucket.secrets.apiKey.
  if (ts.isPropertyAccessExpression(unwrapped) && ts.isPropertyAccessExpression(unwrapped.expression)) {
    const section = unwrapped.expression.name.text;
    if (section === "values" || section === "secrets") {
      return `\${bucket.${section}.${unwrapped.name.text}}`;
    }
  }
  return null;
}

// Check if a feature is disabled and emit a clear phase-numbered source-span diagnostic.
function checkFeatureGate(
  source: ts.SourceFile,
  node: ts.Node,
  feature: string,
  phase: number,
  state: DiscoveryState,
): boolean {
  // Block phased features with explicit diagnostics when disabled on this branch/plan.
  if (state.disabledFeatures.has(feature)) {
    state.diagnostics.push(diagAt(source, node, "feature_disabled", `${feature} is disabled in this environment (Phase ${phase} feature gate)`));
    return false;
  }
  return true;
}

// Record a cache/retry/timeout policy and reject duplicates or unbounded parameters.
function discoverPolicyCall(
  source: ts.SourceFile,
  call: ts.CallExpression,
  kind: "cache" | "retry" | "timeout",
  state: DiscoveryState,
  layerSet: Set<string>,
  recordGlobal = true,
): DiscoveredPolicy | null {
  checkDeterministicExpr(source, call, state);
  // Gate cache() under Phase 6 feature flag when disabled.
  if (kind === "cache" && !checkFeatureGate(source, call, "cache", 6, state)) return null;
  // Reject duplicate policy categories within the same declaration layer.
  if (layerSet.has(kind)) {
    state.diagnostics.push(diagAt(source, call, "duplicate_policy", `Duplicate ${kind} policy in the same layer`));
    return null;
  }
  layerSet.add(kind);
  const policy = parsePolicyArgs(source, call, kind, state);
  // Keep inline useService layer policies scoped to that service rather than leaking globally.
  if (policy && recordGlobal) state.policies.push(policy);
  return policy;
}

// Validate and build a bounded retry policy record using the shared runtime validator.
function parseRetryPolicy(source: ts.SourceFile, call: ts.CallExpression, value: unknown): DiscoveredPolicy {
  const attempts = validateRetryAttempts(value);
  return { category: "retry", attempts, span: spanOf(source, call) };
}

// Parse concrete bounded policy arguments for cache, retry, or timeout.
function parsePolicyArgs(
  source: ts.SourceFile,
  call: ts.CallExpression,
  kind: "cache" | "retry" | "timeout",
  state: DiscoveryState,
): DiscoveredPolicy | null {
  const first = call.arguments[0] ? evalStaticValue(call.arguments[0]) : { ok: false as const };
  // All policy parameters must be compile-time literals so runtime never creates unbounded limits.
  if (!first.ok) {
    state.diagnostics.push(diagAt(source, call, "non_literal_policy", `${kind}() requires a literal bounded argument`));
    return null;
  }
  try {
    // Dispatch to the matching bounded validator for each policy category.
    if (kind === "retry") return parseRetryPolicy(source, call, first.value);
    if (kind === "timeout") return { category: "timeout", durationMs: parseDurationMs(first.value as number | string, MAX_TIMEOUT_MS, "timeout"), span: spanOf(source, call) };
    return parseCachePolicy(source, call, first.value, state);
  } catch (err) {
    state.diagnostics.push(diagAt(source, call, "invalid_policy", err instanceof Error ? err.message : String(err)));
    return null;
  }
}

// Extract an operation name from a clearedBy element supporting string literals and useService operation handles.
function parseClearedByElement(el: ts.Expression, state: DiscoveryState): string {
  const lit = evalStaticValue(el);
  // Plain static string literals validate non-empty operation names directly.
  if (lit.ok) return assertNonEmptyString(lit.value, "cache.clearedBy");
  const unwrapped = unwrapExpression(el);
  // Tracked aliased or destructured native operation identifiers resolve to their operation name.
  if (ts.isIdentifier(unwrapped) && state.nativeOpByVar.has(unwrapped.text)) {
    return state.nativeOpByVar.get(unwrapped.text)!.operation;
  }
  const chain = readMemberChain(unwrapped);
  // Member references on a service variable (e.g. jira.editIssue) extract the trailing operation segment.
  if (chain && chain.segments.length === 1 && isValidNativeOpName(chain.segments[0])) {
    return chain.segments[0];
  }
  throw new Error("cache.clearedBy entries must be non-empty strings or native operation handles");
}

// Parse an optional clearedBy AST expression into validated operation invalidation names.
function parseClearedByAst(expr: ts.Expression | undefined, state: DiscoveryState): string[] {
  // Omitted clearedBy leaves the cache entry dependent on TTL/stale expiration alone.
  if (!expr) return [];
  const unwrapped = unwrapExpression(expr);
  // Require a static array literal so every invalidation edge is inspectable at compile time.
  if (!ts.isArrayLiteralExpression(unwrapped)) {
    throw new Error("cache.clearedBy must be an array of non-empty strings or operation handles");
  }
  return unwrapped.elements.map((el) => parseClearedByElement(el, state));
}

// Read an optional static literal property from a cache options object or throw on dynamic expressions.
function readStaticCacheProp(obj: ts.ObjectLiteralExpression, propName: string, errMessage: string): unknown {
  const expr = findObjectProp(obj, propName);
  // Absent optional properties return undefined without evaluating literals.
  if (!expr) return undefined;
  const res = evalStaticValue(expr);
  // Reject dynamic expressions so cache configuration stays strictly compile-time inspectable.
  if (!res.ok) throw new Error(errMessage);
  return res.value;
}

// Parse static cache options AST supporting both string literals and native operation handles in clearedBy.
function parseCacheOptionsAst(
  optsExpr: ts.Expression | undefined,
  state: DiscoveryState,
): { scope: string; key: string[]; clearedBy: string[]; staleMs?: number } {
  // Omitted options default to global scope with no custom key or invalidation edges.
  if (!optsExpr) return { scope: "global", key: [], clearedBy: [] };
  const unwrapped = unwrapExpression(optsExpr);
  // Require a static object literal without spread properties so options remain deterministic.
  if (!ts.isObjectLiteralExpression(unwrapped) || unwrapped.properties.some((p) => !ts.isPropertyAssignment(p))) {
    throw new Error("cache() options must be a static object literal");
  }
  const rawScope = readStaticCacheProp(unwrapped, "scope", "cache scope must be a static string literal");
  // Default omitted cache scope to "global" before validating against the closed scope vocabulary.
  const scope = validateCacheScope(rawScope ?? "global");
  const rawKey = readStaticCacheProp(unwrapped, "key", "cache.key must be a static string array");
  const key = [...validateStringList(rawKey, "cache.key")];
  const rawStale = readStaticCacheProp(unwrapped, "stale", "cache stale must be a static duration literal");
  // Parse optional stale-while-revalidate duration only when explicitly supplied.
  const staleMs = rawStale !== undefined ? parseDurationMs(rawStale as number | string, MAX_CACHE_TTL_MS, "cache stale") : undefined;
  const clearedBy = parseClearedByAst(findObjectProp(unwrapped, "clearedBy"), state);
  // Omit staleMs when unset so discovered policies never emit undefined properties.
  return { scope, key, clearedBy, ...(staleMs !== undefined ? { staleMs } : {}) };
}

// Parse cache ttl and optional stale/scope/key/clearedBy (invalidation-only dependencies).
function parseCachePolicy(
  source: ts.SourceFile,
  call: ts.CallExpression,
  rawTtl: unknown,
  state: DiscoveryState,
): DiscoveredPolicy {
  const ttlMs = parseDurationMs(rawTtl as number | string, MAX_CACHE_TTL_MS, "cache ttl");
  const { scope, key, clearedBy, staleMs } = parseCacheOptionsAst(call.arguments[1], state);
  return {
    category: "cache",
    ttlMs,
    // Omit staleMs when unset so discovered policies never emit explicit undefined fields.
    ...(staleMs !== undefined ? { staleMs } : {}),
    scope,
    key,
    invalidationDeps: clearedBy,
    span: spanOf(source, call),
  };
}

// Extract optional literal string properties into a discovered service reference.
function applyServiceLiteralOptions(optsObj: ts.ObjectLiteralExpression, entry: DiscoveredServiceRef): void {
  const versionVal = findObjectProp(optsObj, "version");
  const bucketVal = findObjectProp(optsObj, "bucket");
  const ver = versionVal ? evalStaticValue(versionVal) : { ok: false as const };
  const bkt = bucketVal ? evalStaticValue(bucketVal) : { ok: false as const };
  if (ver.ok && typeof ver.value === "string") entry.version = ver.value;
  if (bkt.ok && typeof bkt.value === "string") entry.bucket = bkt.value;
}

// Return whether a node is a direct identifier or member call matching cache/retry/timeout.
function extractInlinePolicyKind(el: ts.Expression): "cache" | "retry" | "timeout" | null {
  const unwrapped = unwrapExpression(el);
  // Only call expressions can declare an inline cache, retry, or timeout policy entry.
  if (!ts.isCallExpression(unwrapped)) return null;
  const calleeName = ts.isIdentifier(unwrapped.expression) ? unwrapped.expression.text : ts.isPropertyAccessExpression(unwrapped.expression) ? unwrapped.expression.name.text : "";
  return calleeName === "cache" || calleeName === "retry" || calleeName === "timeout" ? calleeName : null;
}

// Parse one policy call inside a useService policies array if it targets cache/retry/timeout.
function parseInlineServicePolicy(
  source: ts.SourceFile,
  el: ts.Expression,
  layer: Set<string>,
  state: DiscoveryState,
): DiscoveredPolicy | null {
  const unwrapped = unwrapExpression(el);
  const kind = extractInlinePolicyKind(unwrapped);
  // Ignore non-policy elements in the array without altering the active layer set.
  if (!kind) return null;
  const call = unwrapped as ts.CallExpression;
  // Record the unwrapped call node so wrapped policies like (retry(2)) or retry(2) as any never leak globally.
  state.inlinePolicyCalls.add(call);
  // Inline layer policies belong only to their enclosing useService call, never top-level state.policies.
  return discoverPolicyCall(source, call, kind, state, layer, false);
}

// Discover defineServiceSource(name, { from, auth?, security?, headers? }) declarations.
function discoverServiceSource(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): void {
  checkDeterministicExpr(source, call, state);
  const name = expectStaticString(source, call.arguments[0], "defineServiceSource name", state);
  const specExpr = call.arguments[1] ? unwrapExpression(call.arguments[1]) : undefined;
  // Every service source requires a static object literal containing a literal from descriptor.
  if (!name || !specExpr || !ts.isObjectLiteralExpression(specExpr)) {
    state.diagnostics.push(diagAt(source, call, "invalid_service_source", "defineServiceSource requires a static options object"));
    return;
  }
  const parsedFrom = parseServiceSourceFrom(source, specExpr, call, state);
  // Abort source registration when the protocol/location descriptor failed validation.
  if (!parsedFrom) return;
  const ah = extractAuthAndHeaders(source, specExpr, state, "serviceSource");
  // Reject dynamic ${bucket.*} or ${resource.*} templates on contract imports because dynamic bindings belong on useService().
  if (ah.dynamicHeaders && Object.keys(ah.dynamicHeaders).length > 0) {
    const headersNode = findObjectProp(specExpr, "headers") ?? specExpr;
    state.diagnostics.push(
      diagAt(source, headersNode, "dynamic_service_source_header", "defineServiceSource headers must be static string literals; dynamic templates are only supported on useService()"),
    );
    delete ah.dynamicHeaders;
  }
  state.serviceSources.push({
    name,
    fromKind: parsedFrom.kind,
    location: parsedFrom.location,
    // Surface attachments only when declared so single-surface discovery output stays unchanged.
    ...serviceSourceAttachField(parsedFrom),
    ...ah,
    // Surface canonical lowered authConfigs and securityRequirements directly when auth is declared.
    ...(ah.authPolicy
      ? {
          authConfigs: ah.authPolicy.authConfigs,
          securityRequirements: ah.authPolicy.securityRequirements,
        }
      : {}),
    span: spanOf(source, call),
  });
}

// Validate and extract { kind, location } from either { kind, location } or { openapi: "..." } shorthand.
function parseServiceSourceFrom(
  source: ts.SourceFile,
  specExpr: ts.ObjectLiteralExpression,
  call: ts.CallExpression,
  state: DiscoveryState,
): NormalizedServiceSourceFrom | null {
  const fromExpr = findObjectProp(specExpr, "from");
  const fromVal = fromExpr ? evalStaticValue(fromExpr) : { ok: false as const };
  // Require a static plain object so adapter kind and source location can be verified at compile time.
  if (!fromVal.ok || !isPlainObject(fromVal.value)) {
    state.diagnostics.push(diagAt(source, fromExpr ?? call, "invalid_service_source", "defineServiceSource requires a literal from object"));
    return null;
  }
  try {
    const normalized = normalizeServiceSourceFrom(fromVal.value);
    const gateNode = fromExpr ?? call;
    // Respect feature gates for the primary protocol and each attachment so a disabled protocol cannot ride along.
    if (!serviceSourceKinds(normalized).every((kind) => checkFeatureGate(source, gateNode, kind, 2, state))) return null;
    return normalized;
  } catch (err) {
    state.diagnostics.push(diagAt(source, fromExpr ?? call, "invalid_service_source", err instanceof Error ? err.message : String(err)));
    return null;
  }
}

// Read an optional static version string from a useService options object literal.
function readExplicitServiceVersion(optsExpr: ts.Expression | undefined): string | undefined {
  // Non-object options carry no static version pin to compare against inline @version syntax.
  if (!optsExpr || !ts.isObjectLiteralExpression(optsExpr)) return undefined;
  const verProp = findObjectProp(optsExpr, "version");
  const verVal = verProp ? evalStaticValue(verProp) : { ok: false as const };
  // Ignore non-string or dynamic version properties so applyServiceLiteralOptions/determinism checks own them.
  return verVal.ok && typeof verVal.value === "string" ? verVal.value : undefined;
}

// Discover useService(ref, opts?) declarations including inline @version pins, parent extensions, and layer policies.
function discoverUseService(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): void {
  checkDeterministicExpr(source, call, state);
  const { ref: rawRef, parentRef } = resolveUseServiceRef(source, call.arguments[0], state);
  // Unresolved service references already emit diagnostics and cannot be indexed for lifecycle bindings.
  if (!rawRef) return;
  const optsExpr = call.arguments[1] ? unwrapExpression(call.arguments[1]) : undefined;
  const explicitVersion = readExplicitServiceVersion(optsExpr);
  const parsed = resolveServiceRefWith(rawRef, { version: explicitVersion }, (kind, message) => {
    // Emit distinct diagnostic codes for malformed refs vs conflicting inline/options version pins.
    const code = kind === "invalid" ? "invalid_service_ref" : "conflicting_service_version";
    state.diagnostics.push(diagAt(source, call.arguments[0] ?? call, code, message));
  });
  // Abort service registration when inline ref syntax or version pin conflict failed.
  if (!parsed) return;
  const localName = enclosingVarName(call);
  const entry: DiscoveredServiceRef = {
    localName,
    boundFile: toLogicalPath(source.fileName),
    ref: parsed.ref,
    parentRef,
    // Attach version only when resolved from either inline "ref@version" or explicit options.
    ...(parsed.version !== undefined ? { version: parsed.version } : {}),
    policies: [],
    span: spanOf(source, call),
  };
  // Track variable aliases so downstream .use(), useEvent, useWebhook, and exports resolve service entries.
  if (localName) {
    state.serviceVarRefs.set(localName, parsed.ref);
    state.serviceEntryByVar.set(localName, entry);
  }
  // Extract optional auth, headers, and layer policies only when authored as a static object literal.
  if (optsExpr && ts.isObjectLiteralExpression(optsExpr)) {
    applyServiceLiteralOptions(optsExpr, entry);
    Object.assign(entry, extractAuthAndHeaders(source, optsExpr, state, "useService"));
    extractServiceLayerPolicies(source, optsExpr, entry, state);
  }
  state.lastCreatedService = entry;
  state.services.push(entry);
}

// Resolve a useService target from either a parent service identifier or a literal string.
function resolveUseServiceRef(
  source: ts.SourceFile,
  rawArg: ts.Expression | undefined,
  state: DiscoveryState,
): { ref: string | null; parentRef?: string } {
  const resolved = resolveLifecycleServiceRef(source, rawArg, "useService ref", state);
  return resolved.fromVar ? { ref: resolved.ref, parentRef: resolved.ref ?? undefined } : { ref: resolved.ref };
}

// Parse inline policies: [...] array on a useService call without leaking into the global layer.
function extractServiceLayerPolicies(
  source: ts.SourceFile,
  optsObj: ts.ObjectLiteralExpression,
  entry: DiscoveredServiceRef,
  state: DiscoveryState,
): void {
  const policiesExpr = findObjectProp(optsObj, "policies");
  // Services without an explicit policies property inherit only parent or global defaults.
  if (!policiesExpr) return;
  const unwrapped = unwrapExpression(policiesExpr);
  // Only static array literals can be inspected for inline layer-scoped policy calls.
  if (!ts.isArrayLiteralExpression(unwrapped)) return;
  const layer = new Set<string>();
  for (const el of unwrapped.elements) {
    const p = parseInlineServicePolicy(source, el, layer, state);
    // Append only successfully parsed layer policies while diagnostics record invalid entries.
    if (p) entry.policies.push(p);
  }
}

// Extract and validate static string/idempotency fields for an app() or service() root call.
function parseRootOptions(
  source: ts.SourceFile,
  call: ts.CallExpression,
  kind: "app" | "service",
  state: DiscoveryState,
): DiscoveredIdentity | null {
  const name = expectStaticString(source, call.arguments[0], `${kind} name`, state);
  const optsExpr = call.arguments[1] ? unwrapExpression(call.arguments[1]) : undefined;
  if (optsExpr) checkDeterministicExpr(source, optsExpr, state);
  const optsVal = optsExpr ? evalStaticValue(optsExpr) : { ok: false as const };
  // Root identity requires a static name and literal options containing a string version pin.
  if (!name || !optsVal.ok || !isPlainObject(optsVal.value) || typeof optsVal.value.version !== "string") {
    state.diagnostics.push(diagAt(source, call, "invalid_root_options", `${kind}() requires a literal options object with version`));
    return null;
  }
  return buildRootIdentity(source, call, optsExpr, name, optsVal.value, state);
}

// Build a normalized DiscoveredIdentity from validated literal options.
function buildRootIdentity(
  source: ts.SourceFile,
  call: ts.CallExpression,
  optsExpr: ts.Expression | undefined,
  name: string,
  opts: Record<string, unknown>,
  state: DiscoveryState,
): DiscoveredIdentity {
  const idemp = opts.idempotency;
  const validIdemp = typeof idemp === "string" && IDEMPOTENCY_MODES.has(idemp);
  // Emit a diagnostic when an authored idempotency literal falls outside the closed contract set.
  if (idemp !== undefined && !validIdemp) {
    state.diagnostics.push(diagAt(source, optsExpr ?? call, "invalid_idempotency", "idempotency must be on, off, or required"));
  }
  return {
    name,
    version: opts.version as string,
    team: typeof opts.team === "string" ? opts.team : undefined,
    idempotency: validIdemp ? (idemp as "on" | "off" | "required") : "on",
    description: typeof opts.description === "string" ? opts.description : undefined,
    span: spanOf(source, call),
  };
}

// Discover app(name, opts, setup) or service(name, opts, setup) root identity and namespace.
function discoverRootDeclaration(
  source: ts.SourceFile,
  call: ts.CallExpression,
  kind: "app" | "service",
  bindings: ImportBindingMap,
  state: DiscoveryState,
): void {
  const rel = toLogicalPath(source.fileName);
  // Ignore standalone service(...) publications in imported helper modules when compiling a different entryFile.
  if (rel !== state.entryFile) return;
  // Prevent conflicting multiple root declarations in the entry file.
  if (state.identity) {
    state.diagnostics.push(diagAt(source, call, "duplicate_root", `Duplicate ${kind}() declaration; a project may define only one root`));
    return;
  }
  const identity = parseRootOptions(source, call, kind, state);
  // Stop discovery for this root when required identity options are missing or invalid.
  if (!identity) return;
  state.kind = kind;
  state.identity = identity;
  const setupFn = call.arguments[2] ? unwrapExpression(call.arguments[2]) : undefined;
  // Walk the setup callback body (expanding any called service factory helpers) before inspecting exports.
  if (setupFn && (ts.isArrowFunction(setupFn) || ts.isFunctionExpression(setupFn))) {
    const prevInAppSetup = state.inAppSetup;
    // Mark app() setup active so useFunction() declarations outside app setup are rejected deterministically.
    state.inAppSetup = kind === "app" ? true : prevInAppSetup;
    try {
      walkDiscoverySubtree(source, setupFn.body, bindings, state, `${rel}#root`);
      // Only app() roots return a public function or native-operation namespace tree from their setup callback.
      if (kind === "app") {
        const nativeBindings = preDiscoverSetupBindings(source, setupFn, bindings, state);
        discoverSetupExports(source, setupFn, bindings, nativeBindings, state);
      }
    } finally {
      state.inAppSetup = prevInAppSetup;
    }
  }
}

interface NativeOpCandidate {
  serviceRef: string;
  operation: string;
  fromFused?: boolean;
}

interface SetupNativeBindings {
  serviceVars: Map<string, string>;
  fusedNames: Set<string>;
  fusedNs: Set<string>;
  fusedSvcVars: Map<string, string>;
  nativeOpVars: Map<string, NativeOpCandidate>;
}

// Combine own ServiceRef metadata keys and reserved JS/Object.prototype keys so AST discovery matches runtime Proxy guards.
const RESERVED_NATIVE_OPS = new Set<string>([...SERVICE_REF_OWN_KEYS, ...SERVICE_REF_RESERVED_KEYS]);

// Seed file-level @fused/operations and prior useService bindings before scanning setup() statements.
function initSetupNativeBindings(bindings: ImportBindingMap, state: DiscoveryState): SetupNativeBindings {
  const fusedNames = new Set<string>();
  const fusedNs = new Set<string>();
  for (const [local, info] of bindings.named) {
    // Capture named or aliased imports of `fused` from @fused/operations.
    if (info.pkg === "@fused/operations" && info.imported === "fused") fusedNames.add(local);
  }
  for (const [local, pkg] of bindings.namespaces) {
    // Capture namespace imports (`import * as ops from "@fused/operations"`).
    if (pkg === "@fused/operations") fusedNs.add(local);
  }
  const nativeOpVars = new Map<string, NativeOpCandidate>();
  for (const [varName, info] of state.nativeOpByVar.entries()) {
    nativeOpVars.set(varName, { serviceRef: info.entry.ref, operation: info.operation });
  }
  return {
    serviceVars: new Map(state.serviceVarRefs),
    fusedNames,
    fusedNs,
    fusedSvcVars: new Map(),
    nativeOpVars,
  };
}

// Extract a static root identifier and member-property chain from nested dot/element accesses.
function readMemberChain(expr: ts.Expression): { root: string; segments: string[] } | null {
  const unwrapped = unwrapExpression(expr);
  // Base case: stop recursing at the root identifier starting the member chain.
  if (ts.isIdentifier(unwrapped)) return { root: unwrapped.text, segments: [] };
  // Append static dot-access property names while propagating unresolved bases as null.
  if (ts.isPropertyAccessExpression(unwrapped)) {
    const base = readMemberChain(unwrapped.expression);
    return base ? { root: base.root, segments: [...base.segments, unwrapped.name.text] } : null;
  }
  // Support literal bracket access (e.g. jira["getIssue"]) alongside dot access.
  if (ts.isElementAccessExpression(unwrapped) && unwrapped.argumentExpression) {
    const base = readMemberChain(unwrapped.expression);
    const key = evalStaticValue(unwrapped.argumentExpression);
    return base && key.ok && typeof key.value === "string"
      ? { root: base.root, segments: [...base.segments, key.value] }
      : null;
  }
  return null;
}

// Reject metadata, reserved JS control, prototype, or non-identifier segments as native operation names.
function isValidNativeOpName(name: string): boolean {
  return SINGLE_SEGMENT_PATTERN.test(name) && !RESERVED_NATIVE_OPS.has(name);
}

// Match a static member chain rooted at fused or ops.fused to a service alias or operation reference.
function matchFusedMemberChain(chain: { root: string; segments: string[] }, native: SetupNativeBindings): { service?: string; op?: string } | null {
  let segs = chain.segments;
  // Unwrap leading `fused` segment when accessed through an `@fused/operations` namespace import.
  if (native.fusedNs.has(chain.root) && segs[0] === "fused") segs = segs.slice(1);
  // Reject chains not rooted at a tracked `fused` import binding.
  else if (!native.fusedNames.has(chain.root)) return null;
  // One trailing segment names a service handle (e.g. fused.jira).
  if (segs.length === 1) return { service: segs[0] };
  // Two trailing segments name a service operation leaf when the operation name is valid.
  if (segs.length === 2 && isValidNativeOpName(segs[1])) return { service: segs[0], op: segs[1] };
  return null;
}

// Resolve a single-segment member access on a tracked service or fused-service variable.
function resolveServiceMemberRef(chain: { root: string; segments: string[] }, native: SetupNativeBindings): NativeOpCandidate | null {
  // Only single-segment accesses on a service handle name an operation directly.
  if (chain.segments.length !== 1) return null;
  const op = chain.segments[0];
  // Block own metadata and reserved prototype/control keys from resolving as native operations.
  if (!isValidNativeOpName(op)) return null;
  // Direct service handle member access: jira.getIssue (rejecting own metadata like jira.version).
  if (native.serviceVars.has(chain.root)) return { serviceRef: native.serviceVars.get(chain.root)!, operation: op };
  // Aliased fused service variable: stripe.listCustomers.
  if (native.fusedSvcVars.has(chain.root)) return { serviceRef: native.fusedSvcVars.get(chain.root)!, operation: op, fromFused: true };
  return null;
}

// Unwrap chained `.use(...)` calls to locate the underlying native operation reference expression.
function unwrapOperationUseTarget(expr: ts.Expression): ts.Expression {
  let cursor = unwrapExpression(expr);
  while (ts.isCallExpression(cursor) && ts.isPropertyAccessExpression(cursor.expression) && cursor.expression.name.text === "use") {
    cursor = unwrapExpression(cursor.expression.expression);
  }
  return cursor;
}

// Resolve an expression directly to a native service operation candidate, or null if not a service op.
function resolveNativeExportRef(expr: ts.Expression, native: SetupNativeBindings): NativeOpCandidate | null {
  const unwrapped = unwrapOperationUseTarget(expr);
  // Reuse destructured or aliased native operation variables captured in setup().
  if (ts.isIdentifier(unwrapped)) return native.nativeOpVars.get(unwrapped.text) ?? null;
  const chain = readMemberChain(unwrapped);
  // Dynamic or non-member expressions cannot identify a static native operation.
  if (!chain) return null;
  const svcMember = resolveServiceMemberRef(chain, native);
  // Prefer direct tracked service-variable accesses before checking fused.* chains.
  if (svcMember) return svcMember;
  const fused = matchFusedMemberChain(chain, native);
  // Return fused references only when both service and operation segments resolved.
  return fused?.service && fused.op ? { serviceRef: fused.service, operation: fused.op, fromFused: true } : null;
}

// Record a pre-discovered useService() variable binding without duplicating global service discovery.
function recordPreDiscoveredServiceVar(decl: ts.VariableDeclaration, init: ts.CallExpression, native: SetupNativeBindings): void {
  // Ignore destructured useService() calls because they do not bind a single service variable.
  if (!ts.isIdentifier(decl.name)) return;
  const arg = init.arguments[0] ? unwrapExpression(init.arguments[0]) : undefined;
  // Missing service arguments are reported elsewhere by full useService discovery.
  if (!arg) return;
  // Propagate parent service identity when extending an existing useService() handle.
  if (ts.isIdentifier(arg) && native.serviceVars.has(arg.text)) {
    native.serviceVars.set(decl.name.text, native.serviceVars.get(arg.text)!);
    return;
  }
  const val = evalStaticValue(arg);
  // Strip inline "@version" pins so native exports carry the canonical service ref key.
  if (val.ok && isNonEmptyString(val.value)) {
    const clean = resolveServiceRefWith(val.value, undefined, () => undefined)?.ref ?? val.value;
    native.serviceVars.set(decl.name.text, clean);
  }
}

// Check whether a chain directly names a tracked fused root import.
function isFusedRootChain(chain: { root: string; segments: string[] }, native: SetupNativeBindings): boolean {
  return chain.segments.length === 0 && (native.fusedNames.has(chain.root) || native.fusedNs.has(chain.root));
}

// Determine what kind of source object a destructured initializer points at.
function classifyDestructuredSource(
  chain: { root: string; segments: string[] },
  native: SetupNativeBindings,
): { kind: "op"; serviceRef: string; fromFused?: boolean } | { kind: "fused_root" } | null {
  // Bare identifier may alias a tracked useService or fused service handle.
  if (chain.segments.length === 0) {
    // Tracked useService() handles yield direct native operation candidates when destructured.
    if (native.serviceVars.has(chain.root)) return { kind: "op", serviceRef: native.serviceVars.get(chain.root)! };
    // Tracked fused service aliases also yield native operation candidates when destructured.
    if (native.fusedSvcVars.has(chain.root)) return { kind: "op", serviceRef: native.fusedSvcVars.get(chain.root)!, fromFused: true };
    // Destructuring directly off `fused` binds service aliases rather than operations.
    if (isFusedRootChain(chain, native)) return { kind: "fused_root" };
  }
  const fusedSvc = matchFusedMemberChain(chain, native)?.service;
  // Destructuring off `fused.<service>` binds native operations scoped to that service alias.
  return fusedSvc ? { kind: "op", serviceRef: fusedSvc, fromFused: true } : null;
}

// Record one destructured binding element onto either fused service aliases or native op aliases.
function recordDestructuredElement(
  el: ts.BindingElement,
  target: { kind: "op"; serviceRef: string; fromFused?: boolean } | { kind: "fused_root" },
  native: SetupNativeBindings,
): void {
  // Skip nested binding patterns because operations and services are flat properties.
  if (!ts.isIdentifier(el.name)) return;
  const prop = el.propertyName && ts.isIdentifier(el.propertyName) ? el.propertyName.text : el.name.text;
  // Destructuring directly off fused binds service aliases; destructuring off a service binds native ops.
  if (target.kind === "fused_root") {
    native.fusedSvcVars.set(el.name.text, prop);
  } else if (isValidNativeOpName(prop)) {
    native.nativeOpVars.set(el.name.text, { serviceRef: target.serviceRef, operation: prop, fromFused: target.fromFused });
  }
}

// Record object-destructured service or native operation bindings inside setup().
function recordDestructuredNativeVars(decl: ts.VariableDeclaration, native: SetupNativeBindings): void {
  // Only initialized object destructuring can alias service handles or native operations.
  if (!ts.isObjectBindingPattern(decl.name) || !decl.initializer) return;
  const chain = readMemberChain(decl.initializer);
  const target = chain ? classifyDestructuredSource(chain, native) : null;
  // Ignore destructuring from unrelated values outside tracked service or fused handles.
  if (!target) return;
  for (const el of decl.name.elements) {
    recordDestructuredElement(el, target, native);
  }
}

// Handle pre-discovery of useFunction() and useService() call initializers inside setup().
function preDiscoverSetupCall(
  source: ts.SourceFile,
  decl: ts.VariableDeclaration,
  init: ts.CallExpression,
  bindings: ImportBindingMap,
  state: DiscoveryState,
  native: SetupNativeBindings,
): boolean {
  const callee = resolveFusedCallee(init.expression, bindings);
  // Register useFunction() entries without duplicating spans already discovered in setup().
  if (callee?.pkg === "@fused/unified-app" && callee.name === "useFunction") {
    recordFunctionIfNew(source, init, state);
    return true;
  }
  // Track useService() bindings locally so native export leaves resolve prior to the outer walk.
  if (callee?.pkg === "@fused/services" && callee.name === "useService") {
    recordPreDiscoveredServiceVar(decl, init, native);
    return true;
  }
  return false;
}

// Record one variable declaration for useFunction(), useService(), or native operation aliases.
function preDiscoverSetupDecl(
  source: ts.SourceFile,
  decl: ts.VariableDeclaration,
  bindings: ImportBindingMap,
  state: DiscoveryState,
  native: SetupNativeBindings,
): void {
  // Declarations without initializers cannot bind functions, services, or native operations.
  if (!decl.initializer) return;
  const init = unwrapExpression(decl.initializer);
  // Stop once a useFunction() or useService() call initializer claimed this declaration.
  if (ts.isCallExpression(init) && preDiscoverSetupCall(source, decl, init, bindings, state, native)) return;
  // Record destructured service or operation aliases (`const { getIssue } = jira`).
  if (ts.isObjectBindingPattern(decl.name)) {
    recordDestructuredNativeVars(decl, native);
    return;
  }
  // Only plain identifier bindings can create single native-op or fused-service aliases.
  if (!ts.isIdentifier(decl.name)) return;
  const op = resolveNativeExportRef(init, native);
  // Track direct aliases to native operations (e.g. `const get = jira.getIssue`).
  if (op) {
    native.nativeOpVars.set(decl.name.text, op);
    return;
  }
  const chain = readMemberChain(init);
  const fused = chain ? matchFusedMemberChain(chain, native) : null;
  // Track direct aliases to fused service namespaces (e.g. `const stripe = fused.stripe`).
  if (fused?.service && !fused.op) native.fusedSvcVars.set(decl.name.text, fused.service);
}

// Pre-scan setup() body for variable-bound useFunction(), useService(), and native op aliases.
function preDiscoverSetupBindings(
  source: ts.SourceFile,
  setupFn: ts.ArrowFunction | ts.FunctionExpression,
  bindings: ImportBindingMap,
  state: DiscoveryState,
): SetupNativeBindings {
  const native = initSetupNativeBindings(bindings, state);
  // Concise arrow bodies cannot host preceding variable declarations to pre-discover.
  if (!ts.isBlock(setupFn.body)) return native;
  for (const stmt of setupFn.body.statements) {
    // Only variable declarations can bind named factories or native operation references.
    if (!ts.isVariableStatement(stmt)) continue;
    for (const decl of stmt.declarationList.declarations) {
      preDiscoverSetupDecl(source, decl, bindings, state, native);
    }
  }
  return native;
}

// Extract useFunction() metadata without executing Zod schemas or handlers.
function discoverUseFunction(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): DiscoveredFunction {
  const localName = enclosingVarName(call);
  const id = localName ? `entry_${localName}` : `entry_fn_${++state.fnCounter}`;
  const fn: DiscoveredFunction = { id, localName, searchable: [], snapshot: false, span: spanOf(source, call) };
  const def = call.arguments[0] ? unwrapExpression(call.arguments[0]) : undefined;
  if (def && ts.isObjectLiteralExpression(def)) {
    applyFunctionMetadata(source, def, fn, state);
  }
  state.functions.push(fn);
  if (localName) state.fnByVar.set(localName, fn);
  return fn;
}

// Validate and attach searchable paths from a useFunction object literal.
function applySearchableMeta(source: ts.SourceFile, def: ts.ObjectLiteralExpression, fn: DiscoveredFunction, state: DiscoveryState): void {
  const searchExpr = findObjectProp(def, "searchable");
  // Omit searchable validation when the entry declares no searchable paths.
  if (!searchExpr) return;
  const val = evalStaticValue(searchExpr);
  // Non-literal searchable expressions are rejected by typecheck/runtime rather than silently truncated.
  if (!val.ok || !Array.isArray(val.value)) return;
  try {
    fn.searchable = [...validateSearchablePathsWith(val.value, {
      maxPaths: MAX_SEARCHABLE_PATHS,
      rejectPrefixCollisions: true,
      onError: (kind, detail) => { throw new Error(`${kind}: ${detail}`); },
    })];
  } catch (err) {
    state.diagnostics.push(diagAt(source, searchExpr, "invalid_searchable", err instanceof Error ? err.message : String(err)));
  }
}

// Read an optional static boolean property, emitting invalid_recovery if a non-boolean literal is supplied.
function readOptionalBooleanMeta(
  source: ts.SourceFile,
  def: ts.ObjectLiteralExpression,
  propName: string,
  state: DiscoveryState,
): { value: boolean | undefined; invalid: boolean } {
  const expr = findObjectProp(def, propName);
  // Absent flags leave default lowering rules active.
  if (!expr) return { value: undefined, invalid: false };
  const evaluated = evalStaticValue(expr);
  // Accept literal booleans verbatim so discovery matches runtime validation.
  if (evaluated.ok && typeof evaluated.value === "boolean") {
    return { value: evaluated.value, invalid: false };
  }
  // Reject non-boolean literals loudly so bogus values cannot silently weaken durability.
  if (evaluated.ok) {
    state.diagnostics.push(diagAt(source, expr, "invalid_recovery", `${propName} must be a boolean`));
    return { value: undefined, invalid: true };
  }
  return { value: undefined, invalid: false };
}

// Evaluate an optional recovery property once so callers distinguish omitted/undefined from present values.
function readRecoveryExpr(def: ts.ObjectLiteralExpression): {
  expr: ts.Expression | undefined;
  evalResult: ReturnType<typeof evalStaticValue> | undefined;
  hasRecovery: boolean;
} {
  const expr = findObjectProp(def, "recovery");
  // Absent recovery expressions leave default lowering active without static evaluation.
  if (!expr) return { expr: undefined, evalResult: undefined, hasRecovery: false };
  const unwrapped = unwrapExpression(expr);
  // Treat literal `recovery: undefined` as absent to match runtime `def.recovery !== undefined`
  // (evalStaticValue returns ok: false for identifiers).
  if (ts.isIdentifier(unwrapped) && unwrapped.text === "undefined") {
    return { expr: undefined, evalResult: undefined, hasRecovery: false };
  }
  const evalResult = evalStaticValue(expr);
  return { expr, evalResult, hasRecovery: true };
}

// Validate and attach an optional recovery object literal using the caller's default trigger mode.
function applyOptionalRecoveryProp(
  source: ts.SourceFile,
  rec: ReturnType<typeof readRecoveryExpr>,
  defaultMode: "manual" | "automatic",
  fn: DiscoveredFunction,
  state: DiscoveryState,
): boolean {
  // Omitted or explicitly undefined recovery blocks allow stepRecovery defaults to fill bounded automatic settings later.
  if (!rec.hasRecovery || !rec.expr || !rec.evalResult) return false;
  // Non-object or dynamic recovery expressions cannot be validated statically in Pass 1.
  if (!rec.evalResult.ok || !isPlainObject(rec.evalResult.value)) return false;
  return !applyValidatedRecovery(source, rec.expr, rec.evalResult.value, defaultMode, fn, state);
}

// Lower effective stepRecovery onto DiscoveredFunction snapshot and default bounded recovery fields.
function applyStepRecoveryLowering(
  effectiveStepRecovery: boolean,
  stepInvalid: boolean,
  recInvalid: boolean,
  fn: DiscoveredFunction,
): void {
  // Avoid emitting lowered defaults when stepRecovery itself failed literal validation.
  if (stepInvalid) return;
  fn.stepRecovery = effectiveStepRecovery;
  // When stepRecovery is disabled, keep snapshot false unless explicitly enabled with a recovery block.
  if (!effectiveStepRecovery) return;
  fn.snapshot = true;
  // Supply bounded automatic recovery defaults only when no valid explicit recovery block was authored.
  if (!fn.recovery && !recInvalid) {
    fn.recovery = { ...DEFAULT_STEP_RECOVERY_POLICY };
  }
}

// Validate and attach stepRecovery, recovery, and snapshot policy metadata from a useFunction object literal.
function applyRecoveryMeta(source: ts.SourceFile, def: ts.ObjectLiteralExpression, fn: DiscoveredFunction, state: DiscoveryState): void {
  const snap = readOptionalBooleanMeta(source, def, "snapshot", state);
  const step = readOptionalBooleanMeta(source, def, "stepRecovery", state);
  const rec = readRecoveryExpr(def);
  // Track explicit author intent so Pass 2 only downgrades implicit stepRecovery defaults for useApp callers.
  if (step.value !== undefined || snap.value === true) fn.stepRecoveryExplicit = true;
  // Preserve explicit snapshot: true before evaluating stepRecovery defaults or coupling diagnostics.
  if (snap.value === true) fn.snapshot = true;
  // Explicit snapshot: true still requires an explicit recovery policy so retries stay bounded and intentional.
  if (snap.value === true && !rec.hasRecovery) {
    state.diagnostics.push(diagAt(source, findObjectProp(def, "snapshot") ?? def, "snapshot_without_recovery", "snapshot: true requires an explicit recovery policy"));
    return;
  }
  // Force effective stepRecovery off when its literal failed validation; otherwise reuse the shared runtime flag rule.
  const effectiveStepRecovery = step.invalid ? false : resolveStepRecoveryFlag(snap.value, step.value, rec.hasRecovery);
  const defaultMode = effectiveStepRecovery ? "automatic" : "manual";
  const recInvalid = applyOptionalRecoveryProp(source, rec, defaultMode, fn, state);
  // Mark recoveryExplicit only after Pass 1 accepts an authored recovery block, before default lowering fills fn.recovery.
  if (fn.recovery !== undefined) fn.recoveryExplicit = true;
  applyStepRecoveryLowering(effectiveStepRecovery, step.invalid, recInvalid, fn);
}

// Merge default recovery values and validate bounds, returning true when valid or emitting diagnostics on error.
function applyValidatedRecovery(
  source: ts.SourceFile,
  recExpr: ts.Expression,
  raw: Record<string, unknown>,
  defaultMode: "manual" | "automatic",
  fn: DiscoveredFunction,
  state: DiscoveryState,
): boolean {
  try {
    const merged = {
      mode: defaultMode,
      maxAttempts: DEFAULT_RECOVERY_MAX_ATTEMPTS,
      backoffSeconds: DEFAULT_RECOVERY_BACKOFF_SECONDS,
      ...raw,
    };
    validateRecoveryFields(merged, (_f, msg) => { throw new Error(msg); });
    fn.recovery = merged as DiscoveredFunction["recovery"];
    return true;
  } catch (err) {
    // Surface validation failures as invalid_recovery diagnostics so Pass 1 omits broken recovery blocks from lowering.
    state.diagnostics.push(diagAt(source, recExpr, "invalid_recovery", err instanceof Error ? err.message : String(err)));
    return false;
  }
}

// Validate and attach explicit uses: [...] operation bounds on a discovered function.
function applyUsesMeta(source: ts.SourceFile, def: ts.ObjectLiteralExpression, fn: DiscoveredFunction, state: DiscoveryState): void {
  const usesExpr = findObjectProp(def, "uses");
  // Entries without an explicit uses bound rely purely on static call-graph inference.
  if (!usesExpr) return;
  const usesVal = evalStaticValue(usesExpr);
  // Require every uses entry to be a static string literal so upper bounds stay auditable.
  if (!usesVal.ok || !Array.isArray(usesVal.value) || usesVal.value.some((v) => typeof v !== "string")) {
    state.diagnostics.push(diagAt(source, usesExpr, "invalid_uses", "uses must be a literal array of operation strings"));
    return;
  }
  fn.uses = [...usesVal.value];
}

// Validate and apply optional entry-level idempotency literal, emitting invalid_idempotency on bogus values.
function applyIdempotencyMeta(source: ts.SourceFile, def: ts.ObjectLiteralExpression, fn: DiscoveredFunction, state: DiscoveryState): void {
  const idempExpr = findObjectProp(def, "idempotency");
  // Omitted idempotency inherits the app-level default policy.
  if (!idempExpr) return;
  const idempVal = evalStaticValue(idempExpr);
  // Accept only closed contract modes when statically evaluated; otherwise report invalid_idempotency.
  if (idempVal.ok && typeof idempVal.value === "string" && IDEMPOTENCY_MODES.has(idempVal.value)) {
    fn.idempotency = idempVal.value as "on" | "off" | "required";
    return;
  }
  // Mirror app() diagnostics so bogus literals like "bogus" are never silently ignored.
  if (idempVal.ok && idempVal.value !== undefined) {
    state.diagnostics.push(diagAt(source, idempExpr, "invalid_idempotency", "idempotency must be on, off, or required"));
  }
}

// Populate searchable, description, idempotency, snapshot, stepRecovery, recovery, and uses on a discovered function.
function applyFunctionMetadata(
  source: ts.SourceFile,
  def: ts.ObjectLiteralExpression,
  fn: DiscoveredFunction,
  state: DiscoveryState,
): void {
  const descExpr = findObjectProp(def, "description");
  const descVal = descExpr ? evalStaticValue(descExpr) : { ok: false as const };
  if (descVal.ok && typeof descVal.value === "string") fn.description = descVal.value;
  applySearchableMeta(source, def, fn, state);
  applyIdempotencyMeta(source, def, fn, state);
  applyRecoveryMeta(source, def, fn, state);
  applyUsesMeta(source, def, fn, state);
}

// Find the returned object literal from setup()'s body.
function findSetupReturnObject(fn: ts.ArrowFunction | ts.FunctionExpression): ts.ObjectLiteralExpression | null {
  // Concise expression arrows return their namespace object directly without a block statement.
  if (!ts.isBlock(fn.body)) {
    const expr = unwrapExpression(fn.body);
    return ts.isObjectLiteralExpression(expr) ? expr : null;
  }
  for (const stmt of fn.body.statements) {
    // Inspect the explicit top-level return expression as the app's static export surface.
    if (ts.isReturnStatement(stmt) && stmt.expression) {
      const expr = unwrapExpression(stmt.expression);
      return ts.isObjectLiteralExpression(expr) ? expr : null;
    }
  }
  return null;
}

// Extract and validate static nested namespace exports returned from app setup().
function discoverSetupExports(
  source: ts.SourceFile,
  setupFn: ts.ArrowFunction | ts.FunctionExpression,
  bindings: ImportBindingMap,
  nativeBindings: SetupNativeBindings,
  state: DiscoveryState,
): void {
  const ret = findSetupReturnObject(setupFn);
  // Reject non-literal or mutable export returns so the public contract stays deterministic.
  if (!ret) {
    state.diagnostics.push(diagAt(source, setupFn, "mutable_exports", "app setup() must return a static object literal namespace"));
    return;
  }
  const sdkNames = new Set<string>();
  walkExportObject(source, ret, "", bindings, nativeBindings, state, sdkNames);
  // Reject overlapping export prefixes such as "orders" alongside "orders.get" that conflict in SDK namespaces.
  if (hasDottedPrefixCollision(Object.keys(state.exports))) {
    state.diagnostics.push(diagAt(source, ret, "ambiguous_export_path", "Export paths cannot collide by prefix"));
  }
}

// Recursively walk a static setup() return object and validate every segment and leaf.
function walkExportObject(
  source: ts.SourceFile,
  obj: ts.ObjectLiteralExpression,
  prefix: string,
  bindings: ImportBindingMap,
  nativeBindings: SetupNativeBindings,
  state: DiscoveryState,
  sdkNames: Set<string>,
): void {
  for (const prop of obj.properties) {
    // Reject spread assignments and getters because they obscure the static public namespace.
    if (!ts.isPropertyAssignment(prop) && !ts.isShorthandPropertyAssignment(prop)) {
      state.diagnostics.push(diagAt(source, prop, "mutable_exports", "Export namespace cannot use spread, getters, or dynamic construction"));
      continue;
    }
    const seg = ts.isShorthandPropertyAssignment(prop) ? prop.name.text : staticPropertyName(prop.name);
    // Computed property names cannot be statically flattened into deterministic dotted exports.
    if (seg === null) {
      state.diagnostics.push(diagAt(source, prop, "invalid_export_key", "Export keys must be static identifiers or string literals"));
      continue;
    }
    const fullPath = prefix ? `${prefix}.${seg}` : seg;
    // Skip invalid segments after recording their diagnostic so sibling keys continue checking.
    if (!validateExportSegment(source, prop, seg, fullPath, state)) continue;
    const init = ts.isShorthandPropertyAssignment(prop) ? prop.name : unwrapExpression(prop.initializer);
    // Nested object literals introduce dotted sub-namespaces rather than leaf entries.
    if (ts.isObjectLiteralExpression(init)) {
      walkExportObject(source, init, fullPath, bindings, nativeBindings, state, sdkNames);
      continue;
    }
    bindExportLeaf(source, init, fullPath, bindings, nativeBindings, state, sdkNames);
  }
}

// Validate a single export namespace segment against dots, prototypes, and JS controls.
function validateExportSegment(
  source: ts.SourceFile,
  node: ts.Node,
  seg: string,
  fullPath: string,
  state: DiscoveryState,
): boolean {
  return validateExportSegmentWith(seg, fullPath, (kind, message) => {
    // Keep the dedicated diagnostic code for prototype keys so clients can highlight them clearly.
    const code = kind === "prototype" ? "prototype_export_key" : "invalid_export_key";
    state.diagnostics.push(diagAt(source, node, code, message));
  });
}

// Bind a validated export leaf to an inline/declared useFunction() entry or native service operation.
function bindExportLeaf(
  source: ts.SourceFile,
  init: ts.Expression,
  fullPath: string,
  bindings: ImportBindingMap,
  nativeBindings: SetupNativeBindings,
  state: DiscoveryState,
  sdkNames: Set<string>,
): void {
  // Reuse the shared export reservation check so grammar, duplicates, and SDK collisions match runtime.
  const reserved = validateExportReservationWith(fullPath, state.exports, sdkNames, (kind, message) => {
    const code = kind === "invalid" ? "invalid_export_key" : kind === "duplicate" ? "duplicate_export_path" : "sdk_name_collision";
    state.diagnostics.push(diagAt(source, init, code, message));
  });
  // Stop binding when the export path failed reservation checks.
  if (!reserved) return;
  const entryId = resolveExportTargetEntry(source, init, fullPath, bindings, nativeBindings, state);
  // Record sdkNames and exports only after confirming the leaf resolves to a valid entry.
  if (entryId) {
    sdkNames.add(reserved.sdkName);
    state.exports[fullPath] = entryId;
  }
}

// Resolve a setup() return leaf to a discovered function or native operation entry ID.
function resolveExportTargetEntry(
  source: ts.SourceFile,
  init: ts.Expression,
  fullPath: string,
  bindings: ImportBindingMap,
  nativeBindings: SetupNativeBindings,
  state: DiscoveryState,
): string | null {
  // Reuse pre-discovered variable-bound useFunction() entries when exported by identifier.
  if (ts.isIdentifier(init) && state.fnByVar.has(init.text)) {
    const fn = state.fnByVar.get(init.text)!;
    // Align entry ID with runtime flattenNamespace() so Manifest v2 and bundle entries match exactly.
    fn.id = exportEntryId(fullPath);
    return fn.id;
  }
  // Support inline useFunction() calls written directly as export namespace leaf values.
  if (ts.isCallExpression(init)) {
    const callee = resolveFusedCallee(init.expression, bindings);
    // Confirm the inline call targets @fused/unified-app's useFunction() factory before binding.
    if (callee && callee.pkg === "@fused/unified-app" && callee.name === "useFunction") {
      const fn = findOrDiscoverFunction(source, init, state);
      fn.id = exportEntryId(fullPath);
      return fn.id;
    }
  }
  const nativeOp = resolveNativeExportRef(init, nativeBindings);
  // Record exported native service operations so Pass 2 lowers them to kind: "native" entries.
  if (nativeOp) {
    const id = exportEntryId(fullPath);
    state.nativeExports.push({ id, exportPath: fullPath, ...nativeOp, span: spanOf(source, init) });
    return id;
  }
  const isWholeService = ts.isIdentifier(init) && nativeBindings.serviceVars.has(init.text);
  const message = isWholeService
    ? `Export "${fullPath}" cannot export a whole service handle; select a specific operation`
    : `Export "${fullPath}" must reference a useFunction() entry or native service operation`;
  state.diagnostics.push(diagAt(source, init, "invalid_export_leaf", message));
  return null;
}

// Dispatch one resolved Fused API call expression to its dedicated discovery handler.
function handleFusedCall(
  source: ts.SourceFile,
  call: ts.CallExpression,
  callee: { pkg: string; name: string },
  bindings: ImportBindingMap,
  state: DiscoveryState,
): void {
  // Route app-level authoring APIs separately from service and policy declarations.
  if (callee.pkg === "@fused/unified-app") {
    handleUnifiedAppCall(source, call, callee.name, bindings, state);
    return;
  }
  // Route service, source, lifecycle, and policy declarations to the services table.
  if (callee.pkg === "@fused/services") {
    handleServicesCall(source, call, callee.name, bindings, state);
  }
}

// Return an existing DiscoveredFunction matching the call span or discover it once.
function findOrDiscoverFunction(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): DiscoveredFunction {
  const sp = spanOf(source, call);
  const existing = state.functions.find((f) => f.span.file === sp.file && f.span.line === sp.line && f.span.column === sp.column);
  return existing ?? discoverUseFunction(source, call, state);
}

// Register an inline or standalone useFunction call inside app() setup(), rejecting top-level declarations.
function recordFunctionIfNew(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): void {
  // Reject top-level or service()-scoped useFunction() declarations so manifest entries align 1:1 with app setup().
  if (!state.inAppSetup) {
    state.diagnostics.push(diagAt(source, call, "hook_outside_setup", "useFunction() must be called inside app() setup()"));
    return;
  }
  findOrDiscoverFunction(source, call, state);
}

// Extract static language argument expressions from useSdk({ languages }) or useSdk(...languages).
function extractSdkLanguageSpecs(
  source: ts.SourceFile,
  call: ts.CallExpression,
  state: DiscoveryState,
): Array<{ value: unknown; node: ts.Node }> | null {
  // Require at least one argument when opting into SDK delivery.
  if (call.arguments.length === 0) {
    state.diagnostics.push(diagAt(source, call, "invalid_sdk_languages", "useSdk requires at least one target language"));
    return null;
  }
  // Handle object form useSdk({ languages: [...] }) when a single object literal argument is passed.
  if (call.arguments.length === 1) {
    const unwrapped = unwrapExpression(call.arguments[0]);
    if (ts.isObjectLiteralExpression(unwrapped)) {
      return extractSdkLanguagesObjectProp(source, unwrapped, state);
    }
  }
  return extractSdkVariadicArgs(source, call.arguments, state);
}

// Extract literal element values from the languages: [...] property of a useSdk options object.
function extractSdkLanguagesObjectProp(
  source: ts.SourceFile,
  obj: ts.ObjectLiteralExpression,
  state: DiscoveryState,
): Array<{ value: unknown; node: ts.Node }> | null {
  const langsExpr = findObjectProp(obj, "languages");
  const unwrapped = langsExpr ? unwrapExpression(langsExpr) : undefined;
  // Require a static array literal so individual bad languages report exact source spans.
  if (!unwrapped || !ts.isArrayLiteralExpression(unwrapped)) {
    state.diagnostics.push(diagAt(source, langsExpr ?? obj, "invalid_sdk_languages", "useSdk({ languages }) requires a static array literal"));
    return null;
  }
  return extractSdkVariadicArgs(source, unwrapped.elements, state);
}

// Evaluate every element expression in a useSdk language list while preserving element source nodes.
function extractSdkVariadicArgs(
  source: ts.SourceFile,
  nodes: readonly ts.Expression[],
  state: DiscoveryState,
): Array<{ value: unknown; node: ts.Node }> | null {
  const out: Array<{ value: unknown; node: ts.Node }> = [];
  for (const node of nodes) {
    const res = evalStaticValue(node);
    // Non-literal entries cannot be validated against the closed SDK language set at compile time.
    if (!res.ok) {
      state.diagnostics.push(diagAt(source, node, "invalid_sdk_languages", "useSdk languages must be static string literals"));
      return null;
    }
    out.push({ value: res.value, node });
  }
  return out;
}

// Extract and strictly validate literal language arguments from a useSdk(...) call.
function discoverUseSdk(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): void {
  // Reject duplicate useSdk declarations so generated targets remain singular and deterministic.
  if (state.delivery.sdk !== undefined) {
    state.diagnostics.push(diagAt(source, call, "duplicate_delivery_config", "useSdk may only be called once per app"));
    return;
  }
  const items = extractSdkLanguageSpecs(source, call, state);
  // Stop when argument extraction already emitted a concrete diagnostic.
  if (!items) return;
  // Reuse the shared validator so discovery reports every invalid or duplicate target with its source span.
  const validated = validateSdkLanguagesWith(
    items.map((item) => item.value),
    (kind, index, value) => {
      // Emit a call-level diagnostic when the extracted language list is empty.
      if (kind === "empty") {
        state.diagnostics.push(diagAt(source, call, "invalid_sdk_languages", "useSdk requires at least one target language"));
        return;
      }
      const node = items[index].node;
      // Preserve distinct messages for unsupported vs duplicate language literals.
      const message = kind === "duplicate"
        ? `Duplicate useSdk language "${String(value)}"`
        : `Unsupported useSdk language "${String(value)}"; allowed: typescript, python, go`;
      state.diagnostics.push(diagAt(source, node, "invalid_sdk_languages", message));
    },
  );
  // Attach delivery.sdk only when all declared languages are valid and unique.
  if (validated) state.delivery = { ...state.delivery, sdk: { languages: [...validated] } };
}

type CallHandler = (source: ts.SourceFile, call: ts.CallExpression, bindings: ImportBindingMap, state: DiscoveryState) => void;

const UNIFIED_APP_HANDLERS: Readonly<Record<string, CallHandler>> = {
  // Retired v1 entry builder emits a migration diagnostic immediately.
  buildUnifiedApp: (s, c, _b, st) => { st.diagnostics.push(diagAt(s, c, "retired_v1_api", "buildUnifiedApp is removed; migrate to v2 app(name, { version }, setup)")); },
  // Register the root v2 app declaration and its static setup exports.
  app: (s, c, b, st) => discoverRootDeclaration(s, c, "app", b, st),
  // Capture standalone or inline useFunction declarations without duplicating pre-discovered spans.
  useFunction: (s, c, _b, st) => recordFunctionIfNew(s, c, st),
  // Capture cross-app dependency declarations for Pass 2 resolution.
  useApp: (s, c, _b, st) => discoverUseApp(s, c, st),
  // Record symbolic bucket references used in header bindings.
  useBucket: (s, c, _b, st) => {
    const b = expectStaticString(s, c.arguments[0], "useBucket name", st);
    if (b) st.buckets.push({ localName: enclosingVarName(c), name: b, span: spanOf(s, c) });
  },
  // Record opt-in MCP delivery metadata for the app version.
  useMcp: (s, c, _b, st) => {
    const desc = expectStaticString(s, c.arguments[0], "useMcp description", st);
    if (desc) st.delivery = { ...st.delivery, mcp: { enabled: true, description: desc } };
  },
  // Record opt-in SDK delivery target languages.
  useSdk: (s, c, _b, st) => discoverUseSdk(s, c, st),
  // Record provider event trigger subscriptions tied to a service ref.
  useEvent: (s, c, _b, st) => discoverUseEvent(s, c, st),
};

// Handle @fused/unified-app authoring calls discovered during Pass 1 AST traversal.
function handleUnifiedAppCall(
  source: ts.SourceFile,
  call: ts.CallExpression,
  name: string,
  bindings: ImportBindingMap,
  state: DiscoveryState,
): void {
  // Guard own-property lookup so prototype keys never invoke unexpected handlers.
  const handler = Object.prototype.hasOwnProperty.call(UNIFIED_APP_HANDLERS, name) ? UNIFIED_APP_HANDLERS[name] : undefined;
  if (handler) handler(source, call, bindings, state);
}

// Read optional literal version and team fields from an object expression.
function readAppRefOpts(expr: ts.Expression | undefined): { version?: string; team?: string } {
  const val = expr ? evalStaticValue(expr) : { ok: false as const };
  // Non-literal or non-object options contribute no static version/team overrides.
  if (!val.ok || !isPlainObject(val.value)) return {};
  return pickVersionTeam(val.value);
}

// Merge inline "name@version" shorthand with explicit { version, team } options, rejecting conflicts.
function resolveUseAppFields(
  source: ts.SourceFile,
  call: ts.CallExpression,
  rawName: string,
  opts: { version?: string; team?: string },
  state: DiscoveryState,
): { name: string; version?: string; team?: string } | null {
  // Reuse the shared ref parser and conflict detector so runtime and discovery reject identical inputs.
  return resolveAppRefWith(rawName, opts, (kind, message) => {
    // Map malformed refs to the first argument span and conflicting pins to the full call.
    const code = kind === "invalid" ? "invalid_app_ref" : "conflicting_app_version";
    const target = kind === "invalid" ? (call.arguments[0] ?? call) : call;
    state.diagnostics.push(diagAt(source, target, code, message));
  });
}

// Extract optional literal version and team fields from a static plain object value.
function pickVersionTeam(obj: Record<string, unknown>): { version?: string; team?: string } {
  return {
    version: typeof obj.version === "string" ? obj.version : undefined,
    team: typeof obj.team === "string" ? obj.team : undefined,
  };
}

// Extract raw app ref name and explicit options from either string+opts or single options object form.
function extractRawAppRef(
  value: unknown,
  optsExpr: ts.Expression | undefined,
): { rawName: string; opts: { version?: string; team?: string } } | null {
  // Handle string ref form ("name" or "name@version") with optional second options object.
  if (typeof value === "string") {
    return { rawName: value, opts: readAppRefOpts(optsExpr) };
  }
  // Handle single options object form ({ name, version?, team? }).
  if (isPlainObject(value) && typeof value.name === "string") {
    return { rawName: value.name, opts: pickVersionTeam(value) };
  }
  return null;
}

// Discover useApp(ref, opts?) cross-app dependency declarations including "name@version" shorthand.
function discoverUseApp(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): void {
  const arg = call.arguments[0] ? evalStaticValue(call.arguments[0]) : { ok: false as const };
  const localName = enclosingVarName(call);
  // Require static app references so cross-app graphs stay deterministically analyzable.
  if (!arg.ok) {
    state.diagnostics.push(diagAt(source, call, "non_literal_argument", "useApp requires a literal app ref or options object"));
    return;
  }
  const raw = extractRawAppRef(arg.value, call.arguments[1]);
  // Emit a diagnostic when a literal argument is neither a string ref nor an options object with a string name.
  if (!raw) {
    state.diagnostics.push(diagAt(source, call.arguments[0] ?? call, "invalid_app_ref", "useApp requires a string ref or options object with a string name"));
    return;
  }
  const fields = resolveUseAppFields(source, call, raw.rawName, raw.opts, state);
  // Normalize localId into a valid lowercase Engine attachment alias when recording the dependency.
  if (fields) state.apps.push({ localId: normalizeAppLocalId(localName ?? fields.name), ...fields, span: spanOf(source, call) });
}

// Extract and validate a static trigger id from the options literal of a 4-arg useEvent() call.
function parseTriggerIdOption(source: ts.SourceFile, arg2: ts.Expression | undefined, call: ts.CallExpression, state: DiscoveryState): string | null {
  const optsRes = arg2 ? evalStaticValue(arg2) : { ok: false as const };
  const validObj = optsRes.ok && isPlainObject(optsRes.value);
  const rawId = validObj ? (optsRes.value as Record<string, unknown>).id : undefined;
  // Explicit trigger IDs must be static identifier-safe literals so Engine routing stays deterministic.
  if (typeof rawId !== "string" || !isValidTriggerId(rawId)) {
    state.diagnostics.push(diagAt(source, arg2 ?? call, "invalid_trigger_id", "useEvent options.id must be a static non-empty identifier"));
    return null;
  }
  return rawId;
}

// Resolve trigger ID and handler callback index for 3-arg or 4-arg useEvent() calls.
function resolveTriggerIdAndArgIndex(
  source: ts.SourceFile,
  call: ts.CallExpression,
  state: DiscoveryState,
): { id: string; callbackArgIndex: number } | null {
  const arg2 = call.arguments[2] ? unwrapExpression(call.arguments[2]) : undefined;
  const isOptsObject = arg2 !== undefined && ts.isObjectLiteralExpression(arg2);
  // Default 3-arg form assigns a deterministic sequential ID and reads the handler at argument 2.
  if (call.arguments.length < 4 && !isOptsObject) {
    return { id: `trg_${state.triggers.length + 1}`, callbackArgIndex: 2 };
  }
  const id = parseTriggerIdOption(source, arg2, call, state);
  return id ? { id, callbackArgIndex: 3 } : null;
}

// Discover useEvent(service, eventName, handler) and useEvent(service, eventName, { id }, handler) trigger declarations.
function discoverUseEvent(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): void {
  const svcRef = resolveLifecycleServiceRef(source, call.arguments[0], "useEvent service", state).ref;
  const eventName = expectStaticString(source, call.arguments[1], "useEvent eventName", state);
  const spec = resolveTriggerIdAndArgIndex(source, call, state);
  // Skip incomplete triggers so downstream analysis only binds resolved service/event/id tuples.
  if (!svcRef || !eventName || !spec) return;
  // Reject duplicate trigger IDs so event delivery routing and deduplication stay unambiguous.
  if (state.triggers.some((t) => t.id === spec.id)) {
    state.diagnostics.push(diagAt(source, call, "duplicate_trigger_id", `Duplicate useEvent trigger id "${spec.id}"`));
    return;
  }
  state.triggers.push({ id: spec.id, serviceRef: svcRef, eventName, callbackArgIndex: spec.callbackArgIndex, span: spanOf(source, call) });
}

// Record top-level policy calls while letting inline useService policies track their own layer.
function discoverTopLevelPolicy(source: ts.SourceFile, call: ts.CallExpression, kind: "cache" | "retry" | "timeout", state: DiscoveryState): void {
  // Skip calls already claimed by extractServiceLayerPolicies even when wrapped in parens or assertions.
  if (state.inlinePolicyCalls.has(call)) return;
  // Policy calls inside an array literal are parsed as inline layer policies by discoverUseService.
  if (!call.parent || !ts.isArrayLiteralExpression(call.parent)) {
    discoverPolicyCall(source, call, kind, state, state.seenPolicyCategories);
  }
}

const SERVICES_HANDLERS: Readonly<Record<string, CallHandler>> = {
  // Register the root service declaration when authoring reusable service packages.
  service: (s, c, b, st) => discoverRootDeclaration(s, c, "service", b, st),
  // Capture machine-readable external service source definitions.
  defineServiceSource: (s, c, _b, st) => discoverServiceSource(s, c, st),
  // Capture service dependencies along with optional inline layer policies.
  useService: (s, c, _b, st) => discoverUseService(s, c, st),
  // Record top-level cache policy declarations (skipping inline useService arrays).
  cache: (s, c, _b, st) => discoverTopLevelPolicy(s, c, "cache", st),
  // Record top-level retry policy declarations (skipping inline useService arrays).
  retry: (s, c, _b, st) => discoverTopLevelPolicy(s, c, "retry", st),
  // Record top-level timeout policy declarations (skipping inline useService arrays).
  timeout: (s, c, _b, st) => discoverTopLevelPolicy(s, c, "timeout", st),
  // Record Phase 5 connection lifecycle handlers when the feature gate allows them.
  useConnect: (s, c, _b, st) => {
    // Skip registration when the Phase 5 useConnect feature gate is disabled.
    if (!checkFeatureGate(s, c, "useConnect", 5, st)) return;
    const svcRef = resolveLifecycleServiceRef(s, c.arguments[0], "lifecycle service", st).ref;
    // Record the lifecycle hook only when the target service reference resolved cleanly.
    if (svcRef) st.lifecycle.push({ phase: "connect", serviceRef: svcRef, span: spanOf(s, c) });
  },
  // Record Phase 5 webhook lifecycle hooks when the feature gate allows them.
  useWebhook: (s, c, _b, st) => {
    // Proceed only when the Phase 5 useWebhook feature gate is enabled.
    if (checkFeatureGate(s, c, "useWebhook", 5, st)) discoverUseWebhook(s, c, st);
  },
};

// Handle @fused/services authoring calls discovered during Pass 1 AST traversal.
function handleServicesCall(
  source: ts.SourceFile,
  call: ts.CallExpression,
  name: string,
  bindings: ImportBindingMap,
  state: DiscoveryState,
): void {
  // Guard own-property lookup so prototype keys never invoke unexpected handlers.
  const handler = Object.prototype.hasOwnProperty.call(SERVICES_HANDLERS, name) ? SERVICES_HANDLERS[name] : undefined;
  if (handler) handler(source, call, bindings, state);
}

// Resolve a service target argument from either a prior useService binding or a literal string.
function resolveLifecycleServiceRef(
  source: ts.SourceFile,
  rawArg: ts.Expression | undefined,
  label: string,
  state: DiscoveryState,
): { ref: string | null; fromVar: boolean } {
  const svcExpr = rawArg ? unwrapExpression(rawArg) : undefined;
  // Prefer tracked variable bindings so derived service refs inherit their parent identity.
  if (svcExpr && ts.isIdentifier(svcExpr) && state.serviceVarRefs.has(svcExpr.text)) {
    return { ref: state.serviceVarRefs.get(svcExpr.text)!, fromVar: true };
  }
  return { ref: expectStaticString(source, svcExpr, label, state), fromVar: false };
}

const WEBHOOK_PHASE_MAP = new Map<string, LifecyclePhase>([
  ["register", "webhook_register"],
  ["remove", "webhook_remove"],
]);

// Append matched webhook hooks ordered by canonical phase so Pass 1/2 IDs match runtime services.ts.
function appendOrderedWebhookHooks(
  matched: ReadonlyArray<{ phase: LifecyclePhase; span: SourceSpan }>,
  svcRef: string,
  state: DiscoveryState,
): void {
  // Emit webhook_register before webhook_remove to match services.ts iteration order and stabilize entry IDs.
  for (const targetPhase of WEBHOOK_PHASE_MAP.values()) {
    for (const item of matched) {
      // Preserve declaration order only within each canonical phase bucket.
      if (item.phase === targetPhase) {
        state.lifecycle.push({ phase: item.phase, serviceRef: svcRef, span: item.span });
      }
    }
  }
}

// Discover register and remove hooks inside a useWebhook(service, hooks) call, rejecting custom JS verify hooks.
function discoverUseWebhook(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): void {
  const svcRef = resolveLifecycleServiceRef(source, call.arguments[0], "lifecycle service", state).ref;
  const hooks = call.arguments[1] ? unwrapExpression(call.arguments[1]) : undefined;
  // Require both a resolved service target and a static hooks object literal.
  if (!svcRef || !hooks || !ts.isObjectLiteralExpression(hooks)) return;
  const matched: Array<{ phase: LifecyclePhase; span: SourceSpan }> = [];
  for (const prop of hooks.properties) {
    const key = prop.name ? staticPropertyName(prop.name) : null;
    // Reject custom JS webhook signature verifiers; Engine owns verification via signature_policy.
    if (key === "verify") {
      state.diagnostics.push(diagAt(source, prop, "custom_webhook_verifier_forbidden", CUSTOM_WEBHOOK_VERIFIER_MESSAGE));
      continue;
    }
    // Use Map.get so inherited prototype keys like "toString" can never register a fake phase.
    const phase = key ? WEBHOOK_PHASE_MAP.get(key) : undefined;
    // Retain only recognized lifecycle hook phases so unrelated helper properties are ignored.
    if (phase) {
      matched.push({ phase, span: spanOf(source, prop) });
    }
  }
  appendOrderedWebhookHooks(matched, svcRef, state);
}

// Resolve a receiver expression to a (DiscoveredServiceRef, operationName) pair for `.use(...policies)` calls.
function resolveOperationUseReceiver(
  expr: ts.Expression,
  state: DiscoveryState,
): { entry: DiscoveredServiceRef; operation: string } | null {
  const unwrapped = unwrapOperationUseTarget(expr);
  // Support aliased or destructured operation variables such as `const { getIssue } = jira; getIssue.use(...)`.
  if (ts.isIdentifier(unwrapped)) return state.nativeOpByVar.get(unwrapped.text) ?? null;
  const chain = readMemberChain(unwrapped);
  // Direct member access `jira.getIssue.use(...)` requires a tracked service variable and valid operation name.
  if (!chain || chain.segments.length !== 1 || !isValidNativeOpName(chain.segments[0])) return null;
  const entry = state.serviceEntryByVar.get(chain.root);
  // Return null when the member chain root is not a known useService variable.
  return entry ? { entry, operation: chain.segments[0] } : null;
}

// Merge or replace one parsed operation policy onto a service's operationPolicies[opName] list.
function upsertOperationPolicy(entry: DiscoveredServiceRef, opName: string, policy: DiscoveredPolicy): void {
  // Lazily allocate the per-operation policy table on first override.
  if (!entry.operationPolicies) entry.operationPolicies = {};
  const list = entry.operationPolicies[opName] ?? [];
  const existingIdx = list.findIndex((item) => item.category === policy.category);
  // Allow an app layer to override an imported service factory's earlier default for the same category.
  if (existingIdx >= 0) list[existingIdx] = policy;
  else list.push(policy);
  entry.operationPolicies[opName] = list;
}

// Return the per-layer category set for a specific DiscoveredServiceRef instance and operation name.
function getOperationPolicyLayer(
  entry: DiscoveredServiceRef,
  activeLayerKey: string,
  operation: string,
  state: DiscoveryState,
): Set<string> {
  let byLayer = state.opPolicyLayers.get(entry);
  // Key by DiscoveredServiceRef object identity so two distinct useService() handles on the same ref never collide.
  if (!byLayer) {
    byLayer = new Map<string, Set<string>>();
    state.opPolicyLayers.set(entry, byLayer);
  }
  const layerKey = `${activeLayerKey}:${operation}`;
  let layer = byLayer.get(layerKey);
  // Scope duplicate-category rejection to the current lexical factory or setup() layer.
  if (!layer) {
    layer = new Set<string>();
    byLayer.set(layerKey, layer);
  }
  return layer;
}

// Discover `<service>.<operation>.use(...policies)` calls and keep their policy args out of global state.policies.
function tryDiscoverOperationUseCall(source: ts.SourceFile, call: ts.CallExpression, state: DiscoveryState): boolean {
  const callee = unwrapExpression(call.expression);
  // Only `.use(...)` member calls can attach per-operation policy overrides.
  if (!ts.isPropertyAccessExpression(callee) || callee.name.text !== "use") return false;
  const target = resolveOperationUseReceiver(callee.expression, state);
  // Ignore unrelated `.use(...)` methods on non-service objects.
  if (!target) return false;
  const layer = getOperationPolicyLayer(target.entry, state.activeLayerKey, target.operation, state);
  for (const arg of call.arguments) {
    const parsed = parseInlineServicePolicy(source, arg, layer, state);
    // Record each valid policy override on the target service entry's operation map.
    if (parsed) upsertOperationPolicy(target.entry, target.operation, parsed);
  }
  return true;
}

// Record destructured operation bindings (`const { getIssue, editIssue } = jira`) from a tracked service variable.
function recordDestructuredServiceOps(
  pattern: ts.ObjectBindingPattern,
  svcEntry: DiscoveredServiceRef,
  state: DiscoveryState,
): void {
  for (const el of pattern.elements) {
    // Skip nested binding patterns that do not bind a flat local identifier.
    if (!ts.isIdentifier(el.name)) continue;
    // Resolve renamed destructuring (`{ getIssue: fetchIssue }`) back to the original provider property name.
    const prop = el.propertyName && ts.isIdentifier(el.propertyName) ? el.propertyName.text : el.name.text;
    // Ignore reserved ServiceRef metadata keys so only real native operations enter nativeOpByVar.
    if (isValidNativeOpName(prop)) state.nativeOpByVar.set(el.name.text, { entry: svcEntry, operation: prop });
  }
}

// Record local aliases and destructured native operation bindings (`const { getIssue } = jira`) for `.use()` and clearedBy.
function recordLocalServiceVarAliases(decl: ts.VariableDeclaration, state: DiscoveryState): void {
  // Ignore uninitialized declarations because they introduce no service or operation alias.
  if (!decl.initializer) return;
  const init = unwrapOperationUseTarget(decl.initializer);
  const baseSvc = ts.isIdentifier(init) ? state.serviceEntryByVar.get(init.text) : undefined;
  // Handle object destructuring (`const { getIssue } = jira`) from a tracked service variable.
  if (ts.isObjectBindingPattern(decl.name)) {
    // Populate per-operation variable bindings only when destructuring from a known service handle.
    if (baseSvc) recordDestructuredServiceOps(decl.name, baseSvc, state);
    return;
  }
  // Handle direct identifier aliases to either a service variable (`const j = jira`) or operation (`const op = jira.getIssue`).
  if (!ts.isIdentifier(decl.name)) return;
  // Propagate whole-service variable aliases so `j.getIssue.use(...)` resolves identically to `jira.getIssue.use(...)`.
  if (baseSvc) {
    state.serviceEntryByVar.set(decl.name.text, baseSvc);
    state.serviceVarRefs.set(decl.name.text, baseSvc.ref);
    return;
  }
  const opTarget = resolveOperationUseReceiver(init, state);
  // Track single-operation aliases (`const getIssue = jira.getIssue`) for downstream `.use(...)` or `clearedBy`.
  if (opTarget) state.nativeOpByVar.set(decl.name.text, opTarget);
}

// Resolve a call expression targeting a local or imported service factory helper (`useJira()`) if registered.
function resolveFactoryCallee(
  source: ts.SourceFile,
  call: ts.CallExpression,
  bindings: ImportBindingMap,
  state: DiscoveryState,
): FactoryFunctionRecord | null {
  const expr = unwrapExpression(call.expression);
  // Only bare identifier calls (e.g. `useJira()`) can invoke local or named-imported factory helpers.
  if (!ts.isIdentifier(expr)) return null;
  const imported = bindings.relative.get(expr.text);
  // Prefer relative named imports before checking same-file helper declarations.
  if (imported) {
    const targetId = state.exportedFactories.get(imported.targetFile)?.get(imported.imported);
    // Unmatched exports return null so non-factory helper calls are ignored during Pass 1.
    return targetId ? (state.factories.get(targetId) ?? null) : null;
  }
  const localId = `${toLogicalPath(source.fileName)}#${expr.text}`;
  return state.factories.get(localId) ?? null;
}

// Determine which DiscoveredServiceRef a factory helper body returns to its caller.
function findReturnedFactoryService(fn: ts.FunctionLikeDeclaration, state: DiscoveryState): DiscoveredServiceRef | undefined {
  // Concise arrow factories (`const useJira = () => useService(...)`) return the last created service directly.
  if (!fn.body || !ts.isBlock(fn.body)) return state.lastCreatedService;
  for (const stmt of fn.body.statements) {
    // Scan top-level return statements inside the factory block to match `return jira;`.
    if (!ts.isReturnStatement(stmt) || !stmt.expression) continue;
    const retExpr = unwrapExpression(stmt.expression);
    // Match returned service identifiers directly against tracked service variables in the factory scope.
    if (ts.isIdentifier(retExpr) && state.serviceEntryByVar.has(retExpr.text)) {
      return state.serviceEntryByVar.get(retExpr.text);
    }
  }
  return state.lastCreatedService;
}

// Expand a called service factory helper once and bind the caller's enclosing variable to its returned service ref.
function tryExpandServiceFactoryCall(
  callerSource: ts.SourceFile,
  call: ts.CallExpression,
  factory: FactoryFunctionRecord,
  state: DiscoveryState,
): void {
  // Guard against mutual recursion between helper functions.
  if (state.expandingFactories.has(factory.id) || !factory.node.body) return;
  state.expandingFactories.add(factory.id);
  const prevCreated = state.lastCreatedService;
  state.lastCreatedService = undefined;
  try {
    walkDiscoverySubtree(factory.source, factory.node.body, factory.bindings, state, factory.id);
    const returnedSvc = findReturnedFactoryService(factory.node, state);
    const callerVar = enclosingVarName(call);
    // Bind `const jira = useJira()` in the caller's file scope so `.use()`, `useEvent`, and exports resolve cleanly.
    if (returnedSvc && callerVar) {
      returnedSvc.localName = callerVar;
      returnedSvc.boundFile = toLogicalPath(callerSource.fileName);
      state.serviceVarRefs.set(callerVar, returnedSvc.ref);
      state.serviceEntryByVar.set(callerVar, returnedSvc);
    }
  } finally {
    state.lastCreatedService = prevCreated;
    state.expandingFactories.delete(factory.id);
  }
}

// Walk an AST subtree for Fused authoring calls, `.use()` policies, and called service factories.
function walkDiscoverySubtree(
  source: ts.SourceFile,
  root: ts.Node,
  bindings: ImportBindingMap,
  state: DiscoveryState,
  layerKey: string,
): void {
  const prevLayer = state.activeLayerKey;
  state.activeLayerKey = layerKey;
  // Traverse children while skipping root setup re-walks and uncalled top-level helper declarations.
  function visit(node: ts.Node): void {
    // Visit variable initializers before recording service/operation aliases on the left-hand binding.
    if (ts.isVariableDeclaration(node)) {
      if (node.initializer) visit(node.initializer);
      recordLocalServiceVarAliases(node, state);
      return;
    }
    // Dispatch Fused authoring calls, `.use(...)` operation overrides, and service factory invocations.
    if (ts.isCallExpression(node)) {
      // Claim per-operation `.use(...)` calls before recursing so inline policy args do not leak globally.
      if (tryDiscoverOperationUseCall(source, node, state)) return;
      const callee = resolveFusedCallee(node.expression, bindings);
      // Route direct Fused SDK calls; otherwise check whether the call invokes a local/imported service factory.
      if (callee) {
        handleFusedCall(source, node, callee, bindings, state);
        // Root `app()` / `service()` declarations manage their own `setup` callback traversal.
        if (callee.name === "app" || callee.name === "service") return;
      } else {
        const factory = resolveFactoryCallee(source, node, bindings, state);
        // Expand matched service factories inline so their useService() and `.use()` calls bind into this build.
        if (factory) {
          tryExpandServiceFactoryCall(source, node, factory, state);
          return;
        }
      }
    }
    ts.forEachChild(node, visit);
  }
  try {
    visit(root);
  } finally {
    state.activeLayerKey = prevLayer;
  }
}

// Index top-level helper function and arrow declarations so service factories expand on demand when called.
function indexFileFactories(source: ts.SourceFile, bindings: ImportBindingMap, state: DiscoveryState): Set<ts.Node> {
  const rel = toLogicalPath(source.fileName);
  const exportsMap = new Map<string, string>();
  const deferredNodes = new Set<ts.Node>();
  for (const fn of collectTopLevelFunctions(source, rel)) {
    state.factories.set(fn.id, { id: fn.id, file: rel, source, node: fn.node, bindings });
    // Expose exported top-level helpers so cross-file relative imports resolve factory targets.
    if (fn.isExported) exportsMap.set(fn.name, fn.id);
    deferredNodes.add(fn.declNode);
  }
  state.exportedFactories.set(rel, exportsMap);
  return deferredNodes;
}

// Pass 1: Discover v2 project identity, service sources, refs, exports, policies, and diagnostics with ZERO disk access.
export function discoverProject(request: DiscoverRequest): DiscoverResult {
  const { program, normalizedFiles } = createVirtualProgram(request.files);
  const entryFile = detectEntryFile(normalizedFiles, request.entryFile);
  const state: DiscoveryState = {
    files: normalizedFiles,
    entryFile,
    disabledFeatures: new Set(request.disabledFeatures ?? []),
    diagnostics: [],
    imports: {},
    serviceSources: [],
    services: [],
    serviceVarRefs: new Map(),
    serviceEntryByVar: new Map(),
    nativeOpByVar: new Map(),
    opPolicyLayers: new WeakMap(),
    factories: new Map(),
    exportedFactories: new Map(),
    expandingFactories: new Set(),
    activeLayerKey: "global",
    inAppSetup: false,
    apps: [],
    buckets: [],
    delivery: { rest: true },
    functions: [],
    nativeExports: [],
    fnByVar: new Map(),
    fnCounter: 0,
    exports: {},
    triggers: [],
    lifecycle: [],
    policies: [],
    seenPolicyCategories: new Set(),
    inlinePolicyCalls: new Set(),
    kind: "unknown",
  };
  const filesByOrder = Object.keys(normalizedFiles);
  const perFile: Array<{ sf: ts.SourceFile; rel: string; bindings: ImportBindingMap; deferred: Set<ts.Node> }> = [];
  for (const rel of filesByOrder) {
    const sf = program.getSourceFile(toVirtualPath(rel));
    // Skip project entries absent from the parsed virtual program.
    if (!sf) continue;
    checkDisallowedSyntax(sf, state);
    const bindings = collectFileImports(sf, state);
    const deferred = indexFileFactories(sf, bindings, state);
    perFile.push({ sf, rel, bindings, deferred });
  }
  // Discover top-level declarations across helper files first, then evaluate entryFile root setup last.
  const ordered = [...perFile.filter((f) => f.rel !== entryFile), ...perFile.filter((f) => f.rel === entryFile)];
  for (const { sf, rel, bindings, deferred } of ordered) {
    for (const stmt of sf.statements) {
      // Skip uncalled top-level helper functions; walk top-level variable statements whose decls are not factories.
      if (deferred.has(stmt)) continue;
      // Skip variable statements whose every declaration is an uncalled top-level arrow/function factory.
      if (ts.isVariableStatement(stmt) && stmt.declarationList.declarations.every((d) => deferred.has(d))) continue;
      walkDiscoverySubtree(sf, stmt, bindings, state, `${rel}#top`);
    }
  }
  return {
    entryFile,
    kind: state.kind,
    identity: state.identity,
    sourceSetDigest: computeSourceSetDigest(normalizedFiles),
    imports: state.imports,
    serviceSources: state.serviceSources,
    services: state.services,
    apps: state.apps,
    buckets: state.buckets,
    delivery: state.delivery,
    functions: state.functions,
    nativeExports: state.nativeExports,
    exports: state.exports,
    triggers: state.triggers,
    lifecycle: state.lifecycle,
    policies: state.policies,
    diagnostics: state.diagnostics,
  };
}
