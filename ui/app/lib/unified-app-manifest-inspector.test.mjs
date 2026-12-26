import assert from "node:assert/strict";
import test from "node:test";
import {
  diffManifestV2,
  hasManifestV2DiffChanges,
  manifestFromPayload,
  parseManifestV2,
  projectManifestV2Inspector,
  publicExportNamesFromManifest,
  repositoryUrlFromConfig,
  sourceFilesFromConfig,
} from "./unified-app-manifest-inspector.ts";

/** Builds a complete Manifest v2 fixture exercising every protocol, policy, dependency, and visibility facet. */
function sampleManifestV2() {
  return {
    schemaVersion: 2,
    app: {
      name: "billing-notifier",
      version: "2.1.0",
      ownerRef: "team:platform",
      sourceSetDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      compilerRevision: "compiler-2.0.0",
    },
    services: [
      {
        localId: "stripe",
        serviceKey: "@stripe/api",
        serviceId: "11111111-1111-4111-8111-111111111111",
        serviceVersionId: "22222222-2222-4222-8222-222222222222",
        contractDigest: "sha256:stripe",
        parentServiceRef: "@stripe/base",
        parentLineage: ["@fused/http-base"],
        bucketRef: "billing-prod",
        authPolicy: { type: "bearer", name: "stripeKey", source: "bucket" },
        defaultHeaders: { "X-Client": "fused-billing" },
        dynamicHeaders: { "X-Tenant": "${resource.tenantId}" },
        compiledPolicy: {
          retry: { maxAttempts: 3, backoffSeconds: 2, source: "workspace" },
          timeout: { ms: 5000, source: "app" },
          cache: { ttlSeconds: 60, source: "registry" },
        },
      },
      {
        localId: "slack",
        serviceKey: "@slack/web",
        serviceId: "33333333-3333-4333-8333-333333333333",
        serviceVersionId: "44444444-4444-4444-8444-444444444444",
        contractDigest: "sha256:slack",
      },
    ],
    operations: [
      {
        id: "op_stripe_get",
        serviceLocalId: "stripe",
        service: "stripe",
        operation: "getCustomer",
        stableKey: "stripe.getCustomer",
        serviceId: "11111111-1111-4111-8111-111111111111",
        serviceVersionId: "22222222-2222-4222-8222-222222222222",
        endpointId: "55555555-5555-4555-8555-555555555555",
        protocol: "rest",
        protocolMeta: { method: "get", path: "/v1/customers/{id}" },
        contractDigest: "sha256:op1",
      },
      {
        id: "op_gql_query",
        serviceLocalId: "stripe",
        service: "stripe",
        operation: "invoicesQuery",
        stableKey: "stripe.invoicesQuery",
        serviceId: "11111111-1111-4111-8111-111111111111",
        serviceVersionId: "22222222-2222-4222-8222-222222222222",
        endpointId: "66666666-6666-4666-8666-666666666666",
        protocol: "graphql",
        protocolMeta: { operationType: "query", rootFields: ["invoices", "customer"] },
        contractDigest: "sha256:op2",
      },
      {
        id: "op_mcp_tool",
        serviceLocalId: "slack",
        service: "slack",
        operation: "listChannels",
        stableKey: "slack.listChannels",
        serviceId: "33333333-3333-4333-8333-333333333333",
        serviceVersionId: "44444444-4444-4444-8444-444444444444",
        endpointId: "77777777-7777-4777-8777-777777777777",
        protocol: "mcp",
        protocolMeta: { description: "List public channels" },
        contractDigest: "sha256:op3",
      },
      {
        id: "op_a2a_action",
        serviceLocalId: "slack",
        service: "slack",
        operation: "triageAlert",
        stableKey: "slack.triageAlert",
        serviceId: "33333333-3333-4333-8333-333333333333",
        serviceVersionId: "44444444-4444-4444-8444-444444444444",
        endpointId: "88888888-8888-4888-8888-888888888888",
        protocol: "a2a",
        protocolMeta: { description: "Escalate alert to on-call agent" },
        contractDigest: "sha256:op4",
      },
      {
        id: "op_slack_post",
        serviceLocalId: "slack",
        service: "slack",
        operation: "postMessage",
        stableKey: "slack.postMessage",
        serviceId: "33333333-3333-4333-8333-333333333333",
        serviceVersionId: "44444444-4444-4444-8444-444444444444",
        endpointId: "99999999-9999-4999-8999-999999999999",
        protocol: "rest",
        protocolMeta: { method: "POST", path: "/api/chat.postMessage" },
        contractDigest: "sha256:op5",
      },
    ],
    apps: [
      {
        localId: "audit",
        name: "audit-logger",
        targetFamilyId: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
        versionConstraint: "^1.0.0",
        contractDigest: "sha256:audit",
        calledExports: ["events.record"],
      },
    ],
    entries: [
      {
        id: "entry_notify",
        kind: "function",
        description: "Notify team about overdue invoice",
        inputSchema: { type: "object" },
        outputSchema: { type: "object" },
        idempotency: "required",
        recovery: { mode: "retry", maxAttempts: 3, backoffSeconds: 5 },
        snapshot: true,
        directOperationIds: ["op_stripe_get", "op_slack_post"],
        transitiveOperationIds: ["op_stripe_get", "op_slack_post", "op_gql_query"],
        calledAppExports: ["audit.events.record"],
        approvedEntryCalls: ["entry_helper"],
        sourceSpan: { file: "src/notify.ts", line: 12, column: 3 },
      },
      {
        id: "entry_lookup",
        kind: "native",
        nativeOperationId: "op_stripe_get",
        inputSchema: { type: "object" },
        outputSchema: { type: "object" },
        idempotency: "on",
        directOperationIds: ["op_stripe_get"],
        transitiveOperationIds: ["op_stripe_get"],
        calledAppExports: [],
        approvedEntryCalls: [],
        sourceSpan: { file: "src/app.ts", line: 4, column: 1 },
      },
      {
        id: "entry_helper",
        kind: "function",
        description: "Internal formatting helper",
        inputSchema: { type: "object" },
        outputSchema: { type: "object" },
        idempotency: "off",
        directOperationIds: ["op_gql_query"],
        transitiveOperationIds: ["op_gql_query"],
        calledAppExports: [],
        approvedEntryCalls: [],
        sourceSpan: { file: "src/helper.ts", line: 8, column: 1 },
      },
      {
        id: "entry_webhook",
        kind: "trigger",
        inputSchema: { type: "object" },
        outputSchema: { type: "object" },
        idempotency: "on",
        directOperationIds: ["op_slack_post"],
        transitiveOperationIds: ["op_slack_post"],
        calledAppExports: [],
        approvedEntryCalls: [],
        sourceSpan: { file: "src/webhooks.ts", line: 2, column: 1 },
      },
    ],
    exports: {
      "billing.notify": "entry_notify",
      "customers.get": "entry_lookup",
    },
    triggers: [
      {
        id: "trg_invoice_failed",
        kind: "event",
        sourceRef: "stripe.invoice.payment_failed",
        eventName: "invoice.payment_failed",
        handlerEntryId: "entry_webhook",
        operationIds: ["op_slack_post"],
      },
      {
        id: "trg_daily_digest",
        kind: "schedule",
        sourceRef: "0 9 * * *",
        handlerEntryId: "entry_helper",
        operationIds: ["op_gql_query"],
      },
    ],
    lifecycle: [
      {
        phase: "webhook_register",
        serviceLocalId: "stripe",
        handlerEntryId: "entry_helper",
        operationIds: [],
      },
    ],
    delivery: {
      rest: true,
      mcp: { enabled: true, description: "Billing notifier MCP" },
      publicContractDigest: "sha256:public",
    },
  };
}

