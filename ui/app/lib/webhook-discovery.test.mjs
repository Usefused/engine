import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
import { webcrypto } from "node:crypto";
import ts from "typescript";
import * as contract from "./webhook-discovery-contract.ts";
import { readAllBoundedPages } from "./bounded-pages.ts";

/** Runs the production adapter against a recorded transport instead of provisioning real ingress. */
function adapter(api) {
  const source = readFileSync(new URL("./webhook-discovery-api.ts", import.meta.url), "utf8");
  const code = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText;
  const exports = {};
  /** Reject dependencies outside this explicit test boundary. */
  function require(name) {
    // The actual transport is replaced so tests cannot modify the user's Engine.
    if (name === "./api") return { api };
    // Validation and pagination still execute production implementations.
    if (name === "./webhook-discovery-contract") return contract;
    if (name === "./bounded-pages") return { readAllBoundedPages };
    throw new Error(`Unexpected dependency ${name}`);
  }
  new Function("require", "exports", "crypto", code)(require, exports, webcrypto);
  return exports;
}
const draft = { name: "stripe-events", service: "stripe", secret: "${bucket.default.secret.signing}" };

// Canonical service tags must remain accurate across Registry-backed and older cached service metadata.
test("service tags preserve provider identity and are searchable", () => {
  assert.equal(contract.webhookServiceTag({service_name:"Payments",canonical_ref:"@stripe/payments",service_slug:"legacy"}),"@stripe/payments");
  assert.equal(contract.webhookServiceTag({service_name:"Payments",service_slug:"@stripe/payments"}),"@stripe/payments");
  assert.equal(contract.webhookServiceTag({service_name:"Payments",service_slug:"payments",provider:{handle:"stripe"}}),"@stripe/payments");
  assert.equal(contract.webhookServiceTag({service_name:"Payments",service_slug:"payments"}),"Payments");
  assert.equal(contract.matchesWebhook({label:"Orders",service_name:"Payments",service_ref:"@stripe/payments",callback_url:"",slug:"orders"},"@stripe/"),true);
});

// The browser shares the reviewed hash with CLI APIs and uses the committed identity for navigation.
test("webhook creation plans first and applies only the reviewed receipt", async () => {
  const calls = [];
  const applied = { registrations: [{ slug: "server-issued-slug" }] };
  const api = { appConfig: {
    /** Record planning without implicitly applying it. */
    plan: async (kind, input) => { calls.push({kind,input}); return {plan_id:"plan",source_hash:input.source_hash,summary:{create_webhook:true}}; },
    /** Confirm the request used the reviewed receipt and return an independent receiving identity. */
    apply: async (kind, input) => { calls.push({kind,input}); return applied; },
  }};
  const client = adapter(api), plan = await client.planWebhook(draft,"ops");
  assert.equal(calls.length,1);
  assert.equal(calls[0].kind,"webhook");
  assert.equal(calls[0].input.config_key,"webhook:stripe-events");
  assert.equal(calls[0].input.owner_team,"ops");
  assert.equal(calls[0].input.config.services.stripe.secret,draft.secret);
  assert.deepEqual(await client.createWebhook(plan), applied);
  assert.deepEqual(calls[1],{kind:"webhook",input:{plan_id:"plan",source_hash:plan.source_hash}});
});

// Creation cannot accidentally reconcile an existing registration bundle to one service.
test("creation rejects an existing webhook name", async () => {
  const client = adapter({appConfig:{plan: async () => ({summary:{create_webhook:false}})}});
  await assert.rejects(client.planWebhook(draft,""),/already exists/);
});

// The UI never offers a managed receiver, credential-bearing URL, or relative path as a provider address.
test("only direct HTTP destinations are copyable", () => {
  const registration = {delivery_mode:"direct",callback_url:"https://engine.example/webhook/stripe"};
  assert.equal(contract.copyableWebhookURL(registration),registration.callback_url);
  for (const change of [{delivery_mode:"managed"},{callback_url:"/webhook/stripe"},{callback_url:"javascript:alert(1)"},{callback_url:"https://user:secret@example.com"}]) {
    assert.equal(contract.copyableWebhookURL({...registration,...change}),null);
  }
});

// Provider routing always relies on Engine's configured public URL while secret references stay strictly validated.
test("configuration omits callback_base_url and rejects raw signing secrets", () => {
  const defaultConfig = contract.webhookConfiguration(draft);
  assert.equal("callback_base_url" in defaultConfig, false);
  assert.throws(() => contract.webhookConfiguration({...draft,secret:"raw-signing-secret"}),/reference/);
  assert.equal(contract.webhookConfiguration({...draft,secret:""}).services.stripe.secret,undefined);
});

