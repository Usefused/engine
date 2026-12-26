import assert from "node:assert/strict";
import test from "node:test";
import { z } from "zod";
import { buildUnifiedApp, runUnifiedApp, snapshot, validateRecoveryPolicy } from "../src/index";
import { compileTempApp, createMockHost, executeBundleInVm } from "./helpers";

// Hosted bundles must restore Engine state on every invocation without trusting caller-supplied progress.
test("compiled execution automatically restores snapshots in independent interpreters", async () => {
  const bundle = await compileTempApp(`import * as z from "zod/mini";
import {buildUnifiedApp,snapshot} from "@fused/unified-app";
export default buildUnifiedApp({input:z.object({}),output:z.object({cursor:z.number()}),
// A replacement receives its committed continuation without loading it in authored code.
async execute({snapshot:restored}) {
 const saved=z.nullable(z.object({cursor:z.number()})).parse(restored);
 // Fresh work fails only after its checkpoint has been acknowledged.
 if(saved===null){await snapshot.save({cursor:7});throw new Error("deliberate failure");}
 return saved;
}});`, { selectedOperations: [] }, "fused-snapshot-context-");
  let stored = "null";
  const requests: unknown[] = [];
  const host = createMockHost(
    // Model durable storage shared by otherwise isolated worker instances.
    (request) => {
      requests.push(request);
      assert.equal(request.snapshot, "save");
      stored = JSON.stringify(request.state);
      return null;
    },
    {
      // Record reads so every fresh interpreter proves it restores from Engine storage.
      loadSnapshot: () => {
        requests.push({ snapshot: "load" });
        return stored;
      },
    },
  );
  // Each invocation gets a new interpreter, matching replacement-worker isolation.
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
  const app = buildUnifiedApp({
    input: z.object({}),
    output: z.object({ value: z.unknown() }),
    // Count entry to distinguish restoration failures from authored failures.
    execute({ snapshot }) { entered++; return { value: snapshot }; },
  });
  globalThis.__fusedHost = {
    // Only the automatic restore request is valid before authored execution.
    async fetch(raw) { assert.deepEqual(JSON.parse(raw), { snapshot: "load" }); return stored; },
    // Snapshot restoration cannot fall back to buffered data.
    async dbGet() { throw new Error("unexpected data read"); },
    // Snapshot restoration must remain read-only.
    async dbSet() { throw new Error("unexpected data write"); },
  };
  try {
    // Falsy JSON values are checkpoints, not missing state.
    for (const value of [false, 0, "", [], null]) {
      stored = JSON.stringify(value);
      assert.deepEqual(await runUnifiedApp(app, {}), { value });
    }
    stored = "invalid JSON";
    await assert.rejects(runUnifiedApp(app, {}), SyntaxError);
    // An unavailable read cannot silently reset a retry to fresh work.
    globalThis.__fusedHost.fetch = async () => { throw new Error("snapshot unavailable"); };
    await assert.rejects(runUnifiedApp(app, {}), /snapshot unavailable/);
    assert.equal(entered, 5);
  } finally {
    globalThis.__fusedHost = undefined;
  }
});

// Snapshot helpers must use the recorded host channel and propagate uncertain saves.
test("snapshot uses durable host calls and propagates lost acknowledgements", async () => {
  const requests: unknown[] = [];
  globalThis.__fusedHost = {
    // Simulate one persisted continuation and an unavailable save acknowledgement.
    async fetch(raw) {
      const request = JSON.parse(raw);
      requests.push(request);
      // Reads return saved JSON; writes must not pretend persistence succeeded.
      if (request.snapshot === "load") return '{"cursor":7}';
      throw new Error("save acknowledgement lost");
    },
    // Buffered data must remain independent of crash-safe snapshots.
    async dbGet() { throw new Error("unexpected buffered data access"); },
    // A checkpoint cannot accidentally route to terminal-only data storage.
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
  // Invalid budgets cannot create an unbounded background execution loop.
  for (const maxAttempts of [0, 11, 1.5, Infinity]) {
    assert.throws(() => validateRecoveryPolicy({ maxAttempts }), /maxAttempts/);
  }
  assert.throws(() => validateRecoveryPolicy({ backoffSeconds: 0 }), /backoffSeconds/);
});

// Automatic snapshots run ordinary authored code without issuing explicit state loads or saves.
test("snapshot opt-in delegates checkpoints to Engine", async () => {
  const app = buildUnifiedApp({
    snapshot: true,
    input: z.object({}), output: z.object({ value: z.number() }),
    // No snapshot API is needed to execute a snapshot-enabled app.
    execute() { return { value: 7 }; },
  });
  assert.equal(app.snapshot, true);
  assert.deepEqual(await runUnifiedApp(app, {}), { value: 7 });
  assert.throws(() => buildUnifiedApp({ ...app, snapshot: "yes" } as never), /snapshot/);
});

// Bundle verification must retain the opt-in bit across compilation and immutable manifest admission.
test("compiler preserves automatic snapshot mode", async () => {
  const bundle = await compileTempApp(`import * as z from "zod/mini";
import {buildUnifiedApp} from "@fused/unified-app";
export default buildUnifiedApp({snapshot:true,input:z.object({}),output:z.object({ok:z.boolean()}),
// Ordinary execution has no manual checkpoint responsibility.
execute(){return {ok:true};}});`, { selectedOperations: [] }, "fused-auto-snapshot-");
  const vmApp = executeBundleInVm(bundle.code);
  assert.equal(vmApp.manifest.snapshot, true);
  assert.equal((await vmApp.execute({}) as { ok: boolean }).ok, true);
});
