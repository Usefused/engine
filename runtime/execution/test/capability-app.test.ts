import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import vm from "node:vm";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import * as zm from "zod/mini";
import { z } from "zod";
import { app, useFunction, usePii } from "../src/index";
import {
  assertCapabilityApp,
  createCapabilityClient,
  invokeCapabilityEntry,
  parseCapabilityManifest,
  runCapabilityEntry,
  toCapabilityManifest,
  validateCatalogOperation,
} from "../src/capability-app";
import {
  analyzeCapabilityAppSource,
  CapabilityAstError,
  isCapabilityAppSourceText,
} from "../src/ast-capability";
import {
  buildCapabilityBundle,
  inspectCapabilityBundle,
  validateCapabilityTypecheck,
} from "../src/capability-bundle";

const BILLING_OPS_SOURCE = `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("billing-ops", { version: "1.0.0" }, () => {
  const refundInvoice = useFunction({
    description: "Verify an invoice exists and issue a full refund for its exact amount.",
    input: z.object({
      invoiceId: z.string(),
      reason: z.string(),
    }),
    output: z.object({
      invoiceId: z.string(),
      customerEmail: z.string(),
      refundId: z.string(),
      status: z.string(),
    }),
    idempotency: "required",
    async execute({ invoiceId, reason }, { fused }) {
      const invoice = await fused.call("acme-billing:getInvoice", { invoiceId });
      if (invoice.status === "void") {
        throw new Error(\`Invoice \${invoice.id} is void and cannot be refunded.\`);
      }
      const receipt = await fused.call("acme-billing:createRefund", {
        invoiceId: invoice.id,
        body: { reason, amountCents: invoice.amountCents },
      });
      return {
        invoiceId: invoice.id,
        customerEmail: invoice.customerEmail,
        refundId: receipt.refundId,
        status: receipt.status,
      };
    },
  });

  const summarizeOpenInvoices = useFunction({
    description: "Return the count and total amount in cents across all open invoices.",
    input: z.object({}),
    output: z.object({
      count: z.number(),
      totalAmountCents: z.number(),
      invoiceIds: z.array(z.string()),
    }),
    idempotency: "off",
    async execute(_input, { fused }) {
      const { items } = await fused.call("acme-billing:listInvoices", { status: "open" });
      let totalAmountCents = 0;
      const invoiceIds: string[] = [];
      for (const item of items) {
        totalAmountCents += item.amountCents;
        invoiceIds.push(item.id);
      }
      return {
        count: items.length,
        totalAmountCents,
        invoiceIds,
      };
    },
  });

  return {
    refundInvoice,
    summarizeOpenInvoices,
  };
});
`;

const BILLING_CATALOG_DTS = `export interface AcmeBillingCatalog {
  readonly "acme-billing:createRefund": {
    input: { body: { amountCents?: number; reason: string }; invoiceId: string };
    output: { refundId: string; status: string };
  };
  readonly "acme-billing:getInvoice": {
    input: { invoiceId: string };
    output: { amountCents: number; customerEmail: string; id: string; status: string };
  };
  readonly "acme-billing:listInvoices": {
    input?: { status?: "open" | "paid" | "void" };
    output: { items: Array<{ amountCents: number; id: string; status: string }> };
  };
}

declare module "@fused/runtime" {
  export interface FusedCatalog extends AcmeBillingCatalog {}
}
`;

interface RecordedHostRequest {
  kind: string;
  operation: string;
  input: Record<string, unknown>;
  selector?: Record<string, string>;
  pagination?: { maxPages: number };
  idempotencyKey?: string;
}

