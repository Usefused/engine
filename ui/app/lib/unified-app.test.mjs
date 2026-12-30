import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import ts from "typescript";
import { webcrypto } from "node:crypto";
import * as contract from "./unified-app-contract.ts";
import * as builderContract from "./app-builder-contract.ts";
import * as describeContract from "./app-describe-contract.ts";
import * as authorization from "./authorization-error.ts";

// Load the real client and typed errors against a recorded transport without invoking a model or mutating an Engine.
function client(mock, module = "unified-app-api") {
  const source = readFileSync(new URL(`./${module}.ts`, import.meta.url), "utf8");
  const code = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText;
  const exports = {};
  // Only the production transport and pure contract module may cross this test boundary.
  const require = (name) => {
    // All authoring modules share the same recorded transport.
    if (name === "./app-describe-api") return client(mock, "app-describe-api");
    // Pure selection and plan-envelope rules remain production code in these integration-style tests.
    if (name === "./app-describe-contract") return describeContract;
    if (name === "./app-builder-contract") return builderContract;
    if (name === "./api") return { api: mock };
    if (name === "./unified-app-contract") return contract;
    // Recovery must recognize the same typed error emitted by the production transport.
    if (name === "./authorization-error") return authorization;
    throw new Error(`Unexpected dependency ${name}`);
  };
  new Function("require", "exports", "crypto", code)(require, exports, webcrypto);
  return exports;
}
const source = 'import * as z from "zod/mini";\nimport { app, useFunction } from "@fused/unified-app";\nexport default app("stripe-checkout", { version: "1.0.0" }, () => {\n  const run = useFunction({ description: "Run", input: z.object({}), output: z.object({}), idempotency: "off", async execute() { return {}; } });\n  return { run };\n});';
const service = { service_id: "service-id", service_version_id: "version-id", version: "v1", operations: ["getCustomer"] };

// Source revisions must preserve authored aliases, versions, and unrelated configuration while revising only code.
test("agent revision updates source on the pinned contract without altering identity or settings", async () => {
  const baseline = { name: "stripe-checkout", description: "Existing checkout", source, services: { Stripe: { ...service, operations: ["PostCustomers", "PostCheckoutSessions"] } }, serviceSettings: { Stripe: { service_id: service.service_id, config: { auth: { type: "bearer", name: "bearerAuth" }, bucket: "billing" } } }, configSettings: { mcp: { enabled: true } }, webhookAttachment: "existing-events" };
  const original = structuredClone(baseline);
  const mock = transport({
    RevisePromptUnifiedApp: { draftPromptUnifiedApp: JSON.stringify({ source: source + "\n// lookup then reuse or create", explanation: "Added customer lookup." }) },
  });
  const revised = await client(mock.api).reviseUnifiedApp("Reuse the customer by email, or create one", baseline, () => {});
  assert.deepEqual(baseline, original);
  assert.equal(revised.name, baseline.name);
  assert.equal(revised.description, baseline.description);
  assert.deepEqual(revised.services, baseline.services);
  assert.deepEqual(revised.serviceSettings, baseline.serviceSettings);
  assert.deepEqual(revised.configSettings, baseline.configSettings);
  assert.equal(revised.webhookAttachment, baseline.webhookAttachment);
  assert.match(revised.source, /lookup then reuse/);
  assert.deepEqual(mock.calls.map((call) => call.operation), ["RevisePromptUnifiedApp"]);
  const request = mock.calls[0].variables;
  assert.equal(request.source, baseline.source);
  assert.deepEqual(JSON.parse(request.selections).map((item) => [item.service, item.version, item.operation]), [["Stripe", "v1", "PostCustomers"], ["Stripe", "v1", "PostCheckoutSessions"]]);
});

