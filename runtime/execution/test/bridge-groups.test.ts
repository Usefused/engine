import assert from "node:assert/strict";
import test from "node:test";
import { generateBridgeBindings, type SelectedBridge } from "../src/bridge-bindings";
import { compileTempApp, createMockHost, executeBundleInVm } from "./helpers";

const binding: SelectedBridge = {
  group: "home",
  alias: "pinned_volume",
  connection_id: "echo-show-8",
  operation_id: "volume.set",
  kind: "command",
  input_schema: { type: "object", properties: { level: { type: "integer" } }, required: ["level"], additionalProperties: false },
  output_schema: { type: "object", properties: { accepted: { type: "boolean" } }, required: ["accepted"], additionalProperties: false },
};

// Compile one inline v2 Unified App body against the supplied Bridge capability selections.
function compile(body: string, bindings: SelectedBridge[] = [binding]) {
  const source = `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
import { bridges } from "@fused/operations";
export default app("bridge-groups", { version: "1.0.0" }, () => ({
  run: useFunction({ input: z.object({}), output: z.object({ accepted: z.boolean() }), async execute() { ${body} } }),
}));`;
  return compileTempApp(source, { selectedOperations: [], selectedBridges: bindings }, "bridge-groups-");
}

// Grouped calls must route through the immutable alias while preserving typed response shapes.
test("grouped calls use immutable aliases and preserve typed outputs", async () => {
  const bundle = await compile(`return await bridges.home["echo-show-8"].volume.set({level:25});`);
  const calls: unknown[] = [];
  const host = createMockHost((request) => {
    calls.push(request);
    return { accepted: true };
  });
  const vmApp = executeBundleInVm(bundle.code, host);
  assert.equal((await vmApp.execute({}) as { accepted: boolean }).accepted, true);
  assert.deepEqual(calls, [{ bridge: "pinned_volume", input: { level: 25 } }]);
});

// TypeScript must reject unknown groups, connections, operations, invalid inputs, and invented outputs.
test("type checking rejects unselected destinations, bad inputs and invented response fields", async () => {
  for (const body of [
    `return await bridges.other["echo-show-8"].volume.set({level:25});`,
    `return await bridges.home["other"].volume.set({level:25});`,
    `return await bridges.home["echo-show-8"].volume.get({});`,
    `return await bridges.home["echo-show-8"].volume.set({level:"25"});`,
    `return await bridges.home["echo-show-8"].volume.set({});`,
    `return {accepted:(await bridges.home["echo-show-8"].volume.set({level:25})).imaginary};`,
  ]) {
    await assert.rejects(compile(body), /TypeScript validation failed/);
  }
});

// Prefix collisions cannot overwrite namespaces, and __proto__ stays a safe computed key.
test("paths reject prefix collisions and object special names cannot pollute prototypes", () => {
  assert.throws(() => generateBridgeBindings([binding, { ...binding, alias: "another", operation_id: "volume" }]), /Conflicting/);
  const source = generateBridgeBindings([{ ...binding, connection_id: "__proto__" }]);
  assert.match(source, /\["__proto__"\]/);
  assert.equal(({} as Record<string, unknown>).pinned_volume, undefined);
});

// Closed empty object schemas must reject extra properties and scalar arguments during compilation.
test("closed empty inputs reject extra arguments before publication", async () => {
  const empty = { ...binding, input_schema: { type: "object", properties: {}, additionalProperties: false } };
  await assert.rejects(compile(`return await bridges.home["echo-show-8"].volume.set({level:25});`, [empty]), /TypeScript validation failed/);
  await assert.rejects(compile(`return await bridges.home["echo-show-8"].volume.set(25);`, [empty]), /TypeScript validation failed/);
  await compile(`return await bridges.home["echo-show-8"].volume.set({});`, [empty]);
});