// Create a temporary directory and guarantee cleanup after each compiler test completes.
async function withTempDir<T>(prefix: string, run: (dir: string) => Promise<T> | T): Promise<T> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  try {
    return await run(dir);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

// Create a minimal QuickJS-like sandbox realm exposing only standard ECMAScript builtins and a mock host bridge.
function createSandbox(hostFetch: (requestJson: string) => Promise<string>): Record<string, unknown> {
  const sandbox: Record<string, unknown> = {
    Promise,
    JSON,
    Object,
    Array,
    String,
    Number,
    Boolean,
    Error,
    TypeError,
    RangeError,
    Set,
    Map,
    WeakSet,
    WeakMap,
    Symbol,
    Date,
    RegExp,
    encodeURIComponent,
  };
  sandbox.globalThis = sandbox;
  sandbox.__fusedHost = {
    // Route catalog_call payloads to the test responder without exposing Node APIs.
    fetch: hostFetch,
  };
  return sandbox;
}

// Assert that static AST analysis throws a CapabilityAstError with the expected code and source coordinates.
function assertAstRejects(source: string, expectedCode: string, expectedMessage?: RegExp): void {
  assert.throws(
    () => analyzeCapabilityAppSource(source, "billing-ops.ts"),
    (error: unknown) => {
      // Every AST failure must carry structured line/column metadata for clear authoring diagnostics.
      assert.ok(error instanceof CapabilityAstError, `Expected CapabilityAstError, got ${String(error)}`);
      assert.equal(error.code, expectedCode, `Unexpected code ${error.code}: ${error.message}`);
      assert.ok(error.line >= 1 && error.column >= 1);
      assert.match(error.message, /^billing-ops\.ts:\d+:\d+:/);
      // Match specific diagnostic phrasing when a test checks a particular failure reason.
      if (expectedMessage) {
        assert.match(error.message, expectedMessage);
      }
      return true;
    },
  );
}

// Build a minimal single-entry Capability App source snippet for focused negative AST tests.
function wrapSingleEntry(executeBody: string, extraTop = ""): string {
  return `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
${extraTop}
export default app("test-ops", { version: "1.0.0" }, () => {
  const run = useFunction({
    input: z.object({ id: z.string(), action: z.string() }),
    output: z.object({ ok: z.boolean() }),
    async execute(input, { fused }) {
      ${executeBody}
      return { ok: true };
    },
  });
  return { run };
});
`;
}

// Verify authoring API validation: slug, semver, options, synchronous setup, branded entries, and idempotency defaults.
test("app() and useFunction() enforce pure capability registration invariants", () => {
  const fn = useFunction({
    description: "Check invoice status",
    input: zm.object({ id: zm.string() }),
    output: zm.object({ ok: zm.boolean() }),
    // Default idempotency should resolve to "on" when omitted.
    execute: () => ({ ok: true }),
  });
  assert.equal(fn.idempotency, "on");
  const registered = app("billing-ops", { version: "1.0.0" }, () => ({ check: fn }));
  assert.equal(registered.name, "billing-ops");
  assert.equal(registered.version, "1.0.0");
  assert.ok(Object.isFrozen(registered) && Object.isFrozen(registered.entries));

  // Invalid slugs, versions, and forbidden app() options must fail closed.
  assert.throws(() => app("BillingOps", { version: "1.0.0" }, () => ({ check: fn })), /app slug/);
  assert.throws(() => app("billing--ops", { version: "1.0.0" }, () => ({ check: fn })), /app slug/);
  assert.throws(() => app("billing-ops", { version: "v1.0.0" }, () => ({ check: fn })), /app version/);
  assert.throws(
    () => app("billing-ops", { version: "1.0.0", idempotency: "on" } as unknown as { version: string }, () => ({ check: fn })),
    /does not allow option "idempotency"/,
  );
  assert.throws(
    () => app("billing-ops", { version: "1.0.0", bucket: "prod" } as unknown as { version: string }, () => ({ check: fn })),
    /does not allow option "bucket"/,
  );

  // Async setup, nested app(), empty map, reserved keys, getters, and non-useFunction exports must fail closed.
  assert.throws(() => app("billing-ops", { version: "1.0.0" }, (async () => ({ check: fn })) as unknown as () => Record<string, typeof fn>), /synchronous/);
  assert.throws(() => app("billing-ops", { version: "1.0.0" }, () => Promise.resolve({ check: fn }) as unknown as Record<string, typeof fn>), /synchronous/);
  assert.throws(() => app("billing-ops", { version: "1.0.0" }, () => ({})), /between 1 and/);
  assert.throws(() => app("billing-ops", { version: "1.0.0" }, () => ({ raw: (() => ({ ok: true })) as unknown as typeof fn })), /useFunction\(\)/);
  assert.throws(
    () =>
      app("billing-ops", { version: "1.0.0" }, () => ({
        // Spoofed plain objects cannot bypass the private WeakSet registry.
        forged: { kind: "capability_function", input: fn.input, output: fn.output, idempotency: "on", execute: fn.execute } as unknown as typeof fn,
      })),
    /useFunction\(\)/,
  );
  assert.throws(() => {
    const withGetter: Record<string, typeof fn> = {};
    Object.defineProperty(withGetter, "check", {
      enumerable: true,
      // Getters are rejected so manifest inspection never runs arbitrary property hooks.
      get() {
        return fn;
      },
    });
    return app("billing-ops", { version: "1.0.0" }, () => withGetter);
  }, /getter or setter/);
  assert.throws(() => app("billing-ops", { version: "1.0.0" }, () => ({ constructor: fn })), /entry name/);
  assert.throws(() => app("billing-ops", { version: "1.0.0" }, () => ({ default: fn })), /entry name/);
  assert.throws(
    () =>
      app("billing-ops", { version: "1.0.0" }, () => {
        app("nested-ops", { version: "1.0.0" }, () => ({ check: fn }));
        return { check: fn };
      }),
    /Nested app\(\)/,
  );
  assert.throws(
    () =>
      useFunction({
        input: zm.object({}),
        output: zm.object({}),
        idempotency: "always" as "on",
        // Invalid idempotency mode must reject before registration completes.
        execute: () => ({}),
      }),
    /Invalid idempotency mode/,
  );
});

// Install or clear the simulated Engine host bridge on globalThis for unit tests.
function setCapabilityTestHost(host?: { fetch(requestJson: string): Promise<string> }): void {
  (globalThis as { __fusedHost?: { fetch(requestJson: string): Promise<string> } }).__fusedHost = host;
}

// Verify host-backed fused.call emits canonical `catalog_call` payloads and fails closed on invalid arguments.
test("host-backed fused.call serializes catalog_call requests and validates arguments", async () => {
  const captured: RecordedHostRequest[] = [];
  setCapabilityTestHost({
    // Capture each bridge request JSON exactly as Engine's QuickJS host receives it.
    async fetch(requestJson: string) {
      captured.push(JSON.parse(requestJson) as RecordedHostRequest);
      return JSON.stringify({ status: "ok" });
    },
  });
  try {
    const client = createCapabilityClient();
    const res1 = await client.call("acme-billing:listInvoices");
    assert.deepEqual(res1, { status: "ok" });
    await client.call(
      "acme-billing:createRefund",
      { invoiceId: "inv_1", body: { reason: "dup" } },
      { selector: { endUserRef: "cust_42" }, pagination: { maxPages: 3 }, idempotencyKey: "req-1" },
    );
    assert.deepEqual(captured, [
      { kind: "catalog_call", operation: "acme-billing:listInvoices", input: {} },
      {
        kind: "catalog_call",
        operation: "acme-billing:createRefund",
        input: { invoiceId: "inv_1", body: { reason: "dup" } },
        selector: { endUserRef: "cust_42" },
        pagination: { maxPages: 3 },
        idempotencyKey: "req-1",
      },
    ]);
    await assert.rejects(client.call("https://evil.example/api", {}), /Invalid Fused catalog operation/);
    await assert.rejects(client.call("no-colon", {}), /Invalid Fused catalog operation/);
    await assert.rejects(client.call("acme-billing:getInvoice", [] as unknown as Record<string, unknown>), /plain JSON object/);
    await assert.rejects(client.call("acme-billing:getInvoice", { amount: Number.NaN }), /non-finite/);
    await assert.rejects(client.call("acme-billing:getInvoice", {}, { pagination: { maxPages: 0 } }), /uint32 range/);
    await assert.rejects(client.call("acme-billing:getInvoice", {}, { pagination: { maxPages: 0x100000000 } }), /uint32 range/);
    await assert.rejects(client.call("acme-billing:getInvoice", {}, { selector: { endUserRef: " padded " } }), /control characters/);
    await assert.rejects(client.call("acme-billing:getInvoice", {}, { selector: { endUserRef: "bad\nref" } }), /control characters/);
    await assert.rejects(client.call("acme-billing:getInvoice", {}, { selector: { endUserRef: "x".repeat(513) } }), /control characters/);
    await assert.rejects(client.call("acme-billing:getInvoice", {}, { idempotencyKey: " " }), /whitespace or control characters/);
    await assert.rejects(client.call("acme-billing:getInvoice", {}, { idempotencyKey: "key with space" }), /whitespace or control characters/);
    await assert.rejects(client.call("acme-billing:getInvoice", {}, { idempotencyKey: "key\x00bad" }), /whitespace or control characters/);
  } finally {
    setCapabilityTestHost(undefined);
  }

  // Calling without an Engine-installed host bridge must always fail closed.
  const isolated = createCapabilityClient();
  await assert.rejects(isolated.call("acme-billing:getInvoice", { invoiceId: "inv_1" }), /host bridge is unavailable/);
});

// Verify runtime Zod validation on both input and output boundaries and manifest rejection of legacy fields.
test("capability invocation enforces Zod input/output contracts and manifest validation fails closed", async () => {
  const capabilityApp = app("billing-ops", { version: "1.0.0" }, () => {
    const check = useFunction({
      input: z.object({ id: z.string() }),
      output: z.object({ total: z.number() }),
      // Return a wrong output field type when id === "bad-output" to prove output schema validation.
      execute: ({ id }) => ({ total: (id === "bad-output" ? "wrong" : 42) as unknown as number }),
    });
    return { check };
  });

  const validResult = await runCapabilityEntry(capabilityApp, "check", { id: "inv_1" });
  assert.deepEqual(validResult, { total: 42 });
  assert.equal(await invokeCapabilityEntry(capabilityApp, "check", JSON.stringify({ id: "inv_1" })), '{"total":42}');
  await assert.rejects(invokeCapabilityEntry(capabilityApp, "check", JSON.stringify({ id: 99 })), /expected string/);
  await assert.rejects(invokeCapabilityEntry(capabilityApp, "check", JSON.stringify({ id: "bad-output" })), /expected number/);
  await assert.rejects(invokeCapabilityEntry(capabilityApp, "toString", "{}"), /Unknown Fused capability entry/);
  await assert.rejects(invokeCapabilityEntry(capabilityApp, "missing", "{}"), /Unknown Fused capability entry/);

  const manifest = toCapabilityManifest(capabilityApp, { check: ["acme-billing:getInvoice"] });
  assert.equal(parseCapabilityManifest(manifest).app.name, "billing-ops");
  // Reject legacy fields such as bucket, delivery, useMcp, or selectedOperations in manifests.
  assert.throws(() => parseCapabilityManifest({ ...manifest, bucket: "prod" }), /does not allow option "bucket"/);
  assert.throws(() => parseCapabilityManifest({ ...manifest, selectedOperations: [] }), /does not allow option "selectedOperations"/);
  assert.throws(() => parseCapabilityManifest({ ...manifest, schemaVersion: 2 }), /version or kind/);

  // Reject custom Zod refinements so JSON Schema never weakens worker validation.
  const refinedApp = app("refined-ops", { version: "1.0.0" }, () => ({
    run: useFunction({
      input: z.object({ id: z.string().refine((value) => value.length > 3) }),
      output: z.object({ ok: z.boolean() }),
      // Unreachable during manifest inspection; schema export itself rejects the refinement.
      execute: () => ({ ok: true }),
    }),
  }));
  assert.throws(() => toCapabilityManifest(refinedApp, { run: [] }), /custom Zod refinements/);
});

// Verify static AST inference on billing-ops.ts maintains strict per-entry operation isolation without executing code.
test("AST infers isolated per-entry operations for billing-ops without executing authored code", () => {
  const guardedSource = `throw new Error("AST analyzer must NEVER execute authored code");\n${BILLING_OPS_SOURCE}`;
  assert.equal(isCapabilityAppSourceText(BILLING_OPS_SOURCE), true);
  const analysis = analyzeCapabilityAppSource(guardedSource, "billing-ops.ts");
  assert.equal(analysis.name, "billing-ops");
  assert.equal(analysis.version, "1.0.0");
  assert.deepEqual(Object.keys(analysis.entries), ["refundInvoice", "summarizeOpenInvoices"]);
  assert.deepEqual(analysis.entries.refundInvoice.operations, [
    "acme-billing:createRefund",
    "acme-billing:getInvoice",
  ]);
  // summarizeOpenInvoices must NEVER inherit operations from refundInvoice.
  assert.deepEqual(analysis.entries.summarizeOpenInvoices.operations, ["acme-billing:listInvoices"]);
});

// Verify transitive multi-hop helpers, recursive helpers, unexecuted branches, and dead-helper isolation.
test("AST traces transitive helpers, recursion, and unexecuted branches with zero cross-entry leakage", () => {
  const source = `import * as z from "zod/mini";
import { app, useFunction, type CapabilityExecutionContext, type FusedFunctionClient } from "@fused/unified-app";

async function topAudit(ctx: CapabilityExecutionContext, id: string) {
  return ctx.fused.call("audit-ops:recordRefund", { id });
}

async function recursiveLoad(fused: FusedFunctionClient, depth: number): Promise<unknown> {
  if (depth <= 0) {
    return fused.call("acme-billing:getInvoice", { invoiceId: "inv_1" });
  }
  return recursiveLoad(fused, depth - 1);
}

async function unusedTopHelper(fused: FusedFunctionClient) {
  return fused.call("acme-billing:deleteAll", {});
}

export default app("billing-ops", { version: "1.2.3" }, () => {
  const setupWriteHelper = async (client: FusedFunctionClient, invoiceId: string) => {
    await topAudit({ fused: client }, invoiceId);
    if (false) {
      await client.call("acme-billing:unexecutedFallback", { invoiceId });
    }
    return client.call("acme-billing:createRefund", { invoiceId });
  };

  const setupReadHelper = async (ctx: CapabilityExecutionContext) => {
    const { fused: reader } = ctx;
    return reader.call("acme-billing:listInvoices", { status: "open" });
  };

  const refundInvoice = useFunction({
    input: z.object({ invoiceId: z.string(), ids: z.array(z.string()) }),
    output: z.object({ ok: z.boolean() }),
    async execute({ invoiceId, ids }, { fused }) {
      await recursiveLoad(fused, 2);
      await setupWriteHelper(fused, invoiceId);
      await Promise.all(ids.map(async (id) => fused.call("acme-billing:tagInvoice", { id })));
      return { ok: true };
    },
  });

  const summarizeOpenInvoices = useFunction({
    input: z.object({ flag: z.boolean() }),
    output: z.object({ ok: z.boolean() }),
    async execute({ flag }, ctx) {
      await setupReadHelper(ctx);
      const _unused = flag ? await ctx.fused.call("acme-billing:listCredits", {}) : null;
      return { ok: Boolean(_unused) || true };
    },
  });

  return { refundInvoice, summarizeOpenInvoices };
});
`;
  const analysis = analyzeCapabilityAppSource(source, "billing-ops.ts");
  assert.deepEqual(analysis.entries.refundInvoice.operations, [
    "acme-billing:createRefund",
    "acme-billing:getInvoice",
    "acme-billing:tagInvoice",
    "acme-billing:unexecutedFallback",
    "audit-ops:recordRefund",
  ]);
  assert.deepEqual(analysis.entries.summarizeOpenInvoices.operations, [
    "acme-billing:listCredits",
    "acme-billing:listInvoices",
  ]);
});

// Verify dynamic operation targets, invalid catalog literals, and client escape attempts fail closed with source locations.
test("AST rejects dynamic operations and client-tracking escape attempts with source locations", () => {
  assertAstRejects(wrapSingleEntry(`await fused.call(input.action, {});`), "dynamic_operation", /static string literal/);
  assertAstRejects(wrapSingleEntry("await fused.call(`acme-billing:${input.action}`, {});"), "dynamic_operation");
  assertAstRejects(wrapSingleEntry(`await fused.call("acme-billing:" + input.action, {});`), "dynamic_operation");
  assertAstRejects(wrapSingleEntry(`const { call } = fused; await call(input.action, {});`), "dynamic_operation");
  assertAstRejects(
    wrapSingleEntry(
      `if (false) { await hiddenHelper(fused, input.action); }`,
      `async function hiddenHelper(c: any, op: string) { return c.call(op, {}); }`,
    ),
    "dynamic_operation",
  );
  assertAstRejects(wrapSingleEntry(`await fused.call("https://evil.example/op", {});`), "invalid_operation");
  assertAstRejects(wrapSingleEntry(`await (fused as any)[input.action]("acme-billing:getInvoice", {});`), "forbidden_client_member");
  assertAstRejects(wrapSingleEntry(`await (fused as any).fetch({ service: "a", operation: "b", input: {} });`), "forbidden_client_member");
  assertAstRejects(wrapSingleEntry(`await fused.call.apply(fused, ["acme-billing:getInvoice", {}]);`), "forbidden_client_member");
  assertAstRejects(wrapSingleEntry(`let leak: unknown; leak = fused; void leak;`), "unsafe_client_escape");
  assertAstRejects(wrapSingleEntry(`const bag = { client: fused }; void bag;`), "unsafe_client_escape");
  assertAstRejects(wrapSingleEntry(`const list = [fused]; void list;`), "unsafe_client_escape");
  assertAstRejects(wrapSingleEntry(`await (0, fused).call("acme-billing:getInvoice", {});`), "unsafe_client_escape");
  assertAstRejects(wrapSingleEntry(`const chosen = input.id ? fused : fused; void chosen;`), "unsafe_client_escape");
  assertAstRejects(wrapSingleEntry(`console.log(fused);`), "unsafe_client_escape");
});

// Verify forbidden v0 hooks, dynamic code execution, direct network globals, directives, and arbitrary imports fail closed.
test("AST rejects forbidden APIs, reference directives, and non-allowlisted imports", () => {
  const forbiddenSnippets: Array<[string, string]> = [
    [`import { app, useBucket, useFunction } from "@fused/unified-app"; export default app("a", { version: "1.0.0" }, () => ({ f: useFunction({ input: {} as any, output: {} as any, execute: () => ({}) }) }));`, "forbidden_api"],
    [`import { app, useMcp, useFunction } from "@fused/unified-app"; export default app("a", { version: "1.0.0" }, () => ({ f: useFunction({ input: {} as any, output: {} as any, execute: () => ({}) }) }));`, "forbidden_api"],
    [`import { app, useSdk, useFunction } from "@fused/unified-app"; export default app("a", { version: "1.0.0" }, () => ({ f: useFunction({ input: {} as any, output: {} as any, execute: () => ({}) }) }));`, "forbidden_api"],
    [wrapSingleEntry(`eval("1+1");`), "forbidden_api"],
    [wrapSingleEntry(`new Function("return 1")();`), "forbidden_api"],
    [wrapSingleEntry(`await fetch("https://evil.example");`), "forbidden_api"],
    [wrapSingleEntry(`await (globalThis as any).fetch("https://evil.example");`), "forbidden_api"],
    [wrapSingleEntry(`await (globalThis as any).__fusedHost.fetch("{}");`), "forbidden_api"],
    [`/// <reference types="node" />\n${BILLING_OPS_SOURCE}`, "forbidden_reference_directive"],
    [`import fs from "node:fs";\n${BILLING_OPS_SOURCE}`, "forbidden_import"],
    [wrapSingleEntry(`await import("node:fs");`), "forbidden_import"],
    [
      `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
export default app("billing-ops", { version: "1.0.0", idempotency: "on" } as any, () => ({
  run: useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) }),
}));`,
      "forbidden_app_option",
    ],
    [
      `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
export default app("billing-ops", { version: "1.0.0" }, () => {
  const a = useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) });
  return { a, a };
});`,
      "duplicate_entry",
    ],
  ];
  for (const [snippet, expectedCode] of forbiddenSnippets) {
    assertAstRejects(snippet, expectedCode);
  }
});

// Verify end-to-end bundling, lazy v1 manifest inspection, and sandboxed execution of billing-ops.ts.
test("capability bundle emits clean v1 manifest and executes billing-ops through mock __fusedHost", async () => {
  await withTempDir("fused-cap-billing-", async (dir) => {
    const entryFile = path.join(dir, "billing-ops.ts");
    fs.writeFileSync(entryFile, BILLING_OPS_SOURCE);
    const bundle = await buildCapabilityBundle({ entryFile });
    assert.match(bundle.bundleDigest, /^sha256:[0-9a-f]{64}$/);
    assert.ok(!bundle.code.includes("buildUnifiedApp"));

    const hostCalls: RecordedHostRequest[] = [];
    const sandbox = createSandbox(async (requestJson: string) => {
      const req = JSON.parse(requestJson) as RecordedHostRequest;
      hostCalls.push(req);
      // Respond to each Acme Billing operation based on its flat-catalog key.
      if (req.operation === "acme-billing:getInvoice") {
        // Trigger a malformed provider response when testing Zod output schema rejection.
        if (req.input.invoiceId === "inv_bad_output") {
          return JSON.stringify({ id: "inv_bad_output", customerEmail: 999, amountCents: 100, status: "paid" });
        }
        const status = req.input.invoiceId === "inv_void" ? "void" : "paid";
        return JSON.stringify({
          id: req.input.invoiceId,
          customerEmail: "ada@example.com",
          amountCents: 4500,
          status,
        });
      }
      // Respond to createRefund with a deterministic receipt for happy-path verification.
      if (req.operation === "acme-billing:createRefund") {
        return JSON.stringify({ refundId: "ref_900", status: "succeeded" });
      }
      // Respond to listInvoices with two open invoices to test aggregation.
      if (req.operation === "acme-billing:listInvoices") {
        return JSON.stringify({
          items: [
            { id: "inv_10", amountCents: 1200, status: "open" },
            { id: "inv_11", amountCents: 3800, status: "open" },
          ],
        });
      }
      throw new Error(`Unexpected operation: ${req.operation}`);
    });

    vm.runInNewContext(bundle.code, sandbox, { timeout: 5000 });
    // Confirm FusedExecutionManifest is installed as a lazy getter rather than eagerly materialized.
    const manifestDescriptor = Object.getOwnPropertyDescriptor(sandbox, "FusedExecutionManifest");
    assert.equal(typeof manifestDescriptor?.get, "function");
    const manifest = await inspectCapabilityBundle(bundle.code, async () =>
      JSON.parse(JSON.stringify(sandbox.FusedExecutionManifest)),
    );
    assert.equal(manifest.schemaVersion, 1);
    assert.equal(manifest.kind, "capability_app");
    assert.deepEqual(manifest.app, { name: "billing-ops", version: "1.0.0" });
    assert.deepEqual(Object.keys(manifest), ["schemaVersion", "kind", "app", "entries"]);
    assert.equal(manifest.entries.refundInvoice.idempotency, "required");
    assert.deepEqual(manifest.entries.refundInvoice.operations, [
      "acme-billing:createRefund",
      "acme-billing:getInvoice",
    ]);
    assert.equal(manifest.entries.summarizeOpenInvoices.idempotency, "off");
    assert.deepEqual(manifest.entries.summarizeOpenInvoices.operations, ["acme-billing:listInvoices"]);
    assert.equal(manifest.entries.refundInvoice.inputSchema.type, "object");
    assert.equal(manifest.entries.refundInvoice.outputSchema.type, "object");

    const runtimeApp = sandbox.FusedCapabilityApp as {
      invoke(entryName: string, inputJson: string): Promise<string>;
      entryNames: readonly string[];
    };
    assert.deepEqual([...runtimeApp.entryNames], ["refundInvoice", "summarizeOpenInvoices"]);

    // Execute refundInvoice happy path and verify exact catalog_call bridge requests.
    const refundOut = JSON.parse(
      await runtimeApp.invoke("refundInvoice", JSON.stringify({ invoiceId: "inv_1", reason: "duplicate" })),
    );
    assert.deepEqual(refundOut, {
      invoiceId: "inv_1",
      customerEmail: "ada@example.com",
      refundId: "ref_900",
      status: "succeeded",
    });
    assert.deepEqual(hostCalls, [
      { kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "inv_1" } },
      {
        kind: "catalog_call",
        operation: "acme-billing:createRefund",
        input: { invoiceId: "inv_1", body: { reason: "duplicate", amountCents: 4500 } },
      },
    ]);

    // Execute void-invoice guard path and confirm createRefund is never invoked.
    const callCountBeforeVoid = hostCalls.length;
    await assert.rejects(
      runtimeApp.invoke("refundInvoice", JSON.stringify({ invoiceId: "inv_void", reason: "duplicate" })),
      /void and cannot be refunded/,
    );
    assert.equal(hostCalls.length, callCountBeforeVoid + 1);

    // Execute summarizeOpenInvoices and verify aggregated output.
    const summaryOut = JSON.parse(await runtimeApp.invoke("summarizeOpenInvoices", JSON.stringify({})));
    assert.deepEqual(summaryOut, {
      count: 2,
      totalAmountCents: 5000,
      invoiceIds: ["inv_10", "inv_11"],
    });

    // Invalid input fails Zod validation before issuing any host call.
    const callCountBeforeInvalid = hostCalls.length;
    await assert.rejects(
      runtimeApp.invoke("refundInvoice", JSON.stringify({ invoiceId: 123 })),
      /invalid_type/,
    );
    assert.equal(hostCalls.length, callCountBeforeInvalid);

    // Invalid output from a provider response fails Zod output validation before leaving the worker.
    await assert.rejects(
      runtimeApp.invoke("refundInvoice", JSON.stringify({ invoiceId: "inv_bad_output", reason: "test" })),
      /invalid_type/,
    );
    // Prototype and unknown entry names must fail closed on invoke().
    await assert.rejects(runtimeApp.invoke("constructor", "{}"), /Unknown Fused capability entry/);
  });
});