// Failures and diagnosis-only replies must never mutate baseline source or service scope.
test("revision leaves the baseline intact when source generation fails or only diagnoses", async () => {
  const baseline = { name: "checkout", description: "", source, services: { Stripe: service } };
  const original = structuredClone(baseline);
  const mock = transport({
    RevisePromptUnifiedApp: { draftPromptUnifiedApp: JSON.stringify({ source: "", explanation: "Engine serialization requires a fix; source is valid." }) },
  });
  const revised = await client(mock.api).reviseUnifiedApp("Fix serializer error", baseline, () => {});
  assert.deepEqual(revised.services, baseline.services);
  assert.equal(revised.source, baseline.source);
  assert.match(revised.explanation, /Engine serialization/);
  mock.api.graphql = async () => { throw new Error("offline"); }; // A failed revision cannot mutate baseline objects.
  await assert.rejects(client(mock.api).reviseUnifiedApp("Add lookup", baseline, () => {}), /offline/);
  assert.deepEqual(baseline, original);
});

// Editing uses the existing source and exact reviewed pins without rediscovering services or deploying anything.
test("AI source revision preserves the baseline and selected provider contracts", async () => {
  const mock = transport({ RevisePromptUnifiedApp: { draftPromptUnifiedApp: JSON.stringify({ source: source + "\n// revised" }) } });
  const result = await client(mock.api, "app-describe-api").draftAppSource("Fix the checkout error", { stripe: service }, () => {}, source);
  assert.equal(result, source + "\n// revised");
  assert.equal(mock.calls.length, 1);
  assert.equal(mock.calls[0].operation, "RevisePromptUnifiedApp");
  assert.equal(mock.calls[0].variables.source, source);
  assert.deepEqual(JSON.parse(mock.calls[0].variables.selections), [{ service: "stripe", service_id: service.service_id, version: "v1", operation: "getCustomer" }]);
});

// Failed or oversized revisions must leave the caller's draft unchanged and avoid unbounded paid requests.
test("AI source revision rejects oversized context and preserves clarification", async () => {
  const mock = transport({ RevisePromptUnifiedApp: { draftPromptUnifiedApp: JSON.stringify({ source: "", clarification: "Select the price lookup operation first." }) } });
  const drafter = client(mock.api, "app-describe-api");
  await assert.rejects(drafter.draftAppSource("Fix", { stripe: service }, () => {}, "x".repeat(128 * 1024 + 1)), /128 KiB/);
  assert.equal(mock.calls.length, 0);
  await assert.rejects(drafter.draftAppSource("Fix", { stripe: service }, () => {}, source), /Select the price lookup/);
});

// Runtime diagnoses must not become red generation errors or empty replacements for valid app code.
test("AI review accepts findings without changing valid Stripe array input", async () => {
  const explanation = "line_items matches the selected array contract. The pasted serialization error occurs before dispatch. Check the deployed Engine version and retry with its form-array fix.";
  const mock = transport({ RevisePromptUnifiedApp: { draftPromptUnifiedApp: JSON.stringify({ source: "", clarification: "", explanation }) } });
  const result = await client(mock.api, "app-describe-api").reviseAppSource("Investigate: deepObject parameter requires an object", { stripe: service }, () => {}, source);
  assert.deepEqual(result, { source: "", explanation });
  assert.equal(mock.calls.length, 1);
  assert.equal(mock.calls[0].variables.source, source);
  assert.match(mock.calls[0].variables.q, /deepObject/);
});

// Creation still needs executable source; optional review prose cannot weaken the source or response bounds.
test("AI review distinguishes changes, questions, malformed replies, and initial creation", () => {
  assert.deepEqual(contract.decodeUnifiedSourceRevision(JSON.stringify({ source, explanation: "Validated provider response fields." })), { source, explanation: "Validated provider response fields." });
  assert.deepEqual(contract.decodeUnifiedSourceRevision(JSON.stringify({ source })), { source, explanation: "" });
  assert.throws(() => contract.decodeUnifiedSource(JSON.stringify({ source: "", explanation: "No change needed" })), /app\(\.\.\.\) and useFunction/);
  assert.throws(() => contract.decodeUnifiedSource(JSON.stringify({ source: "export default buildUnifiedApp({});" })), /Retired buildUnifiedApp/);
  assert.throws(() => contract.decodeUnifiedSourceRevision(JSON.stringify({ source: "", clarification: "Which price?" })), contract.UnifiedSourceClarificationError);
  for (const result of [null, [], {}, { source: 3 }, { source: "" }, { source: " ", explanation: " " }, { source: "", explanation: 3 }, { source, explanation: "x".repeat(8193) }, { source: "not TypeScript", explanation: "Changed" }]) {
    assert.throws(() => contract.decodeUnifiedSourceRevision(JSON.stringify(result)));
  }
});

