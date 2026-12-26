import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test, { describe } from "node:test";
import { randomUUID } from "node:crypto";
import { buildExecutionBundle } from "../src/bundle";
import { createMockHost, executeBundleInVm } from "./helpers";
const billingAppsDir = path.resolve(__dirname, "../../../billing/apps");
const account = "11111111-1111-4111-8111-111111111111";
const customer = { account_id: account, name: "Example", email: "billing@example.test", reference: "" };
const dev = { id: "p_dev", lookup_key: "fused_dev_monthly", unit_amount: 2000, currency: "usd", recurring: { interval: "month", interval_count: 1 } };
const scale = { id: "p_scale", lookup_key: "fused_scale_up_monthly", unit_amount: 19900, currency: "usd", recurring: { interval: "month", interval_count: 1 } };
// app compiles deployed source with recorded host effects and optional upgrade-policy drift, never real credentials.
async function app(name: string, respond: (request: any) => unknown, portalOverride?: any) {
 const entryFile = path.join(billingAppsDir, `${name}.ts`);
 const source = fs.readFileSync(entryFile, "utf8");
 // Exact-operation fixtures exercise the real compiler's literal-target admission checks across all declared services.
 const selectedOperations = [...source.matchAll(/service:\s*"([^"]+)",\s*operation:\s*"(\w+)"/g)].map((match) => ({ service: match[1], operation: match[2], serviceId: randomUUID(), serviceVersionId: randomUUID(), endpointId: randomUUID() }));
 const bundle = await buildExecutionBundle({ entryFile, selectedOperations });
 // Host responses preserve the bridge envelope while policy overrides model real provider configuration drift.
 const host = createMockHost((request) => {
  // Common reviewed portal fixtures keep unrelated tests focused on their own effects.
  if (request.operation === "GetBillingPortalConfigurations") return { has_more: false, data: ["manage", "upgrade"].map(policy => ({ id: policy, metadata: { fused_billing_policy: policy, fused_billing_upgrade_price: portalOverride?.price || scale.id }, features: { subscription_update: { default_allowed_updates: ["price"], enabled: policy !== "manage", proration_behavior: "always_invoice", billing_cycle_anchor: "unchanged", schedule_at_period_end: { conditions: [] }, ...(policy === "upgrade" ? portalOverride : {}) } } })) };
  return respond(request);
 });
 const deployed = executeBundleInVm(bundle.code, host).app as {
  input: { parse(value: unknown): unknown };
  output: { parse(value: unknown): any };
  execute(context: { input: unknown }): Promise<unknown>;
 };
 return {
  // Exercise the deployed schemas in the same order as the isolated Engine runtime.
  async execute({ input }: { input: unknown }) { return deployed.output.parse(await deployed.execute({ input: deployed.input.parse(input) })); }
 };
}
// When vendored into Engine, ../../../billing/apps is not copied, so skip the suite cleanly instead of failing CI.
describe("billing apps", { skip: !fs.existsSync(billingAppsDir) ? "billing/apps fixtures are unavailable outside the Registry repository" : false }, () => {
// A stable account marker prevents reuse of another account's customer even when email addresses match.
test("billing customer creates once and validates retained ownership", async () => {
 let creates = 0; let exists = false;
 const run = await app("customer", request => {
  // Lists recover the provider identity after Registry loses a response.
  if (request.operation === "GetCustomers") return { data: exists ? [{ id: "cus", metadata: { fused_account_id: account } }] : [], has_more: false };
  if (request.operation === "PostCustomers") { creates++; exists = true; return { id: "cus" }; } // Only a missing account marker permits creation.
  if (request.operation === "GetCustomersCustomer") return { id: "cus", metadata: { fused_account_id: "other" } }; // A malicious retained reference must be rejected.
  throw Error("unexpected effect");
 });
 await run.execute({ input: customer }); await run.execute({ input: customer }); assert.equal(creates, 1);
 await assert.rejects(run.execute({ input: { ...customer, reference: "cus" } }), /does not belong/);
});
// App composition must resolve the customer before issuing a checkout and must reuse an open matching checkout.
test("billing link composes customer app and avoids duplicate checkout", async () => {
 let pending = false; let creates = 0; const effects: string[] = [];
 const run = await app("subscription-link", request => {
  effects.push(request.unifiedApp || request.operation);
  if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } }; // Exercise the real child-call envelope.
  if (request.operation === "GetPrices") return { data: [{ ...dev, id: "unrelated", lookup_key: "another_product" }, dev, scale], has_more: false }; // Only the exact reviewed lookup key may match.
  if (request.operation === "GetSubscriptions") return { data: [], has_more: false }; // An account without a subscription requires checkout.
  if (request.operation === "GetCheckoutSessions") return { data: pending ? [{ id: "session", url: "https://pay.example/checkout", mode: "subscription", allow_promotion_codes: true, client_reference_id: account, metadata: { fused_plan: "dev" } }] : [], has_more: false };
  if (request.operation === "PostCheckoutSessions") { pending = true; creates++; assert.equal(request.input.allow_promotion_codes, true); return { url: "https://pay.example/checkout" }; } // Record the only mutating provider call.
  throw Error("unexpected effect");
 });
 const input = { customer, plan: { id: "dev", amount: 2000, currency: "usd", interval: "month" }, return_url: "https://fused.example/billing", request_id: randomUUID() };
 await run.execute({ input }); await run.execute({ input }); assert.equal(creates, 1); assert.ok(effects.indexOf("customer") < effects.indexOf("PostCheckoutSessions"));
});
// An upgrade changes the existing subscription item through provider confirmation rather than creating another subscription.
test("billing link upgrades existing subscriptions through confirmation", async () => {
 let flow: any;
 const run = await app("subscription-link", request => {
  if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } }; // The child reference stays private to the parent.
  if (request.operation === "GetPrices") return { data: [scale], has_more: false }; // The target price is server-selected.
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", status: "active", metadata: { fused_account_id: account }, items: { data: [{ id: "item", price: dev }] } }], has_more: false };
  if (request.operation === "PostBillingPortalSessions") { flow = request.input.flow_data; return { url: "https://pay.example/change" }; } // Capture confirmation without charging anything.
  throw Error("unexpected effect");
 });
 await run.execute({ input: { customer, plan: { id: "scale-up", amount: 19900, currency: "usd", interval: "month" }, return_url: "https://fused.example/billing", request_id: randomUUID() } });
 assert.equal(flow.subscription_update_confirm.subscription, "sub"); assert.equal(flow.subscription_update_confirm.items[0].price, "p_scale");
});
// Paid invoice evidence controls access across upgrades, downgrades, and cancellation.
test("billing status preserves paid periods and rejects unpaid upgrades", async () => {
 let current = scale; let paid = dev; let status = "active";
 const until = Math.floor(Date.now() / 1000) + 3600;
 const run = await app("subscription-status", request => {
  if (request.operation === "GetCustomersCustomer") return { id: "cus", metadata: { fused_account_id: account } }; // Scope every provider read to the owning account.
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", status, metadata: { fused_account_id: account }, items: { data: [{ price: current }] } }], has_more: false };
  if (request.operation === "GetInvoices") return { has_more: false, data: [{ status: "paid", lines: { has_more: false, data: [{ pricing: { price_details: { price: paid.id } }, amount: paid.unit_amount, period: { end: until } }] } }] };
  if (request.operation === "GetPrices") return { data: [dev, scale], has_more: false }; // Both historical and current paid tiers can be recognized.
  throw Error("unexpected effect");
 });
 let result = await run.execute({ input: { ...customer, reference: "cus" } }); assert.equal(result.plan, "dev"); assert.ok(result.access_until);
 paid = scale; current = dev; result = await run.execute({ input: { ...customer, reference: "cus" } }); assert.equal(result.plan, "scale-up"); assert.ok(result.access_until);
 status = "canceled"; result = await run.execute({ input: { ...customer, reference: "cus" } }); assert.equal(result.access_until, null);
});