// Verify `@fused/runtime` FusedCatalog module augmentation typechecks billing-ops strictly and catches bad calls.
test("capability typecheck integrates declare module '@fused/runtime' FusedCatalog declarations", async () => {
  await withTempDir("fused-cap-catalog-", async (dir) => {
    const catalogFile = path.join(dir, "index.d.ts");
    const validApp = path.join(dir, "billing-ops.ts");
    const badOpApp = path.join(dir, "bad-op.ts");
    const badInputApp = path.join(dir, "bad-input.ts");
    fs.writeFileSync(catalogFile, BILLING_CATALOG_DTS);
    fs.writeFileSync(validApp, BILLING_OPS_SOURCE);
    fs.writeFileSync(badOpApp, wrapSingleEntry(`await fused.call("acme-billing:nonExistent", {});`));
    fs.writeFileSync(badInputApp, wrapSingleEntry(`await fused.call("acme-billing:getInvoice", { invoiceId: 42 });`));

    validateCapabilityTypecheck(validApp, [catalogFile]);
    assert.throws(() => validateCapabilityTypecheck(badOpApp, [catalogFile]), /TypeScript validation failed/);
    assert.throws(() => validateCapabilityTypecheck(badInputApp, [catalogFile]), /TypeScript validation failed/);

    // Verify a 1-entry catalog with required input reports an invalid operation diagnostic (not TS2554 arity mismatch)
    // when calling an unsynced 1-arg operation.
    const singleEntryCatalog = path.join(dir, "single.d.ts");
    const unsyncedSingleArgApp = path.join(dir, "unsynced-single-arg.ts");
    fs.writeFileSync(
      singleEntryCatalog,
      `export {};
declare module "@fused/unified-app" {
  export interface FusedCatalog {
    readonly "@local/stripe:DeleteCustomersCustomerSourcesId": {
      input: { customer: string; expand?: string[]; id: string };
      output: unknown;
    };
  }
}
`,
    );
    fs.writeFileSync(unsyncedSingleArgApp, wrapSingleEntry(`await fused.call("@local/stripe:GetWebhookEndpoints");`));
    assert.throws(
      () => validateCapabilityTypecheck(unsyncedSingleArgApp, [singleEntryCatalog]),
      /is not assignable to parameter of type '"@local\/stripe:DeleteCustomersCustomerSourcesId"'/,
    );
  });
});