// Each fixture simulates the exact Registry drafting envelopes and records the selected transport.
function transport(overrides = {}) {
  const calls = [];
  const responses = {
    DraftPromptUnifiedApp: { draftPromptUnifiedApp: JSON.stringify({ source }) },
    ...overrides,
  };
  // Reject any unplanned query so a new side effect cannot hide in a successful drafting test.
  function send(channel, query, variables) {
    const operation = query.match(/query\s+(\w+)/)?.[1];
    calls.push({ channel, operation, variables });
    if (!responses[operation]) throw new Error(`Unexpected operation ${operation}`);
    return Promise.resolve(responses[operation]);
  }
  return { calls, api: { graphql: (q, v) => send("registry", q, v), mcpGraphql: (q, v) => send("engine", q, v) } };
}

// Strict fused/v1 App config omits retired bucket, services, and webhook attachment fields.
test("Unified App config builds a strict fused/v1 App document", () => {
  const draft = { source, description: "Handle payments", webhookAttachment: "payments-events", services: { stripe: { ...service, operations: [], webhooks: ["payment.succeeded"] } } };
  const config = contract.unifiedConfig(draft, "payment-handler", "1.0.0", "payments");
  assert.deepEqual(config, {
    apiVersion: "fused/v1",
    kind: "unified_app",
    name: "payment-handler",
    version: "1.0.0",
    description: "Handle payments",
    source,
    owner_team: "payments",
  });
  assert.equal("bucket" in config, false);
  assert.equal("services" in config, false);
  assert.equal("webhook_attachment" in config, false);
  assert.throws(() => contract.unifiedConfig({ ...draft, source: "" }, "payment-handler", "1.0.0"), /source is required/);
});

// Legacy provider metadata refreshes exact reviewed pins once, then reuses unchanged source and selection.
test("plan repairs missing provider identity once without changing the requested app", async () => {
  const calls = [];
  const requestConfig = { name: "Customer", version: "1.0.0", source };
  const mock = {
    workspace: {
      // An enabled version still needs metadata repair when created by an older Engine.
      getServices: async () => [{ service_id: service.service_id, enabled_versions: [{ service_version_id: service.service_version_id, status: "active" }] }],
      // Record exact pins rather than accepting an inferred latest version.
      refreshServiceContract: async (...args) => calls.push(["refresh", ...args]),
    },
    appConfig: {
      // The first admission fails before creating a plan; the second binds refreshed metadata.
      plan: async (kind, request) => {
        calls.push(["plan", kind, request]);
        // Trigger migration recovery only before the recorded refresh.
        if (calls.length === 1) throw new authorization.APIRequestError(409, { code: "service_provider_identity_unavailable" });
        return { plan_id: "repaired" };
      },
    },
  };
  const result = await client(mock).planUnifiedApp(requestConfig, { stripe: service, alias: service }, () => {});
  assert.equal(result.plan_id, "repaired");
  assert.deepEqual(calls[1], ["refresh", "service-id", "version-id"]);
  assert.deepEqual(calls[0], calls[2]);
  assert.equal(calls.length, 3);
});

