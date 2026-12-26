import { isValidAlias } from "./aliases";
import { renderPublicType } from "./client_schema";

export interface SelectedBridge {
  group?: string;
  alias: string;
  connection_id: string;
  operation_id: string;
  kind: string;
  input_schema: Record<string, unknown>;
  output_schema: Record<string, unknown>;
}

type Branch = Map<string, Branch | number>;

// Validate reviewed identities before emitting computed property names.
function groupedPath(binding: SelectedBridge): string[] {
  // Group names become top-level TypeScript property identifiers under bridges.
  if (!isValidAlias(binding.group)) throw new Error("Invalid Bridge group");
  // Only reviewed read/command operations bound to a concrete connection may be exposed.
  if (!binding.connection_id || !binding.operation_id || !["read", "command"].includes(binding.kind)) throw new Error("Invalid grouped Bridge binding");
  const path = [binding.group!, binding.connection_id, ...binding.operation_id.split(".")];
  // Bound nesting depth and reject empty segments to prevent malformed property trees.
  if (path.length > 18 || path.some((part) => !part)) throw new Error("Invalid Bridge method path");
  return path;
}

// An operation cannot replace an existing method or a namespace of methods.
function insertPath(root: Branch, path: string[], index: number): void {
  let node = root;
  for (const [position, part] of path.entries()) {
    const prior = node.get(part);
    // Final path segment stores the binding leaf index; intermediate segments must be branch maps.
    if (position === path.length - 1) {
      // Reject exact duplicates or leaves that overwrite an existing nested namespace.
      if (prior !== undefined) throw new Error("Conflicting Bridge method paths");
      node.set(part, index);
    } else {
      // A leaf cannot double as a parent namespace for a longer operation path.
      if (typeof prior === "number") throw new Error("Conflicting Bridge method paths");
      // Lazily allocate intermediate namespace branches on first traversal.
      if (!prior) node.set(part, new Map());
      node = node.get(part) as Branch;
    }
  }
}

// Create a finite tree from reviewed selectors, never from runtime caller input.
function bridgeTree(bindings: readonly SelectedBridge[]): Branch {
  // Cap selected capabilities per app version to bound generated code size and compile time.
  if (bindings.length > 100) throw new Error("At most 100 Bridge capabilities may be selected");
  const root: Branch = new Map();
  const aliases = new Set<string>();
  for (const [index, binding] of bindings.entries()) {
    // Aliases uniquely identify immutable host bindings and cannot collide or carry routing syntax.
    if (!isValidAlias(binding.alias) || aliases.has(binding.alias)) throw new Error("Invalid or duplicate Bridge alias");
    aliases.add(binding.alias);
    // Only grouped capabilities appear in the typed bridges namespace tree.
    if (binding.group) insertPath(root, groupedPath(binding), index);
  }
  return root;
}

// Render a single leaf entry as either a declaration signature or a runtime bridge dispatcher.
function renderLeaf(binding: SelectedBridge, index: number, declaration: boolean): string {
  // Declarations emit signatures only; runtime wrappers delegate through the immutable alias.
  if (declaration) return `(input: Bridge${index}Input) => Promise<Bridge${index}Output>`;
  return `(input: Bridge${index}Input): Promise<Bridge${index}Output> => runtime.callBridge(${JSON.stringify(binding.alias)}, input as JsonValue) as Promise<unknown> as Promise<Bridge${index}Output>`;
}

// Recursively serialize the capability tree as frozen runtime objects or readonly TypeScript types.
function renderTree(node: Branch, bindings: readonly SelectedBridge[], declaration: boolean): string {
  const entries = [...node].map(([name, child]) => {
    const key = JSON.stringify(name);
    // Numeric entries point to binding leaves; nested maps recurse into child namespaces.
    const value = typeof child === "number"
      ? renderLeaf(bindings[child], child, declaration)
      : renderTree(child, bindings, declaration);
    // Computed keys prevent special names like __proto__ from mutating object prototypes.
    return declaration ? `readonly ${key}: ${value}` : `[${key}]: ${value}`;
  });
  // Declarations emit readonly object types; runtime wrappers freeze objects to prevent mutation.
  return declaration ? `{ ${entries.join("; ")} }` : `Object.freeze({ ${entries.join(", ")} })`;
}

// A closed empty input accepts only {}, whereas TypeScript's bare {} accepts any non-null value.
function bridgeInputType(schema: Record<string, unknown>, index: number): string {
  const properties = schema.properties;
  // Tightly type closed zero-property objects so extra keys or scalars fail type checking.
  if (schema.type === "object" && schema.additionalProperties === false && (!properties || Object.keys(properties as object).length === 0)) {
    return `export type Bridge${index}Input = Record<string, never>;`;
  }
  return renderPublicType(schema, `Bridge${index}Input`);
}

// Shared generation keeps declared TypeScript and emitted runtime routes in agreement.
export function generateBridgeBindings(bindings: readonly SelectedBridge[] = [], declaration = false): string {
  const tree = bridgeTree(bindings);
  // Emit input/output types only for grouped bindings that expose typed methods under bridges.
  const types = bindings.flatMap((binding, index) => binding.group ? [
    bridgeInputType(binding.input_schema, index),
    renderPublicType(binding.output_schema, `Bridge${index}Output`),
  ] : []).join("\n");
  // Emit a typed ambient export for type checking or a frozen runtime constant for bundling.
  return `${types}\nexport const bridges${declaration ? ": " : " = "}${renderTree(tree, bindings, declaration)};`;
}