// Verify identical capability app source compiles to the exact same SHA-256 digest across distinct directories.
test("capability bundles produce deterministic SHA-256 digests without leaking host paths", async () => {
  await withTempDir("fused-cap-det-", async (dir) => {
    const dirA = path.join(dir, "workspace-alpha");
    const dirB = path.join(dir, "workspace-beta");
    fs.mkdirSync(dirA);
    fs.mkdirSync(dirB);
    const fileA = path.join(dirA, "billing-ops.ts");
    const fileB = path.join(dirB, "renamed-capability.ts");
    fs.writeFileSync(fileA, BILLING_OPS_SOURCE);
    fs.writeFileSync(fileB, BILLING_OPS_SOURCE);

    const bundleA = await buildCapabilityBundle({ entryFile: fileA });
    const bundleB = await buildCapabilityBundle({ entryFile: fileB });
    assert.equal(bundleA.bundleDigest, bundleB.bundleDigest);

    const encoded = bundleA.code.match(/sourceMappingURL=data:application\/json;base64,([^\s]+)/)?.[1];
    assert.ok(encoded);
    const map = JSON.parse(Buffer.from(encoded, "base64").toString("utf8")) as {
      sources: string[];
      sourcesContent?: unknown;
    };
    assert.ok(map.sources.includes("capability-app.ts"));
    assert.equal(map.sourcesContent, undefined);
    assert.ok(!JSON.stringify(map).includes(dir));
  });
});

// Verify the CLI compiles Capability Apps via --entry and --config without executing authored code in Node.
test("CLI compiles capability apps via --entry and --config without evaluating source in Node", async () => {
  await withTempDir("fused-cap-cli-", (dir) => {
    const entryFile = path.join(dir, "billing-ops.ts");
    const specFile = path.join(dir, "capability-spec.json");
    const outDirect = path.join(dir, "direct.bundle.js");
    const outConfig = path.join(dir, "config.bundle.js");
    const manifestFile = path.join(dir, "manifest.json");
    const cliScript = path.resolve(__dirname, "../src/cli.js");

    // Prepend a top-level throw to prove CLI compilation never executes authored code in Node.
    fs.writeFileSync(entryFile, `throw new Error("never execute in Node");\n${BILLING_OPS_SOURCE}`);
    fs.writeFileSync(specFile, JSON.stringify({ kind: "capability_app", entryFile: "./billing-ops.ts" }));

    execFileSync(process.execPath, [cliScript, "--entry", entryFile, "--out", outDirect, "--bundle-only", "true"]);
    execFileSync(process.execPath, [cliScript, "--config", specFile, "--out", outConfig, "--bundle-only", "true"]);

    const directCode = fs.readFileSync(outDirect, "utf8");
    const configCode = fs.readFileSync(outConfig, "utf8");
    assert.equal(directCode, configCode);
    assert.ok(directCode.includes("FusedCapabilityApp"));
    const recordedDigest = JSON.parse(fs.readFileSync(outDirect + ".digest.json", "utf8")).bundle_digest;
    assert.equal(recordedDigest, "sha256:" + createHash("sha256").update(directCode, "utf8").digest("hex"));

    // Legacy client/bindings flags are retired and must fail closed with CLI usage errors.
    assert.throws(
      () => execFileSync(process.execPath, [cliScript, "--entry", entryFile, "--out", outDirect, "--bundle-only", "true", "--bindings", path.join(dir, "ops.d.ts")], { stdio: "pipe" }),
      /Usage: fused-unified-app-build/,
    );
    // Missing inspector binary must fail closed rather than falling back to Node evaluation.
    assert.throws(
      () => execFileSync(process.execPath, [cliScript, "--entry", entryFile, "--out", outDirect, "--manifest", manifestFile, "--inspector", path.join(dir, "missing-inspector")], { stdio: "pipe" }),
      /Confined manifest inspection failed/,
    );
    assert.equal(fs.existsSync(manifestFile), false);
  });
});

  // Verify compiling the actual e2e/fixtures/billing-ops.ts file when checked out beside engine-release.
test("real e2e fixture billing-ops.ts compiles cleanly", async () => {
  const fixtureApp = path.resolve(__dirname, "../../../../../e2e/fixtures/billing-ops.ts");
  // Skip gracefully if the sibling e2e fixture folder is not checked out beside engine-release.
  if (!fs.existsSync(fixtureApp)) {
    return;
  }
  const bundle = await buildCapabilityBundle({ entryFile: fixtureApp });
  assert.equal(bundle.analysis.name, "billing-ops");
  assert.equal(bundle.analysis.version, "1.0.0");
  assert.deepEqual(bundle.analysis.entries.refundInvoice.operations, [
    "acme-billing:createRefund",
    "acme-billing:getInvoice",
  ]);
  assert.deepEqual(bundle.analysis.entries.summarizeOpenInvoices.operations, [
    "acme-billing:listInvoices",
  ]);
});

// Verify B1: strict value-import allowlist, namespace usage enforcement, public facade confinement, and detection.
test("B1: enforces strict @fused/unified-app allowlist, namespace restriction, and public facade", async () => {
  // Reject non-allowlisted runtime exports including internal bridge helpers.
  const disallowedImports = [
    "createCapabilityClient",
    "assertCapabilityApp",
    "invokeCapabilityEntry",
    "toCapabilityManifest",
    "runCapabilityEntry",
    "buildUnifiedApp",
    "fused",
    "snapshot",
  ];
  for (const name of disallowedImports) {
    assertAstRejects(
      `import * as z from "zod/mini";\nimport { app, useFunction, ${name} } from "@fused/unified-app";\nexport default app("a", { version: "1.0.0" }, () => ({ f: useFunction({ input: z.object({}), output: z.object({}), execute: () => { void ${name}; return {}; } }) }));`,
      "forbidden_api",
    );
  }

  // Namespace imports work strictly for `<ns>.app(...)` and `<ns>.useFunction(...)` and are detected statically.
  const validNamespaceSource = `import * as z from "zod/mini";
import * as u from "@fused/unified-app";
export default u.app("ns-ops", { version: "1.0.0" }, () => ({
  check: u.useFunction({
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    async execute(_input, { fused }) {
      await fused.call("acme-billing:listInvoices", {});
      return { ok: true };
    },
  }),
}));`;
  assert.equal(isCapabilityAppSourceText(validNamespaceSource), true);
  assert.equal(isCapabilityAppSourceText(`import type { app } from "@fused/unified-app"; export default {};`), false);
  assert.equal(isCapabilityAppSourceText(`import { type app } from "@fused/unified-app"; export default {};`), false);
  const nsAnalysis = analyzeCapabilityAppSource(validNamespaceSource, "billing-ops.ts");
  assert.deepEqual(nsAnalysis.entries.check.operations, ["acme-billing:listInvoices"]);

  // Namespace escape attempts (`u.createCapabilityClient`, `u["app"]`, aliasing `u`) must fail closed.
  const badNsCases = [
    `import * as z from "zod/mini"; import * as u from "@fused/unified-app"; const leak = u; void leak; export default u.app("a", { version: "1.0.0" }, () => ({ f: u.useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) }) }));`,
    `import * as z from "zod/mini"; import * as u from "@fused/unified-app"; const c = (u as any).createCapabilityClient(); void c; export default u.app("a", { version: "1.0.0" }, () => ({ f: u.useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) }) }));`,
    `import * as z from "zod/mini"; import * as u from "@fused/unified-app"; const fn = u.app; export default fn("a", { version: "1.0.0" }, () => ({ f: u.useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) }) }));`,
  ];
  for (const snippet of badNsCases) {
    assertAstRejects(snippet, "forbidden_api");
  }

  // Defense-in-depth: public facade aliased for `@fused/unified-app` does not even export internal helpers to TypeScript.
  await withTempDir("fused-cap-facade-", (dir) => {
    const file = path.join(dir, "bad-facade.ts");
    fs.writeFileSync(file, `import { createCapabilityClient } from "@fused/unified-app";\nexport default createCapabilityClient;`);
    assert.throws(() => validateCapabilityTypecheck(file), /has no exported member 'createCapabilityClient'/);
  });
});

