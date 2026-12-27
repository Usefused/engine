import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { z } from "zod";
import { analyzeProject, computePublicContractDigest, type ResolvedServiceContract } from "../src/analyze";
import { lowerAuthPolicy, lowerServiceSourceAuth, lowerUseServiceAuth, splitAndValidateHeaders } from "../src/auth_headers";
import { buildVirtualExecutionBundle, inspectExecutionBundle } from "../src/bundle";
import { validateVirtualExecutionSource } from "../src/typecheck";
import { parseGraphQLDocument } from "../src/graphql_ast";
import { app, runUnifiedApp, useApp, useEvent, useFunction, useSdk } from "../src/index";
import { ManifestV2ValidationError, manifestV2Digest, validateManifestV2 } from "../src/manifest_v2";
import { discoverProject } from "../src/project";
import {
  beginBuildContext,
  cache,
  defineServiceSource,
  freezeBuildContext,
  isNativeOperationRef,
  retry,
  service,
  timeout,
  useConnect,
  useService,
  useWebhook,
} from "../src/services";
import { sha256Hex } from "../src/aliases";
import { computeSourceSetDigest } from "../src/virtual_fs";
import { createMockHost, executeBundleInVm } from "./helpers";

const SVC_ID = "11111111-1111-4111-8111-000000000101";
const VER_ID = "11111111-1111-4111-8111-000000000201";
const EP_LIST = "11111111-1111-4111-8111-000000000301";
const EP_CREATE = "11111111-1111-4111-8111-000000000302";
const EP_GQL = "11111111-1111-4111-8111-000000000303";

// Build a deterministic resolved service contract fixture shared across Pass 2 tests.
function sampleService(): ResolvedServiceContract {
  return {
    localId: "svc_stripe",
    serviceKey: "@public/stripe",
    serviceId: SVC_ID,
    serviceVersionId: VER_ID,
    contractDigest: `sha256:${"a".repeat(64)}`,
    operations: [
      { id: "op_list", operation: "ListCustomers", stableKey: "stripe:list", endpointId: EP_LIST, protocol: "http", contractDigest: `sha256:${"1".repeat(64)}` },
      { id: "op_create", operation: "CreateCustomer", stableKey: "stripe:create", endpointId: EP_CREATE, protocol: "http", contractDigest: `sha256:${"2".repeat(64)}` },
      { id: "op_gql", operation: "ExecuteGraphql", stableKey: "stripe:gql", endpointId: EP_GQL, protocol: "graphql", contractDigest: `sha256:${"3".repeat(64)}` },
    ],
  };
}

// Verify @fused/services registration context enforces setup scope, freeze, uniqueness, bounds, and feature gates.
test("@fused/services context rejects outside-setup, duplicate policies, conflicts, and unbounded limits", () => {
  assert.throws(() => retry(2), /inside app\(\) or service\(\)/);
  assert.throws(() => timeout("5s"), /inside app\(\) or service\(\)/);
  // Top-level defineServiceSource() returns a frozen validated handle while still rejecting invalid specs outside setup.
  const topLevelSrc = defineServiceSource("x", {
    from: { kind: "openapi", location: "./a.yaml" },
    auth: { bearer: { scheme: "bearer" } },
    headers: { "X-Api-Version": "2026-01" },
  });
  assert.equal(Object.isFrozen(topLevelSrc), true);
  assert.deepEqual(topLevelSrc.from, { kind: "openapi", location: "./a.yaml" });
  assert.deepEqual(topLevelSrc.defaultHeaders, { "X-Api-Version": "2026-01" });
  assert.throws(() => defineServiceSource("", { from: { openapi: "./a.yaml" } }), /non-empty string/);
  assert.throws(() => defineServiceSource("x", { from: { kind: "unknown" as any, location: "./a.yaml" } }), /Unsupported/);
  assert.throws(
    () => defineServiceSource("x", { from: { openapi: "./a.yaml" }, auth: { type: "oauth2", name: "o" } as any }),
    /oauth2 auth requires at least one flow definition/,
  );
  assert.throws(
    () => defineServiceSource("x", { from: { openapi: "./a.yaml" }, headers: { "X-T": "${bucket.values.t}" } }),
    /dynamic templates are only supported on useService/,
  );

  const ctx = beginBuildContext("service");
  try {
    retry(3);
    assert.throws(() => timeout(0), /between 1 and/);
    assert.throws(() => timeout("999h"), /between 1ms and/);
    timeout("5s");
    const c = cache("30s", { clearedBy: ["customers.write"], scope: "tenant" });
    assert.equal(c.ttlMs, 30_000);
    assert.deepEqual(c.clearedBy, ["customers.write"]);
    defineServiceSource("api", { from: { kind: "openapi", location: "./api.yaml" } });
    assert.throws(() => defineServiceSource("api", { from: { kind: "openapi", location: "./other.yaml" } }), /Conflicting/);
  } finally {
    freezeBuildContext();
  }
  assert.equal(ctx.frozen, true);
  // Duplicate top-level policies are rejected when the setup layer is finalized.
  assert.throws(
    () => service("dup-retry", { version: "1.0.0" }, () => {
      retry(3);
      retry(1);
      return {};
    }),
    /Duplicate retry policy/,
  );
  assert.throws(() => useService("billing"), /inside app\(\) or service\(\)/);

  beginBuildContext("service", ["cache", "useConnect", "useWebhook"]);
  try {
    assert.throws(() => cache("10s"), /Phase 6/);
    assert.throws(() => useConnect("billing", () => undefined), /Phase 5/);
    assert.throws(() => useWebhook("billing", { register: () => undefined }), /Phase 5/);
  } finally {
    freezeBuildContext();
  }

  const svc = service("payments", { version: "1.0.0" }, () => {
    const src = defineServiceSource("stripe", { from: { kind: "openapi", location: "./stripe.yaml" } });
    const ref = useService("@public/stripe", { policies: [retry(2), timeout("3s")] });
    return { src, ref };
  });
  assert.equal(svc.name, "payments");
  assert.equal(svc.services[0].policies.length, 2);
});

// Verify app() flattens nested namespaces and rejects dots, prototypes, reserved controls, and SDK collisions.
test("app() namespace validation enforces clean dotted exports", async () => {
  const valid = app("crm", { version: "1.0.0" }, () => ({
    customers: {
      get: useFunction({ input: z.object({ id: z.string() }), output: z.object({ id: z.string() }), execute: ({ input }) => input }),
    },
  }));
  assert.deepEqual(valid.exports, { "customers.get": "entry_customers_get" });
  const fnDef = () => useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) });
  assert.throws(() => app("bad", { version: "1.0.0" }, () => ({ "a.b": fnDef() })), /cannot contain dots/);
  assert.throws(() => app("bad", { version: "1.0.0" }, () => ({ constructor: fnDef() })), /Prototype/);
  assert.throws(() => app("bad", { version: "1.0.0" }, () => ({ then: fnDef() })), /Reserved control/);
  assert.throws(() => app("bad", { version: "1.0.0" }, () => ({ foo_bar: fnDef(), fooBar: fnDef() })), /collides/);
  assert.throws(() => app("bad", { version: "1.0.0" }, () => ({ fetch: fnDef() })), /collides/);
  await assert.rejects(runUnifiedApp(valid, "nonexistent", {}), /Unknown Unified App entry/);
});