// Cancellation must remain available even if a plan price is retired; only provider confirmation applies it.
test("billing cancellation opens confirmation without price lookup or a new purchase", async () => {
 let flow: any;
 const run = await app("subscription-link", request => {
  if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } }; // Customer ownership is still established first.
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", status: "active", metadata: { fused_account_id: account } }], has_more: false }; // Cancel does not depend on a current price item.
  if (request.operation === "PostBillingPortalSessions") { flow = request.input.flow_data; return { url: "https://pay.example/cancel" }; } // Capture the confirmation flow without applying cancellation.
  throw Error("unexpected price lookup or purchase");
 });
 await run.execute({ input: { customer, action: "cancel", return_url: "https://engine.example/integrations/settings?tab=billing", request_id: randomUUID() } });
 assert.equal(flow.type, "subscription_cancel"); assert.equal(flow.subscription_cancel.subscription, "sub");
});

// Invalid return destinations fail at input validation before any provider effect.
test("billing link rejects unsafe return URLs without browser globals", async () => {
 const run = await app("subscription-link", () => { throw Error("provider must not run"); });
 for (const return_url of ["http://fused.example/billing", "javascript:alert(1)", "https://user@fused.example/billing", "https://fused.example/ bad"]) {
  await assert.rejects(run.execute({ input: { customer, action: "cancel", return_url, request_id: randomUUID() } }));
 }
});