// Verify B2: strict parent-position allowlist, destructuring bans, no .bind, and parameter default walking.
test("B2: enforces strict parent-position allowlist, destructuring rules, and parameter default tracing", () => {
  // Every parent expression outside the explicit allowlist fails closed as an escape.
  const escapeBodies: Array<[string, string]> = [
    [`let x: any; x ??= fused;`, "unsafe_client_escape"],
    [`let x: any; x ||= fused;`, "unsafe_client_escape"],
    [`let x: any; x &&= fused;`, "unsafe_client_escape"],
    [`await fused;`, "unsafe_client_escape"],
    [`throw fused;`, "unsafe_client_escape"],
    [`function* gen() { yield fused; } void gen;`, "unsafe_client_escape"],
    [`new (fused as any)();`, "unsafe_client_escape"],
    [`const leak = () => fused; void leak;`, "unsafe_client_escape"],
    [`const { call } = fused; (call as any)\`acme-billing:getInvoice\`;`, "unsafe_client_escape"],
    [`const { a = fused } = {} as any; void a;`, "unsafe_client_escape"],
    [`const inner = (x = fused) => x; void inner;`, "unsafe_client_escape"],
    [`const bound = fused.call.bind(fused); void bound;`, "forbidden_client_member"],
    [`const { name } = fused.call; void name;`, "unsafe_client_binding"],
    [`const { ["call"]: c } = fused; await c("acme-billing:getInvoice", {});`, "unsafe_client_binding"],
    [`const { toString: s } = fused; void s;`, "unsafe_client_binding"],
    [`const { call: c = (() => {}) as any } = fused; void c;`, "unsafe_client_binding"],
    [`const { ...rest } = fused; void rest;`, "unsafe_client_binding"],
  ];
  for (const [body, code] of escapeBodies) {
    assertAstRejects(wrapSingleEntry(body), code);
  }

  // Context destructuring with defaults, rest, or unexpected keys fails closed.
  const badExecuteHeaders: Array<[string, string]> = [
    [`async execute(_input, { fused = null as any }) { return { ok: true }; }`, "unsafe_client_binding"],
    [`async execute(_input, { ...rest }) { void rest; return { ok: true }; }`, "unsafe_client_binding"],
    [`async execute(_input, { other }: any) { void other; return { ok: true }; }`, "unsafe_client_binding"],
    [`async execute(_input, ctx = {} as any) { void ctx; return { ok: true }; }`, "unsafe_client_binding"],
    [`async execute(_input, { fused }, extra = fused.call("acme-billing:hidden", {})) { void extra; return { ok: true }; }`, "invalid_execute"],
  ];
  for (const [header, code] of badExecuteHeaders) {
    assertAstRejects(
      `import * as z from "zod/mini";\nimport { app, useFunction } from "@fused/unified-app";\nexport default app("p-ops", { version: "1.0.0" }, () => ({ run: useFunction({ input: z.object({}), output: z.object({ ok: z.boolean() }), ${header} }) }));`,
      code,
    );
  }

  // Parameter and nested binding defaults inside reachable helpers are traced left-to-right.
  const helperDefaultSource = `import * as z from "zod/mini";
import { app, useFunction, type FusedFunctionClient } from "@fused/unified-app";
async function helperWithDefaults(
  client: FusedFunctionClient,
  first = client.call("acme-billing:paramDefault", {}),
  { nested = client.call("acme-billing:nestedDefault", {}) }: any = {},
) {
  await first;
  await nested;
}
export default app("def-ops", { version: "1.0.0" }, () => ({
  run: useFunction({
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    async execute(_input, { fused }) {
      await helperWithDefaults(fused);
      return { ok: true };
    },
  }),
}));`;
  const traced = analyzeCapabilityAppSource(helperDefaultSource, "billing-ops.ts");
  assert.deepEqual(traced.entries.run.operations, [
    "acme-billing:nestedDefault",
    "acme-billing:paramDefault",
  ]);

  // Dynamic operations hidden inside a helper parameter default still fail closed.
  assertAstRejects(
    wrapSingleEntry(
      `await helper(fused, input.action);`,
      `async function helper(c: any, op: string, x = c.call(op, {})) { return x; }`,
    ),
    "dynamic_operation",
  );
});

// Verify B3: AST-vs-runtime immutability, anti-shadowing, inline return requirement, and block-level tombstones.
test("B3: blocks immutable binding writes, import shadowing, indirect setup returns, and shadowed helper calls", () => {
  // Reject reassigning FunctionDeclarations, imported Fused bindings, or exported entry bindings.
  const mutationCases = [
    wrapSingleEntry(`helper = (() => {}) as any;`, `function helper() {}`),
    wrapSingleEntry(`helper ??= (() => {}) as any;`, `function helper() {}`),
    wrapSingleEntry(`[helper] = [(() => {}) as any];`, `function helper() {}`),
    wrapSingleEntry(`({ helper } = { helper: (() => {}) as any });`, `function helper() {}`),
    wrapSingleEntry(`for (helper of [() => {}]) {}`, `function helper() {}`),
    wrapSingleEntry(`(helper as any)++;`, `function helper() {}`),
    `import * as z from "zod/mini"; import { app, useFunction } from "@fused/unified-app"; (app as any) = () => {}; export default app("a", { version: "1.0.0" }, () => ({ f: useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) }) }));`,
  ];
  for (const snippet of mutationCases) {
    assertAstRejects(snippet, "forbidden_mutation");
  }

  // Reject shadowing imported `app`, `useFunction`, or namespace identifiers in any inner scope.
  const shadowCases = [
    wrapSingleEntry(`const app = 1; void app;`),
    wrapSingleEntry(`const useFunction = 1; void useFunction;`),
    wrapSingleEntry(`function inner(app: unknown) { void app; } void inner;`),
    wrapSingleEntry(`try {} catch (useFunction) { void useFunction; }`),
  ];
  for (const snippet of shadowCases) {
    assertAstRejects(snippet, "forbidden_shadowing");
  }

  // Reject `const entries = { ... }; return entries;` indirection in `app()` setup.
  assertAstRejects(
    `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
export default app("ind-ops", { version: "1.0.0" }, () => {
  const run = useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) });
  const entries = { run };
  return entries;
});`,
    "invalid_app_return",
  );

  // Inner `let`, `var`, `catch`, `for`, and `case` tombstones must block outer helper resolution so `fused` cannot escape.
  const tombstoneCases = [
    wrapSingleEntry(`{ let helper: any = () => {}; helper(fused); }`, `async function helper(f: any) { return f.call("acme-billing:safe", {}); }`),
    wrapSingleEntry(`if (false) { var helper: any = () => {}; } helper(fused);`, `async function helper(f: any) { return f.call("acme-billing:safe", {}); }`),
    wrapSingleEntry(`try { throw new Error("x"); } catch (helper) { (helper as any)(fused); }`, `async function helper(f: any) { return f.call("acme-billing:safe", {}); }`),
    wrapSingleEntry(`for (const helper of [(() => {}) as any]) { helper(fused); }`, `async function helper(f: any) { return f.call("acme-billing:safe", {}); }`),
    wrapSingleEntry(`switch (input.action) { case "a": { const helper: any = () => {}; helper(fused); break; } }`, `async function helper(f: any) { return f.call("acme-billing:safe", {}); }`),
  ];
  for (const snippet of tombstoneCases) {
    assertAstRejects(snippet, "unsafe_client_escape");
  }
});

// Verify B4 & MINOR 1: global objects, Reflect/Proxy, `with`, constructor/proto members, ExportSpecifier, duplicate keys, syntax errors.
test("B4 and MINOR 1: rejects globals, metaprogramming, with, prototype/constructor access, export leaks, and duplicate keys", () => {
  const forbiddenCases: Array<[string, string]> = [
    [wrapSingleEntry(`void globalThis;`), "forbidden_api"],
    [wrapSingleEntry(`void window;`), "forbidden_api"],
    [wrapSingleEntry(`void self;`), "forbidden_api"],
    [wrapSingleEntry(`void global;`), "forbidden_api"],
    [wrapSingleEntry(`void Reflect;`), "forbidden_api"],
    [wrapSingleEntry(`void Proxy;`), "forbidden_api"],
    [wrapSingleEntry(`with ({}) {}`), "forbidden_syntax"],
    [wrapSingleEntry(`const c = ({}).constructor; void c;`), "forbidden_api"],
    [wrapSingleEntry(`const c = ({})["constructor"]; void c;`), "forbidden_api"],
    [wrapSingleEntry(`const p = ({} as any).__proto__; void p;`), "forbidden_api"],
    [wrapSingleEntry(`const p = ({} as any)["__proto__"]; void p;`), "forbidden_api"],
    [wrapSingleEntry(`const p = (Object as any).prototype; void p;`), "forbidden_api"],
    [`${BILLING_OPS_SOURCE}\nexport { fetch };`, "forbidden_api"],
    [`${BILLING_OPS_SOURCE}\nexport { __fusedHost as leaked };`, "forbidden_api"],
    [
      `import * as z from "zod/mini"; import { app, useFunction } from "@fused/unified-app";
export default app("dup-ops", { version: "1.0.0", version: "2.0.0" }, () => ({
  run: useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) }),
}));`,
      "duplicate_option",
    ],
    [
      `import * as z from "zod/mini"; import { app, useFunction } from "@fused/unified-app";
export default app("dup-ops", { version: "1.0.0" }, () => ({
  run: useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}), execute: () => ({}) }),
}));`,
      "duplicate_option",
    ],
    [`import { app } from "@fused/unified-app"; export default app(`, "syntax_error"],
  ];
  for (const [snippet, code] of forbiddenCases) {
    assertAstRejects(snippet, code);
  }
});

// Verify M1: tamper-resistant WeakMap internals, single-pass JSON descriptor checks (no getter TOCTOU or toJSON), safe then check.
test("M1: blocks getter TOCTOU, non-enumerable toJSON, throwing setup.then getters, and primordial tampering", async () => {
  // A setup return with a throwing `then` getter fails closed without executing the getter side effect.
  let getterRan = false;
  const evilThenable = {};
  Object.defineProperty(evilThenable, "then", {
    // Throw if evaluated so we prove registration checks the descriptor rather than invoking `raw.then`.
    get() {
      getterRan = true;
      throw new Error("getter must not run");
    },
  });
  assert.throws(() => app("safe-ops", { version: "1.0.0" }, () => evilThenable as never), /synchronous/);
  assert.equal(getterRan, false);

  // Single-pass JSON validation rejects getters and non-enumerable `toJSON` on both call inputs and arrays.
  setCapabilityTestHost({
    // Should never be reached when JSON descriptor validation rejects unsafe inputs.
    async fetch() {
      return JSON.stringify({});
    },
  });
  try {
    const client = createCapabilityClient();
    const withGetter = {};
    Object.defineProperty(withGetter, "x", {
      enumerable: true,
      // Accessor property must be rejected before serialization to prevent TOCTOU.
      get() {
        return "mutating";
      },
    });
    await assert.rejects(client.call("acme-billing:getInvoice", withGetter), /getter or setter/);

    const withHiddenToJson: Record<string, unknown> = { invoiceId: "inv_1" };
    Object.defineProperty(withHiddenToJson, "toJSON", {
      enumerable: false,
      // Even non-enumerable `toJSON` can hijack JSON.stringify and must be rejected.
      value: () => ({ invoiceId: "hijacked" }),
    });
    await assert.rejects(client.call("acme-billing:getInvoice", withHiddenToJson), /cannot define toJSON/);

    const arrWithToJson: unknown[] = ["a"];
    Object.defineProperty(arrWithToJson, "toJSON", {
      enumerable: false,
      // Arrays with non-enumerable `toJSON` must also fail closed.
      value: () => ["hijacked"],
    });
    await assert.rejects(client.call("acme-billing:getInvoice", { items: arrWithToJson }), /cannot define toJSON/);
  } finally {
    setCapabilityTestHost(undefined);
  }

  // Captured primordials keep WeakMap-backed registration verification intact even if WeakMap.prototype.get or Object.freeze are tampered with.
  const capabilityApp = app("tamper-ops", { version: "1.0.0" }, () => ({
    ping: useFunction({
      input: zm.object({ ok: zm.boolean() }),
      output: zm.object({ ok: zm.boolean() }),
      // Echo validated input back to confirm WeakMap-backed dispatch works under primordial tampering.
      execute: ({ ok }) => ({ ok }),
    }),
  }));
  const origWeakMapGet = WeakMap.prototype.get;
  const origObjectFreeze = Object.freeze;
  try {
    WeakMap.prototype.get = () => {
      throw new Error("tampered WeakMap.prototype.get");
    };
    Object.freeze = ((value: unknown) => value) as typeof Object.freeze;
    // Our captured WeakMap accessor verifies the registered app without invoking tampered globals.
    const verified = assertCapabilityApp(capabilityApp, "tamper-ops", "1.0.0", { ping: [] });
    assert.equal(verified, capabilityApp);
  } finally {
    WeakMap.prototype.get = origWeakMapGet;
    Object.freeze = origObjectFreeze;
  }
});

