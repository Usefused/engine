import assert from "node:assert/strict";
import test from "node:test";
import { fused } from "../src/index";
import { operationAliases } from "../src/aliases";
import { compileTempApp, createMockHost, executeBundleInVm } from "./helpers";

// Malformed aliases and facade collisions must fail before a local capability can be invoked.
test("Bridge calls retain a reserved facade name and reject routing URLs", async () => {
  await assert.rejects(fused.callBridge("https://other/bridge", 20), /alias/);
  assert.notEqual(operationAliases(["callBridge"], true).get("callBridge"), "callBridge");
});

// The real compiler must preserve scalar local payloads through the recorded host-effect channel.
test("compiled Bridge calls use only the selected alias and JSON input", async () => {
  const bundle = await compileTempApp(`import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
import { fused } from "@fused/operations";
export default app("bridge-call", { version: "1.0.0" }, () => ({
  // One local effect belongs to the existing host transcript.
  setVolume: useFunction({
    input: z.object({ volume: z.number() }),
    output: z.object({ volume: z.number() }),
    async execute({ input }) {
      return { volume: z.number().parse(await fused.callBridge("volume", input.volume)) };
    },
  }),
}));`, { selectedOperations: [] }, "fused-bridge-call-");
  const requests: unknown[] = [];
  const host = createMockHost((request) => {
    requests.push(request);
    return 20;
  });
  const vmApp = executeBundleInVm(bundle.code, host);
  const result = await vmApp.execute({ volume: 20 }) as { volume: number };
  assert.equal(result.volume, 20);
  assert.deepEqual(requests, [{ bridge: "volume", input: 20 }]);
});