// Local Engine returns must survive the app boundary while arbitrary public HTTP URLs remain rejected.
test("billing portal retains the configured loopback settings return", async () => {
 let returned = "";
 // Exercise the actual compiled app with only the ownership and portal effects required by management.
 const run = await app("subscription-link", request => {
  // The customer child retains ownership verification before portal creation.
  if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } };
  // An existing account-owned subscription is sufficient for management.
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", status: "active", metadata: { fused_account_id: account } }], has_more: false };
  // The exact Registry-selected return destination must reach the provider unchanged.
  if (request.operation === "PostBillingPortalSessions") { returned = request.input.return_url; return { url: "https://pay.example/manage" }; }
  throw Error("unexpected effect");
 });
 for (const return_url of ["http://127.0.0.1:53182/integrations/settings?tab=billing", "http://localhost:53182/integrations/settings?tab=billing", "http://[::1]:53182/integrations/settings?tab=billing"]) {
  await run.execute({ input: { customer, action: "manage", return_url, request_id: randomUUID() } });
  assert.equal(returned, return_url);
 }
});

// Multiple recent invoices must preserve the highest paid tier despite later adjustments or an unpaid provider update.
test("paid upgrade activates immediately and later lower invoices do not erase its remaining period", async () => {
 const now = Math.floor(Date.now() / 1000), until = now + 86400;
 let upgraded = false;
 // These exact invoice effects model settled upgrade proration alongside the original paid month.
 const run = await app("subscription-status", request => {
  if (request.operation === "GetCustomersCustomer") return { id: "cus", metadata: { fused_account_id: account } }; // Keep ownership mandatory.
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", customer: "cus", status: "active", metadata: { fused_account_id: account }, items: { data: [{ price: scale }] } }], has_more: false }; // Provider selection alone grants no higher tier.
  if (request.operation === "GetPrices") return { data: [dev, scale], has_more: false }; // Both paid prices belong to the reviewed catalogue.
  if (request.operation === "GetInvoices") return { has_more: false, data: [dev, ...(upgraded ? [scale] : [])].map(price => ({ status: "paid", lines: { has_more: false, data: [{ price: price.id, amount: price.unit_amount, period: { start: now - 60, end: until } }] } })) }; // A settled proration supplies the missing higher-tier evidence.
  throw Error("unexpected effect");
 });
 let result = await run.execute({ input: { ...customer, reference: "cus" } });
 assert.equal(result.plan, "dev"); assert.equal(result.pending_plan, "scale-up"); assert.equal(result.pending_change, "awaiting_payment"); assert.equal(result.change_at, null);
 upgraded = true; result = await run.execute({ input: { ...customer, reference: "cus" } });
 assert.equal(result.plan, "scale-up"); assert.equal(result.pending_change, "");
});
// A scheduled downgrade retains the higher paid plan while exposing the exact next phase and effective date.
test("scheduled downgrade displays its renewal date without lowering current paid access", async () => {
 const now = Math.floor(Date.now() / 1000), until = now + 86400;
 // Provider schedule identity must match the same subscription and customer before display.
 const run = await app("subscription-status", request => {
  if (request.operation === "GetCustomersCustomer") return { id: "cus", metadata: { fused_account_id: account } }; // Ownership remains the first check.
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", customer: "cus", schedule: "sched", status: "active", metadata: { fused_account_id: account }, items: { data: [{ price: scale }] } }], has_more: false }; // Current subscription remains higher until renewal.
  if (request.operation === "GetSubscriptionSchedulesSchedule") return { subscription: "sub", customer: "cus", status: "active", phases: [{ start_date: now - 60, items: [{ price: scale.id }] }, { start_date: until, items: [{ price: dev.id }] }] }; // Only the next future phase is pending.
  if (request.operation === "GetPrices") return { data: [dev, scale], has_more: false }; // Scheduled IDs resolve through the catalogue.
  if (request.operation === "GetInvoices") return { has_more: false, data: [{ status: "paid", lines: { has_more: false, data: [{ price: scale.id, amount: 19900, period: { start: now - 60, end: until } }] } }] }; // Paid Scale-Up survives until its period ends.
  throw Error("unexpected effect");
 });
 const result = await run.execute({ input: { ...customer, reference: "cus" } });
 assert.equal(result.plan, "scale-up"); assert.equal(result.pending_plan, "dev"); assert.equal(result.pending_change, "scheduled"); assert.equal(result.change_at, new Date(until * 1000).toISOString());
});
// The adapter itself denies lower prices even when called directly with an extra forged eligibility flag.
test("downgrades always require support and never open provider confirmation", async () => {
 let portals = 0;
 // Any portal effect is a failure because support exclusively owns lower-tier transitions.
 const run = await app("subscription-link", request => {
  if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } }; // Ownership is still established.
  if (request.operation === "GetPrices") return { data: [dev, scale], has_more: false }; // The reviewed lower price does not authorize a downgrade.
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", status: "active", metadata: { fused_account_id: account }, items: { data: [{ id: "item", price: scale }] } }], has_more: false }; // Provider state independently proves this is a reduction.
  if (request.operation === "PostBillingPortalSessions") { portals++; return { url: "https://pay.example/change" }; } // Record any prohibited provider mutation.
  throw Error("unexpected effect");
 });
 const input = { customer, plan: { id: "dev", amount: 2000, currency: "usd", interval: "month" }, return_url: "https://fused.example/billing", request_id: randomUUID() };
 await assert.rejects(run.execute({ input }), /Contact Fused to downgrade/);
 await assert.rejects(run.execute({ input: { ...input, downgrade_allowed: true } }), /Contact Fused to downgrade/);
 assert.equal(portals, 0);
});