// Canonical picker names must repair legacy membership through verified activation before authorization runs.
test("plan repairs an active legacy service name only during user compilation", async () => {
  const calls = [];
  const mock = {
    workspace: {
      // Registry metadata identifies the same immutable service despite its older saved slug.
      getServices: async () => [{ service_id: service.service_id, service_slug: "stripe", canonical_ref: "@stripe/stripe", enabled_versions: [{ service_version_id: service.service_version_id, status: "active" }] }],
      // Re-adding the exact pin repairs identity without changing the activated version.
      addService: async (...args) => calls.push(["activate", ...args]),
    },
    appConfig: {
      // Capture ordering so plan admission cannot run before the legacy name is repaired.
      plan: async () => { calls.push(["plan"]); return { plan_id: "p" }; },
    },
  };
  const config = { name: "Customer", version: "1.0.0", source };
  // Agent validation has no authority to change membership metadata.
  await assert.rejects(client(mock).planUnifiedApp(config, { "@stripe/stripe": service }, () => {}, "", false), /Validate and compile/);
  assert.deepEqual(calls, []);
  await client(mock).planUnifiedApp(config, { "@stripe/stripe": service }, () => {});
  assert.deepEqual(calls, [["activate", "service-id", "@stripe/stripe", "v1", "version-id"], ["plan"]]);
});

// Admission errors never become unbounded retries or permission-bypassing recovery.
test("plan stops after one repair and never refreshes unrelated errors", async () => {
  for (const code of ["service_provider_identity_unavailable", "permission_denied"]) {
    let attempts = 0;
    let refreshes = 0;
    const mock = {
      workspace: {
        // Keep the existing immutable activation constant throughout the failed retry.
        getServices: async () => [{ service_id: service.service_id, enabled_versions: [{ service_version_id: service.service_version_id, status: "active" }] }],
        // Count repair mutations independently from plan attempts.
        refreshServiceContract: async () => { refreshes += 1; },
      },
      appConfig: {
        // A persistent server failure must escape the bounded recovery path.
        plan: async () => { attempts += 1; throw new authorization.APIRequestError(409, { code }); },
      },
    };
    await assert.rejects(client(mock).planUnifiedApp({ name: "Customer", version: "1" }, { stripe: service }, () => {}));
    // Only the explicit migration error authorizes the one repair attempt.
    assert.equal(refreshes, code === "service_provider_identity_unavailable" ? 1 : 0);
    assert.equal(attempts, 1 + refreshes);
  }
});

// Private source compilation is the first lifecycle action, and only follows explicit UI review.
test("plan activates exact dependencies and submits the strict fused/v1 unified-app plan envelope", async () => {
  const calls = [];
  const mock = {
    workspace: {
      // Empty membership forces a reviewed exact activation before planning.
      getServices: async () => [],
      addService: async (...args) => calls.push(["activate", ...args]),
    },
    appConfig: {
      // Capture the real plan shape while prohibiting accidental apply in this boundary.
      plan: async (kind, input) => { calls.push(["plan", kind, input]); return { plan_id: "p", plan_revision: 1, config_key: input.config_key, source_hash: "sha256:engine" }; },
    },
  };
  const config = contract.unifiedConfig({ source, description: "", services: { "@stripe/stripe": service } }, "Customer", "1.0.0");
  const plan = await client(mock).planUnifiedApp(config, { "@stripe/stripe": service }, () => {});
  assert.deepEqual(calls[0], ["activate", "service-id", "@stripe/stripe", "v1", "version-id"]);
  assert.equal(calls[1][1], "unified-app");
  assert.equal(calls[1][2].config_key, "unified_app:customer:1.0.0");
  assert.equal("source_hash" in calls[1][2], false);
  assert.equal("owner_team" in calls[1][2], false);
  assert.deepEqual(calls[1][2].config, { apiVersion: "fused/v1", kind: "unified_app", name: "Customer", version: "1.0.0", source });
  assert.equal(plan.source_hash, "sha256:engine");
  assert.equal(config.kind, "unified_app");
  assert.equal(config.source, source);
});

// Bad model output must never turn into a successful empty source draft.
test("source validation mirrors CLI ambiguity and size checks", () => {
  assert.throws(() => contract.decodeUnifiedSource('{"clarification":"Specify the mapping"}'), /Specify the mapping/);
  assert.throws(() => contract.decodeUnifiedSource('{"source":""}'), /app\(\.\.\.\) and useFunction/);
  assert.throws(() => contract.decodeUnifiedSource(JSON.stringify({ source: 'export default app("demo", { version: "1.0.0" }, () => ({}));' })), /useFunction/);
  assert.throws(() => contract.decodeUnifiedSource(JSON.stringify({ source: "export default buildUnifiedApp({});" })), /Retired buildUnifiedApp/);
  assert.throws(() => contract.decodeUnifiedSource(JSON.stringify({ source: source + "x".repeat(65536) })), /bounded/);
  assert.throws(() => contract.decodeUnifiedSource("not JSON"));
});