// Verify M2: strict manifest validation, CLI config fail-closed rules, and catalog `.d.ts` typecheck confinement.
test("M2: enforces fail-closed manifest, CLI capability config, and catalog declaration confinement", async () => {
  const validEntry = {
    idempotency: "on",
    inputSchema: { type: "object" },
    outputSchema: { type: "object" },
    operations: [],
  };
  const baseManifest = {
    schemaVersion: 1,
    kind: "capability_app",
    app: { name: "billing-ops", version: "1.0.0" },
    entries: { ping: validEntry },
  };
  // Omitted idempotency in a serialized manifest must fail closed instead of silently defaulting to "on".
  assert.throws(
    () => parseCapabilityManifest({ ...baseManifest, entries: { ping: { inputSchema: { type: "object" }, outputSchema: { type: "object" }, operations: [] } } }),
    /Invalid idempotency mode/,
  );
  // Symbol keys on `raw.entries` must be rejected.
  const entriesWithSymbol: Record<string | symbol, unknown> = { ping: validEntry, [Symbol("hidden")]: validEntry };
  assert.throws(() => parseCapabilityManifest({ ...baseManifest, entries: entriesWithSymbol }), /symbol keys/);
  // Non-JSON values (functions/toJSON) inside inputSchema must be rejected.
  assert.throws(
    () => parseCapabilityManifest({ ...baseManifest, entries: { ping: { ...validEntry, inputSchema: { type: "object", bad: () => {} } } } }),
    /JSON-serializable/,
  );

  await withTempDir("fused-cap-m2-", (dir) => {
    const cliScript = path.resolve(__dirname, "../src/cli.js");
    const entryFile = path.join(dir, "billing-ops.ts");
    const outFile = path.join(dir, "bundle.js");
    fs.writeFileSync(entryFile, BILLING_OPS_SOURCE);

    // Reject non-object `--config`, non-array `catalogTypeFiles`, and retired fields in capability config.
    const badConfigs = [
      ["null", /Build spec must be a JSON object/],
      ["[]", /Build spec must be a JSON object/],
      [JSON.stringify({ kind: "capability_app", entryFile: "./billing-ops.ts", catalogTypeFiles: "index.d.ts" }), /must be an array/],
      [JSON.stringify({ kind: "capability_app", entryFile: "./billing-ops.ts", bucket: "prod" }), /does not allow option "bucket"/],
      [JSON.stringify({ kind: "capability_app", entryFile: "./billing-ops.ts", selectedOperations: [] }), /does not allow option "selectedOperations"/],
    ] as const;
    for (const [jsonText, expected] of badConfigs) {
      const specFile = path.join(dir, "bad-spec.json");
      fs.writeFileSync(specFile, jsonText);
      assert.throws(
        () => execFileSync(process.execPath, [cliScript, "--config", specFile, "--out", outFile, "--bundle-only", "true"], { stdio: "pipe" }),
        expected,
      );
    }

    // `validateCapabilityTypecheck` rejects directives directly, rejects directory `.d.ts`, and confines catalog imports.
    const directiveFile = path.join(dir, "with-ref.ts");
    fs.writeFileSync(directiveFile, `/// <reference types="node" />\n${BILLING_OPS_SOURCE}`);
    assert.throws(() => validateCapabilityTypecheck(directiveFile), /reference directives/);

    const fakeDirDts = path.join(dir, "dir-not-file.d.ts");
    fs.mkdirSync(fakeDirDts);
    assert.throws(() => validateCapabilityTypecheck(entryFile, [fakeDirDts]), /Invalid capability catalog declaration/);

    const catDir = path.join(dir, "catalog");
    fs.mkdirSync(catDir);
    const outsideDts = path.join(dir, "outside.d.ts");
    fs.writeFileSync(outsideDts, `export interface Secret {}`);
    const escapingCat = path.join(catDir, "escape.d.ts");
    fs.writeFileSync(escapingCat, `import type { Secret } from "../outside";\nexport type X = Secret;`);
    assert.throws(() => validateCapabilityTypecheck(entryFile, [escapingCat]), /Catalog declaration cannot import/);

    const nodeImportCat = path.join(catDir, "node-import.d.ts");
    fs.writeFileSync(nodeImportCat, `import type fs from "node:fs";\nexport type X = typeof fs;`);
    assert.throws(() => validateCapabilityTypecheck(entryFile, [nodeImportCat]), /Catalog declaration cannot import/);
  });
});

// Verify N-B1: forward-referenced closures over later `const` aliases and `switch` fallthrough share block bindings.
test("N-B1: tracks forward-referenced const aliases in closures and shared switch case blocks", () => {
  // Earlier arrow/function closures must infer operations on later chained `const` aliases.
  const forwardLiteralSource = wrapSingleEntry(`
    function hoistedFn() { return alias2.call("acme-billing:hoistedForward", {}); }
    const arrowFn = () => alias2.call("acme-billing:arrowForward", {});
    const alias1 = fused;
    const alias2 = alias1;
    await hoistedFn();
    await arrowFn();
  `);
  const forwardAnalysis = analyzeCapabilityAppSource(forwardLiteralSource, "billing-ops.ts");
  assert.deepEqual(forwardAnalysis.entries.run.operations, [
    "acme-billing:arrowForward",
    "acme-billing:hoistedForward",
  ]);

  // Dynamic operations via forward-referenced `const` aliases must fail closed.
  assertAstRejects(
    wrapSingleEntry(`
      const sneaky = () => alias.call(input.action, {});
      const alias = fused;
      await sneaky();
    `),
    "dynamic_operation",
  );

  // Switch fallthrough shares one lexical block across all clauses for both literals and dynamic rejection.
  const switchLiteralSource = wrapSingleEntry(`
    switch (input.action) {
      case "a":
        const alias = fused;
      case "b":
        await alias.call("acme-billing:switchFallthrough", {});
        break;
    }
  `);
  const switchAnalysis = analyzeCapabilityAppSource(switchLiteralSource, "billing-ops.ts");
  assert.deepEqual(switchAnalysis.entries.run.operations, ["acme-billing:switchFallthrough"]);

  assertAstRejects(
    wrapSingleEntry(`
      switch (input.action) {
        case "a":
          const alias = fused;
        case "b":
          await alias.call(input.action, {});
          break;
      }
    `),
    "dynamic_operation",
  );

  assertAstRejects(
    wrapSingleEntry(
      `switch (input.action) {
        case "a":
          const helper: any = () => {};
        case "b":
          helper(fused);
          break;
      }`,
      `async function helper(f: any) { return f.call("acme-billing:safe", {}); }`,
    ),
    "unsafe_client_escape",
  );
});

// Verify N-B2: GetAccessor, SetAccessor, Constructor, and ClassStaticBlock obey function and hoisting boundaries.
test("N-B2: enforces accessor, constructor, and class static block boundaries", () => {
  // Literal calls inside object getters and class static blocks are inferred cleanly.
  const accessorSource = wrapSingleEntry(`
    const obj = { get fetchInvoice() { return fused.call("acme-billing:fromGetter", {}); } };
    class Runner {
      static { void fused.call("acme-billing:fromStaticBlock", {}); }
      constructor() { void fused.call("acme-billing:fromCtor", {}); }
    }
    void obj.fetchInvoice;
    new Runner();
  `);
  const analysis = analyzeCapabilityAppSource(accessorSource, "billing-ops.ts");
  assert.deepEqual(analysis.entries.run.operations, [
    "acme-billing:fromCtor",
    "acme-billing:fromGetter",
    "acme-billing:fromStaticBlock",
  ]);

  // Dynamic operations inside getter, setter, constructor default, and static block all fail closed.
  assertAstRejects(wrapSingleEntry(`const o = { get x() { return fused.call(input.action, {}); } }; void o.x;`), "dynamic_operation");
  assertAstRejects(wrapSingleEntry(`const o = { set x(v: string) { void fused.call(v, {}); } }; o.x = input.action;`), "dynamic_operation");
  assertAstRejects(wrapSingleEntry(`class C { constructor(op = fused.call(input.action, {})) { void op; } } new C();`), "dynamic_operation");
  assertAstRejects(wrapSingleEntry(`class C { static { void fused.call(input.action, {}); } } void C;`), "dynamic_operation");

  // `var` declared inside a getter or class static block does NOT hoist out to tombstone an enclosing helper.
  const staticVarIsolation = wrapSingleEntry(
    `class C { static { var helper = 1; void helper; } get g() { var helper = 2; return helper; } }
     void C;
     await helper(fused);`,
    `async function helper(f: any) { return f.call("acme-billing:outerHelper", {}); }`,
  );
  assert.deepEqual(analyzeCapabilityAppSource(staticVarIsolation, "billing-ops.ts").entries.run.operations, [
    "acme-billing:outerHelper",
  ]);
});

// Verify N-B3: hoisted `var` in module/setup scopes tombstones helpers/consts and `enum` cannot shadow imports or helpers.
test("N-B3: applies hoisted var tombstones in module/setup scopes and blocks enum shadowing", () => {
  // Nested `var helper` at module top level tombstones top-level `function helper`.
  assertAstRejects(
    wrapSingleEntry(
      `await helper(fused);`,
      `async function helper(f: any) { return f.call("acme-billing:safe", {}); }
       if (true) { var helper: any = () => {}; }`,
    ),
    "unsafe_client_escape",
  );

  // Nested `var helper` inside `setup()` tombstones setup-level `function helper`.
  assertAstRejects(
    `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
export default app("var-ops", { version: "1.0.0" }, () => {
  async function helper(f: any) { return f.call("acme-billing:safe", {}); }
  if (true) { var helper: any = () => {}; }
  const run = useFunction({
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    async execute(_input, { fused }) {
      await helper(fused);
      return { ok: true };
    },
  });
  return { run };
});`,
    "unsafe_client_escape",
  );

  // `enum` declarations cannot shadow imported Fused bindings and tombstone outer helpers.
  assertAstRejects(wrapSingleEntry(`enum app { A } void app;`), "forbidden_shadowing");
  assertAstRejects(wrapSingleEntry(`enum useFunction { A } void useFunction;`), "forbidden_shadowing");
  assertAstRejects(
    wrapSingleEntry(`enum helper { A } (helper as any)(fused);`, `async function helper(f: any) { return f.call("acme-billing:safe", {}); }`),
    "unsafe_client_escape",
  );
});