// The operator-reviewed upgrade price binding is revalidated on each link request.
test("upgrade portal rejects configurations bound to a different target price", async () => {
 // Read-only provider fixtures must never progress to portal creation under an unsafe configuration.
 const run = await app("subscription-link", request => {
  if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } }; // Retain customer ownership flow.
  if (request.operation === "GetPrices") return { data: [dev, scale], has_more: false }; // Select the reviewed higher price.
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", status: "active", metadata: { fused_account_id: account }, items: { data: [{ id: "item", price: dev }] } }], has_more: false }; // This is a legitimate upgrade intent.
  throw Error("unsafe portal must not open");
 }, { price: dev.id, enabled: true, proration_behavior: "always_invoice", billing_cycle_anchor: "unchanged", default_allowed_updates: ["price"], products: [{ prices: [dev.id, scale.id] }] });
 await assert.rejects(run.execute({ input: { customer, plan: { id: "scale-up", amount: 19900, currency: "usd", interval: "month" }, return_url: "https://fused.example/billing", request_id: randomUUID() } }), /only the selected upgrade/);
});

// Deferred invoicing or any renewal scheduling rule must fail before a customer can confirm an upgrade.
test("upgrade portal rejects deferred billing and scheduled plan changes", async () => {
 for (const policy of [{ proration_behavior: "create_prorations" }, { schedule_at_period_end: { conditions: [{ type: "decreasing_item_amount" }] } }, { schedule_at_period_end: { conditions: [{ type: "shortening_interval" }] } }]) {
  let portals = 0;
  // Model a valid Developer-to-Scale-Up request with only the provider timing policy made unsafe.
  const run = await app("subscription-link", request => {
   if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } }; // Ownership must still be resolved.
   if (request.operation === "GetPrices") return { data: [dev, scale], has_more: false }; // Reviewed prices make this a legitimate upgrade.
   if (request.operation === "GetSubscriptions") return { data: [{ id: "sub", status: "active", metadata: { fused_account_id: account }, items: { data: [{ id: "item", price: dev }] } }], has_more: false }; // Existing paid plan is lower.
   if (request.operation === "PostBillingPortalSessions") { portals++; return { url: "https://pay.example/change" }; } // Detect any accidental handoff to deferred confirmation.
   throw Error("unexpected effect");
  }, policy);
  await assert.rejects(run.execute({ input: { customer, plan: { id: "scale-up", amount: 19900, currency: "usd", interval: "month" }, return_url: "https://fused.example/billing", request_id: randomUUID() } }), /Portal must (invoice|apply) upgrades immediately/);
  assert.equal(portals, 0);
 }
});