// CLI event matching gives exact names precedence and rejects tied candidates.
test("event matching fails closed on ambiguity", () => {
  const events = [{ name: "payment.created", description: "Payment created" }, { name: "payment.updated", description: "Payment updated" }];
  assert.throws(() => describeContract.matchDescribeEvents(["payment"], events), /exact webhook event/);
  assert.deepEqual(describeContract.matchDescribeEvents(["payment.created"], events), ["payment.created"]);
  assert.deepEqual(describeContract.matchDescribeEvents([], events), ["payment.created", "payment.updated"]);
});

// Hydration proves named operations still belong to the exact immutable pin.
test("selection hydration rejects missing operations and mismatched versions", async () => {
  // An empty operation catalogue cannot satisfy a non-empty proposal.
  const api = { graphql: async () => ({ service: { id: "service-id", webhooks: [] }, serviceVersions: [{ id: "version-id", name: "v1" }], serviceOperations: [] }) };
  await assert.rejects(client(api, "app-describe-selection").loadDescribedSelection({ stripe: service }), /unavailable/);
  // A same-named version with another immutable ID must not substitute for the selected version.
  api.graphql = async () => ({ service: { id: "service-id", webhooks: [] }, serviceVersions: [{ id: "different-version", name: "v1" }], serviceOperations: [{ id: "op-id", name: "getCustomer" }] });
  await assert.rejects(client(api, "app-describe-selection").loadDescribedSelection({ stripe: service }), /unavailable/);
});

// Hydrated IDs connect described operations and events to the existing manual picker.
test("selection hydration preserves operation and event states", async () => {
  const calls = [];
  // Capture exact-version reads while returning a bounded provider fixture.
  const api = { graphql: async (query, variables) => {
    calls.push(variables);
    return { service: { id: "service-id", webhooks: [{ id: "event-id", name: "payment.succeeded" }] }, serviceVersions: [{ id: "version-id", name: "v1" }], serviceOperations: [{ id: "op-id", name: "getCustomer" }] };
  } };
  const hydrated = await client(api, "app-describe-selection").loadDescribedSelection({ stripe: { ...service, webhooks: ["payment.succeeded"] } });
  assert.deepEqual(calls, [{ id: "service-id", version: "v1" }]);
  assert.deepEqual([...hydrated.selections["service-id"]], ["op-id"]);
  assert.deepEqual([...hydrated.webhookSelections["service-id"]], ["event-id"]);
  assert.equal(hydrated.versionSelections["service-id"], "version-id");
});

// Requests across different services must share the same finite pool, not one pool per operation group.
test("describe scheduler caps concurrency and preserves request order", async () => {
  const schedule = describeContract.createDescribeScheduler();
  let active = 0, maximum = 0;
  const releases = [];
  // Hold each admitted request so accidental eager scheduling is visible without timing assumptions.
  const jobs = Array.from({ length: 9 }, (_, index) => schedule(async () => {
    active++; maximum = Math.max(maximum, active);
    await new Promise((resolve) => releases.push(resolve));
    active--; return index;
  }));
  assert.equal(releases.length, 4);
  // Release successive batches while allowing promise continuations to admit waiting work.
  for (let batch = 0; batch < 3; batch++) {
    releases.splice(0).forEach((release) => release());
    await new Promise((resolve) => setImmediate(resolve));
  }
  assert.deepEqual(await describeContract.settleDescribe(jobs), [0,1,2,3,4,5,6,7,8]);
  assert.equal(maximum, 4);
});