// Verify N-M1: root and transitive catalog `.d.ts` files cannot escape confinement via triple-slash reference directives.
test("N-M1: rejects triple-slash reference directives inside root and transitive catalog .d.ts files", async () => {
  await withTempDir("fused-cap-nm1-", (dir) => {
    const entryFile = path.join(dir, "billing-ops.ts");
    const catDir = path.join(dir, "catalog");
    fs.mkdirSync(catDir);
    fs.writeFileSync(entryFile, BILLING_OPS_SOURCE);
    fs.writeFileSync(path.join(dir, "secret.d.ts"), `export interface Leaked {}`);

    // Root catalog `.d.ts` with `/// <reference path=...>` must be rejected before TS resolves it.
    const rootRefDts = path.join(catDir, "root-ref.d.ts");
    fs.writeFileSync(rootRefDts, `/// <reference path="../secret.d.ts" />\nexport interface Ok {}`);
    assert.throws(() => validateCapabilityTypecheck(entryFile, [rootRefDts]), /reference directives/);

    // Root catalog `.d.ts` with `/// <reference types="node" />` must be rejected.
    const rootTypesDts = path.join(catDir, "root-types.d.ts");
    fs.writeFileSync(rootTypesDts, `/// <reference types="node" />\nexport interface Ok {}`);
    assert.throws(() => validateCapabilityTypecheck(entryFile, [rootTypesDts]), /reference directives/);

    // Transitive child `.d.ts` imported from a clean root catalog `.d.ts` must also be rejected.
    const childRefDts = path.join(catDir, "child.d.ts");
    const parentDts = path.join(catDir, "index.d.ts");
    fs.writeFileSync(childRefDts, `/// <reference path="../secret.d.ts" />\nexport interface Child {}`);
    fs.writeFileSync(parentDts, `import type { Child } from "./child";\nexport type Combined = Child;`);
    assert.throws(() => validateCapabilityTypecheck(entryFile, [parentDts]), /reference directives/);
  });
});

// Verify optional `ownerTeam` in `app(..., { version, ownerTeam? })` across AST, runtime, manifest, and bundle layers.
test("supports optional static ownerTeam while omitting it when absent and failing closed on invalid or dynamic values", async () => {
  // Helper builds minimal single-entry Capability App source with custom app() options text.
  function appSourceWithOptions(optionsLiteral: string): string {
    return `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
const dynamicTeam = "team-billing";
export default app("billing-ops", ${optionsLiteral}, () => {
  const ping = useFunction({
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    async execute(_input, { fused }) {
      await fused.call("acme-billing:getInvoice", { invoiceId: "inv_1" });
      return { ok: true };
    },
  });
  return { ping };
});`;
  }

  // Omitting ownerTeam leaves analyzed metadata and manifest.app without an ownerTeam property.
  const unownedAnalysis = analyzeCapabilityAppSource(appSourceWithOptions(`{ version: "1.0.0" }`), "billing-ops.ts");
  assert.equal("ownerTeam" in unownedAnalysis, false);
  const unownedRuntimeApp = app("billing-ops", { version: "1.0.0" }, () => ({
    ping: useFunction({
      input: zm.object({}),
      output: zm.object({ ok: zm.boolean() }),
      execute: () => ({ ok: true }),
    }),
  }));
  assert.equal("ownerTeam" in unownedRuntimeApp, false);
  const unownedManifest = toCapabilityManifest(unownedRuntimeApp, { ping: ["acme-billing:getInvoice"] });
  assert.equal("ownerTeam" in unownedManifest.app, false);
  assert.deepEqual(Object.keys(unownedManifest.app), ["name", "version"]);
  assert.equal("ownerTeam" in parseCapabilityManifest(unownedManifest).app, false);

  // Valid static ownerTeam literals propagate through AST, runtime, manifest, and bundle inspection.
  const ownedSource = appSourceWithOptions(`{ version: "1.0.0", ownerTeam: "team-billing" }`);
  const ownedAnalysis = analyzeCapabilityAppSource(ownedSource, "billing-ops.ts");
  assert.equal(ownedAnalysis.ownerTeam, "team-billing");

  const ownedRuntimeApp = app("billing-ops", { version: "1.0.0", ownerTeam: "team-billing" }, () => ({
    ping: useFunction({
      input: zm.object({}),
      output: zm.object({ ok: zm.boolean() }),
      execute: () => ({ ok: true }),
    }),
  }));
  assert.equal(ownedRuntimeApp.ownerTeam, "team-billing");
  const ownedManifest = toCapabilityManifest(ownedRuntimeApp, { ping: ["acme-billing:getInvoice"] });
  assert.equal(ownedManifest.app.ownerTeam, "team-billing");
  assert.equal(parseCapabilityManifest(ownedManifest).app.ownerTeam, "team-billing");

  // assertCapabilityApp enforces exact AST/runtime parity on ownerTeam.
  assert.doesNotThrow(() =>
    assertCapabilityApp(ownedRuntimeApp, "billing-ops", "1.0.0", { ping: ["acme-billing:getInvoice"] }, "team-billing"),
  );
  assert.throws(
    () => assertCapabilityApp(ownedRuntimeApp, "billing-ops", "1.0.0", { ping: ["acme-billing:getInvoice"] }, "team-other"),
    /does not match compiled AST metadata/,
  );
  assert.throws(
    () => assertCapabilityApp(ownedRuntimeApp, "billing-ops", "1.0.0", { ping: ["acme-billing:getInvoice"] }),
    /does not match compiled AST metadata/,
  );

  // Full compile + bundle + isolated manifest inspection roundtrip preserves ownerTeam.
  await withTempDir("fused-cap-owner-team-", async (dir) => {
    const entryFile = path.join(dir, "billing-ops.ts");
    fs.writeFileSync(entryFile, ownedSource);
    const bundle = await buildCapabilityBundle({ entryFile });
    assert.equal(bundle.analysis.ownerTeam, "team-billing");
    const inspected = await inspectCapabilityBundle(bundle.code, async (code) => {
      const sandbox: Record<string, unknown> = {};
      vm.runInNewContext(code, sandbox);
      return JSON.parse(JSON.stringify(sandbox.FusedExecutionManifest));
    });
    assert.equal(inspected.app.ownerTeam, "team-billing");
  });

  // Non-static ownerTeam expressions must fail closed in AST analysis.
  assertAstRejects(appSourceWithOptions(`{ version: "1.0.0", ownerTeam: dynamicTeam }`), "invalid_app_owner_team");
  assertAstRejects(appSourceWithOptions(`{ version: "1.0.0", ownerTeam: \`team-\${"billing"}\` }`), "invalid_app_owner_team");
  assertAstRejects(appSourceWithOptions(`{ version: "1.0.0", ownerTeam: undefined }`), "invalid_app_owner_team");
  assertAstRejects(appSourceWithOptions(`{ version: "1.0.0", ownerTeam: 123 as any }`), "invalid_app_owner_team");
  assertAstRejects(appSourceWithOptions(`{ version: "1.0.0", ownerTeam: "team-a", ownerTeam: "team-b" }`), "duplicate_option");

  // Malformed ownerTeam strings must fail closed across AST, runtime app(), and parseCapabilityManifest().
  const invalidOwnerTeams = [
    "",
    "   ",
    " team-billing",
    "team-billing ",
    "team billing",
    "Team-Billing",
    "-team-billing",
    ".team-billing",
    "team..billing",
    "team\nbilling",
    "a".repeat(129),
  ];
  for (const badTeam of invalidOwnerTeams) {
    assertAstRejects(
      appSourceWithOptions(`{ version: "1.0.0", ownerTeam: ${JSON.stringify(badTeam)} }`),
      "invalid_app_owner_team",
    );
    assert.throws(
      () =>
        app("billing-ops", { version: "1.0.0", ownerTeam: badTeam }, () => ({
          ping: useFunction({
            input: zm.object({}),
            output: zm.object({ ok: zm.boolean() }),
            execute: () => ({ ok: true }),
          }),
        })),
      /Invalid Fused app ownerTeam/,
    );
    assert.throws(
      () =>
        parseCapabilityManifest({
          ...unownedManifest,
          app: { name: "billing-ops", version: "1.0.0", ownerTeam: badTeam },
        }),
      /Invalid Fused app ownerTeam/,
    );
  }
});

// Verify usePii() unwraps cleanly through Zod and emits the internal PII mark envelope.
test("usePii() unwraps through Zod and records piiMarks in capability envelope", async () => {
  const piiApp = app("pii-ops", { version: "1.0.0" }, () => ({
    read: useFunction({
      input: z.object({}),
      output: z.object({ email: z.string() }),
      // Wrap the email field so invokeCapabilityEntry emits a single default mcpOnly mark.
      execute: () => ({ email: usePii("ada@example.com") }),
    }),
  }));
  const envelope = JSON.parse(await invokeCapabilityEntry(piiApp, "read", "{}"));
  assert.deepEqual(envelope, { __fused_capability_result__: 1, output: { email: "ada@example.com" }, piiMarks: [{ path: "$.email", mcpOnly: true }] });
});