// Webhook creation delegates webhook-event filtering to Engine's workspaceServicePage(has_webhooks: true) resolver.
test("webhookServices requests backend has_webhooks filtering", async () => {
  const calls = [];
  const services = [{ service_id: "stripe", service_name: "Stripe", webhook_count: 12 }];
  const client = adapter({
    workspace: {
      getServicesPage: async (limit, offset, names, q, hasWebhooks) => {
        calls.push({ limit, offset, names, q, hasWebhooks });
        return { data: services, total: services.length };
      },
    },
  });
  const loaded = await client.webhookServices();
  assert.deepEqual(loaded, services);
  assert.deepEqual(calls, [{ limit: 100, offset: 0, names: undefined, q: undefined, hasWebhooks: true }]);
});

// One page must issue one direct summary query even when the total spans many pages.
test("discovery sends filters once and returns only the requested server page", async () => {
  const calls = [];
  const rawItem = { service_id: "stripe", service_name: "Stripe", slug: "route", label: "events" };
  const page = { items: [rawItem], total: 1000 };
  const client = adapter({
    // Any attempted service catalogue request is a regression back to discovery fan-out.
    workspace: { getServicesPage: async () => { throw new Error("Unexpected service catalogue request"); } },
    // Record the direct Engine query without automatically fetching subsequent pages.
    mcpGraphql: async (query, variables, options) => { calls.push({ query, variables, options }); return { workspaceWebhookPage: page }; },
  });
  const filters = { limit: 20, offset: 40, serviceId: "stripe", search: "invoice" };
  // Missing lifecycle_mode/subscriptions fields default safely to manual/null for backwards compatibility.
  assert.deepEqual(await client.webhookListings(filters), {
    items: [{ ...rawItem, lifecycle_mode: "manual", subscriptions: null }],
    total: 1000,
  });
  assert.equal(calls.length, 1);
  assert.deepEqual(calls[0].variables, filters);
  assert.match(calls[0].query, /workspaceWebhookPage/);
  assert.match(calls[0].query, /\blifecycle_mode\b/);
  assert.match(calls[0].query, /subscriptions\s*\{\s*active\s+pending\s+rotating\s+renew_failed\s+reconnect_required\s+draining\s+next_renew_at\s+last_error_code\s*\}/);
  assert.doesNotMatch(calls[0].query, /workspaceServices|auth_options|callback_url|signing_secret|token|ciphertext/);
  assert.ok(calls[0].options.signal instanceof AbortSignal);
});

// Managed, relay, manual, and missing-field responses normalize cleanly without inventing secrets or invalid counts.
test("lifecycle parsing normalizes managed, relay, manual, and legacy missing-field payloads", async () => {
  const managedRaw = {
    id: "wh-managed",
    service_id: "svc-1",
    service_name: "Docs",
    slug: "docs-managed",
    label: "Docs watch",
    delivery_mode: "direct",
    signature: "none",
    lifecycle_mode: "managed",
    subscriptions: {
      active: 3,
      pending: 1,
      rotating: 0,
      renew_failed: 0,
      reconnect_required: 0,
      draining: 0,
      next_renew_at: " 2026-12-30T10:15:00Z ",
      last_error_code: "   ",
    },
  };
  const legacyRelayRaw = {
    id: "wh-relay",
    service_id: "svc-2",
    service_name: "Queue",
    slug: "queue-relay",
    label: "Queue relay",
    delivery_mode: "managed",
    signature: "none",
  };
  const client = adapter({
    /** Supplies mixed modern and legacy webhook rows to verify normalization on read. */
    mcpGraphql: async () => ({ workspaceWebhookPage: { items: [managedRaw, legacyRelayRaw], total: 2 } }),
  });
  const result = await client.webhookListings({ limit: 20, offset: 0 });
  assert.equal(result.items[0].lifecycle_mode, "managed");
  assert.deepEqual(result.items[0].subscriptions, {
    active: 3,
    pending: 1,
    rotating: 0,
    renew_failed: 0,
    reconnect_required: 0,
    draining: 0,
    next_renew_at: "2026-12-30T10:15:00Z",
    last_error_code: null,
  });
  // Legacy relay items without lifecycle_mode fall back to relay with null subscriptions.
  assert.equal(result.items[1].lifecycle_mode, "relay");
  assert.equal(result.items[1].subscriptions, null);

  // Malformed or negative counts and blank strings collapse to safe zero/null defaults.
  assert.deepEqual(
    contract.parseWebhookSubscriptionSummary({ active: -2, pending: Number.NaN, rotating: 2.9, last_error_code: "" }),
    { active: 0, pending: 0, rotating: 2, renew_failed: 0, reconnect_required: 0, draining: 0, next_renew_at: null, last_error_code: null }
  );
  assert.equal(contract.parseWebhookLifecycleMode("unknown", "direct"), "manual");
  assert.equal(contract.parseWebhookLifecycleMode(undefined, "managed"), "relay");
  assert.equal(contract.parseWebhookLifecycleMode("managed", "direct"), "managed");
});