// Rejects non-v2 or incomplete payloads so legacy metadata never masquerades as Manifest v2.
test("parseManifestV2 accepts schemaVersion 2 and rejects legacy shapes", () => {
  assert.ok(parseManifestV2(sampleManifestV2()));
  assert.equal(parseManifestV2({ ...sampleManifestV2(), schemaVersion: 1 }), null);
  assert.equal(parseManifestV2({ schemaVersion: 2 }), null);
  assert.equal(parseManifestV2(null), null);
});

// Inspector projects services, lineage, effective policy layers, all protocols, cross-app deps, and visibility boundaries.
test("projectManifestV2Inspector extracts services, protocols, dependencies, and visibility", () => {
  const manifest = sampleManifestV2();
  const model = projectManifestV2Inspector(manifest);

  assert.deepEqual(publicExportNamesFromManifest(manifest), ["billing.notify", "customers.get"]);
  assert.equal(model.services.length, 2);
  const stripe = model.services.find((item) => item.localId === "stripe");
  assert.deepEqual(stripe.parentLineage, ["@fused/http-base"]);
  assert.equal(stripe.parentServiceRef, "@stripe/base");
  assert.equal(stripe.bucketRef, "billing-prod");
  assert.deepEqual(
    stripe.policies.map((policy) => [policy.key, policy.sourceLayer]),
    [
      ["auth", "bucket"],
      ["defaultHeaders", "app"],
      ["dynamicHeaders", "app"],
      ["retry", "workspace"],
      ["timeout", "app"],
      ["cache", "registry"],
    ],
  );

  // Protocol features split cleanly across REST, GraphQL, MCP, A2A, webhooks, schedules, and lifecycle.
  assert.equal(model.protocolFeatures.rest.length, 2);
  const stripeRest = model.protocolFeatures.rest.find((item) => item.stableKey === "stripe.getCustomer");
  assert.equal(stripeRest.method, "GET");
  assert.equal(stripeRest.path, "/v1/customers/{id}");
  assert.deepEqual(model.protocolFeatures.graphql[0].rootFields, ["invoices", "customer"]);
  assert.equal(model.protocolFeatures.graphql[0].operationType, "query");
  assert.equal(model.protocolFeatures.mcp[0].stableKey, "slack.listChannels");
  assert.equal(model.protocolFeatures.a2a[0].stableKey, "slack.triageAlert");
  assert.equal(model.protocolFeatures.webhooks.length, 1);
  assert.equal(model.protocolFeatures.schedules.length, 1);
  assert.equal(model.protocolFeatures.lifecycle.length, 1);

  // Cross-app dependency records exact called public exports.
  assert.deepEqual(model.appDependencies[0].calledExports, ["events.record"]);

  // slack.postMessage remains internal-only while native stripe.getCustomer is directly exposed.
  const slackPost = model.internalOperations.find((item) => item.stableKey === "slack.postMessage");
  assert.equal(slackPost.exposedDirectly, false);
  assert.deepEqual(slackPost.usedByEntries, ["entry_notify", "entry_webhook"]);
  assert.deepEqual(slackPost.usedByTriggers, ["trg_invoice_failed"]);
  const stripeGet = model.internalOperations.find((item) => item.stableKey === "stripe.getCustomer");
  assert.equal(stripeGet.exposedDirectly, true);

  assert.deepEqual(model.hiddenFromDirectCallers.map((entry) => entry.entryId), ["entry_helper", "entry_webhook"]);
});

