import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { z } from "zod";
import { analyzeProject, type ResolvedServiceContract } from "../src/analyze";
import { lowerAuthPolicy, splitAndValidateHeaders } from "../src/auth_headers";
import { buildVirtualExecutionBundle } from "../src/bundle";
import { parseGraphQLDocument } from "../src/graphql_ast";
import { app, runUnifiedApp, useFunction } from "../src/index";
import { manifestV2Digest, validateManifestV2 } from "../src/manifest_v2";
import { discoverProject } from "../src/project";
import {
  beginBuildContext,
  cache,
  defineServiceSource,
  freezeBuildContext,
  retry,
  service,
  timeout,
  useConnect,
  useService,
  useWebhook,
} from "../src/services";
import { computeSourceSetDigest } from "../src/virtual_fs";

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
  assert.throws(() => defineServiceSource("x", { from: { kind: "openapi", location: "./a.yaml" } }), /inside app\(\) or service\(\)/);

  const ctx = beginBuildContext("service");
  try {
    retry(3);
    assert.throws(() => retry(1), /Duplicate retry policy/);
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

// Verify Pass 1 discovery runs purely in memory, rejects mcp/a2a, non-determinism, and gates Phase 5/6.
test("Pass 1 discovery validates adapters, auth/headers, non-determinism, and feature gates", () => {
  const res = discoverProject({
    files: {
      "service.ts": `
        import { service, defineServiceSource, cache, useConnect, useWebhook } from "@fused/services";
        export default service("payments", { version: "1.0.0" }, () => {
          defineServiceSource("openapi_src", {
            from: { kind: "openapi", location: "./openapi.yaml" },
            auth: { type: "bearer", name: "tok" },
            headers: { "X-Env": "prod", "X-Bad": "sk_live_1234567890abcdef" },
          });
          defineServiceSource("mcp_src", { from: { kind: "mcp", location: "https://mcp.example" } });
          defineServiceSource("a2a_src", { from: { kind: "a2a", location: "https://a2a.example" } });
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
  assert.ok(codes.has("unsupported_source_adapter"));
  assert.ok(codes.has("feature_disabled"));
  assert.equal(res.serviceSources.length, 1);
  assert.equal(res.serviceSources[0].authPolicy?.authConfigs[0].type, "http");
  assert.equal(res.diagnostics.filter((d) => d.code === "feature_disabled").length, 3);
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