// Verify Node-free compilation of aliases.ts, index.ts, and services.ts with types: [] and lib: es2022.
test("runtime authoring modules stay Node-free under sandboxed tsc", () => {
  const root = path.resolve(__dirname, "../..");
  const tsc = path.join(root, "node_modules/typescript/bin/tsc");
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "fused-node-free-"));
  try {
    const cfgPath = path.join(tmpDir, "tsconfig.json");
    fs.writeFileSync(cfgPath, JSON.stringify({
      compilerOptions: {
        noEmit: true,
        strict: true,
        skipLibCheck: true,
        target: "ES2022",
        module: "ESNext",
        moduleResolution: "Bundler",
        types: [],
        lib: ["ES2022"],
      },
      files: [
        path.join(root, "src/aliases.ts"),
        path.join(root, "src/services.ts"),
        path.join(root, "src/index.ts"),
      ],
    }));
    execFileSync(process.execPath, [tsc, "-p", cfgPath], { stdio: "pipe" });
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

// Verify auth lowering across all 6 schemes with default OR and explicit OR-of-AND security tuples.
test("auth lowering supports all 6 canonical schemes and OR-of-AND matrices", () => {
  const policy = lowerAuthPolicy([
    { type: "bearer", name: "tok", bearerFormat: "JWT" },
    { type: "basic", name: "key", emptyPassword: true },
    { type: "apiKey", name: "hdrKey", in: "header", paramName: "X-Vendor-Key" },
    { type: "oauth2", name: "oauth", pkceRequired: true, flows: { authorizationCode: { authorizationUrl: "https://a", tokenUrl: "https://t", scopes: { read: "r" } } } },
    { type: "oidc", name: "oidc", issuerUrl: "https://issuer.example" },
    { type: "mtls", name: "cert" },
  ], [{ oauth: ["read"], cert: [] }, ["hdrKey"]]);
  assert.equal(policy.authConfigs.length, 6);
  assert.equal(policy.authConfigs[3].type, "oauth2");
  assert.equal(policy.authConfigs[4].type, "openIdConnect");
  assert.equal(policy.authConfigs[5].type, "mutualTLS");
  assert.deepEqual(policy.securityRequirements, [
    { schemes: [{ scheme: "oauth", scopes: ["read"] }, { scheme: "cert", scopes: [] }] },
    { schemes: [{ scheme: "hdrKey", scopes: [] }] },
  ]);
  const defaultOr = lowerAuthPolicy([{ type: "bearer", name: "b" }, { type: "mtls", name: "m" }]);
  assert.equal(defaultOr.securityRequirements.length, 2);
});

// Verify static vs templated header validation rejects CR/LF, protected/smuggling names, and inline secrets.
test("header validation splits static/dynamic and blocks smuggling, CRLF, and inline secrets", () => {
  const ok = splitAndValidateHeaders({
    "X-Tenant": "acme",
    "X-Account": "${bucket.values.accountId}",
    "X-Custom-Key": "${bucket.secrets.vendorKey}",
    "X-Resource": "${resource.region}",
  });
  assert.equal(ok.errors.length, 0);
  assert.deepEqual(ok.defaultHeaders, { "X-Tenant": "acme" });
  assert.equal(Object.keys(ok.dynamicHeaders).length, 3);

  const bad = splitAndValidateHeaders({
    Authorization: "Bearer anything",
    "X-Api-Key": "something",
    "X-Bad\r\nName": "v",
    "X-Secret": "sk_live_1234567890abcdef",
    "X-Interp": "${process.env.TOKEN}",
  });
  assert.equal(bad.errors.length, 5);
});

// Verify GraphQL recursive-descent literal parser extracts kind, name, and unaliased root fields.
test("GraphQL literal AST parser handles queries, mutations, aliases, directives, and fragments", () => {
  const mut = parseGraphQLDocument(`
    mutation CreateUser($email: String!) @audit {
      created: createUser(email: $email) { id }
      ... on Mutation @include(if: true) { ping }
      auditLog(action: "create") { ok }
    }
  `);
  assert.equal(mut.operationKind, "mutation");
  assert.equal(mut.operationName, "CreateUser");
  assert.deepEqual(mut.rootFields, ["createUser", "auditLog"]);

  const anon = parseGraphQLDocument(`{ viewer { id } }`);
  assert.equal(anon.operationKind, "query");
  assert.deepEqual(anon.rootFields, ["viewer"]);
});

// Verify Pass 1 discovery supports all 5 service source protocols (including shorthand), auth/headers lowering, and feature gates.
test("Pass 1 discovery validates adapters, auth/headers, non-determinism, and feature gates", () => {
  const res = discoverProject({
    files: {
      "service.ts": `
        import { service, defineServiceSource, cache, useConnect, useWebhook } from "@fused/services";
        export default service("payments", { version: "1.0.0" }, () => {
          defineServiceSource("openapi_src", {
            from: { openapi: "./openapi.yaml" },
            auth: { bearer: { scheme: "bearer" } },
            headers: { "X-Env": "prod", "X-Bad": "sk_live_1234567890abcdef" },
          });
          defineServiceSource("mcp_src", { from: { mcp: "https://mcp.example" } });
          defineServiceSource("a2a_src", { from: { kind: "a2a", location: "https://a2a.example" } });
          defineServiceSource("gql_src", { from: { graphql: "./schema.graphql" } });
          defineServiceSource("gdisc_src", { from: { googleDiscovery: "https://discovery.example" } });
          cache("10s", { clearedBy: ["orders.write"] });
          useConnect("payments", () => undefined);
          useWebhook("payments", { register: () => undefined });
          return { seed: Date.now() };
        });
      `,
    },
    disabledFeatures: ["cache", "useConnect", "useWebhook"],
  });
  const codes = new Set(res.diagnostics.map((d) => d.code));
  assert.ok(codes.has("inline_secret_header"));
  assert.equal(codes.has("unsupported_source_adapter"), false);
  assert.ok(codes.has("feature_disabled"));
  assert.deepEqual(res.serviceSources.map((s) => s.fromKind), ["openapi", "mcp", "a2a", "graphql", "googleDiscovery"]);
  assert.deepEqual(res.serviceSources[0].authConfigs, [{ name: "bearer", type: "http", scheme: "bearer" }]);
  assert.deepEqual(res.serviceSources[0].securityRequirements, [{ schemes: [{ scheme: "bearer", scopes: [] }] }]);
  assert.equal(res.diagnostics.filter((d) => d.code === "feature_disabled").length, 3);
});

// Verify multi-surface `from` onboards one endpoint contract plus A2A/MCP attachments at runtime and in Pass 1,
// while rejecting ambiguous combinations (two endpoint contracts, or attachments with no endpoint contract).
test("defineServiceSource multi-surface from attaches a2a/mcp onto one endpoint contract", () => {
  const handle = defineServiceSource("acme-billing", {
    from: { openapi: "../specs/acme-billing.yaml", mcp: "https://mcp.acme.example", a2a: "../specs/acme-billing-agent.json" },
    headers: { "X-Api-Version": "2026-01" },
  });
  assert.deepEqual(handle.from, { kind: "openapi", location: "../specs/acme-billing.yaml" });
  // Attachments are sorted by kind regardless of authoring key order.
  assert.deepEqual(handle.attach, [
    { kind: "a2a", location: "../specs/acme-billing-agent.json" },
    { kind: "mcp", location: "https://mcp.acme.example" },
  ]);
  // Single-surface sources keep their original shape with no attach key.
  assert.equal("attach" in defineServiceSource("solo", { from: { a2a: "./agent.json" } }), false);
  assert.throws(
    () => defineServiceSource("x", { from: { openapi: "./a.yaml", graphql: "./schema.graphql" } as any }),
    /exactly one endpoint contract/,
  );
  assert.throws(() => defineServiceSource("x", { from: { a2a: "./agent.json", mcp: "https://mcp.example" } }), /exactly one endpoint contract/);
  assert.throws(() => defineServiceSource("x", { from: { openapi: "./a.yaml", a2a: "" } }), /non-empty string/);

  // Changing an attachment under the same name inside one build context is a conflict, not a silent merge.
  beginBuildContext("service");
  try {
    defineServiceSource("acme", { from: { openapi: "./a.yaml", a2a: "./agent.json" } });
    defineServiceSource("acme", { from: { a2a: "./agent.json", openapi: "./a.yaml" } });
    assert.throws(() => defineServiceSource("acme", { from: { openapi: "./a.yaml", a2a: "./other.json" } }), /Conflicting/);
  } finally {
    freezeBuildContext();
  }

  const res = discoverProject({
    files: {
      "service.ts": `
        import { service, defineServiceSource } from "@fused/services";
        export default service("billing", { version: "1.0.0" }, () => {
          defineServiceSource("acme-billing", { from: { openapi: "./billing.yaml", a2a: "./agent.json" } });
          defineServiceSource("bad", { from: { openapi: "./a.yaml", postman: "./b.json" } });
          return {};
        });
      `,
    },
    disabledFeatures: [],
  });
  assert.deepEqual(res.serviceSources.map((s) => [s.name, s.fromKind, s.attach]), [
    ["acme-billing", "openapi", [{ kind: "a2a", location: "./agent.json" }]],
  ]);
  assert.ok(res.diagnostics.some((d) => d.code === "invalid_service_source" && /exactly one endpoint contract/.test(d.message)));

  // Disabling an attached protocol rejects the whole declaration in Pass 1.
  const gated = discoverProject({
    files: {
      "service.ts": `
        import { service, defineServiceSource } from "@fused/services";
        export default service("billing", { version: "1.0.0" }, () => {
          defineServiceSource("acme-billing", { from: { openapi: "./billing.yaml", a2a: "./agent.json" } });
          return {};
        });
      `,
    },
    disabledFeatures: ["a2a"],
  });
  assert.equal(gated.serviceSources.length, 0);
  assert.ok(gated.diagnostics.some((d) => d.code === "feature_disabled"));
});

// Verify inline useService layer policies stay scoped, invalid cache options fail loudly, and prototype webhook keys are ignored.
test("Pass 1 isolates inline useService policies, validates cache lists, and ignores prototype webhook keys", () => {
  const res = discoverProject({
    files: {
      "service.ts": `
        import { service, useService, useWebhook, retry, timeout, cache } from "@fused/services";
        export default service("billing", { version: "1.0.0" }, () => {
          const stripe = useService("@public/stripe", { policies: [retry(2), timeout("3s")] });
          useWebhook(stripe, { register() {}, toString() { return "x"; } });
          cache("10s", { key: [123 as any], clearedBy: [""] });
          return { stripe };
        });
      `,
    },
  });
  assert.equal(res.services.length, 1);
  assert.equal(res.services[0].policies.length, 2);
  assert.equal(res.policies.length, 0);
  assert.deepEqual(res.lifecycle.map((l) => l.phase), ["webhook_register"]);
  assert.ok(res.diagnostics.some((d) => d.code === "invalid_policy"));
});

// Verify wrapped inline useService policies (parenthesized or type-asserted) stay scoped and never leak globally.
test("Pass 1 keeps parenthesized and type-asserted inline useService policies scoped", () => {
  const res = discoverProject({
    files: {
      "service.ts": `
        import { service, useService, retry, timeout } from "@fused/services";
        export default service("billing", { version: "1.0.0" }, () => {
          const stripe = useService("@public/stripe", { policies: [(retry(2)), timeout("3s") as any] });
          return { stripe };
        });
      `,
    },
  });
  assert.equal(res.services.length, 1);
  assert.equal(res.services[0].policies.length, 2);
  assert.equal(res.policies.length, 0);
  assert.equal(res.diagnostics.length, 0);
});

// Verify Pass 2 analyzes method-shorthand webhook lifecycle hooks and records referenced operations.
test("Pass 2 analyzes method-shorthand webhook hooks", () => {
  const result = analyzeProject({
    files: {
      "service.ts": `
        import { service, useService, useWebhook } from "@fused/services";
        import { fused } from "@fused/operations";
        export default service("billing", { version: "1.0.0" }, () => {
          const stripe = useService("@public/stripe");
          useWebhook(stripe, {
            async register() {
              await fused.stripe.listCustomers({});
            },
          });
          return { stripe };
        });
      `,
    },
    resolvedServices: [sampleService()],
  });
  assert.deepEqual(result.diagnostics, []);
  assert.equal(result.manifest.lifecycle.length, 1);
  assert.equal(result.manifest.lifecycle[0].phase, "webhook_register");
  assert.deepEqual(result.manifest.lifecycle[0].operationIds, ["op_list"]);
});

// Verify Pass 2 tracks helper imports, aliases, destructuring, unexecuted branches, GraphQL docs, and produces valid Manifest v2.
test("Pass 2 AST analyzer tracks cross-file helpers, dead branches, aliases, and GraphQL documents", () => {
  const result = analyzeProject({
    files: {
      "helpers.ts": `
        import { fused as f } from "@fused/operations";
        export async function createViaHelper(email: string) {
          const { stripe } = f;
          const { createCustomer } = stripe;
          return createCustomer({ email });
        }
      `,
      "app.ts": `
        import { z } from "zod";
        import { app, useFunction, useMcp, useSdk } from "@fused/unified-app";
        import { fused } from "@fused/operations";
        import { createViaHelper } from "./helpers";
        export default app("crm-v2", { version: "1.0.0", team: "team-1" }, () => {
          useMcp("CRM operations");
          useSdk("typescript", "python");
          const sync = useFunction({
            input: z.object({ email: z.string() }),
            output: z.object({ ok: z.boolean() }),
            async execute({ input }) {
              if (false) {
                await fused.stripe.listCustomers({});
              }
              await createViaHelper(input.email);
              await fused.stripe.executeGraphql({
                query: "mutation Tag($id: ID!) { tagCustomer(id: $id) { ok } }",
              });
              return { ok: true };
            },
          });
          return { customers: { sync } };
        });
      `,
    },
    resolvedServices: [sampleService()],
  });
  assert.deepEqual(result.diagnostics, []);
  const validated = validateManifestV2(result.manifest);
  assert.equal(result.manifestDigest, manifestV2Digest(validated));
  const trace = result.entryTraces["entry_customers_sync"];
  assert.deepEqual(trace.transitiveOperationIds, ["op_create", "op_gql", "op_list"]);
  assert.deepEqual(trace.directOperationIds, ["op_gql", "op_list"]);
  assert.equal(trace.graphqlDocuments.length, 1);
  assert.equal(trace.graphqlDocuments[0].operationKind, "mutation");
  assert.deepEqual(trace.graphqlDocuments[0].rootFields, ["tagCustomer"]);
  const helperTrace = trace.operationTraces.find((t) => t.target === "op_create");
  assert.ok(helperTrace && helperTrace.chain.length === 2);
});

// Verify Pass 2 enforces dynamic provider choice uses bounds and rejects forbidden host effects.
test("Pass 2 enforces uses bounds on dynamic calls and rejects forbidden host constructs", () => {
  const missingUses = analyzeProject({
    files: {
      "app.ts": `
        import { z } from "zod";
        import { app, useFunction } from "@fused/unified-app";
        import { fused } from "@fused/operations";
        export default app("dyn", { version: "1.0.0" }, () => ({
          run: useFunction({
            input: z.object({ op: z.string() }),
            output: z.object({}),
            async execute({ input }) {
              await fused.fetch({ service: "@public/stripe", operation: input.op, input: {} });
              return {};
            },
          }),
        }));
      `,
    },
    resolvedServices: [sampleService()],
  });
  assert.ok(missingUses.diagnostics.some((d) => d.code === "unresolved_dynamic_operation"));

  const bounded = analyzeProject({
    files: {
      "app.ts": `
        import { z } from "zod";
        import { app, useFunction } from "@fused/unified-app";
        import { fused } from "@fused/operations";
        export default app("dyn", { version: "1.0.0" }, () => ({
          run: useFunction({
            input: z.object({ op: z.string() }),
            output: z.object({}),
            uses: ["@public/stripe.ListCustomers", "op_create"],
            async execute({ input }) {
              await fused.fetch({ service: "@public/stripe", operation: input.op, input: {} });
              await fused.stripe.listCustomers({});
              return {};
            },
          }),
        }));
      `,
    },
    resolvedServices: [sampleService()],
  });
  assert.deepEqual(bounded.diagnostics, []);
  assert.deepEqual(bounded.entryTraces.entry_run.unusedDeclaredUses, ["op_create"]);

  const forbidden = analyzeProject({
    files: {
      "app.ts": `
        import { z } from "zod";
        import { app, useFunction } from "@fused/unified-app";
        export default app("bad", { version: "1.0.0" }, () => ({
          run: useFunction({
            input: z.object({}),
            output: z.object({}),
            async execute() {
              await fetch("https://evil.example");
              eval("1+1");
              new Function("return 1");
              await import("zod");
              return {};
            },
          }),
        }));
      `,
    },
    resolvedServices: [],
  });
  const codes = new Set(forbidden.diagnostics.map((d) => d.code));
  assert.ok(codes.has("forbidden_fetch"));
  assert.ok(codes.has("forbidden_eval"));
  assert.ok(codes.has("forbidden_function_constructor"));
  assert.ok(codes.has("forbidden_dynamic_import"));
});

// Verify virtual multi-file bundling is deterministic and CLI --mode discover|analyze|bundle work without executing author code.
test("Pass 3 virtual multi-file bundle and CLI 3-pass modes operate over JSON stdin", async () => {
  const files = {
    "helpers.ts": `export function greet(name: string) { return "hi " + name; }`,
    "app.ts": `
      import { z } from "zod";
      import { app, useFunction } from "@fused/unified-app";
      import { greet } from "./helpers";
      export default app("multi", { version: "1.0.0" }, () => ({
        hello: useFunction({
          input: z.object({ name: z.string() }),
          output: z.object({ text: z.string() }),
          execute({ input }) { return { text: greet(input.name) }; },
        }),
      }));
    `,
  };
  const b1 = await buildVirtualExecutionBundle({ files, entryFile: "app.ts", selectedOperations: [] });
  const b2 = await buildVirtualExecutionBundle({ files, entryFile: "app.ts", selectedOperations: [] });
  assert.equal(b1.bundleDigest, b2.bundleDigest);
  assert.equal(b1.code, b2.code);

  const cliPath = path.resolve(__dirname, "../src/cli.js");
  const discOut = JSON.parse(execFileSync(process.execPath, [cliPath, "--mode", "discover"], {
    input: JSON.stringify({ files }),
    encoding: "utf8",
  }));
  assert.equal(discOut.kind, "app");
  assert.equal(discOut.identity.name, "multi");

  const analyzeOut = JSON.parse(execFileSync(process.execPath, [cliPath, "--mode", "analyze"], {
    input: JSON.stringify({ files, resolvedServices: [] }),
    encoding: "utf8",
  }));
  assert.equal(analyzeOut.manifest.schemaVersion, 2);

  const bundleOut = JSON.parse(execFileSync(process.execPath, [cliPath, "--mode", "bundle"], {
    input: JSON.stringify({ files, entryFile: "app.ts", selectedOperations: [] }),
    encoding: "utf8",
    maxBuffer: 16 * 1024 * 1024,
  }));
  assert.equal(bundleOut.bundleDigest, b1.bundleDigest);
});

// Verify computeSourceSetDigest length-prefixes paths and contents with UTF-8 byte lengths, not UTF-16 code units.
test("computeSourceSetDigest uses UTF-8 byte length prefixes for multi-byte paths and contents", () => {
  const key = "café.ts";
  const content = 'export const emoji = "🚀";\n';
  const expected = "sha256:3767f16ab61e24b91232704a5e9590d1fdd020f85fed12a367a4d2dad32ccb21";
  // Confirm the chosen fixture actually diverges between UTF-16 code units and UTF-8 bytes.
  assert.notEqual(key.length, Buffer.byteLength(key, "utf8"));
  assert.notEqual(content.length, Buffer.byteLength(content, "utf8"));
  // Guard against reverting to UTF-16 .length prefixes.
  const utf16Digest = `sha256:${createHash("sha256").update(`${key.length}:${key}\n${content.length}:${content}\n`, "utf8").digest("hex")}`;
  const actual = computeSourceSetDigest({ [key]: content });
  assert.equal(actual, expected);
  assert.notEqual(actual, utf16Digest);
});

// Build a deterministic Jira service fixture with explicit operation schemas for native export tests.
function jiraService(): ResolvedServiceContract {
  return {
    localId: "svc_jira",
    serviceKey: "@public/jira",
    serviceId: "22222222-2222-4222-8222-000000000101",
    serviceVersionId: "22222222-2222-4222-8222-000000000201",
    contractDigest: `sha256:${"c".repeat(64)}`,
    operations: [
      {
        id: "op_jira_get",
        operation: "GetIssue",
        stableKey: "jira:getIssue",
        endpointId: "22222222-2222-4222-8222-000000000301",
        protocol: "http",
        contractDigest: `sha256:${"d".repeat(64)}`,
        inputSchema: { type: "object", properties: { key: { type: "string" } }, required: ["key"] },
        outputSchema: { type: "object", properties: { key: { type: "string" }, summary: { type: "string" } } },
      },
      {
        id: "op_jira_search",
        operation: "SearchIssues",
        stableKey: "jira:searchIssues",
        endpointId: "22222222-2222-4222-8222-000000000302",
        protocol: "http",
        contractDigest: `sha256:${"e".repeat(64)}`,
        inputSchema: { type: "object", properties: { jql: { type: "string" } }, required: ["jql"] },
        outputSchema: { type: "object", properties: { issues: { type: "array" } } },
      },
    ],
  };
}

// Verify native service exports lower cleanly in nested, bare, destructured, fused, and mixed apps.
test("native exports lower to kind:native entries across nested, bare, destructured, and mixed apps", () => {
  const files = {
    "app.ts": `
      import { z } from "zod";
      import { app, useFunction } from "@fused/unified-app";
      import { useService } from "@fused/services";
      import { fused } from "@fused/operations";
      export default app("support", { version: "1.0.0", idempotency: "required" }, () => {
        const jira = useService("@public/jira");
        const { searchIssues } = jira;
        const escalate = useFunction({
          input: z.object({ key: z.string() }),
          output: z.object({ ok: z.boolean() }),
          execute() { return { ok: true }; },
        });
        return {
          jira: { getIssue: jira.getIssue, searchIssues },
          directGet: fused.jira.getIssue,
          escalate,
        };
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [jiraService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.equal(analyzed.manifest.exports["jira.getIssue"], "entry_jira_getIssue");
  assert.equal(analyzed.manifest.exports["jira.searchIssues"], "entry_jira_searchIssues");
  assert.equal(analyzed.manifest.exports["directGet"], "entry_directGet");
  assert.equal(analyzed.manifest.exports["escalate"], "entry_escalate");
  const getEntry = analyzed.manifest.entries.find((e) => e.id === "entry_jira_getIssue");
  assert.ok(getEntry);
  assert.equal(getEntry.kind, "native");
  assert.equal(getEntry.nativeOperationId, "op_jira_get");
  assert.deepEqual(getEntry.directOperationIds, ["op_jira_get"]);
  assert.deepEqual(getEntry.transitiveOperationIds, ["op_jira_get"]);
  assert.equal(getEntry.idempotency, "required");
  assert.equal(getEntry.snapshot, false);
  assert.equal(getEntry.handlerId, undefined);
  assert.deepEqual(getEntry.inputSchema, jiraService().operations[0].inputSchema);
  assert.equal(analyzed.admittedOperations.length, 2);
});

// Verify native-only apps pass discover -> analyze -> bundle and emit valid empty-handler runtime bundles.
test("native-only app completes discover, analyze, and deterministic VM bundle execution", async () => {
  const files = {
    "app.ts": `
      import { app } from "@fused/unified-app";
      import { useService } from "@fused/services";
      export default app("jira-facade", { version: "1.0.0" }, () => {
        const jira = useService("@public/jira");
        return { getIssue: jira.getIssue, jira: { searchIssues: jira.searchIssues } };
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [jiraService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.equal(analyzed.discovery.functions.length, 0);
  assert.equal(analyzed.manifest.entries.length, 2);
  const b1 = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
    manifest: analyzed.manifest,
    sourceSetDigest: analyzed.discovery.sourceSetDigest,
  });
  const b2 = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
    manifest: analyzed.manifest,
    sourceSetDigest: analyzed.discovery.sourceSetDigest,
  });
  assert.ok(b1.code.length > 0);
  assert.equal(b1.bundleDigest, b2.bundleDigest);
  const vmApp = executeBundleInVm(b1.code, createMockHost(() => ({})));
  // Native entries carry metadata stubs in app.entries (matching executionappvm inspection) without JS handlers.
  assert.deepEqual(Object.keys(vmApp.app.entries).sort(), ["entry_getIssue", "entry_jira_searchIssues"]);
  assert.equal(vmApp.app.entries["entry_getIssue"].kind, "native");
  assert.equal(vmApp.app.entries["entry_getIssue"].execute, undefined);
  assert.equal(vmApp.app.entries["entry_jira_searchIssues"].kind, "native");
  assert.equal(vmApp.app.entries["entry_jira_searchIssues"].execute, undefined);
  assert.equal(vmApp.app.exports["getIssue"], "entry_getIssue");
  assert.equal(vmApp.app.exports["jira.searchIssues"], "entry_jira_searchIssues");
  assert.equal(vmApp.manifest.delivery.publicContractDigest, analyzed.manifest.delivery.publicContractDigest);
  assert.equal(validateManifestV2(JSON.parse(JSON.stringify(vmApp.manifest))).entries.length, 2);
});

// Verify invalid export leaves (non-service props, whole handles, metadata props, calls) are rejected in Pass 1 and runtime.
test("native exports reject non-service references, whole handles, metadata fields, and direct calls", () => {
  const disc = discoverProject({
    files: {
      "app.ts": `
        import { app } from "@fused/unified-app";
        import { useService } from "@fused/services";
        export default app("bad-native", { version: "1.0.0" }, () => {
          const jira = useService("@public/jira");
          const other = { getIssue: () => ({}) };
          return {
            a: other.getIssue,
            b: jira,
            c: jira.version,
            d: jira.getIssue(),
            e: () => jira.getIssue,
            f: 123,
          };
        });
      `,
    },
  });
  assert.equal(disc.diagnostics.filter((d) => d.code === "invalid_export_leaf").length, 6);
  assert.equal(Object.keys(disc.exports).length, 0);

  assert.throws(() => app("bad-rt", { version: "1.0.0" }, () => ({ whole: useService("@public/jira") })), /useFunction\(\) result/);
  assert.throws(() => app("bad-rt", { version: "1.0.0" }, () => ({ meta: useService("@public/jira").version })), /useFunction\(\) result/);
  assert.throws(() => app("bad-rt", { version: "1.0.0" }, () => ({ num: 42 })), /useFunction\(\) result/);
  const rtOk = app("ok-rt", { version: "1.0.0" }, () => {
    const jira = useService("@public/jira");
    return { jira: { getIssue: jira.getIssue }, bare: jira.searchIssues };
  });
  assert.deepEqual(Object.keys(rtOk.entries), []);
  assert.deepEqual(rtOk.nativeEntries["entry_jira_getIssue"], { kind: "native_op", service: "@public/jira", operation: "getIssue" });
  assert.deepEqual(rtOk.nativeEntries["entry_bare"], { kind: "native_op", service: "@public/jira", operation: "searchIssues" });
});

// Verify useApp("name@version") shorthand, scoped names, explicit options, and conflict/syntax rejections.
test("useApp supports name@version shorthand, explicit options, and rejects invalid or conflicting pins", () => {
  const disc = discoverProject({
    files: {
      "app.ts": `
        import { app, useApp } from "@fused/unified-app";
        export default app("deps", { version: "1.0.0" }, () => {
          const dir = useApp("employee-directory@1");
          const scoped = useApp("@hr/payroll@2.1.0");
          const explicit = useApp("ledger", { version: "3.0.0", team: "finance" });
          const obj = useApp({ name: "crm", version: "1.2.3", team: "sales" });
          useApp("broken@");
          useApp("conflict@1", { version: "2" });
          return { dir: undefined as any };
        });
      `,
    },
  });
  assert.deepEqual(
    disc.apps.map((a) => ({ localId: a.localId, name: a.name, version: a.version, team: a.team })),
    [
      { localId: "dir", name: "employee-directory", version: "1", team: undefined },
      { localId: "scoped", name: "@hr/payroll", version: "2.1.0", team: undefined },
      { localId: "explicit", name: "ledger", version: "3.0.0", team: "finance" },
      { localId: "obj", name: "crm", version: "1.2.3", team: "sales" },
    ],
  );
  assert.ok(disc.diagnostics.some((d) => d.code === "invalid_app_ref"));
  assert.ok(disc.diagnostics.some((d) => d.code === "conflicting_app_version"));

  beginBuildContext("app");
  try {
    assert.deepEqual(useApp("employee-directory@1"), { kind: "app_ref", name: "employee-directory", version: "1", team: undefined });
    assert.throws(() => useApp("employee-directory@2"), /Conflicting/);
    assert.throws(() => useApp("broken@"), /Invalid useApp ref/);
    assert.throws(() => useApp("conflict@1", { version: "2" }), /Conflicting version pins/);
  } finally {
    freezeBuildContext();
  }
});

// Verify useSdk({ languages }) and Manifest v2 allow only unique typescript/python/go values.
test("useSdk and Manifest v2 strictly validate SDK target languages", () => {
  const validDisc = discoverProject({
    files: { "app.ts": `import { app, useSdk } from "@fused/unified-app"; export default app("a", { version: "1.0.0" }, () => { useSdk({ languages: ["typescript", "python", "go"] }); return {}; });` },
  });
  assert.deepEqual(validDisc.diagnostics, []);
  assert.deepEqual(validDisc.delivery.sdk, { languages: ["typescript", "python", "go"] });

  const invalidCases = [
    `useSdk({ languages: [] });`,
    `useSdk({ languages: ["rust"] });`,
    `useSdk({ languages: ["typescript", "typescript"] });`,
    `useSdk({ languages: ["typescript"] }); useSdk({ languages: ["go"] });`,
  ];
  for (const snippet of invalidCases) {
    const res = discoverProject({
      files: { "app.ts": `import { app, useSdk } from "@fused/unified-app"; export default app("a", { version: "1.0.0" }, () => { ${snippet} return {}; });` },
    });
    assert.ok(res.diagnostics.some((d) => d.code === "invalid_sdk_languages" || d.code === "duplicate_delivery_config"), snippet);
  }

  const base = analyzeProject({
    files: { "app.ts": `import { app } from "@fused/unified-app"; export default app("a", { version: "1.0.0" }, () => ({}));` },
    resolvedServices: [],
  }).manifest;
  for (const bad of [[], ["java"], ["go", "go"]]) {
    assert.throws(
      () => validateManifestV2({ ...base, delivery: { ...base.delivery, sdk: { languages: bad } } }),
      (err: unknown) => err instanceof ManifestV2ValidationError && err.code === "invalid_field",
    );
  }

  beginBuildContext("app");
  try {
    assert.throws(() => useSdk({ languages: [] }), /at least one/);
    assert.throws(() => useSdk({ languages: ["ruby"] }), /Invalid or duplicate/);
    assert.throws(() => useSdk({ languages: ["python", "python"] }), /Invalid or duplicate/);
    useSdk({ languages: ["typescript", "go"] });
  } finally {
    freezeBuildContext();
  }
});

// Verify publicContractDigest ignores private helpers and sdk languages, changes on public contract edits, and survives bundling.
test("publicContractDigest stays stable across private-entry and sdk-language edits and matches bundle output", async () => {
  const makeApp = (sdkLangs: string[], privateMsg: string, publicDesc: string, publicIdemp = "on", exportName = "ping") => ({
    "app.ts": `
      import { z } from "zod";
      import { app, useFunction, useSdk } from "@fused/unified-app";
      export default app("contract", { version: "1.0.0" }, () => {
        useSdk({ languages: ${JSON.stringify(sdkLangs)} });
        const slackHelper = useFunction({
          input: z.object({ msg: z.string() }),
          output: z.object({ sent: z.boolean() }),
          description: ${JSON.stringify(privateMsg)},
          execute() { return { sent: true }; },
        });
        const pub = useFunction({
          input: z.object({ id: z.string() }),
          output: z.object({ ok: z.boolean() }),
          description: ${JSON.stringify(publicDesc)},
          idempotency: ${JSON.stringify(publicIdemp)},
          execute() { void slackHelper; return { ok: true }; },
        });
        return { ${exportName}: pub };
      });
    `,
  });
  const base = analyzeProject({ files: makeApp(["typescript"], "private v1", "public v1"), resolvedServices: [] });
  const changedPrivateAndLangs = analyzeProject({ files: makeApp(["typescript", "python"], "private v2", "public v1"), resolvedServices: [] });
  assert.equal(base.manifest.delivery.publicContractDigest, changedPrivateAndLangs.manifest.delivery.publicContractDigest);
  assert.equal(
    base.manifest.delivery.publicContractDigest,
    computePublicContractDigest(base.manifest.exports, base.manifest.entries),
  );
  const changedDesc = analyzeProject({ files: makeApp(["typescript"], "private v1", "public v2"), resolvedServices: [] });
  const changedIdemp = analyzeProject({ files: makeApp(["typescript"], "private v1", "public v1", "required"), resolvedServices: [] });
  const changedName = analyzeProject({ files: makeApp(["typescript"], "private v1", "public v1", "on", "pong"), resolvedServices: [] });
  assert.notEqual(base.manifest.delivery.publicContractDigest, changedDesc.manifest.delivery.publicContractDigest);
  assert.notEqual(base.manifest.delivery.publicContractDigest, changedIdemp.manifest.delivery.publicContractDigest);
  assert.notEqual(base.manifest.delivery.publicContractDigest, changedName.manifest.delivery.publicContractDigest);

  // Confirm bundle.ts recomputes publicContractDigest over schema-swapped entries instead of keeping stale/source digests.
  const bundleWithManifest = await buildVirtualExecutionBundle({
    files: makeApp(["typescript"], "private v1", "public v1"),
    entryFile: "app.ts",
    selectedOperations: [],
    manifest: base.manifest,
    sourceSetDigest: base.discovery.sourceSetDigest,
  });
  const vmWithManifest = executeBundleInVm(bundleWithManifest.code, createMockHost(() => ({})));
  assert.equal(
    vmWithManifest.manifest.delivery.publicContractDigest,
    computePublicContractDigest(vmWithManifest.manifest.exports, vmWithManifest.manifest.entries as any),
  );
  assert.notEqual(vmWithManifest.manifest.delivery.publicContractDigest, base.manifest.delivery.publicContractDigest);
  assert.notEqual(vmWithManifest.manifest.delivery.publicContractDigest, base.discovery.sourceSetDigest);

  // Confirm explicit fallback digest is honored when no manifest is embedded.
  const fallbackBundle = await buildVirtualExecutionBundle({
    files: makeApp(["typescript"], "private v1", "public v1"),
    entryFile: "app.ts",
    selectedOperations: [],
    publicContractDigest: base.manifest.delivery.publicContractDigest,
    sourceSetDigest: base.discovery.sourceSetDigest,
  });
  const vmFallback = executeBundleInVm(fallbackBundle.code, createMockHost(() => ({})));
  assert.equal(vmFallback.manifest.delivery.publicContractDigest, base.manifest.delivery.publicContractDigest);

  // Confirm no-manifest fallback without explicit digest computes over emitted entries instead of sourceSetDigest.
  const fallbackComputed = await buildVirtualExecutionBundle({
    files: makeApp(["typescript"], "private v1", "public v1"),
    entryFile: "app.ts",
    selectedOperations: [],
    sourceSetDigest: base.discovery.sourceSetDigest,
  });
  const vmComputed = executeBundleInVm(fallbackComputed.code, createMockHost(() => ({})));
  assert.equal(
    vmComputed.manifest.delivery.publicContractDigest,
    computePublicContractDigest(vmComputed.manifest.exports, vmComputed.manifest.entries as any),
  );
  assert.notEqual(vmComputed.manifest.delivery.publicContractDigest, base.discovery.sourceSetDigest);
});

// Verify ServiceRef Proxy blocks prototype/control/legacy keys and rejects forged native_op objects.
test("wrapServiceRef blocks reserved/prototype keys and isNativeOperationRef rejects forged plain objects", () => {
  const blocked = [
    "__proto__",
    "constructor",
    "prototype",
    "then",
    "toJSON",
    "toString",
    "valueOf",
    "hasOwnProperty",
    "__defineGetter__",
    "__defineSetter__",
    "__lookupGetter__",
    "__lookupSetter__",
  ];
  beginBuildContext("app");
  let jira;
  try {
    jira = useService("@public/jira");
  } finally {
    freezeBuildContext();
  }
  for (const key of blocked) {
    assert.equal(jira[key], undefined, `expected ${key} to be blocked on ServiceRef`);
  }
  const authentic = jira.getIssue;
  assert.equal(isNativeOperationRef(authentic), true);
  assert.equal(Object.isFrozen(authentic), true);
  const forged = { kind: "native_op", service: "@public/jira", operation: "getIssue" };
  assert.equal(isNativeOperationRef(forged), false);
  assert.throws(
    () => app("forged", { version: "1.0.0" }, () => ({ bad: forged })),
    /useFunction\(\) result/,
  );
});

// Verify pure ES2020 sha256Hex matches Node crypto across empty, ASCII, multi-block, and UTF-8 inputs.
test("pure ES2020 sha256Hex matches node:crypto across representative inputs", () => {
  const samples = [
    "",
    "abc",
    "a".repeat(55),
    "a".repeat(56),
    "a".repeat(128),
    "Fused canonical digest 🚀 — café",
  ];
  for (const sample of samples) {
    const expected = createHash("sha256").update(sample, "utf8").digest("hex");
    assert.equal(sha256Hex(sample), expected, `sha256 mismatch for length ${sample.length}`);
  }
});

// Verify invalid literal useApp args emit diagnostics and failed export leaves do not poison sdkNames.
test("useApp rejects invalid literal arguments and failed export leaves do not reserve sdkNames", () => {
  const appDisc = discoverProject({
    files: {
      "app.ts": `
        import { app, useApp } from "@fused/unified-app";
        export default app("bad-use-app", { version: "1.0.0" }, () => {
          useApp(123 as any);
          useApp({ version: "1.0.0" } as any);
          return {};
        });
      `,
    },
  });
  assert.equal(appDisc.diagnostics.filter((d) => d.code === "invalid_app_ref").length, 2);

  const exportDisc = discoverProject({
    files: {
      "app.ts": `
        import { app } from "@fused/unified-app";
        import { useService } from "@fused/services";
        export default app("no-poison", { version: "1.0.0" }, () => {
          const jira = useService("@public/jira");
          return {
            get_issue: 123,
            getIssue: jira.getIssue,
          };
        });
      `,
    },
  });
  assert.equal(exportDisc.diagnostics.filter((d) => d.code === "invalid_export_leaf").length, 1);
  assert.equal(exportDisc.diagnostics.filter((d) => d.code === "sdk_name_collision").length, 0);
  assert.equal(exportDisc.exports["getIssue"], "entry_getIssue");
});

// Verify no-manifest fallback bundling supports native-only and mixed apps with valid Manifest v2.
test("no-manifest fallback bundle emits valid Manifest v2 for native-only and mixed apps", async () => {
  const files = {
    "app.ts": `
      import { z } from "zod";
      import { app, useFunction } from "@fused/unified-app";
      import { useService } from "@fused/services";
      export default app("mixed-fallback", { version: "1.0.0" }, () => {
        const jira = useService("@public/jira");
        const escalate = useFunction({
          input: z.object({ key: z.string() }),
          output: z.object({ ok: z.boolean() }),
          execute() { return { ok: true }; },
        });
        return { getIssue: jira.getIssue, escalate };
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [jiraService()] });
  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
    sourceSetDigest: analyzed.discovery.sourceSetDigest,
  });
  const vmApp = executeBundleInVm(bundle.code, createMockHost(() => ({})));
  const manifest = validateManifestV2(JSON.parse(JSON.stringify(vmApp.manifest)));
  assert.equal(manifest.entries.length, 2);
  assert.equal(manifest.operations.length, 1);
  assert.equal(manifest.services.length, 1);
  assert.equal(manifest.entries.find((e) => e.id === "entry_getIssue")?.kind, "native");
  assert.equal(manifest.entries.find((e) => e.id === "entry_getIssue")?.nativeOperationId, "op_1");
  assert.equal(
    manifest.delivery.publicContractDigest,
    computePublicContractDigest(manifest.exports, manifest.entries),
  );
  assert.notEqual(manifest.delivery.publicContractDigest, analyzed.discovery.sourceSetDigest);

  // Also confirm native-only fallback without pinnedOperations keeps exports non-dangling.
  const nativeOnly = {
    "app.ts": `
      import { app } from "@fused/unified-app";
      import { useService } from "@fused/services";
      export default app("native-fallback", { version: "1.0.0" }, () => {
        const jira = useService("@public/jira");
        return { getIssue: jira.getIssue };
      });
    `,
  };
  const nativeBundle = await buildVirtualExecutionBundle({
    files: nativeOnly,
    entryFile: "app.ts",
    selectedOperations: [],
  });
  const nativeVm = executeBundleInVm(nativeBundle.code, createMockHost(() => ({})));
  const nativeManifest = validateManifestV2(JSON.parse(JSON.stringify(nativeVm.manifest)));
  assert.equal(nativeManifest.entries.length, 1);
  assert.equal(nativeManifest.entries[0].kind, "native");
  assert.equal(nativeManifest.exports["getIssue"], "entry_getIssue");
  assert.equal(nativeManifest.entries[0].stepRecovery, undefined);
});

// Verify useFunction emits invalid_idempotency on bogus literals instead of silently ignoring them.
test("discoverProject rejects invalid useFunction idempotency and non-boolean stepRecovery", () => {
  const bogusIdemp = discoverProject({
    files: {
      "app.ts": `
        import * as z from "zod/mini";
        import { app, useFunction } from "@fused/unified-app";
        export default app("bad-idemp", { version: "1.0.0" }, () => ({
          run: useFunction({
            idempotency: "bogus" as "on",
            input: z.object({}),
            output: z.object({ ok: z.boolean() }),
            execute: () => ({ ok: true }),
          }),
        }));
      `,
    },
  });
  assert.ok(bogusIdemp.diagnostics.some((d) => d.code === "invalid_idempotency"));

  const badStep = discoverProject({
    files: {
      "app.ts": `
        import * as z from "zod/mini";
        import { app, useFunction } from "@fused/unified-app";
        export default app("bad-step", { version: "1.0.0" }, () => ({
          run: useFunction({
            stepRecovery: "yes" as unknown as boolean,
            input: z.object({}),
            output: z.object({ ok: z.boolean() }),
            execute: () => ({ ok: true }),
          }),
        }));
      `,
    },
  });
  assert.ok(badStep.diagnostics.some((d) => d.code === "invalid_recovery"));
  assert.throws(() => useFunction({
    stepRecovery: "yes" as unknown as boolean,
    input: z.object({}),
    output: z.object({}),
    execute: () => ({}),
  }), /stepRecovery/);
});

// Verify runtime useFunction() defaults stepRecovery to true with bounded automatic recovery and supports opt-outs.
test("useFunction runtime lowers stepRecovery defaults, overrides, manual snapshot opt-out, and explicit false", () => {
  const built = app("recovery-defaults", { version: "1.0.0" }, () => ({
    autoDefault: useFunction({
      input: z.object({}),
      output: z.object({ ok: z.boolean() }),
      execute: () => ({ ok: true }),
    }),
    withOverride: useFunction({
      recovery: { maxAttempts: 5 },
      input: z.object({}),
      output: z.object({ ok: z.boolean() }),
      execute: () => ({ ok: true }),
    }),
    manualSnapshot: useFunction({
      snapshot: false,
      recovery: { mode: "manual", maxAttempts: 2, backoffSeconds: 10 },
      input: z.object({}),
      output: z.object({ ok: z.boolean() }),
      execute: () => ({ ok: true }),
    }),
    disabled: useFunction({
      stepRecovery: false,
      input: z.object({}),
      output: z.object({ ok: z.boolean() }),
      execute: () => ({ ok: true }),
    }),
  }));
  const def = built.entries[built.exports.autoDefault];
  assert.equal(def.stepRecovery, true);
  assert.equal(def.snapshot, true);
  assert.deepEqual(def.recovery, { mode: "automatic", maxAttempts: 3, backoffSeconds: 5 });

  const override = built.entries[built.exports.withOverride];
  assert.equal(override.stepRecovery, true);
  assert.equal(override.snapshot, true);
  assert.deepEqual(override.recovery, { mode: "automatic", maxAttempts: 5, backoffSeconds: 5 });

  const manual = built.entries[built.exports.manualSnapshot];
  assert.equal(manual.stepRecovery, false);
  assert.equal(manual.snapshot, false);
  assert.deepEqual(manual.recovery, { mode: "manual", maxAttempts: 2, backoffSeconds: 10 });

  const disabled = built.entries[built.exports.disabled];
  assert.equal(disabled.stepRecovery, false);
  assert.equal(disabled.snapshot, false);
  assert.equal(disabled.recovery, undefined);
});

// Verify analyzeProject and bundle fallback manifests lower stepRecovery identically and exclude native entries.
test("analyzeProject and bundle preserve stepRecovery lowering for function entries only", async () => {
  const files = {
    "app.ts": `
      import * as z from "zod/mini";
      import { app, useFunction } from "@fused/unified-app";
      import { useService } from "@fused/services";
      export default app("step-recovery-v2", { version: "1.0.0" }, () => {
        const jira = useService("@public/jira");
        const autoFn = useFunction({
          input: z.object({}),
          output: z.object({ ok: z.boolean() }),
          execute: () => ({ ok: true }),
        });
        const overrideFn = useFunction({
          recovery: { maxAttempts: 4 },
          input: z.object({}),
          output: z.object({ ok: z.boolean() }),
          execute: () => ({ ok: true }),
        });
        const manualFn = useFunction({
          snapshot: false,
          recovery: { mode: "manual", maxAttempts: 2, backoffSeconds: 8 },
          input: z.object({}),
          output: z.object({ ok: z.boolean() }),
          execute: () => ({ ok: true }),
        });
        const offFn = useFunction({
          stepRecovery: false,
          input: z.object({}),
          output: z.object({ ok: z.boolean() }),
          execute: () => ({ ok: true }),
        });
        return { autoFn, overrideFn, manualFn, offFn, getIssue: jira.getIssue };
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [jiraService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  const byId = new Map(analyzed.manifest.entries.map((entry) => [entry.id, entry]));
  assert.equal(byId.get("entry_autoFn")?.stepRecovery, true);
  assert.equal(byId.get("entry_autoFn")?.snapshot, true);
  assert.deepEqual(byId.get("entry_autoFn")?.recovery, { mode: "automatic", maxAttempts: 3, backoffSeconds: 5 });
  assert.deepEqual(byId.get("entry_overrideFn")?.recovery, { mode: "automatic", maxAttempts: 4, backoffSeconds: 5 });
  assert.equal(byId.get("entry_manualFn")?.stepRecovery, false);
  assert.equal(byId.get("entry_manualFn")?.snapshot, false);
  assert.equal(byId.get("entry_offFn")?.stepRecovery, false);
  assert.equal(byId.get("entry_offFn")?.snapshot, false);
  assert.equal(byId.get("entry_getIssue")?.stepRecovery, undefined);

  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
  });
  const vmApp = executeBundleInVm(bundle.code, createMockHost(() => ({})));
  const vmManifest = validateManifestV2(JSON.parse(JSON.stringify(vmApp.manifest)));
  const vmById = new Map(vmManifest.entries.map((entry) => [entry.id, entry]));
  assert.equal(vmById.get("entry_autoFn")?.stepRecovery, true);
  assert.equal(vmById.get("entry_offFn")?.stepRecovery, false);
  assert.equal(vmById.get("entry_offFn")?.snapshot, false);
  assert.equal(vmById.get("entry_getIssue")?.stepRecovery, undefined);
});

// Verify functions calling nested apps via useApp downgrade implicit stepRecovery defaults,
// preserve explicit stepRecovery: true / snapshot: true for Engine rejection, and align bundled runtime entries.
test("useApp callers downgrade implicit stepRecovery while preserving explicit opt-ins and bundle alignment", async () => {
  const files = {
    "app.ts": `
      import * as z from "zod/mini";
      import { app, useApp, useFunction } from "@fused/unified-app";
      export default app("nested-recovery", { version: "1.0.0" }, () => {
        const dir = useApp("directory@1");
        const implicitApp = useFunction({
          input: z.object({ id: z.string() }),
          output: z.object({ ok: z.boolean() }),
          async execute({ input }) {
            await (dir.lookup as (arg: { id: string }) => Promise<unknown>)({ id: input.id });
            return { ok: true };
          },
        });
        const implicitAppWithUndefinedRecovery = useFunction({
          recovery: undefined,
          input: z.object({ id: z.string() }),
          output: z.object({ ok: z.boolean() }),
          async execute({ input }) {
            await (dir.lookup as (arg: { id: string }) => Promise<unknown>)({ id: input.id });
            return { ok: true };
          },
        });
        const implicitAppWithRecovery = useFunction({
          recovery: { maxAttempts: 5 },
          input: z.object({ id: z.string() }),
          output: z.object({ ok: z.boolean() }),
          async execute({ input }) {
            await (dir.lookup as (arg: { id: string }) => Promise<unknown>)({ id: input.id });
            return { ok: true };
          },
        });
        const explicitApp = useFunction({
          stepRecovery: true,
          input: z.object({ id: z.string() }),
          output: z.object({ ok: z.boolean() }),
          async execute({ input }) {
            await (dir.lookup as (arg: { id: string }) => Promise<unknown>)({ id: input.id });
            return { ok: true };
          },
        });
        const explicitSnapshotApp = useFunction({
          snapshot: true,
          recovery: { mode: "automatic", maxAttempts: 2, backoffSeconds: 4 },
          input: z.object({ id: z.string() }),
          output: z.object({ ok: z.boolean() }),
          async execute({ input }) {
            await (dir.lookup as (arg: { id: string }) => Promise<unknown>)({ id: input.id });
            return { ok: true };
          },
        });
        const ordinaryFn = useFunction({
          input: z.object({}),
          output: z.object({ ok: z.boolean() }),
          execute: () => ({ ok: true }),
        });
        return { implicitApp, implicitAppWithUndefinedRecovery, implicitAppWithRecovery, explicitApp, explicitSnapshotApp, ordinaryFn };
      });
    `,
  };
  const analyzed = analyzeProject({
    files,
    resolvedServices: [],
    resolvedApps: [{
      localId: "dir",
      name: "directory",
      targetFamilyId: "33333333-3333-4333-8333-000000000101",
      versionConstraint: "1",
      contractDigest: `sha256:${"f".repeat(64)}`,
      exports: { lookup: { inputSchema: { type: "object" }, outputSchema: { type: "object" } } },
    }],
  });
  assert.deepEqual(analyzed.diagnostics, []);
  const byId = new Map(analyzed.manifest.entries.map((entry) => [entry.id, entry]));

  // Implicit useApp caller is downgraded to non-recoverable without an auto-synthesized policy.
  assert.equal(byId.get("entry_implicitApp")?.stepRecovery, false);
  assert.equal(byId.get("entry_implicitApp")?.snapshot, false);
  assert.equal(byId.get("entry_implicitApp")?.recovery, undefined);
  assert.deepEqual(byId.get("entry_implicitApp")?.calledAppExports, ["dir.lookup"]);

  // Implicit useApp caller with explicit `recovery: undefined` is treated as omitted and omits auto-synthesized defaults.
  assert.equal(byId.get("entry_implicitAppWithUndefinedRecovery")?.stepRecovery, false);
  assert.equal(byId.get("entry_implicitAppWithUndefinedRecovery")?.snapshot, false);
  assert.equal(byId.get("entry_implicitAppWithUndefinedRecovery")?.recovery, undefined);

  // Implicit useApp caller with an authored recovery block keeps only that explicit policy.
  assert.equal(byId.get("entry_implicitAppWithRecovery")?.stepRecovery, false);
  assert.equal(byId.get("entry_implicitAppWithRecovery")?.snapshot, false);
  assert.deepEqual(byId.get("entry_implicitAppWithRecovery")?.recovery, { mode: "automatic", maxAttempts: 5, backoffSeconds: 5 });

  // Explicit stepRecovery: true and snapshot: true remain enabled so Engine plan rejects them.
  assert.equal(byId.get("entry_explicitApp")?.stepRecovery, true);
  assert.equal(byId.get("entry_explicitApp")?.snapshot, true);
  assert.equal(byId.get("entry_explicitSnapshotApp")?.stepRecovery, true);
  assert.equal(byId.get("entry_explicitSnapshotApp")?.snapshot, true);

  // Ordinary functions without nested app calls keep default automatic step recovery.
  assert.equal(byId.get("entry_ordinaryFn")?.stepRecovery, true);
  assert.equal(byId.get("entry_ordinaryFn")?.snapshot, true);
  assert.deepEqual(byId.get("entry_ordinaryFn")?.recovery, { mode: "automatic", maxAttempts: 3, backoffSeconds: 5 });

  // Bundled runtime entries must align with the embedded analyzed manifest (including omitted recovery).
  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: [],
    selectedAppExports: analyzed.admittedAppExports,
    manifest: analyzed.manifest,
    sourceSetDigest: analyzed.discovery.sourceSetDigest,
  });
  let snapshotLoadCount = 0;
  const host = createMockHost(
    () => null,
    {
      // Count explicit snapshot loads to confirm executeWithSnapshot received the aligned flag.
      loadSnapshot: () => {
        snapshotLoadCount += 1;
        return "null";
      },
    },
  );
  const vmApp = executeBundleInVm(bundle.code, host);
  const rtImplicit = vmApp.app.entries["entry_implicitApp"] as typeof vmApp.app.entries[string] & {
    stepRecovery?: boolean;
    snapshot?: boolean;
    recovery?: { mode: string; maxAttempts: number; backoffSeconds: number };
  };
  assert.equal(rtImplicit.stepRecovery, false);
  assert.equal(rtImplicit.snapshot, false);
  assert.equal(rtImplicit.recovery, undefined);
  const rtOrdinary = vmApp.app.entries["entry_ordinaryFn"] as typeof rtImplicit;
  assert.equal(rtOrdinary.stepRecovery, true);
  assert.equal(rtOrdinary.snapshot, true);
  // Clone across the VM realm boundary so deepStrictEqual compares plain host prototypes.
  assert.deepEqual(JSON.parse(JSON.stringify(rtOrdinary.recovery)), { mode: "automatic", maxAttempts: 3, backoffSeconds: 5 });

  // Executing the downgraded entry must invoke snapshot: "load" (manual/non-checkpointed path)
  // before reaching the mocked nested app handle.
  await assert.rejects(rtImplicit.execute({ input: { id: "u1" } }));
  assert.equal(snapshotLoadCount, 1);

  // Executing the ordinary entry must stay on automatic checkpoint mode without calling snapshot: "load".
  snapshotLoadCount = 0;
  // Clone across the VM realm boundary so deepStrictEqual compares plain host prototypes.
  assert.deepEqual(JSON.parse(JSON.stringify(await rtOrdinary.execute({ input: {} }))), { ok: true });
  assert.equal(snapshotLoadCount, 0);
});

// Verify literal `recovery: undefined` behaves as absent for snapshot coupling and manual opt-out rules.
test("literal recovery: undefined is treated as absent for snapshot coupling and stepRecovery", () => {
  const diagProject = discoverProject({
    files: {
      "app.ts": `
        import * as z from "zod/mini";
        import { app, useFunction } from "@fused/unified-app";
        export default app("undef-recovery-diag", { version: "1.0.0" }, () => {
          const badSnap = useFunction({
            snapshot: true,
            recovery: undefined,
            input: z.object({}),
            output: z.object({ ok: z.boolean() }),
            execute: () => ({ ok: true }),
          });
          return { badSnap };
        });
      `,
    },
  });
  assert.ok(
    diagProject.diagnostics.some((d) => d.code === "snapshot_without_recovery"),
    `expected snapshot_without_recovery diagnostic, got ${JSON.stringify(diagProject.diagnostics)}`,
  );

  const analyzed = analyzeProject({
    files: {
      "app.ts": `
        import * as z from "zod/mini";
        import { app, useFunction } from "@fused/unified-app";
        export default app("undef-recovery-ok", { version: "1.0.0" }, () => {
          const snapFalseUndef = useFunction({
            snapshot: false,
            recovery: undefined,
            input: z.object({}),
            output: z.object({ ok: z.boolean() }),
            execute: () => ({ ok: true }),
          });
          return { snapFalseUndef };
        });
      `,
    },
    resolvedServices: [],
  });
  assert.deepEqual(analyzed.diagnostics, []);
  const entry = analyzed.manifest.entries.find((e) => e.id === "entry_snapFalseUndef");
  assert.equal(entry?.stepRecovery, true);
  assert.equal(entry?.snapshot, true);
  assert.deepEqual(entry?.recovery, { mode: "automatic", maxAttempts: 3, backoffSeconds: 5 });
});

// Verify useConnect wraps input with account.reject(reason) returning a clean structured rejection in VM.
test("useConnect discovers, analyzes, bundles, and executes account.reject cleanly in VM", async () => {
  const files = {
    "app.ts": `
      import { app } from "@fused/unified-app";
      import { useService, useConnect } from "@fused/services";
      import { fused } from "@fused/operations";
      export default app("connect-app", { version: "1.0.0" }, () => {
        const stripe = useService("@public/stripe");
        useConnect(stripe, async (account: any) => {
          if (account.status === "deactivated") {
            return account.reject("deactivated");
          }
          await fused.stripe.listCustomers({});
          return { accepted: true, id: account.id };
        });
        return {};
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [sampleService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.equal(analyzed.manifest.lifecycle.length, 1);
  assert.equal(analyzed.manifest.lifecycle[0].phase, "connect");
  assert.equal(analyzed.manifest.lifecycle[0].handlerEntryId, "entry_lc_connect_1");
  assert.deepEqual(analyzed.manifest.lifecycle[0].operationIds, ["op_list"]);
  assert.equal(analyzed.manifest.entries.find((e) => e.id === "entry_lc_connect_1")?.kind, "lifecycle");

  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
    manifest: analyzed.manifest,
    sourceSetDigest: analyzed.discovery.sourceSetDigest,
  });
  const vmApp = executeBundleInVm(bundle.code, createMockHost(() => ({})));
  const entry = vmApp.app.entries["entry_lc_connect_1"];
  assert.equal(entry.kind, "lifecycle");
  const rejected = await entry.execute({ input: { id: "acct_1", status: "deactivated" } });
  // Clone across VM realm boundary before deep comparison against host prototypes.
  assert.deepEqual(JSON.parse(JSON.stringify(rejected)), { rejected: true, reason: "deactivated" });
  const accepted = await entry.execute({ input: { id: "acct_2", status: "active" } });
  assert.deepEqual(JSON.parse(JSON.stringify(accepted)), { accepted: true, id: "acct_2" });
});

// Verify useWebhook separates register/remove into distinct private lifecycle entries and executes both in VM.
test("useWebhook analyzes separate register and remove entries with distinct operationIds and executes in VM", async () => {
  const files = {
    "app.ts": `
      import { app } from "@fused/unified-app";
      import { useService, useWebhook } from "@fused/services";
      import { fused } from "@fused/operations";
      export default app("webhook-app", { version: "1.0.0" }, () => {
        const stripe = useService("@public/stripe");
        useWebhook(stripe, {
          async register(ctx: any) {
            await fused.stripe.createCustomer({ url: ctx.url });
            return { hookId: "wh_1" };
          },
          async remove(ctx: any) {
            await fused.stripe.listCustomers({ hookId: ctx.hookId });
            return { removed: true };
          },
        });
        return {};
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [sampleService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.equal(analyzed.manifest.lifecycle.length, 2);
  const reg = analyzed.manifest.lifecycle.find((l) => l.phase === "webhook_register");
  const rem = analyzed.manifest.lifecycle.find((l) => l.phase === "webhook_remove");
  assert.equal(reg?.handlerEntryId, "entry_lc_webhook_register_1");
  assert.deepEqual(reg?.operationIds, ["op_create"]);
  assert.equal(rem?.handlerEntryId, "entry_lc_webhook_remove_2");
  assert.deepEqual(rem?.operationIds, ["op_list"]);
  assert.notEqual(reg?.handlerEntryId, rem?.handlerEntryId);

  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
    manifest: analyzed.manifest,
    sourceSetDigest: analyzed.discovery.sourceSetDigest,
  });
  const vmApp = executeBundleInVm(bundle.code, createMockHost(() => ({})));
  const regOut = await vmApp.app.entries["entry_lc_webhook_register_1"].execute({ input: { url: "https://example.test/hook" } });
  const remOut = await vmApp.app.entries["entry_lc_webhook_remove_2"].execute({ input: { hookId: "wh_1" } });
  assert.deepEqual(JSON.parse(JSON.stringify(regOut)), { hookId: "wh_1" });
  assert.deepEqual(JSON.parse(JSON.stringify(remOut)), { removed: true });
});

// Verify reversed { remove, register } key order still emits register before remove to match services.ts IDs.
test("useWebhook with reversed { remove, register } order produces identical IDs in analysis and runtime", async () => {
  const files = {
    "app.ts": `
      import { app } from "@fused/unified-app";
      import { useService, useWebhook } from "@fused/services";
      import { fused } from "@fused/operations";
      export default app("webhook-reversed", { version: "1.0.0" }, () => {
        const stripe = useService("@public/stripe");
        useWebhook(stripe, {
          async remove(ctx: any) {
            await fused.stripe.listCustomers({ hookId: ctx.hookId });
            return { removed: true };
          },
          async register(ctx: any) {
            await fused.stripe.createCustomer({ url: ctx.url });
            return { hookId: "wh_rev" };
          },
        });
        return {};
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [sampleService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.equal(analyzed.manifest.lifecycle.length, 2);
  assert.equal(analyzed.manifest.lifecycle[0].phase, "webhook_register");
  assert.equal(analyzed.manifest.lifecycle[0].handlerEntryId, "entry_lc_webhook_register_1");
  assert.deepEqual(analyzed.manifest.lifecycle[0].operationIds, ["op_create"]);
  assert.equal(analyzed.manifest.lifecycle[1].phase, "webhook_remove");
  assert.equal(analyzed.manifest.lifecycle[1].handlerEntryId, "entry_lc_webhook_remove_2");
  assert.deepEqual(analyzed.manifest.lifecycle[1].operationIds, ["op_list"]);

  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
    manifest: analyzed.manifest,
    sourceSetDigest: analyzed.discovery.sourceSetDigest,
  });
  const vmApp = executeBundleInVm(bundle.code, createMockHost(() => ({})));
  const regOut = await vmApp.app.entries["entry_lc_webhook_register_1"].execute({ input: { url: "https://example.test/hook" } });
  const remOut = await vmApp.app.entries["entry_lc_webhook_remove_2"].execute({ input: { hookId: "wh_rev" } });
  assert.deepEqual(JSON.parse(JSON.stringify(regOut)), { hookId: "wh_rev" });
  assert.deepEqual(JSON.parse(JSON.stringify(remOut)), { removed: true });
});

// Verify custom JS webhook verifiers are rejected both at runtime and during Pass 1 AST discovery.
test("useWebhook rejects custom verify hook at runtime and in Pass 1 with custom_webhook_verifier_forbidden", () => {
  const expectedMsg = "Custom JavaScript webhook signature verifiers are not allowed; Engine owns verification via signature_policy";
  const disc = discoverProject({
    files: {
      "app.ts": `
        import { app } from "@fused/unified-app";
        import { useService, useWebhook } from "@fused/services";
        export default app("bad-verify", { version: "1.0.0" }, () => {
          const stripe = useService("@public/stripe");
          useWebhook(stripe, {
            register: () => ({ ok: true }),
            verify: () => true,
          } as any);
          return {};
        });
      `,
    },
  });
  const diag = disc.diagnostics.find((d) => d.code === "custom_webhook_verifier_forbidden");
  assert.ok(diag, `expected custom_webhook_verifier_forbidden diagnostic, got ${JSON.stringify(disc.diagnostics)}`);
  assert.equal(diag.message, expectedMsg);
  assert.deepEqual(disc.lifecycle.map((l) => l.phase), ["webhook_register"]);

  beginBuildContext("app");
  try {
    assert.throws(
      () => useWebhook("@public/stripe", { verify: () => true } as any),
      (err: unknown) => err instanceof Error && err.message === expectedMsg,
    );
    // Own verify property must be rejected even when its value is undefined to match Pass 1 discovery.
    assert.throws(
      () => useWebhook("@public/stripe", { register: () => ({ ok: true }), verify: undefined } as any),
      (err: unknown) => err instanceof Error && err.message === expectedMsg,
    );
  } finally {
    freezeBuildContext();
  }
});

// Verify useEvent supports default trg_1 and explicit stable { id } with 4-arg AST tracing and duplicate rejection.
test("useEvent supports default and stable trigger IDs, rejects duplicates, traces 4-arg callbacks, and executes in VM", async () => {
  const files = {
    "app.ts": `
      import { app, useEvent } from "@fused/unified-app";
      import { useService } from "@fused/services";
      import { fused } from "@fused/operations";
      export default app("events-app", { version: "1.0.0" }, () => {
        const stripe = useService("@public/stripe");
        useEvent(stripe, "customer.created", async (evt: any) => {
          await fused.stripe.listCustomers({});
          return { kind: "default", id: evt.id };
        });
        useEvent(stripe, "invoice.paid", { id: "ticket_created" }, async (evt: any) => {
          await fused.stripe.createCustomer({ email: evt.email });
          return { kind: "stable", email: evt.email };
        });
        return {};
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [sampleService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.equal(analyzed.manifest.triggers.length, 2);
  const defTrg = analyzed.manifest.triggers[0];
  const stableTrg = analyzed.manifest.triggers[1];
  assert.equal(defTrg.id, "trg_1");
  assert.equal(defTrg.handlerEntryId, "entry_trg_1");
  assert.deepEqual(defTrg.operationIds, ["op_list"]);
  assert.equal(stableTrg.id, "ticket_created");
  assert.equal(stableTrg.handlerEntryId, "entry_ticket_created");
  assert.deepEqual(stableTrg.operationIds, ["op_create"]);

  // Duplicate trigger IDs must fail in both Pass 1 AST discovery and runtime.
  const dupDisc = discoverProject({
    files: {
      "app.ts": `
        import { app, useEvent } from "@fused/unified-app";
        export default app("dup-events", { version: "1.0.0" }, () => {
          useEvent("@public/stripe", "a", { id: "dup_id" }, () => ({}));
          useEvent("@public/stripe", "b", { id: "dup_id" }, () => ({}));
          useEvent("@public/stripe", "c", { id: "bad.id" }, () => ({}));
          return {};
        });
      `,
    },
  });
  assert.ok(dupDisc.diagnostics.some((d) => d.code === "duplicate_trigger_id"));
  assert.ok(dupDisc.diagnostics.some((d) => d.code === "invalid_trigger_id"));

  assert.throws(() => app("dup-rt", { version: "1.0.0" }, () => {
    useEvent("@public/stripe", "a", { id: "dup_id" }, () => ({}));
    useEvent("@public/stripe", "b", { id: "dup_id" }, () => ({}));
    return {};
  }), /Duplicate useEvent trigger id/);
  assert.throws(() => app("bad-id-rt", { version: "1.0.0" }, () => {
    useEvent("@public/stripe", "a", { id: "bad.id" }, () => ({}));
    return {};
  }), /valid non-empty identifier/);

  // Bundle with analyzed manifest and execute both trigger entries inside the VM.
  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
    manifest: analyzed.manifest,
    sourceSetDigest: analyzed.discovery.sourceSetDigest,
  });
  const vmApp = executeBundleInVm(bundle.code, createMockHost(() => ({})));
  const out1 = await vmApp.app.entries["entry_trg_1"].execute({ input: { id: "evt_1" } });
  const out2 = await vmApp.app.entries["entry_ticket_created"].execute({ input: { email: "a@b.test" } });
  assert.deepEqual(JSON.parse(JSON.stringify(out1)), { kind: "default", id: "evt_1" });
  assert.deepEqual(JSON.parse(JSON.stringify(out2)), { kind: "stable", email: "a@b.test" });

  // No-manifest fallback bundle must also emit matching trigger/lifecycle entries and bindings.
  const fallbackBundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: analyzed.admittedOperations,
  });
  const fallbackVm = executeBundleInVm(fallbackBundle.code, createMockHost(() => ({})));
  const fallbackManifest = validateManifestV2(JSON.parse(JSON.stringify(fallbackVm.manifest)));
  assert.deepEqual(fallbackManifest.triggers.map((t) => t.id), ["trg_1", "ticket_created"]);
  assert.deepEqual(fallbackManifest.entries.map((e) => e.id).sort(), ["entry_ticket_created", "entry_trg_1"]);

  // No-manifest fallback bundle with useConnect and useWebhook must emit valid svc_* serviceLocalId references.
  const hookFiles = {
    "app.ts": `
      import { app } from "@fused/unified-app";
      import { useService, useConnect, useWebhook } from "@fused/services";
      import { fused } from "@fused/operations";
      export default app("fallback-hooks", { version: "1.0.0" }, () => {
        const stripe = useService("@public/stripe");
        useConnect(stripe, async (account: any) => {
          await fused.stripe.listCustomers({});
          return { ok: Boolean(account?.id) };
        });
        useWebhook(stripe, {
          remove: async () => ({ removed: true }),
          register: async () => ({ hookId: "wh_fb" }),
        });
        return {};
      });
    `,
  };
  const hookAnalyzed = analyzeProject({ files: hookFiles, resolvedServices: [sampleService()] });
  assert.deepEqual(hookAnalyzed.diagnostics, []);
  const hookFallbackBundle = await buildVirtualExecutionBundle({
    files: hookFiles,
    entryFile: "app.ts",
    selectedOperations: hookAnalyzed.admittedOperations,
  });
  const hookFallbackVm = executeBundleInVm(hookFallbackBundle.code, createMockHost(() => ({})));
  const hookFallbackManifest = validateManifestV2(JSON.parse(JSON.stringify(hookFallbackVm.manifest)));
  assert.equal(hookFallbackManifest.services.length, 1);
  assert.equal(hookFallbackManifest.services[0].localId, "svc_1");
  assert.equal(hookFallbackManifest.services[0].serviceKey, "@public/stripe");
  assert.deepEqual(
    hookFallbackManifest.lifecycle.map((l) => [l.phase, l.serviceLocalId, l.handlerEntryId]),
    [
      ["connect", "svc_1", "entry_lc_connect_1"],
      ["webhook_register", "svc_1", "entry_lc_webhook_register_2"],
      ["webhook_remove", "svc_1", "entry_lc_webhook_remove_3"],
    ],
  );

  // Unpinned lifecycle service in a no-manifest fallback bundle must fail loudly instead of emitting dangling IDs.
  const unpinnedFallbackBundle = await buildVirtualExecutionBundle({
    files: hookFiles,
    entryFile: "app.ts",
    selectedOperations: [],
    skipTypecheck: true,
  });
  const unpinnedVm = executeBundleInVm(unpinnedFallbackBundle.code, createMockHost(() => ({})));
  assert.throws(
    () => unpinnedVm.manifest,
    /Lifecycle hook references unpinned service: @public\/stripe/,
  );

  // Cross-namespace entry ID collisions between exports, triggers, and lifecycle hooks must fail loudly in app().
  assert.throws(() => app("collision-fn-trg", { version: "1.0.0" }, () => {
    useEvent("@public/stripe", "evt", { id: "ping" }, () => ({ ok: true }));
    return {
      ping: useFunction({
        input: z.object({}),
        output: z.object({ ok: z.boolean() }),
        execute: () => ({ ok: true }),
      }),
    };
  }), /Duplicate entry ID "entry_ping" across exports, triggers, and lifecycle hooks/);
  assert.throws(() => app("collision-trg-lc", { version: "1.0.0" }, () => {
    useConnect("@public/stripe", () => ({ ok: true }));
    useEvent("@public/stripe", "evt", { id: "lc_connect_1" }, () => ({ ok: true }));
    return {};
  }), /Duplicate entry ID "entry_lc_connect_1" across exports, triggers, and lifecycle hooks/);
});

// Build a Jira resolved service fixture containing read and write operations for cache policy tests.
function sampleJiraService(): ResolvedServiceContract {
  return {
    localId: "jira",
    serviceKey: "@public/jira",
    serviceId: "22222222-2222-4222-8222-000000000101",
    serviceVersionId: "22222222-2222-4222-8222-000000000201",
    contractDigest: `sha256:${"b".repeat(64)}`,
    compiledPolicy: { timeoutMs: 5000 },
    operations: [
      { id: "op_jira_get", operation: "getIssue", stableKey: "rest:GET:/issues/{id}", endpointId: "22222222-2222-4222-8222-000000000301", protocol: "rest", contractDigest: `sha256:${"4".repeat(64)}` },
      { id: "op_jira_update", operation: "updateIssue", stableKey: "rest:POST:/issues/{id}", endpointId: "22222222-2222-4222-8222-000000000302", protocol: "rest", contractDigest: `sha256:${"5".repeat(64)}` },
      { id: "op_jira_delete", operation: "deleteIssue", stableKey: "rest:DELETE:/issues/{id}", endpointId: "22222222-2222-4222-8222-000000000303", protocol: "rest", contractDigest: `sha256:${"6".repeat(64)}` },
    ],
  };
}

// Verify cache(ttl, { stale, clearedBy }) compiles into compiledPolicy.cache without granting authority for clearedBy targets.
test("cache policy compiles staleMs and clearedBy without expanding admitted operations", () => {
  const ctx = beginBuildContext("app");
  try {
    const policy = cache("5m", { stale: "10m", clearedBy: ["updateIssue"] });
    assert.equal(policy.ttlMs, 300_000);
    assert.equal(policy.staleMs, 600_000);
    assert.deepEqual(policy.clearedBy, ["updateIssue"]);
  } finally {
    freezeBuildContext();
  }

  const files = {
    "app.ts": `
      import { app, useFunction } from "@fused/unified-app";
      import { cache, useService } from "@fused/services";
      import { fused } from "@fused/operations";
      import { z } from "zod";
      export default app("jira-cache", { version: "1.0.0" }, () => {
        cache("5m", { stale: "10m", clearedBy: ["updateIssue", "deleteIssue"] });
        useService("jira");
        return {
          issue: useFunction({
            input: z.object({ id: z.string() }),
            output: z.object({ ok: z.boolean() }),
            execute: async ({ input }) => {
              await fused.jira.getIssue({ id: input.id });
              return { ok: true };
            },
          }),
        };
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [sampleJiraService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.deepEqual(analyzed.manifest.services[0].compiledPolicy, {
    timeoutMs: 5000,
    cache: {
      ttlMs: 300_000,
      staleMs: 600_000,
      scope: "global",
      key: [],
      clearedBy: ["updateIssue", "deleteIssue"],
    },
  });
  // Verify clearedBy invalidation targets never leak into operations, admittedOperations, or entry edges.
  assert.deepEqual(analyzed.manifest.operations.map((o) => o.operation), ["getIssue"]);
  assert.deepEqual(analyzed.admittedOperations.map((o) => o.operation), ["getIssue"]);
  assert.deepEqual(analyzed.manifest.entries[0].directOperationIds, ["op_jira_get"]);
  assert.deepEqual(analyzed.manifest.entries[0].transitiveOperationIds, ["op_jira_get"]);
});

// Verify inline useService cache policy overrides top-level cache policy for that service only.
test("inline useService cache policy overrides top-level cache policy", () => {
  const files = {
    "app.ts": `
      import { app, useFunction } from "@fused/unified-app";
      import { cache, useService } from "@fused/services";
      import { fused } from "@fused/operations";
      import { z } from "zod";
      export default app("cache-override", { version: "1.0.0" }, () => {
        cache("5m", { stale: "10m", scope: "tenant" });
        const jira = useService("jira", { policies: [cache("1m")] });
        useService("@public/stripe");
        return {
          read: useFunction({
            input: z.object({}),
            output: z.object({ ok: z.boolean() }),
            execute: async () => {
              await fused.jira.getIssue({});
              await fused.stripe.listCustomers({});
              return { ok: true };
            },
          }),
        };
      });
    `,
  };
  const analyzed = analyzeProject({ files, resolvedServices: [sampleJiraService(), sampleService()] });
  assert.deepEqual(analyzed.diagnostics, []);
  const jiraSvc = analyzed.manifest.services.find((s) => s.localId === "jira");
  const stripeSvc = analyzed.manifest.services.find((s) => s.localId === "svc_stripe");
  assert.deepEqual(jiraSvc?.compiledPolicy?.cache, {
    ttlMs: 60_000,
    scope: "global",
    key: [],
    clearedBy: [],
  });
  assert.deepEqual(stripeSvc?.compiledPolicy?.cache, {
    ttlMs: 300_000,
    staleMs: 600_000,
    scope: "tenant",
    key: [],
    clearedBy: [],
  });
});

// Verify invalid or unbounded stale durations are rejected at runtime and during Pass 1 AST discovery.
test("cache stale rejects zero, negative, over-ceiling, and malformed durations", () => {
  const badValues: Array<number | string> = ["0ms", "48h", -1, "bogus"];
  for (const stale of badValues) {
    beginBuildContext("app");
    try {
      assert.throws(() => cache("5m", { stale }), /cache stale/);
    } finally {
      freezeBuildContext();
    }
    const res = discoverProject({
      files: {
        "app.ts": `
          import { app } from "@fused/unified-app";
          import { cache } from "@fused/services";
          export default app("bad-stale", { version: "1.0.0" }, () => {
            cache("5m", { stale: ${JSON.stringify(stale)} });
            return {};
          });
        `,
      },
    });
    assert.ok(res.diagnostics.some((d) => d.code === "invalid_policy"), `expected invalid_policy for stale=${String(stale)}`);
  }
});

// Verify two services can declare distinct inline cache policies without colliding in the top-level layer.
test("runtime policy scoping keeps inline cache policies isolated across services", () => {
  const builtApp = app("multi-inline-cache", { version: "1.0.0" }, () => {
    useService("jira", { policies: [cache("5m", { clearedBy: ["updateIssue"] })] });
    useService("@public/stripe", { policies: [cache("1m")] });
    return {};
  });
  assert.equal(builtApp.services.length, 2);
  assert.deepEqual(builtApp.services[0].policies, [
    { category: "cache", ttlMs: 300_000, key: [], clearedBy: ["updateIssue"], scope: "global" },
  ]);
  assert.deepEqual(builtApp.services[1].policies, [
    { category: "cache", ttlMs: 60_000, key: [], clearedBy: [], scope: "global" },
  ]);

  const builtSvc = service("multi-inline-cache-svc", { version: "1.0.0" }, () => {
    useService("jira", { policies: [cache("5m", { clearedBy: ["updateIssue"] })] });
    useService("@public/stripe", { policies: [cache("1m")] });
    return {};
  });
  // Inline policies must stay on their owning service refs and never leak into top-level svc.policies.
  assert.deepEqual(builtSvc.policies, []);
  assert.equal(builtSvc.services[0].policies.length, 1);
  assert.equal(builtSvc.services[1].policies.length, 1);
});

// Verify top-level cache policy coexists with an inline useService cache override on app() and service().
test("runtime policy scoping allows app-level cache with inline useService override", () => {
  const builtApp = app("cache-override-rt", { version: "1.0.0" }, () => {
    cache("5m", { stale: "10m", scope: "tenant" });
    useService("jira", { policies: [cache("1m")] });
    useService("@public/stripe");
    return {};
  });
  assert.deepEqual(builtApp.services[0].policies, [
    { category: "cache", ttlMs: 60_000, key: [], clearedBy: [], scope: "global" },
  ]);
  assert.deepEqual(builtApp.services[1].policies, []);

  const builtSvc = service("cache-override-svc", { version: "1.0.0" }, () => {
    cache("5m", { stale: "10m", scope: "tenant" });
    useService("jira", { policies: [cache("1m")] });
    useService("@public/stripe");
    return {};
  });
  assert.deepEqual(builtSvc.policies, [
    { category: "cache", ttlMs: 300_000, staleMs: 600_000, key: [], clearedBy: [], scope: "tenant" },
  ]);
  assert.deepEqual(builtSvc.services[0].policies, [
    { category: "cache", ttlMs: 60_000, key: [], clearedBy: [], scope: "global" },
  ]);
  assert.deepEqual(builtSvc.services[1].policies, []);
});

// Verify a shared cache policy constant reused across multiple useService calls stays out of the top-level layer.
test("runtime policy scoping allows reusing a shared cache policy across services", () => {
  const builtSvc = service("shared-cache-svc", { version: "1.0.0" }, () => {
    const sharedCache = cache("2m", { scope: "user" });
    useService("jira", { policies: [sharedCache] });
    useService("@public/stripe", { policies: [sharedCache] });
    return {};
  });
  assert.deepEqual(builtSvc.policies, []);
  assert.deepEqual(builtSvc.services[0].policies, [
    { category: "cache", ttlMs: 120_000, key: [], clearedBy: [], scope: "user" },
  ]);
  assert.deepEqual(builtSvc.services[1].policies, [
    { category: "cache", ttlMs: 120_000, key: [], clearedBy: [], scope: "user" },
  ]);

  const builtApp = app("shared-cache-app", { version: "1.0.0" }, () => {
    const sharedCache = cache("2m", { scope: "user" });
    useService("jira", { policies: [sharedCache] });
    useService("@public/stripe", { policies: [sharedCache] });
    return {};
  });
  assert.equal(builtApp.services[0].policies.length, 1);
  assert.equal(builtApp.services[1].policies.length, 1);
});

// Verify duplicate cache policies remain rejected both at top level and within a single useService layer.
test("runtime policy scoping still rejects duplicate cache policies in the same layer", () => {
  assert.throws(
    () => app("dup-top-cache-app", { version: "1.0.0" }, () => {
      cache("1m");
      cache("2m");
      return {};
    }),
    /Duplicate cache policy in the same layer/,
  );
  assert.throws(
    () => service("dup-top-cache-svc", { version: "1.0.0" }, () => {
      cache("1m");
      cache("2m");
      return {};
    }),
    /Duplicate cache policy in the same layer/,
  );
  assert.throws(
    () => app("dup-inline-cache", { version: "1.0.0" }, () => {
      useService("jira", { policies: [cache("1m"), cache("2m")] });
      return {};
    }),
    /Duplicate cache policy in the same layer/,
  );
});

// Verify retry and timeout follow the same layer scoping rules for inline overrides, sharing, and duplicate rejection.
test("runtime policy scoping applies identically to retry and timeout policies", () => {
  const builtSvc = service("retry-timeout-scoping", { version: "1.0.0" }, () => {
    retry(3);
    timeout("10s");
    const sharedTimeout = timeout("2s");
    useService("jira", { policies: [retry(1), sharedTimeout] });
    useService("@public/stripe", { policies: [retry(5), sharedTimeout] });
    return {};
  });
  assert.deepEqual(builtSvc.policies, [
    { category: "retry", attempts: 3 },
    { category: "timeout", durationMs: 10_000 },
  ]);
  assert.deepEqual(builtSvc.services[0].policies, [
    { category: "retry", attempts: 1 },
    { category: "timeout", durationMs: 2_000 },
  ]);
  assert.deepEqual(builtSvc.services[1].policies, [
    { category: "retry", attempts: 5 },
    { category: "timeout", durationMs: 2_000 },
  ]);
  assert.throws(
    () => app("dup-top-timeout", { version: "1.0.0" }, () => {
      timeout("1s");
      timeout("2s");
      return {};
    }),
    /Duplicate timeout policy in the same layer/,
  );
  assert.throws(
    () => app("dup-inline-retry", { version: "1.0.0" }, () => {
      useService("jira", { policies: [retry(1), retry(2)] });
      return {};
    }),
    /Duplicate retry policy in the same layer/,
  );
  assert.throws(
    () => app("dup-inline-timeout", { version: "1.0.0" }, () => {
      useService("jira", { policies: [timeout("1s"), timeout("2s")] });
      return {};
    }),
    /Duplicate timeout policy in the same layer/,
  );
});

// Verify a setup error is propagated directly without being masked by deferred duplicate top-level policies.
test("runtime policy scoping does not mask setup exceptions with deferred policy errors", () => {
  assert.throws(
    () => app("setup-error-wins", { version: "1.0.0" }, () => {
      cache("1m");
      cache("2m");
      throw new Error("boom from setup");
    }),
    /boom from setup/,
  );
  // Ensure the failed build still froze and cleared the active build context.
  assert.throws(() => cache("1m"), /inside app\(\) or service\(\)/);
});

// Verify lowerServiceSourceAuth lowers all 6 ergonomic TS auth forms into canonical Registry models.AuthConfig fields.
test("lowerServiceSourceAuth lowers ergonomic keyed auth maps and canonical models.AuthConfig fields", () => {
  const lowered = lowerServiceSourceAuth({
    bearer: { scheme: "bearer" },
    basic: { emptyPassword: true },
    apiKey: { in: "header", paramName: "X-Vendor-Key" },
    oauth2: { pkceRequired: true, flows: { authorizationCode: { authorizationUrl: "https://a.example", tokenUrl: "https://t.example" } } },
    oidc: { issuerUrl: "https://issuer.example/" },
    mtls: true,
  });
  assert.deepEqual(lowered.authConfigs, [
    { name: "bearer", type: "http", scheme: "bearer" },
    { name: "basic", type: "http", scheme: "basic", basic_password_mode: "empty" },
    { name: "apiKey", type: "apiKey", location: "header", key_name: "X-Vendor-Key" },
    {
      name: "oauth2",
      type: "oauth2",
      pkce_required: true,
      oauth2_flows: { authorizationCode: { authorization_url: "https://a.example", token_url: "https://t.example", scopes: {} } },
    },
    { name: "oidc", type: "openIdConnect", open_id_connect_url: "https://issuer.example/.well-known/openid-configuration" },
    { name: "mtls", type: "mutualTLS" },
  ]);
  assert.equal(lowered.securityRequirements.length, 6);

  const built = service("@acme/billing", { version: "1.0.0" }, () =>
    defineServiceSource("@acme/billing", {
      from: { mcp: "https://mcp.billing.example" },
      auth: { bearer: { scheme: "bearer" } },
      headers: { "X-Api-Version": "2026-01" },
    }),
  );
  assert.deepEqual(built.sources[0].from, { kind: "mcp", location: "https://mcp.billing.example" });
  assert.deepEqual(built.sources[0].defaultHeaders, { "X-Api-Version": "2026-01" });

  // Reject dynamic ${bucket.*} or ${resource.*} header templates on defineServiceSource at both runtime and Pass 1.
  assert.throws(
    () =>
      service("@acme/bad-src", { version: "1.0.0" }, () =>
        defineServiceSource("@acme/bad-src", {
          from: { openapi: "./spec.yaml" },
          headers: { "X-Tenant": "${bucket.values.tenant}" },
        }),
      ),
    /dynamic templates are only supported on useService/,
  );
  const badSrcDisc = discoverProject({
    files: {
      "service.ts": `
        import { defineServiceSource, service } from "@fused/services";
        export default service("@acme/bad-src", { version: "1.0.0" }, () =>
          defineServiceSource("@acme/bad-src", {
            from: { openapi: "./spec.yaml" },
            headers: { "X-Tenant": "\${resource.tenant_id}" },
          }),
        );
      `,
    },
  });
  assert.ok(badSrcDisc.diagnostics.some((d) => d.code === "dynamic_service_source_header"));
});

// Verify useService operation handles attach per-operation .use() policies, accept handle clearedBy, and reject duplicates or post-freeze calls.
test("useService operation handles support .use() policy chaining, handle clearedBy, and post-freeze guards", () => {
  let leakedHandle: any;
  let savedTimeout: any;
  const built = app("op-policies", { version: "1.0.0" }, () => {
    savedTimeout = timeout("5s");
    const jira = useService("@atlassian/jira@3", { policies: [savedTimeout] });
    leakedHandle = jira.getIssue.use(
      cache("5m", { stale: "10m", clearedBy: [jira.editIssue] }),
      retry(5),
    );
    assert.equal(leakedHandle, jira.getIssue);
    assert.equal(typeof jira.getIssue, "function");
    assert.equal(isNativeOperationRef(jira.getIssue), true);
    assert.throws(() => jira.getIssue.use(retry(5), retry(2)), /Duplicate retry policy in the same layer/);
    return { getIssue: jira.getIssue };
  });
  assert.equal(built.services[0].ref, "@atlassian/jira");
  assert.equal(built.services[0].version, "3");
  assert.equal(leakedHandle.policies.length, 2);
  assert.deepEqual(leakedHandle.policies[0].clearedBy, ["editIssue"]);
  assert.throws(() => leakedHandle.use(savedTimeout), /frozen/);
});

// Verify callable useService and useApp handles fail closed outside an active handler invocation and block reserved SDK segments.
test("callable useService and useApp handles fail closed outside an active handler invocation", async () => {
  let getIssueFn: any;
  let lookupFn: any;
  let dirHandle: any;
  app("guard-app", { version: "1.0.0" }, () => {
    const jira = useService("@atlassian/jira@3");
    const dir = useApp("employee-directory@1");
    dirHandle = dir;
    getIssueFn = jira.getIssue;
    lookupFn = dir.lookupOnCall;
    return { getIssue: jira.getIssue };
  });
  // Reserved SDK client and JS control properties must resolve to undefined rather than minting bogus export proxies.
  for (const reserved of ["close", "transport", "config", "then", "hasOwnProperty"]) {
    assert.equal(dirHandle[reserved], undefined);
    assert.equal(dirHandle.users[reserved], undefined);
  }
  assert.throws(
    () => app("reexport-app-handle", { version: "1.0.0" }, () => ({ dir: useApp("employee-directory@1") })),
    /cannot re-export a useApp\(\) dependency handle/,
  );
  await assert.rejects(() => getIssueFn({ key: "ISS-1" }), /active Fused handler execution/);
  await assert.rejects(() => lookupFn({ team: "support" }), /active Fused handler execution/);
});

// Build resolved Jira, Slack, and Directory fixtures matching plans/plan-fused-as-code.md:65-118.
function supportPlanContracts() {
  const jiraSvc: ResolvedServiceContract = {
    localId: "jira",
    serviceKey: "@atlassian/jira",
    serviceId: "11111111-1111-4111-8111-000000000010",
    serviceVersionId: "22222222-2222-4222-8222-000000000010",
    contractDigest: `sha256:${"a".repeat(64)}`,
    operations: [
      { id: "op_jira_get", operation: "GetIssue", stableKey: "rest:GET:/issue", endpointId: "33333333-3333-4333-8333-000000000011", protocol: "http", contractDigest: `sha256:${"b".repeat(64)}` },
      { id: "op_jira_search", operation: "SearchIssues", stableKey: "rest:GET:/search", endpointId: "33333333-3333-4333-8333-000000000012", protocol: "http", contractDigest: `sha256:${"c".repeat(64)}` },
      { id: "op_jira_edit", operation: "EditIssue", stableKey: "rest:PUT:/issue", endpointId: "33333333-3333-4333-8333-000000000013", protocol: "http", contractDigest: `sha256:${"d".repeat(64)}` },
    ],
  };
  const slackSvc: ResolvedServiceContract = {
    localId: "slack",
    serviceKey: "@slack/web-api",
    serviceId: "11111111-1111-4111-8111-000000000020",
    serviceVersionId: "22222222-2222-4222-8222-000000000020",
    contractDigest: `sha256:${"e".repeat(64)}`,
    operations: [
      { id: "op_slack_post", operation: "postMessage", stableKey: "rest:POST:/chat.postMessage", endpointId: "33333333-3333-4333-8333-000000000021", protocol: "http", contractDigest: `sha256:${"f".repeat(64)}` },
    ],
  };
  const directoryApp = {
    localId: "directory",
    name: "employee-directory",
    targetFamilyId: "44444444-4444-4444-8444-000000000030",
    versionConstraint: "1",
    contractDigest: `sha256:${"9".repeat(64)}`,
    exports: {
      lookupOnCall: { inputSchema: { type: "object" }, outputSchema: { type: "object" } },
      "users.lookup": { inputSchema: { type: "object" }, outputSchema: { type: "object" } },
    },
  };
  return { jiraSvc, slackSvc, directoryApp };
}

// Build the multi-file support app source from plans/plan-fused-as-code.md:65-118.
function supportPlanFiles(): Record<string, string> {
  return {
    "services/jira.ts": `
      import { cache, retry, service, timeout, useService } from "@fused/services";
      export function useJira() {
        const jira = useService("@atlassian/jira@3", {
          headers: { "X-Atlassian-Token": "no-check" },
        });
        jira.getIssue.use(cache("5m", { stale: "10m", clearedBy: [jira.editIssue] }), retry(5));
        jira.searchIssues.use(retry(3), timeout("20s"));
        return jira;
      }
      export default service("@acme/jira", { team: "platform", version: "1.0.0" }, () => useJira());
    `,
    "apps/support.ts": `
      import * as z from "zod/mini";
      import { cache, useService } from "@fused/services";
      import { app, useApp, useBucket, useEvent, useFunction, useMcp, useSdk } from "@fused/unified-app";
      import { useJira } from "../services/jira";
      export default app("support", { team: "support", version: "2.0.0", idempotency: "on" }, () => {
        const jira = useJira();
        const slack = useService("@slack/web-api@2");
        const directory = useApp("employee-directory@1");
        useBucket("support-prod");
        useMcp("Triage and escalate support issues.");
        useSdk("typescript", "python");
        jira.searchIssues.use(cache("30s"));
        const escalate = useFunction({
          input: z.object({ key: z.string() }),
          output: z.object({ ts: z.string() }),
          idempotency: "on",
          async execute({ key }) {
            const issue = await jira.getIssue({ key });
            const owner = await directory.lookupOnCall({ team: "support" });
            const user = await directory.users.lookup({ id: owner.id });
            const sent = await slack.postMessage({
              channel: "#incidents",
              text: \`\${issue.key} (\${user.handle}): \${issue.summary}\`,
            });
            return { ts: sent.ts };
          },
        });
        useEvent(jira, "issue.created", (event) => escalate({ key: event.issue.key }));
        return { jira: { getIssue: jira.getIssue, searchIssues: jira.searchIssues }, escalate };
      });
    `,
  };
}

// Verify Pass 1 & Pass 2 trace useJira() factory, per-op .use() overrides, useApp exports, and useEvent -> useFunction edges.
test("multi-file authoring contract traces useJira factory, per-op .use() overrides, useApp, and sibling useFunction calls", () => {
  const { jiraSvc, slackSvc, directoryApp } = supportPlanContracts();
  const analyzed = analyzeProject({
    files: supportPlanFiles(),
    entryFile: "apps/support.ts",
    resolvedServices: [jiraSvc, slackSvc],
    resolvedApps: [directoryApp],
  });
  assert.deepEqual(analyzed.diagnostics, []);
  const byId = new Map(analyzed.manifest.entries.map((e) => [e.id, e]));
  const escalateEntry = byId.get("entry_escalate")!;
  assert.deepEqual(escalateEntry.directOperationIds, ["op_jira_get", "op_slack_post"]);
  assert.deepEqual(escalateEntry.calledAppExports, ["directory.lookupOnCall", "directory.users.lookup"]);

  const triggerEntry = byId.get("entry_trg_1")!;
  assert.deepEqual(triggerEntry.approvedEntryCalls, ["entry_escalate"]);
  assert.deepEqual(triggerEntry.directOperationIds, []);
  assert.deepEqual(triggerEntry.transitiveOperationIds, ["op_jira_get", "op_slack_post"]);
  assert.deepEqual(triggerEntry.calledAppExports, ["directory.lookupOnCall", "directory.users.lookup"]);
  assert.deepEqual(analyzed.manifest.triggers[0].operationIds, ["op_jira_get", "op_slack_post"]);
  assert.deepEqual(analyzed.manifest.apps[0].calledExports, ["lookupOnCall", "users.lookup"]);

  // Verify clearedBy: [jira.editIssue] resolves to EditIssue without admitting op_jira_edit for execution.
  assert.equal(analyzed.manifest.operations.some((o) => o.id === "op_jira_edit"), false);
  const getPin = analyzed.manifest.operations.find((o) => o.id === "op_jira_get")!;
  const searchPin = analyzed.manifest.operations.find((o) => o.id === "op_jira_search")!;
  assert.deepEqual(getPin.policy, {
    cache: { ttlMs: 300_000, staleMs: 600_000, scope: "global", key: [], clearedBy: ["EditIssue"] },
    retry: { attempts: 5 },
  });
  assert.deepEqual(searchPin.policy, {
    cache: { ttlMs: 30_000, scope: "global", key: [], clearedBy: [] },
    retry: { attempts: 3 },
    timeoutMs: 20_000,
  });
});

// Verify Pass 3 bundles and executes callable useService, nested useApp, and useEvent -> useFunction handles in VM.
test("bundled VM executes callable useService, nested useApp, and useEvent -> useFunction handles end to end", async () => {
  const { jiraSvc, slackSvc, directoryApp } = supportPlanContracts();
  const files = supportPlanFiles();
  const analyzed = analyzeProject({
    files,
    entryFile: "apps/support.ts",
    resolvedServices: [jiraSvc, slackSvc],
    resolvedApps: [directoryApp],
  });
  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "apps/support.ts",
    selectedOperations: analyzed.admittedOperations,
    selectedAppExports: analyzed.admittedAppExports,
    manifest: analyzed.manifest,
  });
  const hostCalls: Array<Record<string, any>> = [];
  const host = createMockHost((req) => {
    hostCalls.push(req);
    // Simulate each admitted provider operation and cross-app execution envelope in sequence.
    if (req.operation === "GetIssue") return { key: req.input.key, summary: "Login broken" };
    if (req.unifiedApp === "directory:lookupOnCall") return { status: "succeeded", output: { id: "u_42" } };
    if (req.unifiedApp === "directory:users.lookup") return { status: "succeeded", output: { handle: "@alice" } };
    if (req.operation === "postMessage") return { ts: "1700000000.001" };
    throw new Error(`Unexpected host call: ${JSON.stringify(req)}`);
  });
  const vmApp = executeBundleInVm(bundle.code, host);
  const res = await vmApp.execute({ issue: { key: "SUP-99" } }, { entry: "entry_trg_1" });
  assert.deepEqual(JSON.parse(JSON.stringify(res)), { ts: "1700000000.001" });
  assert.equal(hostCalls.length, 4);
  assert.equal(hostCalls[3].input.text, "SUP-99 (@alice): Login broken");
});

// Verify cyclic intra-app useFunction calls fail Pass 2 with entry_call_cycle diagnostic.
test("Pass 2 rejects cyclic intra-app useFunction calls with entry_call_cycle diagnostic", () => {
  const analyzed = analyzeProject({
    files: {
      "app.ts": `
        import * as z from "zod/mini";
        import { app, useFunction } from "@fused/unified-app";
        export default app("cycle-app", { version: "1.0.0" }, () => {
          const first: any = useFunction({
            input: z.object({ n: z.number() }),
            output: z.object({ n: z.number() }),
            execute: ({ n }) => second({ n }),
          });
          const second: any = useFunction({
            input: z.object({ n: z.number() }),
            output: z.object({ n: z.number() }),
            execute: ({ n }) => first({ n }),
          });
          return { first, second };
        });
      `,
    },
    resolvedServices: [],
  });
  assert.ok(analyzed.diagnostics.some((d) => d.code === "entry_call_cycle"));
});

// Verify @fused/operations apps proxy forwards "<localId>:<exportPath>" and unwraps .output.
test("@fused/operations apps proxy forwards <localId>:<exportPath> and unwraps .output", async () => {
  const files = {
    "app.ts": `
      import * as z from "zod/mini";
      import { app, useFunction } from "@fused/unified-app";
      import { apps } from "@fused/operations";
      export default app("ops-apps", { version: "1.0.0" }, () => ({
        run: useFunction({
          input: z.object({ id: z.string() }),
          output: z.object({ handle: z.string() }),
          async execute({ id }) {
            const res = await apps.directory.users.lookup({ id }) as { handle: string };
            return { handle: res.handle };
          },
        }),
      }));
    `,
  };
  const bundle = await buildVirtualExecutionBundle({
    files,
    entryFile: "app.ts",
    selectedOperations: [],
    selectedAppExports: [{
      localId: "directory",
      exportPath: "users.lookup",
      inputSchema: { type: "object", properties: { id: { type: "string" } }, required: ["id"] },
      outputSchema: { type: "object", properties: { handle: { type: "string" } }, required: ["handle"] },
    }],
  });
  const requests: Array<Record<string, any>> = [];
  const host = createMockHost((req) => {
    requests.push(req);
    return { status: "succeeded", output: { handle: "@bob" } };
  });
  const vmApp = executeBundleInVm(bundle.code, host);
  const out = await vmApp.execute({ id: "u_7" }, { entry: "run" });
  assert.deepEqual(JSON.parse(JSON.stringify(out)), { handle: "@bob" });
  assert.deepEqual(requests, [{ unifiedApp: "directory:users.lookup", input: { id: "u_7" } }]);
});

// Verify export path grammar rejects uppercase, underscore-leading, >64-char, reserved SDK words, and _sync collisions.
test("export segment grammar rejects uppercase, underscore-leading, >64-char, reserved SDK words, and _sync collisions", () => {
  const fnDef = () => useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) });
  const badSegments = ["GetIssue", "_helper", "a".repeat(65), "close", "transport", "config", "from", "async"];
  // Check both runtime app() export flattening and Pass 1 AST export discovery for every forbidden segment.
  for (const bad of badSegments) {
    assert.throws(() => app("bad-exp", { version: "1.0.0" }, () => ({ [bad]: fnDef() })), /Invalid export|Reserved control/);
    const disc = discoverProject({
      files: {
        "app.ts": `
          import * as z from "zod/mini";
          import { app, useFunction } from "@fused/unified-app";
          export default app("bad-exp", { version: "1.0.0" }, () => ({
            ${JSON.stringify(bad)}: useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) }),
          }));
        `,
      },
    });
    assert.ok(disc.diagnostics.some((d) => d.code === "invalid_export_key"), `expected invalid_export_key for "${bad}"`);
  }
  assert.throws(
    () => app("sync-col", { version: "1.0.0" }, () => ({ orders: { run: fnDef(), run_sync: fnDef() } })),
    /collides/,
  );
});

// Verify cross-layer .use(retry(1)) overrides factory .use(retry(3)), distinct useService handles on the same ref do not collide, and top-level useFunction is rejected.
test("service factory .use() override, distinct same-ref useService handles, and top-level useFunction guard", async () => {
  // Runtime cross-layer override: useJira() sets retry(3), outer app() overrides with retry(1) cleanly.
  const useJiraRuntime = () => {
    const internalJira = useService("@atlassian/jira@3");
    internalJira.searchIssues.use(retry(3));
    return internalJira;
  };
  let runtimeSearchHandle: any;
  app("override-runtime", { version: "1.0.0" }, () => {
    const jira = useJiraRuntime();
    jira.searchIssues.use(retry(1));
    runtimeSearchHandle = jira.searchIssues;
    // Two distinct useService handles on the same ref in one setup() keep independent operation policy layers.
    const jiraRead = useService("@atlassian/jira@3");
    const jiraWrite = useService("@atlassian/jira@3");
    jiraRead.getIssue.use(retry(2));
    jiraWrite.getIssue.use(retry(4));
    assert.deepEqual(jiraRead.getIssue.policies, [{ category: "retry", attempts: 2 }]);
    assert.deepEqual(jiraWrite.getIssue.policies, [{ category: "retry", attempts: 4 }]);
    return { search: jira.searchIssues };
  });
  assert.deepEqual(runtimeSearchHandle.policies, [{ category: "retry", attempts: 1 }]);

  // Pass 1 + Pass 2: factory retry(3) overridden by app retry(1), and two distinct handles on @atlassian/jira@3 do not collide.
  const { jiraSvc } = supportPlanContracts();
  const analyzed = analyzeProject({
    files: {
      "services/jira.ts": `
        import { retry, useService } from "@fused/services";
        export function useJira() {
          const privateHelperJira = useService("@atlassian/jira@3");
          privateHelperJira.searchIssues.use(retry(3));
          return privateHelperJira;
        }
      `,
      "app.ts": `
        import { retry, useService } from "@fused/services";
        import { app } from "@fused/unified-app";
        import { useJira } from "./services/jira";
        export default app("override-ast", { version: "1.0.0" }, () => {
          const jira = useJira();
          jira.searchIssues.use(retry(1));
          const secondJira = useService("@atlassian/jira@3");
          secondJira.searchIssues.use(retry(4));
          return { search: jira.searchIssues };
        });
      `,
    },
    entryFile: "app.ts",
    resolvedServices: [jiraSvc],
  });
  assert.deepEqual(analyzed.diagnostics, []);
  const searchPin = analyzed.manifest.operations.find((o) => o.id === "op_jira_search")!;
  assert.deepEqual(searchPin.policy, { retry: { attempts: 1 } });

  // Private service variable names inside helper files must stay scoped to boundFile and never leak into entryFile.
  const isolatedVarAnalysis = analyzeProject({
    files: {
      "services/jira.ts": `
        import { useService } from "@fused/services";
        export function initJiraSideEffect() {
          const privateHelperJira = useService("@atlassian/jira@3");
          return privateHelperJira;
        }
      `,
      "app.ts": `
        import * as z from "zod/mini";
        import { app, useFunction } from "@fused/unified-app";
        import { initJiraSideEffect } from "./services/jira";
        export default app("no-leak-app", { version: "1.0.0" }, () => {
          initJiraSideEffect();
          const probe = useFunction({
            input: z.object({}),
            output: z.object({}),
            async execute() {
              await privateHelperJira.getIssue();
              return {};
            },
          });
          return { probe };
        });
      `,
    },
    entryFile: "app.ts",
    resolvedServices: [jiraSvc],
  });
  assert.deepEqual(isolatedVarAnalysis.manifest.operations, []);

  // Duplicate separate .use(retry(...)) calls on the same handle within the same lexical layer still emit duplicate_policy.
  const dupSameLayer = discoverProject({
    files: {
      "app.ts": `
        import { retry, useService } from "@fused/services";
        import { app } from "@fused/unified-app";
        export default app("dup-layer", { version: "1.0.0" }, () => {
          const jira = useService("@atlassian/jira@3");
          jira.getIssue.use(retry(3));
          jira.getIssue.use(retry(1));
          return { getIssue: jira.getIssue };
        });
      `,
    },
  });
  assert.ok(dupSameLayer.diagnostics.some((d) => d.code === "duplicate_policy"));

  // Top-level useFunction() outside app() setup() fails Pass 1 with hook_outside_setup.
  const outsideSetup = discoverProject({
    files: {
      "app.ts": `
        import * as z from "zod/mini";
        import { app, useFunction } from "@fused/unified-app";
        const rogue = useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) });
        export default app("rogue-app", { version: "1.0.0" }, () => ({ rogue }));
      `,
    },
  });
  assert.ok(outsideSetup.diagnostics.some((d) => d.code === "hook_outside_setup"));

  // Synthetic manifest mismatch on unexported private useFunction() entries fails closed during bundle initialization.
  const mismatchBundle = await buildVirtualExecutionBundle({
    files: {
      "app.ts": `
        import * as z from "zod/mini";
        import { app, useFunction } from "@fused/unified-app";
        export default app("mismatch-app", { version: "1.0.0" }, () => ({
          run: useFunction({ input: z.object({}), output: z.object({}), execute: () => ({}) }),
        }));
      `,
    },
    entryFile: "app.ts",
    selectedOperations: [],
    manifest: {
      ...analyzed.manifest,
      entries: [
        { id: "entry_run", kind: "function", handlerId: "entry_run", inputSchema: { type: "object" }, outputSchema: { type: "object" }, idempotency: "on", directOperationIds: [], transitiveOperationIds: [], calledAppExports: [], approvedEntryCalls: [], sourceSpan: { file: "app.ts", line: 1, column: 1 } },
        { id: "entry_fn_phantom", kind: "function", handlerId: "entry_fn_phantom", inputSchema: { type: "object" }, outputSchema: { type: "object" }, idempotency: "on", directOperationIds: [], transitiveOperationIds: [], calledAppExports: [], approvedEntryCalls: [], sourceSpan: { file: "app.ts", line: 1, column: 1 } },
      ],
    },
  });
  assert.throws(() => executeBundleInVm(mismatchBundle.code, createMockHost(() => ({}))), /Unexported useFunction\(\) count mismatch/);
});

// Verify lowerUseServiceAuth lowers exact scheme selectors, mode shorthands, and full declarations while failing closed on invalid inputs.
test("lowerUseServiceAuth lowers scheme selectors, modes, and full declarations while failing closed", () => {
  // Exact scheme selectors (`{ type, name? }`, `{ ref }`, `{ type: "http", scheme }`, `{ type: "none" }`).
  assert.deepEqual(lowerUseServiceAuth({ type: "oauth2", name: "acme_oauth" }), { type: "oauth2", name: "acme_oauth" });
  assert.deepEqual(lowerUseServiceAuth({ type: "oauth2" }), { type: "oauth2" });
  assert.deepEqual(lowerUseServiceAuth({ ref: "acme_oauth" }), { ref: "acme_oauth" });
  assert.deepEqual(lowerUseServiceAuth({ type: "http", scheme: "bearer", name: "pat" }), { type: "http", scheme: "bearer", name: "pat" });
  assert.deepEqual(lowerUseServiceAuth({ type: "bearer", name: "pat", scheme: "bearer" }), { type: "bearer", name: "pat" });
  assert.deepEqual(lowerUseServiceAuth({ type: "basic", name: "creds" }), { type: "basic", name: "creds" });
  assert.deepEqual(lowerUseServiceAuth({ type: "apiKey", name: "hdr" }), { type: "apiKey", name: "hdr" });
  assert.deepEqual(lowerUseServiceAuth({ type: "oidc", name: "okta" }), { type: "oidc", name: "okta" });
  assert.deepEqual(lowerUseServiceAuth({ type: "mtls", name: "cert" }), { type: "mtls", name: "cert" });
  assert.deepEqual(lowerUseServiceAuth({ type: "none" }), { mode: "none" });
  // Canonical mode shorthands matching Engine extractManifestAuthPolicy.
  assert.deepEqual(lowerUseServiceAuth({ mode: "none" }), { mode: "none" });
  assert.deepEqual(lowerUseServiceAuth({ mode: "oauth", name: "acme_oauth" }), { mode: "oauth", name: "acme_oauth" });
  assert.deepEqual(lowerUseServiceAuth({ mode: "apiKey", in: "header", paramName: "X-Key" }), { mode: "apiKey", location: "header", keyName: "X-Key" });
  // Full auth declarations continue to fall back cleanly to lowerServiceSourceAuth.
  assert.deepEqual(lowerUseServiceAuth({ bearer: true }), {
    authConfigs: [{ name: "bearer", type: "http", scheme: "bearer" }],
    securityRequirements: [{ schemes: [{ scheme: "bearer", scopes: [] }] }],
  });
  assert.deepEqual(lowerUseServiceAuth({ type: "apiKey", name: "k", in: "header", paramName: "X-Key" }), {
    authConfigs: [{ name: "k", type: "apiKey", location: "header", key_name: "X-Key" }],
    securityRequirements: [{ schemes: [{ scheme: "k", scopes: [] }] }],
  });

  // Malformed, blank, unknown, unschemed, or forged selector inputs must all fail closed.
  const invalidCases: Array<[unknown, unknown?]> = [
    [{}],
    [{ ref: "" }],
    [{ ref: "   " }],
    [{ ref: "acme_oauth", extra: true }],
    [{ ref: "acme_oauth", type: "oauth2" }],
    [{ type: "bogus" }],
    [{ type: "oauth2", name: "   " }],
    [{ type: "oauth2", forged: 1 }],
    [{ type: "http" }],
    [{ type: "http", scheme: "negotiate" }],
    [{ type: "bearer", scheme: "basic" }],
    [{ type: "oauth2", scheme: "bearer" }],
    [{ type: "none", name: "acme_oauth" }],
    [{ mode: "http" }],
    [{ mode: "bogus" }],
    [{ mode: "none", type: "oauth2" }],
    [{ mode: "oauth", name: "a", authName: "b" }],
    [{ mode: "oauth", forged: 1 }],
    [{ type: "oauth2", name: "acme_oauth", flows: {} }],
    [{ ref: "acme_oauth" }, [["acme_oauth"]]],
  ];
  // Verify every malformed selector throws synchronously rather than degrading to unconstrained auth.
  for (const [rawAuth, rawSecurity] of invalidCases) {
    assert.throws(() => lowerUseServiceAuth(rawAuth, rawSecurity));
  }
});

// Verify useService auth selectors ({ type, name } and { ref }) pass Pass 1, Pass 2, Pass 3 typecheck/bundle, and runtime setup.
test("useService auth selectors pass Pass 1, Pass 2, Pass 3, and runtime setup without flows", async () => {
  const serviceFiles = {
    "fused/services/acme-billing.ts": `
      import { service, useService } from "@fused/services";
      export default service("@acme/billing", { version: "1.0.0" }, () => {
        const billing = useService("acme-billing@1.0.0", {
          auth: { type: "oauth2", name: "acme_oauth" },
        });
        const billingByRef = useService("acme-billing@1.0.0", {
          auth: { ref: "acme_oauth" },
        });
        return { billing, billingByRef };
      });
    `,
  };
  const discSvc = discoverProject({ files: serviceFiles, entryFile: "fused/services/acme-billing.ts" });
  assert.deepEqual(discSvc.diagnostics, []);
  assert.equal(discSvc.services.length, 2);
  assert.deepEqual(discSvc.services[0].authPolicy, { type: "oauth2", name: "acme_oauth" });
  assert.deepEqual(discSvc.services[1].authPolicy, { ref: "acme_oauth" });

  // Verify Pass 1, Pass 2, Pass 3 strict typecheck, and Pass 3 bundle/VM execution on an app using both selectors.
  const appFiles = {
    "app.ts": `
      import { useService } from "@fused/services";
      import { app } from "@fused/unified-app";
      export default app("acme-billing-app", { version: "1.0.0" }, () => {
        const billing = useService("acme-billing@1.0.0", {
          auth: { type: "oauth2", name: "acme_oauth" },
        });
        const refBilling = useService("acme-billing@1.0.0", {
          auth: { ref: "acme_oauth" },
        });
        return {
          invoices: { list: billing.listInvoices },
          customers: { list: refBilling.listCustomers },
        };
      });
    `,
  };
  const discApp = discoverProject({ files: appFiles, entryFile: "app.ts" });
  assert.deepEqual(discApp.diagnostics, []);
  assert.deepEqual(discApp.services[0].authPolicy, { type: "oauth2", name: "acme_oauth" });
  assert.deepEqual(discApp.services[1].authPolicy, { ref: "acme_oauth" });

  const billingContract: ResolvedServiceContract = {
    localId: "svc_1",
    serviceKey: "acme-billing",
    serviceId: SVC_ID,
    serviceVersionId: VER_ID,
    contractDigest: "sha256:" + "a".repeat(64),
    authPolicy: discApp.services[0].authPolicy as unknown as Record<string, unknown>,
    operations: [
      { id: "op_1", operation: "listInvoices", stableKey: "rest:GET:/invoices", endpointId: EP_LIST, protocol: "rest", contractDigest: "sha256:" + "b".repeat(64) },
      { id: "op_2", operation: "listCustomers", stableKey: "rest:GET:/customers", endpointId: EP_CREATE, protocol: "rest", contractDigest: "sha256:" + "c".repeat(64) },
    ],
  };
  const refContract: ResolvedServiceContract = {
    ...billingContract,
    localId: "svc_2",
    authPolicy: discApp.services[1].authPolicy as unknown as Record<string, unknown>,
  };
  const analyzed = analyzeProject({
    files: appFiles,
    entryFile: "app.ts",
    resolvedServices: [billingContract, refContract],
  });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.deepEqual(analyzed.manifest.services[0].authPolicy, { type: "oauth2", name: "acme_oauth" });
  assert.deepEqual(analyzed.manifest.services[1].authPolicy, { ref: "acme_oauth" });
  assert.doesNotThrow(() => validateManifestV2(analyzed.manifest));

  // Pass 3 strict virtual typecheck and bundle execution must both accept selector syntax cleanly.
  assert.doesNotThrow(() => validateVirtualExecutionSource({ files: serviceFiles, selectedOperations: [] }));
  assert.doesNotThrow(() => validateVirtualExecutionSource({ files: appFiles, selectedOperations: [] }));
  const bundled = await buildVirtualExecutionBundle({
    files: appFiles,
    entryFile: "app.ts",
    selectedOperations: [],
    manifest: analyzed.manifest,
  });
  const vmResult = executeBundleInVm(bundled.code, createMockHost(() => ({})));
  // Round-trip VM manifest through JSON so cross-realm Object.prototype compares cleanly under deepStrictEqual.
  const vmServices = JSON.parse(JSON.stringify(vmResult.manifest.services));
  assert.deepEqual(vmServices[0].authPolicy, { type: "oauth2", name: "acme_oauth" });
  assert.deepEqual(vmServices[1].authPolicy, { ref: "acme_oauth" });

  // Runtime useService() accepts valid selectors and fails closed on invalid selectors.
  assert.doesNotThrow(() =>
    service("@acme/rt-ok", { version: "1.0.0" }, () => {
      useService("acme-billing@1.0.0", { auth: { type: "oauth2", name: "acme_oauth" } });
      useService("acme-billing@1.0.0", { auth: { ref: "acme_oauth" } });
    }),
  );
  assert.throws(
    () => service("@acme/rt-bad", { version: "1.0.0" }, () => useService("acme-billing@1.0.0", { auth: { ref: "" } })),
    /non-empty string/,
  );
});

// Verify invalid useService selectors emit invalid_auth while defineServiceSource still enforces full oauth2 flow definitions.
test("Pass 1 rejects invalid useService auth selectors and keeps defineServiceSource auth strict", () => {
  const invalidUseServiceSources = [
    `useService("acme-billing@1.0.0", { auth: { ref: "" } });`,
    `useService("acme-billing@1.0.0", { auth: { type: "bogus_scheme" } });`,
    `useService("acme-billing@1.0.0", { auth: {} });`,
    `useService("acme-billing@1.0.0", { auth: { type: "http" } });`,
    `useService("acme-billing@1.0.0", { auth: { type: "oauth2", forged: true } });`,
  ];
  // Confirm every invalid useService selector fails Pass 1 with invalid_auth rather than passing silently.
  for (const callSrc of invalidUseServiceSources) {
    const disc = discoverProject({
      files: {
        "svc.ts": `
          import { service, useService } from "@fused/services";
          export default service("@acme/bad", { version: "1.0.0" }, () => { ${callSrc} });
        `,
      },
    });
    assert.ok(disc.diagnostics.some((d) => d.code === "invalid_auth"), `expected invalid_auth for: ${callSrc}`);
  }

  // defineServiceSource MUST remain strict and still reject oauth2 without flows at both Pass 1 and runtime.
  const badSourceDisc = discoverProject({
    files: {
      "svc.ts": `
        import { defineServiceSource, service } from "@fused/services";
        export default service("@acme/strict", { version: "1.0.0" }, () => {
          defineServiceSource("acme", {
            from: { openapi: "./openapi.yaml" },
            auth: { type: "oauth2", name: "acme_oauth" },
          });
        });
      `,
    },
  });
  const badAuthDiag = badSourceDisc.diagnostics.find((d) => d.code === "invalid_auth");
  assert.ok(badAuthDiag, "expected invalid_auth diagnostic on defineServiceSource oauth2 without flows");
  assert.match(badAuthDiag.message, /oauth2 auth requires at least one flow definition/);

  assert.throws(
    () =>
      service("@acme/strict-rt", { version: "1.0.0" }, () =>
        defineServiceSource("acme", {
          from: { openapi: "./openapi.yaml" },
          auth: { type: "oauth2", name: "acme_oauth" } as any,
        }),
      ),
    /oauth2 auth requires at least one flow definition/,
  );

  // defineServiceSource must also reject useService-only `{ ref }` selectors with invalid_auth.
  const refOnSourceDisc = discoverProject({
    files: {
      "svc.ts": `
        import { defineServiceSource, service } from "@fused/services";
        export default service("@acme/strict-ref", { version: "1.0.0" }, () => {
          defineServiceSource("acme", {
            from: { openapi: "./openapi.yaml" },
            auth: { ref: "acme_oauth" },
          });
        });
      `,
    },
  });
  assert.ok(refOnSourceDisc.diagnostics.some((d) => d.code === "invalid_auth"));
});

// Verify a multi-file app importing a service module with top-level defineServiceSource() passes Pass 1/2/3, VM evaluation, and inspection.
test("multi-file app importing top-level defineServiceSource service module bundles, inspects, and executes cleanly in VM", async () => {
  const files = {
    "fused/services/acme-billing.ts": `
      import { cache, defineServiceSource, retry, service, useService } from "@fused/services";
      export const acmeBillingSource = defineServiceSource("@acme/billing", {
        from: { openapi: "./specs/billing.yaml" },
        auth: { bearer: { scheme: "bearer" } },
        headers: { "X-Api-Version": "2026-01" },
      });
      export function useAcmeBilling() {
        const billing = useService("@acme/billing@1.0.0", {
          auth: { type: "oauth2", name: "acme_oauth" },
          headers: { "X-Billing-Env": "prod" },
        });
        billing.getInvoice.use(cache("2m"), retry(3));
        return billing;
      }
      export default service("@acme/billing", { team: "platform", version: "1.0.0" }, () => useAcmeBilling());
    `,
    "fused/apps/billing-ops.ts": `
      import * as z from "zod/mini";
      import { app, useBucket, useFunction, useMcp, useSdk } from "@fused/unified-app";
      import { useAcmeBilling } from "../services/acme-billing";
      export default app("billing-ops", { team: "finance", version: "1.0.0" }, () => {
        const billing = useAcmeBilling();
        useBucket("billing-prod");
        useMcp("Manage billing invoices.");
        useSdk("typescript", "python");
        const issueInvoice = useFunction({
          input: z.object({ customerId: z.string() }),
          output: z.object({ invoiceId: z.string() }),
          async execute({ customerId }) {
            const created = await billing.createInvoice({ customerId });
            return { invoiceId: String(created.id) };
          },
        });
        return {
          billing: { getInvoice: billing.getInvoice },
          issueInvoice,
        };
      });
    `,
  };

  // Pass 1 must discover the imported service factory and its auth/header policy with zero diagnostics.
  const disc = discoverProject({ files, entryFile: "fused/apps/billing-ops.ts" });
  assert.deepEqual(disc.diagnostics, []);
  assert.equal(disc.identity?.name, "billing-ops");
  assert.equal(disc.services.length, 1);
  assert.deepEqual(disc.services[0].authPolicy, { type: "oauth2", name: "acme_oauth" });
  assert.deepEqual(disc.services[0].defaultHeaders, { "X-Billing-Env": "prod" });
  assert.equal(disc.buckets[0]?.name, "billing-prod");
  assert.equal(disc.delivery.mcp?.enabled, true);
  assert.deepEqual(disc.delivery.sdk?.languages, ["typescript", "python"]);

  // Pass 2 must resolve both native read and authored function entries with the lowered authPolicy intact.
  const billingContract: ResolvedServiceContract = {
    localId: "svc_1",
    serviceKey: "@acme/billing",
    serviceId: SVC_ID,
    serviceVersionId: VER_ID,
    contractDigest: "sha256:" + "a".repeat(64),
    authPolicy: disc.services[0].authPolicy as unknown as Record<string, unknown>,
    defaultHeaders: disc.services[0].defaultHeaders,
    operations: [
      { id: "op_1", operation: "getInvoice", stableKey: "rest:GET:/invoices/{id}", endpointId: EP_LIST, protocol: "rest", contractDigest: "sha256:" + "b".repeat(64) },
      { id: "op_2", operation: "createInvoice", stableKey: "rest:POST:/invoices", endpointId: EP_CREATE, protocol: "rest", contractDigest: "sha256:" + "c".repeat(64) },
    ],
  };
  const analyzed = analyzeProject({
    files,
    entryFile: "fused/apps/billing-ops.ts",
    resolvedServices: [billingContract],
  });
  assert.deepEqual(analyzed.diagnostics, []);
  assert.deepEqual(analyzed.manifest.services[0].authPolicy, { type: "oauth2", name: "acme_oauth" });
  assert.equal(analyzed.manifest.exports["billing.getInvoice"], "entry_billing_getInvoice");
  assert.equal(analyzed.manifest.exports["issueInvoice"], "entry_issueInvoice");

  // Pass 3 strict virtual typecheck, bundling, VM module evaluation, and manifest inspection must all succeed.
  assert.doesNotThrow(() => validateVirtualExecutionSource({ files, selectedOperations: [] }));
  const bundled = await buildVirtualExecutionBundle({
    files,
    entryFile: "fused/apps/billing-ops.ts",
    selectedOperations: analyzed.admittedOperations,
    manifest: analyzed.manifest,
  });

  // Evaluate and inspect the compiled bundle in a fresh VM realm mirroring QuickJS inspection.
  const inspected = await inspectExecutionBundle(bundled.code, async (code) => {
    const vmApp = executeBundleInVm(code, createMockHost(() => ({})));
    return JSON.parse(JSON.stringify(vmApp.manifest));
  });
  assert.equal(inspected.app.name, "billing-ops");
  assert.deepEqual(inspected.services[0].authPolicy, { type: "oauth2", name: "acme_oauth" });

  // Execute the authored function entry in VM to prove runtime module evaluation + host dispatch work end to end.
  const seenOps: string[] = [];
  const vmApp = executeBundleInVm(
    bundled.code,
    createMockHost((req) => {
      seenOps.push(String(req.operation));
      return { id: `inv_${req.input.customerId}` };
    }),
  );
  const result = await vmApp.execute({ customerId: "cust_42" }, { entry: "issueInvoice" });
  assert.deepEqual(JSON.parse(JSON.stringify(result)), { invoiceId: "inv_cust_42" });
  assert.deepEqual(seenOps, ["createInvoice"]);
});