// Structured diff classifies additions, removals, and edits into the exact five review sections.
test("diffManifestV2 reports all five structured diff sections against the promoted baseline", () => {
  const baseline = sampleManifestV2();
  const next = structuredClone(baseline);
  next.app.version = "2.2.0";
  // Add one public export, remove one internal operation, change policy timeout, and alter a trigger.
  next.exports["billing.retry"] = "entry_helper";
  next.operations = next.operations.filter((item) => item.id !== "op_a2a_action");
  next.services[0].compiledPolicy.timeout = { ms: 9000, source: "app" };
  next.triggers[0].operationIds = [];

  const diff = diffManifestV2(baseline, next);
  assert.equal(diff.hasBaseline, true);
  assert.equal(hasManifestV2DiffChanges(diff), true);
  assert.deepEqual(diff.publicOperations.added, ["billing.retry"]);
  assert.deepEqual(diff.internalAccess.removed, ["slack.triageAlert"]);
  assert.equal(diff.backgroundAccess.changed[0].key, "event:trg_invoice_failed");
  assert.equal(diff.policy.changed.some((item) => item.key === "stripe.timeout"), true);
  assert.deepEqual(diff.hiddenFromDirectCallers.removed, ["entry_helper"]);

  // Identical versions produce an empty diff across every category.
  const identical = diffManifestV2(baseline, baseline);
  assert.equal(hasManifestV2DiffChanges(identical), false);
});

// Multi-file extraction supports array lists, path->content maps, and single-source fallback cleanly.
test("sourceFilesFromConfig handles array, record, and legacy single-source payloads", () => {
  assert.deepEqual(
    sourceFilesFromConfig({
      files: [
        { path: "src/z.ts", content: "export const z = 1;" },
        { path: "src/a.ts", content: "export const a = 2;" },
      ],
    }).map((file) => file.path),
    ["src/a.ts", "src/z.ts"],
  );
  assert.deepEqual(
    sourceFilesFromConfig({ source_files: { "b.ts": "b", "a.ts": "a" } }).map((file) => file.path),
    ["a.ts", "b.ts"],
  );
  assert.deepEqual(sourceFilesFromConfig({ source: "export default app({});" }), [{ path: "app.ts", content: "export default app({});" }]);
  assert.deepEqual(sourceFilesFromConfig(null), []);
});

// Shared route helpers unwrap plain config envelopes while rejecting array config fields and non-objects.
test("repositoryUrlFromConfig and manifestFromPayload reject array configs safely", () => {
  const manifest = sampleManifestV2();
  assert.equal(repositoryUrlFromConfig({ config: { repository_url: " https://github.com/fused/app " } }), "https://github.com/fused/app");
  assert.equal(repositoryUrlFromConfig({ repositoryUrl: "https://github.com/fused/direct" }), "https://github.com/fused/direct");
  assert.equal(repositoryUrlFromConfig({ config: [] }), undefined);
  assert.equal(repositoryUrlFromConfig(null), undefined);

  assert.deepEqual(manifestFromPayload({ config: { manifest } }), manifest);
  assert.deepEqual(manifestFromPayload({ manifest }), manifest);
  assert.equal(manifestFromPayload({ config: [] }), null);
  assert.equal(manifestFromPayload(null), null);
});
