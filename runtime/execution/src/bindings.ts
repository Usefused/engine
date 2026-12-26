import { generateBridgeBindings, type SelectedBridge } from "./bridge-bindings";
import type { SelectedOperation } from "./bundle";
import { renderPublicType } from "./client_schema";
import { operationAliases } from "./aliases";

export interface SelectedAppExport {
  localId: string;
  exportPath: string;
  inputSchema?: Record<string, unknown>;
  outputSchema?: Record<string, unknown>;
}

// Emit one input/output TypeScript type pair using broad fallbacks when schema hints are omitted.
function renderIoTypes(
  inputSchema: Record<string, unknown> | undefined,
  outputSchema: Record<string, unknown> | undefined,
  prefix: string,
): string {
  // Missing optional typing hints stay broad rather than inventing provider fields.
  const input = inputSchema
    ? renderPublicType(inputSchema, `${prefix}Input`)
    : `export type ${prefix}Input = Record<string, unknown>;`;
  const output = outputSchema
    ? renderPublicType(outputSchema, `${prefix}Output`)
    : `export type ${prefix}Output = unknown;`;
  return `${input}\n${output}`;
}

// Keep one stable type pair per selected endpoint, including providers with punctuation in their names.
function operationTypes(operation: SelectedOperation, index: number): string {
  return renderIoTypes(operation.inputSchema, operation.outputSchema, `Operation${index}`);
}

// Emit type pairs for admitted cross-app public exports so callers only invoke promoted surfaces.
function appExportTypes(appExports: readonly SelectedAppExport[]): string {
  return appExports.map((exp, index) => renderIoTypes(exp.inputSchema, exp.outputSchema, `AppExport${index}`)).join("\n");
}

interface AppNamespaceTree {
  leaves: Map<string, number>;
  children: Map<string, AppNamespaceTree>;
}

// Insert one dotted cross-app export path into a nested namespace tree for typed dot-access emission.
function insertAppExportNode(root: AppNamespaceTree, segments: readonly string[], index: number): void {
  let cursor = root;
  for (let i = 0; i < segments.length - 1; i++) {
    const seg = segments[i];
    // Allocate intermediate namespace nodes on first encounter.
    if (!cursor.children.has(seg)) {
      cursor.children.set(seg, { leaves: new Map(), children: new Map() });
    }
    cursor = cursor.children.get(seg)!;
  }
  cursor.leaves.set(segments[segments.length - 1], index);
}

// Render one callable leaf member for a cross-app export as either a declaration signature or frozen runtime method.
function renderAppExportMember(
  localId: string,
  keyName: string,
  exportPath: string,
  index: number,
  declaration: boolean,
): string {
  const key = JSON.stringify(keyName);
  // Declarations emit typed async method signatures; runtime methods forward "<localId>:<exportPath>" and unwrap .output.
  return declaration
    ? `readonly ${key}: (input: AppExport${index}Input) => Promise<AppExport${index}Output>;`
    : `[${key}]: (input: AppExport${index}Input): Promise<AppExport${index}Output> => invokeAppExport(${JSON.stringify(localId)}, ${JSON.stringify(exportPath)}, input as JsonObject) as Promise<unknown> as Promise<AppExport${index}Output>`;
}

// Render one nested cross-app namespace node as either TypeScript declarations or frozen runtime functions.
function renderAppTreeMembers(
  localId: string,
  node: AppNamespaceTree,
  allExports: readonly SelectedAppExport[],
  declaration: boolean,
): string[] {
  const members: string[] = [];
  for (const [leafName, index] of node.leaves.entries()) {
    const exp = allExports[index];
    members.push(renderAppExportMember(localId, leafName, exp.exportPath, index, declaration));
  }
  for (const [childName, childNode] of node.children.entries()) {
    const inner = renderAppTreeMembers(localId, childNode, allExports, declaration);
    const key = JSON.stringify(childName);
    // Emit nested namespace objects as readonly type literals in declarations and frozen objects at runtime.
    members.push(
      declaration
        ? `readonly ${key}: { ${inner.join(" ")} };`
        : `[${key}]: Object.freeze({ ${inner.join(", ")} })`,
    );
  }
  return members;
}

// Emit callable runtime or declaration bindings strictly for Engine-admitted cross-app exports.
function renderAppBindings(appExports: readonly SelectedAppExport[], declaration: boolean): string {
  const byApp = new Map<string, Array<[SelectedAppExport, number]>>();
  for (const [index, exp] of appExports.entries()) {
    // Group exports under their dependency localId so unrelated app surfaces stay unreachable.
    if (!byApp.has(exp.localId)) byApp.set(exp.localId, []);
    byApp.get(exp.localId)!.push([exp, index]);
  }
  const entries = [...byApp].map(([localId, items]) => {
    const tree: AppNamespaceTree = { leaves: new Map(), children: new Map() };
    const flatMembers: string[] = [];
    for (const [exp, index] of items) {
      const segments = exp.exportPath.split(".");
      insertAppExportNode(tree, segments, index);
      // Preserve flat dotted bracket access alongside nested namespaces when exportPath contains dots.
      if (segments.length > 1) {
        flatMembers.push(renderAppExportMember(localId, exp.exportPath, exp.exportPath, index, declaration));
      }
    }
    const methods = [...renderAppTreeMembers(localId, tree, appExports, declaration), ...flatMembers];
    // Declaration surfaces remain readonly types while runtime namespaces are frozen objects.
    return declaration
      ? `readonly ${JSON.stringify(localId)}: { ${methods.join(" ")} };`
      : `[${JSON.stringify(localId)}]: Object.freeze({ ${methods.join(", ")} })`;
  });
  // Emit either the ambient module declaration or the frozen runtime `apps` binding object.
  return declaration
    ? `export const apps: { ${entries.join(" ")} };`
    : `export const apps = Object.freeze({ ${entries.join(", ")} });`;
}