// Credit top-up link composes customer ownership, reuses matching open sessions, and expires mismatched amounts.
test("credit top-up link deduplicates open sessions and creates one-time payment checkouts", async () => {
 let openSession: any = null; let creates = 0; let expires = 0;
 const run = await app("credit-topup-link", request => {
  if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } };
  if (request.operation === "GetCheckoutSessions") return { data: openSession ? [openSession] : [], has_more: false };
  if (request.operation === "PostCheckoutSessionsSessionExpire") { expires++; openSession = null; return { id: "cs_expired" }; }
  if (request.operation === "PostCheckoutSessions") {
   creates++;
   assert.equal(request.input.allow_promotion_codes, true);
   openSession = { id: `cs_${creates}`, url: `https://pay.example/topup/${creates}`, mode: "payment", allow_promotion_codes: true, client_reference_id: account, metadata: request.input.metadata };
   return openSession;
  }
  throw Error("unexpected effect");
 });
 const first = await run.execute({ input: { customer, amount_cents: 2500, currency: "usd", return_url: "https://threadify.example/u/settings?tab=billing", request_id: randomUUID() } });
 const second = await run.execute({ input: { customer, amount_cents: 2500, currency: "usd", return_url: "https://threadify.example/u/settings?tab=billing", request_id: randomUUID() } });
 assert.equal(creates, 1); assert.equal(expires, 0); assert.equal(first.session_reference, second.session_reference);
 // Changing top-up amount expires the old open checkout before opening a fresh session.
 const third = await run.execute({ input: { customer, amount_cents: 5000, currency: "usd", return_url: "https://threadify.example/u/settings?tab=billing", request_id: randomUUID() } });
 assert.equal(expires, 1); assert.equal(creates, 2); assert.equal(third.session_reference, "cs_2");
});

// Stripe checkout.session.completed webhooks settle paid credit top-ups into Registry and ignore unrelated checkouts.
test("credit top-up link settles paid Stripe webhooks and ignores subscriptions or unpaid sessions", async () => {
 const paidAt = Math.floor(Date.now() / 1000) - 60;
 const settledCalls: any[] = [];
 const run = await app("credit-topup-link", request => {
  if (request.service === "fused-registry-credits" && request.operation === "ApplyCreditTopup") {
   settledCalls.push(request.input);
   return { status: "applied", applied: true, applied_topups: 1, balance_millicents: 2500000 };
  }
  throw Error(`unexpected effect: ${request.service}.${request.operation}`);
 });
 // Paid one-time AI credit top-up forwards exact normalized fields to Registry.
 const settled = await run.execute({
  input: {
   body: {
    type: "checkout.session.completed",
    created: paidAt,
    data: { object: { id: "cs_paid_wh_1", mode: "payment", payment_status: "paid", amount_total: 2500, currency: "usd", client_reference_id: account, metadata: { fused_account_id: account, fused_credit_topup: "true" } } },
   },
   path: { eventName: "checkout.session.completed" },
  }
 });
 assert.equal(settled.settled, true);
 assert.equal(settled.reference, "cs_paid_wh_1");
 assert.equal(settled.balance_millicents, 2500000);
 assert.equal(settledCalls.length, 1);
 assert.equal(settledCalls[0].account_id, account);
 assert.equal(settledCalls[0].amount_cents, 2500);
 assert.equal(settledCalls[0].currency, "usd");

 // Recurring subscription checkouts and unpaid sessions must be ignored without calling Registry.
 const ignoredSub = await run.execute({
  input: {
   body: { type: "checkout.session.completed", created: paidAt, data: { object: { id: "cs_sub_1", mode: "subscription", payment_status: "paid", amount_total: 2000, currency: "usd", client_reference_id: account, metadata: { fused_account_id: account } } } },
  }
 });
 assert.equal(ignoredSub.settled, false); assert.equal(ignoredSub.ignored, true);
 const ignoredUnpaid = await run.execute({
  input: {
   body: { type: "checkout.session.completed", created: paidAt, data: { object: { id: "cs_unpaid_1", mode: "payment", payment_status: "unpaid", amount_total: 2500, currency: "usd", client_reference_id: account, metadata: { fused_account_id: account, fused_credit_topup: "true" } } } },
  }
 });
 assert.equal(ignoredUnpaid.settled, false); assert.equal(ignoredUnpaid.ignored, true);
 assert.equal(settledCalls.length, 1);
});