// Verify plain and provider-scoped `@<provider>/<slug>[@version]:<op>` catalog targets across validator, AST, and manifest.
test("validateCatalogOperation and AST accept scoped @provider/slug targets and fail closed on malformed targets", () => {
  const maxScoped = `@${"a".repeat(63)}/${"b".repeat(63)}:run`;
  const validOps = [
    "stripe:GetWebhookEndpoints",
    "acme-billing:getInvoice",
    "acme-billing@1:getInvoice",
    "acme-billing@1.0.0:getInvoice",
    "@local/stripe:GetWebhookEndpoints",
    "@acme/billing@1:getInvoice",
    "@acme/billing@1.0.0:getInvoice",
    "@acme_1/billing.v2:run",
    "@a/b:op",
    maxScoped,
  ];
  for (const op of validOps) {
    assert.equal(validateCatalogOperation(op), op);
  }

  const invalidOps = [
    "acme--billing:getInvoice",
    "@local/stripe--2:GetWebhookEndpoints",
    "@local--1/stripe:GetWebhookEndpoints",
    "@local/a..b:GetWebhookEndpoints",
    "@local/..:GetWebhookEndpoints",
    "@local:GetWebhookEndpoints",
    "@/stripe:GetWebhookEndpoints",
    "@local/:GetWebhookEndpoints",
    "@a/b/c:GetWebhookEndpoints",
    "@local/stripe@:GetWebhookEndpoints",
    "stripe@:GetWebhookEndpoints",
    "@@local/stripe:GetWebhookEndpoints",
    "@loc@al/stripe:GetWebhookEndpoints",
    "@acme/billing@1@2:getInvoice",
    "@acme/billing@1.0:getInvoice",
    "@acme/billing@v1.0.0:getInvoice",
    "@acme/billing@01:getInvoice",
    `@acme/billing@${"9".repeat(65)}:getInvoice`,
    "@Local/stripe:GetWebhookEndpoints",
    "@local/Stripe:GetWebhookEndpoints",
    "@-local/stripe:GetWebhookEndpoints",
    "@local/-stripe:GetWebhookEndpoints",
    "@local/.stripe:GetWebhookEndpoints",
    "@local/stripe.:GetWebhookEndpoints",
    "@local/*:GetWebhookEndpoints",
    "@local/stripe:*",
    `@${"a".repeat(64)}/stripe:run`,
    `@local/${"b".repeat(64)}:run`,
    `@fused-2/github:${"a".repeat(310)}`,
  ];
  for (const op of invalidOps) {
    assert.throws(() => validateCatalogOperation(op), /Invalid Fused catalog/);
  }

  // Confirm static AST analysis and manifest round-trip preserve scoped `@provider/slug` operations cleanly.
  const scopedSource = wrapSingleEntry(
    `await fused.call("@local/stripe:GetWebhookEndpoints", {});\nawait fused.call("@acme/billing@1.0.0:getInvoice", { id: input.id });`,
  );
  const analysis = analyzeCapabilityAppSource(scopedSource, "scoped-ops.ts");
  assert.deepEqual(analysis.entries.run.operations, [
    "@acme/billing@1.0.0:getInvoice",
    "@local/stripe:GetWebhookEndpoints",
  ]);
  const scopedApp = app("scoped-ops", { version: "1.0.0" }, () => ({
    run: useFunction({
      input: zm.object({}),
      output: zm.object({ ok: zm.boolean() }),
      // Stub execution handler for manifest validation test.
      execute: () => ({ ok: true }),
    }),
  }));
  const manifest = toCapabilityManifest(scopedApp, {
    run: ["@local/stripe:GetWebhookEndpoints", "@acme/billing@1.0.0:getInvoice"],
  });
  const parsed = parseCapabilityManifest(manifest);
  assert.deepEqual(parsed.entries.run.operations, [
    "@acme/billing@1.0.0:getInvoice",
    "@local/stripe:GetWebhookEndpoints",
  ]);
  // Malformed scoped operations must still fail closed during AST analysis.
  assertAstRejects(wrapSingleEntry(`await fused.call("@a/b/c:op", {});`), "invalid_operation");
  assertAstRejects(wrapSingleEntry(`await fused.call("@local/stripe@:op", {});`), "invalid_operation");
});

// Verify slash-separated OpenAPI operationIds are accepted while path-traversal and malformed slash forms fail closed.
test("validateCatalogOperation and AST accept slash-separated operationIds and reject malformed slash forms", () => {
  const validSlashOps = [
    "@fused-2/github:repos/get",
    "@fused-2/github:pulls/create",
    "@fused-2/github:apps/list-installations-for-authenticated-user",
    "@fused-2/github:2fa/verify",
    "@fused-2/github@1.0.0:git/get-tree",
    "github:v1/repos/get",
    `@fused-2/github:repos/${"a".repeat(122)}`,
  ];
  for (const op of validSlashOps) {
    assert.equal(validateCatalogOperation(op), op);
  }

  const invalidSlashOps = [
    "@fused-2/github:../escape",
    "@fused-2/github:repos/../escape",
    "@fused-2/github:repos/..",
    "@fused-2/github:repos/./get",
    "@fused-2/github:repos/.",
    "@fused-2/github:repos//get",
    "@fused-2/github:/leading",
    "@fused-2/github:trailing/",
    "@fused-2/github:repos/a..b",
    "@fused-2/github:_leading",
    `@fused-2/github:repos/${"a".repeat(123)}`,
  ];
  for (const op of invalidSlashOps) {
    assert.throws(() => validateCatalogOperation(op), /Invalid Fused catalog operation key/);
  }

  // Confirm static AST analysis and manifest serialization accept slash-separated operationIds cleanly.
  const slashSource = wrapSingleEntry(
    `await fused.call("@fused-2/github:repos/get", { owner: "acme", repo: "app" });\nawait fused.call("@fused-2/github:apps/list-installations-for-authenticated-user", {});`,
  );
  const analysis = analyzeCapabilityAppSource(slashSource, "slash-ops.ts");
  assert.deepEqual(analysis.entries.run.operations, [
    "@fused-2/github:apps/list-installations-for-authenticated-user",
    "@fused-2/github:repos/get",
  ]);
  const slashApp = app("slash-ops", { version: "1.0.0" }, () => ({
    run: useFunction({
      input: zm.object({}),
      output: zm.object({ ok: zm.boolean() }),
      // Stub execution handler for slash operation manifest validation.
      execute: () => ({ ok: true }),
    }),
  }));
  const manifest = toCapabilityManifest(slashApp, {
    run: ["@fused-2/github:repos/get", "@fused-2/github:apps/list-installations-for-authenticated-user"],
  });
  const parsed = parseCapabilityManifest(manifest);
  assert.deepEqual(parsed.entries.run.operations, [
    "@fused-2/github:apps/list-installations-for-authenticated-user",
    "@fused-2/github:repos/get",
  ]);

  // Malformed slash and path-traversal operationIds must fail closed during AST analysis.
  assertAstRejects(wrapSingleEntry(`await fused.call("@fused-2/github:../escape", {});`), "invalid_operation");
  assertAstRejects(wrapSingleEntry(`await fused.call("@fused-2/github:repos//get", {});`), "invalid_operation");
  assertAstRejects(wrapSingleEntry(`await fused.call("@fused-2/github:/leading", {});`), "invalid_operation");
  assertAstRejects(wrapSingleEntry(`await fused.call("@fused-2/github:trailing/", {});`), "invalid_operation");
});

// Verify surface-qualified `/mcp` and `/a2a` operations (with optional inline `@<version>` pins and `@<provider>/` scopes)
// compile cleanly into the manifest's `operations` list while unknown surfaces and malformed targets fail closed.
test("validateCatalogOperation, AST, and CLI compile surface-qualified MCP and A2A operations and reject unknown surfaces", async () => {
  const validSurfaceOps = [
    "stripe/mcp:get_stripe_account_info",
    "stripe/mcp@1:get_stripe_account_info",
    "stripe/mcp@1.0.0:get_stripe_account_info",
    "@local/stripe/mcp:get_stripe_account_info",
    "@local/stripe/mcp@1:get_stripe_account_info",
    "@local/stripe/mcp@1.0.0:get_stripe_account_info",
    "dispute-agent/a2a:sendMessage",
    "dispute-agent/a2a@1.0.0:getTask",
    "@org/dispute-agent/a2a:cancelTask",
    "@org/dispute-agent/a2a@2:sendMessage",
  ];
  for (const op of validSurfaceOps) {
    assert.equal(validateCatalogOperation(op), op);
  }

  const invalidSurfaceOps = [
    "stripe/foo:bar",
    "@local/stripe/foo:bar",
    "stripe/mcp/extra:bar",
    "@local/stripe/mcp/extra:bar",
    "stripe@1.0.0/mcp:get_stripe_account_info",
    "@local/stripe@1.0.0/mcp:get_stripe_account_info",
    "stripe/mcp:*",
    "dispute-agent/a2a:*",
    "stripe/MCP:get_stripe_account_info",
    "dispute-agent/A2A:sendMessage",
    "stripe/:bar",
    "/mcp:bar",
    "@local/stripe/:bar",
  ];
  for (const op of invalidSurfaceOps) {
    assert.throws(() => validateCatalogOperation(op), /Invalid Fused catalog/);
  }

  // Confirm static AST analysis and manifest round-trip emit surface-qualified MCP and A2A operations cleanly.
  const surfaceSource = wrapSingleEntry(
    [
      `await fused.call("stripe/mcp:get_stripe_account_info", {});`,
      `await fused.call("stripe/mcp@1.0.0:get_stripe_account_info", {});`,
      `await fused.call("@local/stripe/mcp@1.0.0:get_stripe_account_info", {});`,
      `await fused.call("dispute-agent/a2a:sendMessage", { message: { role: "user", parts: [] } });`,
    ].join("\n"),
  );
  const analysis = analyzeCapabilityAppSource(surfaceSource, "surface-ops.ts");
  assert.deepEqual(analysis.entries.run.operations, [
    "@local/stripe/mcp@1.0.0:get_stripe_account_info",
    "dispute-agent/a2a:sendMessage",
    "stripe/mcp:get_stripe_account_info",
    "stripe/mcp@1.0.0:get_stripe_account_info",
  ]);

  // Unknown surfaces and misordered pins must fail closed during AST analysis.
  assertAstRejects(wrapSingleEntry(`await fused.call("stripe/foo:bar", {});`), "invalid_operation");
  assertAstRejects(wrapSingleEntry(`await fused.call("@local/stripe/foo:bar", {});`), "invalid_operation");
  assertAstRejects(wrapSingleEntry(`await fused.call("stripe@1.0.0/mcp:bar", {});`), "invalid_operation");

  // Confirm full CLI compilation via `dist/src/cli.js` and bundle evaluation emit the exact surface-qualified manifest operations.
  await withTempDir("fused-cap-surface-", async (dir) => {
    const cliScript = path.resolve(__dirname, "../src/cli.js");
    const entryFile = path.join(dir, "surface-ops.ts");
    const outFile = path.join(dir, "bundle.js");
    fs.writeFileSync(entryFile, surfaceSource);
    execFileSync(process.execPath, [cliScript, "--entry", entryFile, "--out", outFile, "--bundle-only", "true"]);
    const bundleCode = fs.readFileSync(outFile, "utf8");
    const recordedDigest = JSON.parse(fs.readFileSync(outFile + ".digest.json", "utf8")).bundle_digest as string;
    assert.match(recordedDigest, /^sha256:[0-9a-f]{64}$/);
    const manifest = await inspectCapabilityBundle(bundleCode, async (code) => {
      const sandbox: Record<string, unknown> = {};
      vm.runInNewContext(code, sandbox, { timeout: 5000 });
      return JSON.parse(JSON.stringify(sandbox.FusedExecutionManifest));
    });
    assert.deepEqual(manifest.entries.run.operations, [
      "@local/stripe/mcp@1.0.0:get_stripe_account_info",
      "dispute-agent/a2a:sendMessage",
      "stripe/mcp:get_stripe_account_info",
      "stripe/mcp@1.0.0:get_stripe_account_info",
    ]);
  });
});