// Group only selected author keys so absent operations never become callable methods.
function serviceGroups(operations: readonly SelectedOperation[]): Map<string, Array<[SelectedOperation, number]>> {
  const groups = new Map<string, Array<[SelectedOperation, number]>>();
  for (const [index, operation] of operations.entries()) {
    // The first operation establishes its exact service namespace.
    if (!groups.has(operation.service)) groups.set(operation.service, []);
    groups.get(operation.service)!.push([operation, index]);
  }
  return groups;
}

// Emit the same selected methods as either declarations or Engine-backed runtime functions.
function serviceSource(service: string, entries: Array<[SelectedOperation, number]>, declaration: boolean): string {
  const methods = entries.map(([operation, index]) => {
    // Declarations expose reviewed types while execution always forwards the original provider keys.
    if (declaration) return `readonly ${JSON.stringify(operation.operation)}: (input: Operation${index}Input, options?: OperationOptions) => Promise<Operation${index}Output>;`;
    return `[${JSON.stringify(operation.operation)}]: (input: Operation${index}Input, options: OperationOptions = {}): Promise<Operation${index}Output> => transport.fetch({ ...options, service: ${JSON.stringify(service)}, operation: ${JSON.stringify(operation.operation)}, input: input as JsonObject }) as Promise<unknown> as Promise<Operation${index}Output>`;
  });
  // Computed keys keep even __proto__ an ordinary selected property at runtime.
  return declaration ? `readonly ${JSON.stringify(service)}: { ${methods.join(" ")} };` : `[${JSON.stringify(service)}]: Object.freeze({ ${methods.join(", ")} })`;
}

// Build safe dot-access aliases as references to the existing exact operation bindings.
function aliasedServices(operations: readonly SelectedOperation[], declaration: boolean): string {
  const groups = serviceGroups(operations);
  const services = operationAliases([...groups.keys()], true);
  return [...groups].map(([service, entries]) => {
    const aliases = operationAliases(entries.map(([operation]) => operation.operation), false);
    const methods = entries.map(([operation]) => `${JSON.stringify(aliases.get(operation.operation))}: ${declaration ? "ExactServices" : "services"}[${JSON.stringify(service)}][${JSON.stringify(operation.operation)}]`);
    return `${JSON.stringify(services.get(service))}: { ${methods.join(declaration ? "; " : ", ")} }`;
  }).join(declaration ? "; " : ", ");
}

// Keep SDK-style calls on the same fetch bridge, including selectors, pagination and connected users.
export function generateExecutionBindingsSource(
  operations: readonly SelectedOperation[],
  bridges: readonly SelectedBridge[] = [],
  appExports: readonly SelectedAppExport[] = [],
): string {
  const types = operations.map(operationTypes).join("\n");
  const appTypes = appExportTypes(appExports);
  const exact = [...serviceGroups(operations)].map(([service, entries]) => serviceSource(service, entries, false)).join(", ");
  return `import { fused as runtime, invokeAppExport, type JsonObject, type JsonValue, type WorkspaceOperationRequest } from "@fused/unified-app";
${types}
${appTypes}
${generateBridgeBindings(bridges)}
${renderAppBindings(appExports, false)}
type OperationOptions = Pick<WorkspaceOperationRequest, "selector" | "pagination" | "idempotencyKey">;
// Each facade binds exact selected operations to one existing Engine transport.
function bindOperations(transport: Pick<typeof runtime, "fetch">) {
  const services = Object.freeze({ ${exact} });
  return { services, methods: { ${aliasedServices(operations, false)} } };
}
const bound = bindOperations(runtime);
export const services = bound.services;
export const fused = Object.freeze({ ...runtime, ...bound.methods,
  // A connected-user facade reuses the canonical reference validation and selector merge.
  forUserRef(ref: string) { const transport = runtime.forUserRef(ref); return Object.freeze({ ...transport, ...bindOperations(transport).methods }); },
  // Exact service keys continue to own per-service connected-user routing.
  forServiceUserRefs(refs: Readonly<Record<string, string>>) { const transport = runtime.forServiceUserRefs(refs); return Object.freeze({ ...transport, ...bindOperations(transport).methods }); }
});`;
}

// Emit the same callable surface for local TypeScript checks without changing authorization manifests.
export function generateExecutionBindingsDeclaration(
  operations: readonly SelectedOperation[],
  bridges: readonly SelectedBridge[] = [],
  appExports: readonly SelectedAppExport[] = [],
): string {
  const types = operations.map(operationTypes).join("\n");
  const appTypes = appExportTypes(appExports);
  const exact = [...serviceGroups(operations)].map(([service, entries]) => serviceSource(service, entries, true)).join(" ");
  return `declare module "@fused/operations" {
import { fused as runtime, type WorkspaceOperationRequest } from "@fused/unified-app";
${types}
${appTypes}
${generateBridgeBindings(bridges, true)}
${renderAppBindings(appExports, true)}
export type OperationOptions = Pick<WorkspaceOperationRequest, "selector" | "pagination" | "idempotencyKey">;
type ExactServices = { ${exact} };
type SelectedServices = { ${aliasedServices(operations, true)} };
type BoundFused = ReturnType<typeof runtime.forUserRef> & SelectedServices;
export const services: ExactServices;
export const fused: Omit<typeof runtime, "forUserRef" | "forServiceUserRefs"> & SelectedServices & {
  forUserRef(ref: string): BoundFused;
  forServiceUserRefs(refs: Readonly<Record<string, string>>): BoundFused;
};
}\n`;
}