// Stripe subscription and invoice webhooks reconcile canonical state and push to Registry while ignoring top-ups and foreign customers.
test("subscription status reconciles Stripe webhooks to Registry and ignores credit top-ups or foreign customers", async () => {
 const until = Math.floor(Date.now() / 1000) + 3600;
 const syncedCalls: any[] = [];
 const run = await app("subscription-status", request => {
  if (request.service === "fused-registry-credits" && request.operation === "ApplySubscriptionWebhook") {
   syncedCalls.push(request.input);
   return { status: "synchronized" };
  }
  if (request.operation === "GetCustomersCustomer") {
   if (request.input.customer === "cus_foreign") return { id: "cus_foreign", metadata: { margin_account_id: "other" } };
   return { id: "cus_sub", metadata: { fused_account_id: account } };
  }
  if (request.operation === "GetSubscriptions") return { data: [{ id: "sub_1", status: "active", metadata: { fused_account_id: account }, items: { data: [{ price: scale }] } }], has_more: false };
  if (request.operation === "GetInvoices") return { has_more: false, data: [{ status: "paid", lines: { has_more: false, data: [{ pricing: { price_details: { price: scale.id } }, amount: scale.unit_amount, period: { end: until } }] } }] };
  if (request.operation === "GetPrices") return { data: [dev, scale], has_more: false };
  throw Error(`unexpected effect: ${request.service}.${request.operation}`);
 });

 // Subscription/invoice webhook resolves authoritative customer metadata, reconciles canonical state, and pushes to Registry.
 const synced = await run.execute({
  input: {
   body: { type: "invoice.paid", data: { object: { id: "in_1", customer: "cus_sub" } } },
   path: { eventName: "invoice.paid" },
  }
 });
 assert.equal(synced.synced, true);
 assert.equal(synced.plan, "scale-up");
 assert.equal(synced.status, "active");
 assert.equal(syncedCalls.length, 1);
 assert.equal(syncedCalls[0].account_id, account);
 assert.equal(syncedCalls[0].customer_reference, "cus_sub");
 assert.equal(syncedCalls[0].plan, "scale-up");

 // One-time credit top-up checkouts and non-Fused Stripe customers must be ignored cleanly.
 const ignoredTopup = await run.execute({
  input: {
   body: { type: "checkout.session.completed", data: { object: { id: "cs_topup", mode: "payment", customer: "cus_sub", metadata: { fused_credit_topup: "true" } } } },
  }
 });
 assert.equal(ignoredTopup.synced, false); assert.equal(ignoredTopup.ignored, true);
 const ignoredForeign = await run.execute({
  input: {
   body: { type: "customer.subscription.updated", data: { object: { id: "sub_margin", customer: "cus_foreign" } } },
  }
 });
 assert.equal(ignoredForeign.synced, false); assert.equal(ignoredForeign.ignored, true);
 assert.equal(syncedCalls.length, 1);
});

// Pre-existing open checkouts created without promotion-code support must be expired and replaced rather than reused.
test("billing link expires stale open checkout missing allow_promotion_codes", async () => {
 let expired = ""; let createdInput: any = null;
 const run = await app("subscription-link", request => {
  // Resolve customer ownership before inspecting open sessions.
  if (request.unifiedApp) return { status: "succeeded", output: { customer_reference: "cus" } };
  if (request.operation === "GetPrices") return { data: [dev], has_more: false };
  if (request.operation === "GetSubscriptions") return { data: [], has_more: false };
  // Model an open checkout created by an earlier app version without allow_promotion_codes enabled.
  if (request.operation === "GetCheckoutSessions") return { data: [{ id: "cs_legacy", url: "https://pay.example/legacy", mode: "subscription", allow_promotion_codes: null, client_reference_id: account, metadata: { fused_plan: "dev" } }], has_more: false };
  if (request.operation === "PostCheckoutSessionsSessionExpire") { expired = request.input.session; return { id: "cs_legacy" }; }
  if (request.operation === "PostCheckoutSessions") { createdInput = request.input; return { url: "https://pay.example/fresh" }; }
  throw Error(`unexpected effect: ${request.operation}`);
 });
 const result = await run.execute({ input: { customer, plan: { id: "dev", amount: 2000, currency: "usd", interval: "month" }, return_url: "https://fused.example/billing", request_id: randomUUID() } });
 assert.equal(expired, "cs_legacy");
 assert.equal(createdInput.allow_promotion_codes, true);
 assert.equal(result.url, "https://pay.example/fresh");
});
});
