import assert from "node:assert/strict";
import test from "node:test";
import { z } from "zod";
import { app, runUnifiedApp, snapshot, useFunction, validateRecoveryPolicy } from "../src/index";
import { compileTempApp, createMockHost, executeBundleInVm } from "./helpers";

// Hosted bundles must restore Engine state on every invocation without trusting caller-supplied progress.
test("compiled execution automatically restores snapshots in independent interpreters", async () => {
  const bundle = await compileTempApp(`import * as z from "zod/mini";
import { app, snapshot, useFunction } from "@fused/unified-app";
export default app("snap-app", { version: "1.0.0" }, () => ({
  // A replacement receives its committed continuation without loading it in authored code.
  step: useFunction({
    // Manual snapshot tests opt out of default automatic step recovery so Engine loads snapshots directly.
    stepRecovery: false,
    input: z.object({}),
    output: z.object({ cursor: z.number() }),
    async execute({ snapshot: restored }) {
      const saved = z.nullable(z.object({ cursor: z.number() })).parse(restored);
      // Fresh work fails only after its checkpoint has been acknowledged.
      if (saved === null) { await snapshot.save({ cursor: 7 }); throw new Error("deliberate failure"); }
      return saved;
    },
  }),
}));`, { selectedOperations: [] }, "fused-snapshot-context-");
  let stored = "null";
  const requests: unknown[] = [];
  const host = createMockHost(
    (request) => {
      requests.push(request);
      assert.equal(request.snapshot, "save");
      stored = JSON.stringify(request.state);
      return null;
    },
    {
      loadSnapshot: () => {
        requests.push({ snapshot: "load" });
        return stored;
      },
    },
  );
  const invoke = async () => executeBundleInVm(bundle.code, host).execute({}, { snapshot: { cursor: 999 } });
  await assert.rejects(invoke(), /deliberate failure/);
  assert.deepEqual(JSON.parse(JSON.stringify(await invoke())), { cursor: 7 });
  assert.deepEqual(requests, [{ snapshot: "load" }, { snapshot: "save", state: { cursor: 7 } }, { snapshot: "load" }]);
  stored = "null";
  await assert.rejects(invoke(), /deliberate failure/);
  assert.equal(requests.length, 5);
});

// Failed restoration must stop before authored effects, while scalar JSON checkpoints remain valid.
test("runtime restores JSON snapshots and fails closed before execute", async () => {
  let stored = "false";
  let entered = 0;
  const myApp = app("snap-rt", { version: "1.0.0" }, () => ({
    run: useFunction({
      // Manual snapshot tests opt out of default automatic step recovery so runtime restores snapshots directly.
      stepRecovery: false,
      input: z.object({}),
      output: z.object({ value: z.unknown() }),
      execute({ snapshot: restored }) { entered++; return { value: restored }; },
    }),
  }));
  const entryId = myApp.exports.run;
  globalThis.__fusedHost = {
    async fetch(raw) { assert.deepEqual(JSON.parse(raw), { snapshot: "load" }); return stored; },
    async dbGet() { throw new Error("unexpected data read"); },
    async dbSet() { throw new Error("unexpected data write"); },
  };
  try {
    for (const value of [false, 0, "", [], null]) {
      stored = JSON.stringify(value);
      assert.deepEqual(await runUnifiedApp(myApp, entryId, {}), { value });
    }
    stored = "invalid JSON";
    await assert.rejects(runUnifiedApp(myApp, entryId, {}), SyntaxError);
    globalThis.__fusedHost.fetch = async () => { throw new Error("snapshot unavailable"); };
    await assert.rejects(runUnifiedApp(myApp, entryId, {}), /snapshot unavailable/);
    assert.equal(entered, 5);
  } finally {
    globalThis.__fusedHost = undefined;
  }
});

// Snapshot helpers must use the recorded host channel and propagate uncertain saves.
test("snapshot uses durable host calls and propagates lost acknowledgements", async () => {
  const requests: unknown[] = [];
  globalThis.__fusedHost = {
    async fetch(raw) {
      const request = JSON.parse(raw);
      requests.push(request);
      if (request.snapshot === "load") return '{"cursor":7}';
      throw new Error("save acknowledgement lost");
    },
    async dbGet() { throw new Error("unexpected buffered data access"); },
    async dbSet() { throw new Error("unexpected buffered data write"); },
  };
  try {
    assert.deepEqual(await snapshot.load(), { cursor: 7 });
    await assert.rejects(snapshot.save({ cursor: 8 }), /acknowledgement lost/);
    assert.deepEqual(requests, [{ snapshot: "load" }, { snapshot: "save", state: { cursor: 8 } }]);
    await assert.rejects(snapshot.save({ bad: undefined } as never), /JSON/);
  } finally {
    globalThis.__fusedHost = undefined;
  }
});

// Recovery remains manual by default, and every policy has finite retry and delay limits.
test("recovery policy defaults to manual and bounds both trigger modes", () => {
  assert.deepEqual(validateRecoveryPolicy(), { mode: "manual", maxAttempts: 3, backoffSeconds: 5 });
  assert.equal(validateRecoveryPolicy({ mode: "automatic" }).mode, "automatic");
  for (const maxAttempts of [0, 11, 1.5, Infinity]) {
    assert.throws(() => validateRecoveryPolicy({ maxAttempts }), /maxAttempts/);
  }
  assert.throws(() => validateRecoveryPolicy({ backoffSeconds: 0 }), /backoffSeconds/);
});

// Automatic snapshots require explicit recovery policy in v2 and delegate checkpoints to Engine.
test("snapshot opt-in delegates checkpoints to Engine and requires recovery", async () => {
  assert.throws(() => useFunction({
    snapshot: true,
    input: z.object({}), output: z.object({ value: z.number() }),
    execute() { return { value: 7 }; },
  }), /recovery/);
  const myApp = app("auto-snap", { version: "1.0.0" }, () => ({
    run: useFunction({
      snapshot: true,
      recovery: { mode: "automatic", maxAttempts: 3, backoffSeconds: 5 },
      input: z.object({}), output: z.object({ value: z.number() }),
      execute() { return { value: 7 }; },
    }),
  }));
  assert.equal(myApp.entries[myApp.exports.run].snapshot, true);
  assert.deepEqual(await runUnifiedApp(myApp, myApp.exports.run, {}), { value: 7 });
  assert.throws(() => useFunction({ ...myApp.entries[myApp.exports.run], snapshot: "yes" } as never), /snapshot/);
});

// Bundle verification must retain snapshot and recovery across compilation and Manifest v2 admission.
test("compiler preserves automatic snapshot mode in Manifest v2", async () => {
  const bundle = await compileTempApp(`import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
export default app("auto-snap", { version: "1.0.0" }, () => ({
  run: useFunction({
    snapshot: true,
    recovery: { mode: "automatic", maxAttempts: 2, backoffSeconds: 10 },
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    execute() { return { ok: true }; },
  }),
}));`, { selectedOperations: [] }, "fused-auto-snapshot-");
  const vmApp = executeBundleInVm(bundle.code);
  assert.equal(vmApp.manifest.schemaVersion, 2);
  assert.equal(vmApp.manifest.entries[0].snapshot, true);
  assert.equal((await vmApp.execute({}) as { ok: boolean }).ok, true);
});