// Status pills distinguish healthy managed, degraded managed, relay, and manual registrations compactly.
test("status badges format managed health, warnings, relay, and manual modes accurately", () => {
  assert.deepEqual(
    contract.webhookStatusBadges({
      delivery_mode: "direct",
      signature: "none",
      lifecycle_mode: "managed",
      subscriptions: { active: 3, pending: 0, rotating: 0, renew_failed: 0, reconnect_required: 0, draining: 0 },
    }),
    [{ label: "Managed · 3 active", tone: "emerald" }]
  );
  assert.deepEqual(
    contract.webhookStatusBadges({
      delivery_mode: "direct",
      signature: "none",
      lifecycle_mode: "managed",
      subscriptions: { active: 2, pending: 1, rotating: 0, renew_failed: 1, reconnect_required: 2, draining: 0 },
    }),
    [
      { label: "Managed · 2 active", tone: "slate" },
      { label: "1 renew failed", tone: "red" },
      { label: "2 reconnect required", tone: "amber" },
      { label: "1 pending", tone: "slate" },
    ]
  );
  assert.deepEqual(
    contract.webhookStatusBadges({ delivery_mode: "managed", signature: "none", lifecycle_mode: "relay" }),
    [{ label: "Relay", tone: "slate" }]
  );
  assert.deepEqual(
    contract.webhookStatusBadges({ delivery_mode: "direct", signature: "set", lifecycle_mode: "manual" }),
    [
      { label: "Manual", tone: "subtle" },
      { label: "Signing secret set", tone: "slate" },
    ]
  );
  assert.deepEqual(
    contract.webhookStatusBadges({ delivery_mode: "direct", signature: "none" }),
    [
      { label: "Manual", tone: "subtle" },
      { label: "No signing secret", tone: "slate" },
    ]
  );
});

// Detail count tiles and renewal timestamps keep consistent ordering and reject malformed timestamps.
test("subscription count items and renewal timestamp formatting handle healthy and invalid inputs", () => {
  const counts = contract.webhookSubscriptionCountItems({
    active: 4,
    pending: 1,
    rotating: 2,
    renew_failed: 1,
    reconnect_required: 3,
    draining: 0,
  });
  assert.deepEqual(counts, [
    { key: "active", label: "Active", count: 4, tone: "emerald" },
    { key: "pending", label: "Pending", count: 1, tone: "slate" },
    { key: "rotating", label: "Rotating", count: 2, tone: "slate" },
    { key: "renew_failed", label: "Renew Failed", count: 1, tone: "red" },
    { key: "reconnect_required", label: "Reconnect Required", count: 3, tone: "amber" },
    { key: "draining", label: "Draining", count: 0, tone: "slate" },
  ]);
  const formatted = contract.formatWebhookRenewalTimestamp("2026-12-30T10:15:00Z", "en-US", "UTC");
  assert.ok(formatted && formatted.includes("2026"));
  assert.equal(contract.formatWebhookRenewalTimestamp(null), null);
  assert.equal(contract.formatWebhookRenewalTimestamp("   "), null);
  assert.equal(contract.formatWebhookRenewalTimestamp("not-a-date"), null);
});

// A stale load must stop its network work rather than keep a service scan running after navigation.
test("discovery cancellation reaches the transport and pre-aborted loads issue no request", async () => {
  const controller = new AbortController();
  let calls = 0;
  const client = adapter({
    // Emulate fetch cancellation while leaving control of navigation with the test.
    mcpGraphql: async (_query,_variables,{signal}) => {
      calls++;
      return new Promise((_resolve,reject) => {
        // Fetch rejects once the shared page signal is cancelled.
        signal.addEventListener("abort",() => reject(signal.reason),{once:true});
      });
    },
  });
  const pending = client.webhookListings({limit:20,offset:0},controller.signal);
  controller.abort();
  await assert.rejects(pending,{name:"AbortError"});
  await assert.rejects(client.webhookListings({limit:20,offset:0},controller.signal),{name:"AbortError"});
  assert.equal(calls,1);
});
