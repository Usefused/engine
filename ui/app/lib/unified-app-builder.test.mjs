import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import ts from "typescript";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { Simulate } from "react-dom/test-utils";
import { JSDOM } from "jsdom";
import * as contract from "./unified-app-contract.ts";
import * as editing from "./unified-app-edit.ts";
import * as buckets from "./unified-app-runtime-buckets.ts";
import * as describing from "./app-describe-contract.ts";
import * as builder from "./app-builder-contract.ts";
import * as inspector from "./unified-app-manifest-inspector.ts";
import * as webhookCoverage from "./unified-app-webhook-coverage.ts";

/** Runs the v2 builder route verifying read-only multi-file source, repository links, and plan diff rendering. */
test("compact builder displays read-only multi-file v2 source and retains config state across tabs", async () => {
  const dom = new JSDOM('<div id="root"></div>', { url: "http://localhost" });
  const previous = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT };
  globalThis.window = dom.window; globalThis.document = dom.window.document; globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  const saved = {
    app_id: "billing-v1", owner_team: "billing",
    config: {
      kind: "unified_app",
      name: "fused-billing-customer",
      version: "1.0.1",
      bucket: "default",
      description: "Find a billing customer",
      repository_url: "https://github.com/fused/billing-app",
      source: 'export default app({ exports: {} });',
      files: [
        { path: "src/app.ts", content: 'export default app({ exports: {} });' },
        { path: "src/notify.ts", content: 'export function notify() { return true; }' },
      ],
      services: { Stripe: { version: "v1", operations: ["getCustomer"] } },
    },
    service_pins: [{ key: "Stripe", service_id: "stripe", service_version_id: "stripe-v1" }],
  };
  const plans = [], opens = [];
  let registeredEditor;
  const agent = {
    // Keep the assistant bridge attached across tab changes.
    registerEditor: (value) => { registeredEditor = value; return () => {}; },
    // Record conversation opens without sending model requests in this test.
    open: (prompt) => opens.push(prompt),
  };
  const params = new URLSearchParams("edit=billing-v1");
  const require = createRequire(import.meta.url);
  const dependencies = {
    "~/components/layout/PageBackLink": { PageBackLink: ({ to, children }) => createElement("a", { href: to }, children) },
    "~/components/apps/AppDetailChrome": { AppDetailBackLink: ({ to }) => createElement("a", { href: to }, "Back to app") },
    "~/components/apps/AppCredentialWarning": { AppCredentialWarning: () => null },
    "@remix-run/react": {
      useSearchParams: () => [params], useLocation: () => ({ hash: "" }),
      Link: ({ to, ...props }) => createElement("a", { ...props, href: to }),
    },
    "~/lib/api": { api: { appConfig: { source: async () => structuredClone(saved) } } },
    "~/lib/unified-app-edit": editing,
    "~/lib/unified-app-contract": contract,
    "~/lib/unified-app-runtime-buckets": buckets,
    "~/lib/app-describe-contract": describing,
    "~/lib/app-builder-contract": builder,
    "~/lib/unified-app-manifest-inspector": inspector,
    "~/lib/unified-app-webhook-coverage": webhookCoverage,
    "~/lib/webhook-discovery-api": { webhookAttachmentRegistrations: async () => [] },
    "~/lib/app-builder": {
      listAppBuildSelectors: async () => ({ items: [{ resource_id: "default", display_name: "default" }, { resource_id: "deployment-id", display_name: "deployment" }] }),
    },
    "~/lib/unified-app-api": {
      planUnifiedApp: async (config) => { plans.push(config); return { plan_id: "reviewed", source_hash: "sha256:reviewed", summary: { version: config.version } }; },
    },
    "~/components/access/CurrentActorAccess": { useCurrentActorAccess: () => ({ access: {} }) },
    "~/lib/current-actor-access": { hasWorkspacePermission: () => true, hasAnyPermission: () => true, hasResourcePermission: () => true },
    "~/components/agent/FusedAgentContext": { useFusedAgent: () => agent },
    "~/components/apps/useAppCredentialReview": { useAppCredentialReview: () => ({}) },
    "~/components/buckets/useCredentialSetCreation": { useCredentialSetCreation: () => ({}) },
    "~/components/apps/AppServiceBuilder": { AppOperationPicker: () => createElement("div", null, "Selected Stripe operations") },
    "~/components/apps/AppServiceAuthFields": { AppServiceAuthFields: () => null },
  };
  const aliases = {
    "~/components/apps/UnifiedAppBuilderLayout": "../components/apps/UnifiedAppBuilderLayout.tsx",
    "~/components/apps/UnifiedAppFeaturesInspector": "../components/apps/UnifiedAppFeaturesInspector.tsx",
    "~/components/apps/UnifiedAppCompileAction": "../components/apps/UnifiedAppCompileAction.tsx",
    "~/components/apps/UnifiedAppBucketScope": "../components/apps/UnifiedAppBucketScope.tsx",
    "~/components/forms/Select": "../components/forms/Select.ts",
    "~/components/forms/FieldLabel": "../components/forms/FieldLabel.ts",
  };
  /** Loads real route components while replacing only remote transports and unrelated pickers. */
  function load(file) {
    const code = ts.transpileModule(readFileSync(new URL(file, import.meta.url), "utf8"), { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
    const exports = {};
    /** Resolves test overrides first, then real authoring subcomponents, then Node modules. */
    function resolve(name) {
      if (dependencies[name]) return dependencies[name];
      if (aliases[name]) return load(aliases[name]);
      if (name === "../../../branding/searchable_select.js") return require(new URL("../../branding/searchable_select.js", import.meta.url).pathname);
      if (name.startsWith("~/")) return {};
      return require(name);
    }
    new Function("require", "exports", code)(resolve, exports);
    return exports;
  }
  const CreateUnifiedApp = load("../routes/integrations.unified-apps.new.tsx").default;
  const root = createRoot(document.getElementById("root"));
  /** Locates a builder tab button by visible label. */
  function tab(name) { return [...document.querySelectorAll('[role="tab"]')].find((element) => element.textContent === name); }
  try {
    await act(async () => root.render(createElement(CreateUnifiedApp)));
    assert.equal(tab("Config").getAttribute("aria-selected"), "true");
    assert.match(document.body.textContent, /Review Unified App/);
    // Switch to Code tab and verify read-only multi-file source viewer and repository link (no inline textarea editor).
    await act(async () => Simulate.click(tab("Code")));
    assert.equal(tab("Code").getAttribute("aria-selected"), "true");
    assert.equal(document.querySelector("textarea#unified-app-source"), null);
    assert.match(document.body.textContent, /Read-only/);
    const repoLink = [...document.querySelectorAll("a")].find((link) => link.textContent.includes("Edit in repository"));
    assert.equal(repoLink.getAttribute("href"), "https://github.com/fused/billing-app");
    // Switch files via the multi-file source selector.
    const fileSelect = document.querySelector('select[aria-label="Source file"]');
    assert.ok(fileSelect);
    await act(async () => Simulate.change(fileSelect, { target: { value: "src/notify.ts" } }));
    assert.match(document.body.textContent, /function notify/);
    // Compile from Config tab and confirm files and repository URL survive into the plan request.
    await act(async () => Simulate.click(tab("Config")));
    const version = document.querySelectorAll('[aria-label="App settings"] input')[1];
    await act(async () => Simulate.change(version, { target: { value: "1.0.3" } }));
    await act(async () => Simulate.click([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Validate and compile"))));
    assert.equal(plans.length, 1);
    assert.equal(plans[0].version, "1.0.3");
    assert.equal(plans[0].files.length, 2);
    assert.equal(plans[0].repository_url, "https://github.com/fused/billing-app");
    assert.match(document.querySelector("footer").textContent, /Ready to deploy/);
    // Assistant button switches to Code tab and binds the registered editor bridge.
    await act(async () => Simulate.click([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Ask Fused"))));
    assert.equal(tab("Code").getAttribute("aria-selected"), "true");
    assert.equal(registeredEditor.fieldID, "unified-app-source");
    assert.equal(opens.length, 1);
  } finally {
    await act(async () => root.unmount()); dom.window.close();
    globalThis.window = previous.window; globalThis.document = previous.document; globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
});

/** Choosing a webhook registered for another service surfaces that service's events and warns if unrelated events are selected. */
test("deep-linked webhook registration focuses its covered service and explains coverage mismatches", async () => {
  const dom = new JSDOM('<div id="root"></div>', { url: "http://localhost" });
  const previous = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT };
  globalThis.window = dom.window; globalThis.document = dom.window.document; globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  const saved = {
    app_id: "margin-ai", owner_team: "margin",
    config: {
      kind: "unified_app", name: "margin-ai-generation", version: "1.2.1", bucket: "default", description: "",
      source: 'export default app({ exports: {} });',
      services: { OpenAI: { version: "2.3.0", operations: ["createResponse"] } },
    },
    service_pins: [{ key: "OpenAI", service_id: "openai-id", service_version_id: "openai-v230" }],
  };
  const params = new URLSearchParams("edit=margin-ai&webhook=margin-billing&webhookService=stripe-id&webhookServiceName=Stripe");
  const plans = [];
  let pickerProps = null;
  const require = createRequire(import.meta.url);
  const dependencies = {
    "~/components/layout/PageBackLink": { PageBackLink: ({ to, children }) => createElement("a", { href: to }, children) },
    "~/components/apps/AppDetailChrome": { AppDetailBackLink: ({ to }) => createElement("a", { href: to }, "Back to app") },
    "~/components/apps/AppCredentialWarning": { AppCredentialWarning: () => null },
    "@remix-run/react": {
      useSearchParams: () => [params], useLocation: () => ({ hash: "#app-service-selection" }),
      Link: ({ to, ...props }) => createElement("a", { ...props, href: to }),
    },
    "~/lib/api": { api: { appConfig: { source: async () => structuredClone(saved) } } },
    "~/lib/unified-app-edit": editing,
    "~/lib/unified-app-contract": contract,
    "~/lib/unified-app-runtime-buckets": buckets,
    "~/lib/app-describe-contract": describing,
    "~/lib/app-builder-contract": builder,
    "~/lib/unified-app-manifest-inspector": inspector,
    "~/lib/unified-app-webhook-coverage": webhookCoverage,
    "~/lib/webhook-discovery-api": {
      webhookAttachmentRegistrations: async (label) => label === "margin-billing"
        ? [{ label: "margin-billing", service_id: "stripe-id", service_name: "Stripe", service_ref: "@martins-joseph/stripe", slug: "margin-billing-stripe" }]
        : [],
    },
    "~/lib/app-builder": { listAppBuildSelectors: async () => ({ items: [{ resource_id: "default", display_name: "default" }] }) },
    "~/lib/unified-app-api": { planUnifiedApp: async (config) => { plans.push(config); return { plan_id: "ok", source_hash: "sha256:ok", summary: { version: config.version } }; } },
    "~/components/access/CurrentActorAccess": { useCurrentActorAccess: () => ({ access: {} }) },
    "~/lib/current-actor-access": { hasWorkspacePermission: () => true, hasAnyPermission: () => true, hasResourcePermission: () => true },
    "~/components/agent/FusedAgentContext": { useFusedAgent: () => null },
    "~/components/apps/useAppCredentialReview": { useAppCredentialReview: () => ({}) },
    "~/components/buckets/useCredentialSetCreation": { useCredentialSetCreation: () => ({}) },
    "~/components/apps/WebhookRegistrationPicker": { WebhookRegistrationPicker: ({ selected }) => createElement("div", { "data-selected-webhook": selected }, "Webhook picker") },
    "~/components/apps/AppServiceBuilder": {
      AppOperationPicker: (props) => { pickerProps = props; return createElement("div", null, "Picker"); },
    },
    "~/components/apps/AppServiceAuthFields": { AppServiceAuthFields: () => null },
  };
  const aliases = {
    "~/components/apps/UnifiedAppBuilderLayout": "../components/apps/UnifiedAppBuilderLayout.tsx",
    "~/components/apps/UnifiedAppFeaturesInspector": "../components/apps/UnifiedAppFeaturesInspector.tsx",
    "~/components/apps/UnifiedAppCompileAction": "../components/apps/UnifiedAppCompileAction.tsx",
    "~/components/apps/UnifiedAppBucketScope": "../components/apps/UnifiedAppBucketScope.tsx",
    "~/components/forms/Select": "../components/forms/Select.ts",
    "~/components/forms/FieldLabel": "../components/forms/FieldLabel.ts",
  };
  /** Loads production route components while isolating transport and picker dependencies. */
  function load(file) {
    const code = ts.transpileModule(readFileSync(new URL(file, import.meta.url), "utf8"), { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
    const exports = {};
    /** Resolves test overrides first, then real authoring subcomponents, then Node modules. */
    function resolve(name) {
      if (dependencies[name]) return dependencies[name];
      if (aliases[name]) return load(aliases[name]);
      if (name === "../../../branding/searchable_select.js") return require(new URL("../../branding/searchable_select.js", import.meta.url).pathname);
      if (name.startsWith("~/")) return {};
      return require(name);
    }
    new Function("require", "exports", code)(resolve, exports);
    return exports;
  }
  const CreateUnifiedApp = load("../routes/integrations.unified-apps.new.tsx").default;
  const root = createRoot(document.getElementById("root"));
  try {
    await act(async () => root.render(createElement(CreateUnifiedApp)));
    assert.deepEqual(pickerProps.webhookFocusServices, [{ serviceId: "stripe-id", serviceName: "Stripe" }]);
    assert.equal(pickerProps.webhookFocusVersion, 1);
    assert.match(pickerProps.eventCoverageNotice("openai-id", "OpenAI"), /registers Stripe, not OpenAI/);
    assert.equal(pickerProps.eventCoverageNotice("stripe-id", "Stripe"), "");
    assert.match(document.body.textContent, /margin-billing · Stripe/);
    await act(async () => pickerProps.onChange({
      OpenAI: { service_id: "openai-id", service_version_id: "openai-v230", version: "2.3.0", operations: ["createResponse"], webhooks: ["agent.session.created"] },
    }));
    const alerts = [...document.querySelectorAll('[role="alert"]')].map((node) => node.textContent);
    assert.equal(alerts.some((text) => /Webhook "margin-billing" registers Stripe, not OpenAI/.test(text)), true);
    assert.equal(document.querySelector("details").open, true);
    await act(async () => pickerProps.onChange({
      OpenAI: { service_id: "openai-id", service_version_id: "openai-v230", version: "2.3.0", operations: ["createResponse"], webhooks: [] },
      "@martins-joseph/stripe": { service_id: "stripe-id", service_version_id: "stripe-v1", version: "1.0.0", operations: [], webhooks: ["invoice.paid"] },
    }));
    assert.equal(document.querySelector('[role="alert"]'), null);
    await act(async () => Simulate.click([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Validate and compile"))));
    assert.equal(plans.length, 1);
    assert.equal(plans[0].webhook_attachment, "margin-billing");
    assert.deepEqual(plans[0].services.OpenAI.webhooks, []);
    assert.deepEqual(plans[0].services["@martins-joseph/stripe"].webhooks, ["invoice.paid"]);
  } finally {
    await act(async () => root.unmount()); dom.window.close();
    globalThis.window = previous.window; globalThis.document = previous.document; globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
});