// A failed paid request cancels queued work and drains admitted siblings before another attempt can start.
test("describe scheduler stops queued work on failure", async () => {
  const schedule = describeContract.createDescribeScheduler();
  let started = 0;
  const releases = [];
  const failure = new Error("provider unavailable");
  const jobs = Array.from({ length: 8 }, (_, index) => schedule(async () => {
    started++;
    await new Promise((resolve) => releases.push(resolve));
    // One provider failure invalidates this complete discovery snapshot.
    if (index === 0) throw failure;
    return index;
  }));
  const settled = assert.rejects(describeContract.settleDescribe(jobs), /provider unavailable/);
  releases.splice(0).forEach((release) => release());
  await settled;
  assert.equal(started, 4);
});

// Clarification must request a revised selection rather than endlessly retrying the same incomplete pins.
// Both stages share question handling while retaining the source-specific retry behavior.
test("source clarification is distinguishable from a retryable transport failure", () => {
  assert.throws(() => contract.decodeUnifiedSource('{"clarification":"Which lookup should be used?"}'), contract.UnifiedSourceClarificationError);
  assert.throws(() => contract.decodeUnifiedSource('{"clarification":"Which lookup should be used?"}'), contract.AppDescriptionClarificationError);
  assert.throws(() => contract.decodeUnifiedSource('{"source":""}'), (error) => !(error instanceof contract.UnifiedSourceClarificationError));
});

// A plain-language answer supplements the user's original goal without inventing endpoint names or losing earlier decisions.
test("description follow-ups preserve the original goal and ordered answers", () => {
  const goal = "Create a payment link for the subscription they picked using their email and name.";
  const answers = [{ question: "Is this a new subscription or an existing one?", answer: "A new subscription" }];
  const continued = describeContract.describeGoalWithAnswers(goal, answers);
  assert.ok(continued.startsWith(goal));
  assert.ok(continued.endsWith(JSON.stringify(answers)));
  assert.equal(describeContract.describeGoalWithAnswers(goal, []), goal);
  assert.deepEqual(answers, [{ question: "Is this a new subscription or an existing one?", answer: "A new subscription" }]);
  assert.throws(() => describeContract.describeGoalWithAnswers("界".repeat(6000), []), /too long/);
});

// Editing an existing team-owned app must carry its immutable owner inside the strict v1 config document.
test("successor planning retains the saved owner team inside config", async () => {
  let submitted;
  const mock = {
    workspace: {
      // Already-enabled dependencies require no workspace mutation during the successor plan.
      getServices: async () => [{ service_id: service.service_id, enabled_versions: [{ service_version_id: service.service_version_id, status: "active" }] }],
    },
    appConfig: {
      // Record the exact request crossing the production management boundary.
      plan: async (kind, request) => { submitted = { kind, request }; return { plan_id: "successor", plan_revision: 1, config_key: request.config_key, source_hash: "sha256:successor" }; },
    },
  };
  await client(mock).planUnifiedApp({ name: "Customer", version: "1.0.1", source }, { stripe: service }, () => {}, "payments");
  assert.equal(submitted.kind, "unified-app");
  assert.equal("owner_team" in submitted.request, false);
  assert.equal(submitted.request.config.owner_team, "payments");
  assert.equal(submitted.request.config_key, "unified_app:customer:1.0.1");
});

// Conversational compilation must not enable services or rewrite persisted contract metadata behind the form.
test('agent compilation leaves dependency activation and repair to the user', async () => {
  let mutations = 0;
  const mock = {
    workspace: {
      // Missing selections need an explicit user compile action before conversational validation.
      getServices: async () => [],
      addService: async () => { mutations++; },
      refreshServiceContract: async () => { mutations++; },
    },
    appConfig: { plan: async () => { throw new authorization.APIRequestError(409, { code: 'service_provider_identity_unavailable' }); } },
  };
  await assert.rejects(client(mock).planUnifiedApp({ name: 'Customer', version: '1' }, { stripe: service }, () => {}, '', false), /Validate and compile/);
  mock.workspace.getServices = async () => [{ service_id: service.service_id, enabled_versions: [{ service_version_id: service.service_version_id, status: 'active' }] }];
  await assert.rejects(client(mock).planUnifiedApp({ name: 'Customer', version: '1' }, { stripe: service }, () => {}, '', false));
  assert.equal(mutations, 0);
});
