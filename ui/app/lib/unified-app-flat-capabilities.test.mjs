import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import ts from "typescript";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { Simulate } from "react-dom/test-utils";
import { JSDOM } from "jsdom";

/** Compile a local UI TypeScript/TSX module into CommonJS so unit tests render the real component tree in JSDOM. */
function loadTSXModule(relPath, resolver) {
  const exports = {};
  const code = ts.transpileModule(readFileSync(new URL(relPath, import.meta.url), "utf8"), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX },
  }).outputText;
  new Function("require", "exports", code)(resolver, exports);
  return exports;
}

/** Resource-grouped picker must render collapsible resource sections, lazy loading, events, and exact version callbacks cleanly. */
test("service capabilities render resource-grouped EndpointSelectionList, lazy resource expand, events, and immutable versions", async () => {
  const dom = new JSDOM('<div id="root"></div>');
  const before = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT };
  globalThis.window = dom.window; globalThis.document = dom.window.document; globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  const baseRequire = createRequire(import.meta.url);
  const moduleCache = new Map();

  /** Resolve ~/ imports cleanly to real local TSX modules or minimal DOM stubs for icons and select elements. */
  function resolve(name) {
    if (moduleCache.has(name)) return moduleCache.get(name);
    let mod;
    if (name === "~/components/forms/Select") {
      // Keep select native here so change events carry the exact immutable version ID.
      mod = { Select: (selectProps) => { const rest = { ...selectProps }; delete rest.density; return createElement("select", rest); } };
    } else if (name === "~/components/ObserverTarget") {
      // Skip IntersectionObserver in JSDOM unit tests.
      mod = { ObserverTarget: () => null };
    } else if (name === "~/lib/format") {
      mod = { stripLinks: (value) => value || "" };
    } else if (name === "~/components/ServiceIcon") {
      mod = loadTSXModule("../components/ServiceIcon.tsx", resolve);
    } else if (name === "~/components/SelectionCheckboxRow") {
      mod = loadTSXModule("../components/SelectionCheckboxRow.tsx", resolve);
    } else if (name === "~/components/EndpointSelectionList") {
      mod = loadTSXModule("../components/EndpointSelectionList.tsx", resolve);
    } else if (name === "~/components/WebhookSelectionList") {
      mod = loadTSXModule("../components/WebhookSelectionList.tsx", resolve);
    } else {
      mod = baseRequire(name);
    }
    moduleCache.set(name, mod);
    return mod;
  }

  const exports = loadTSXModule("../components/apps/CompactServiceCapabilities.tsx", resolve);
  const calls = [];
  const props = {
    item: {
      service: { id: "crm", name: "CRM", endpoint_count: 1, webhook_count: 1, resources: [{ id: "customers", name: "Customers" }, { id: "invoices", name: "Invoices" }] },
      serviceVersions: [{ id: "v1-id", name: "2026-09-30.endive" }, { id: "v2-id", name: "2026-10-01.fennel" }],
      integrations: [{ id: "get-id", name: "getCustomer", method: "GET", path: "/customers", description: "Find customer", resource: "Customers", resource_id: "customers" }],
      webhooks: [{ id: "event-id", name: "customer.created", description: "Created" }],
    },
    selectedOperations: new Set(["get-id"]),
    selectedEvents: new Set(),
    version: "v1-id",
    loaded: true,
    loading: false,
    allowEvents: true,
    resourceLoading: {},
    resourceMore: {},
    onOperation: (id) => calls.push(["operation", id]),
    onEvent: (id) => calls.push(["event", id]),
    onVersion: (id) => calls.push(["version", id]),
    onLoad: () => calls.push(["load"]),
    onResource: (id, name) => calls.push(["resource", id, name]),
    onMore: (name) => calls.push(["more", name]),
  };

  const root = createRoot(document.getElementById("root"));
  try {
    await act(/** Render the real resource-grouped picker with one selected resource and one unloaded resource. */ async () => root.render(createElement(exports.CompactServiceCapabilities, props)));
    // Selected resource group auto-expands with its checked operation visible, while unloaded resources stay collapsed (no inline purple link wall).
    assert.equal(document.querySelector('input[aria-label="getCustomer"]').checked, true);
    assert.equal(document.body.textContent.includes("Load Invoices operations"), false);
    assert.equal(document.querySelectorAll('[role="tab"]').length, 2);

    // Expanding the collapsed Invoices resource section triggers lazy loading for that exact resource ID and name.
    const resourceHeaders = Array.from(document.querySelectorAll('button[aria-expanded]'));
    const invoicesHeader = resourceHeaders.find((button) => button.textContent.includes("Invoices"));
    assert.ok(invoicesHeader, "expected collapsible Invoices resource group header");
    assert.equal(invoicesHeader.getAttribute("aria-expanded"), "false");
    await act(async () => Simulate.click(invoicesHeader));

    await act(/** Toggling one visible operation preserves all other categories. */ async () => Simulate.change(document.querySelector('input[aria-label="getCustomer"]'), { target: { checked: false } }));
    await act(/** Selecting a new version forwards its exact immutable version ID. */ async () => Simulate.change(document.querySelector("select"), { target: { value: "v2-id" } }));
    await act(/** Keyboard navigation switches directly to Events. */ async () => Simulate.keyDown(document.querySelector('[role="tablist"]'), { target: document.querySelector('[role="tab"]'), key: "ArrowRight" }));
    assert.match(document.activeElement.textContent, /Events/);
    assert.equal(document.querySelector('input[aria-label="getCustomer"]'), null);
    await act(/** Provider event scope remains independent of operations. */ async () => Simulate.change(document.querySelector('input[aria-label="customer.created"]'), { target: { checked: true } }));
    assert.deepEqual(calls, [["resource", "invoices", "Invoices"], ["operation", "get-id"], ["version", "v2-id"], ["event", "event-id"]]);

    // Focusing a service from a webhook choice opens Events directly and shows coverage mismatch notes only on Events.
    await act(async () => root.render(createElement(exports.CompactServiceCapabilities, { ...props, preferEventsVersion: 1, eventNotice: 'Attached webhook "margin-billing" registers Stripe, not CRM.' })));
    assert.match(document.querySelector('[role="note"]').textContent, /registers Stripe, not CRM/);
    await act(async () => Simulate.click(document.querySelector('[role="tab"]')));
    assert.equal(document.querySelector('[role="note"]'), null);

    // Collapsing the service hides its capability list while preserving its name, selection summary, and toggle button.
    let toggleCount = 0;
    await act(async () => root.render(createElement(exports.CompactServiceCapabilities, { ...props, expanded: false, onToggleExpanded: () => { toggleCount += 1; } })));
    const toggle = document.querySelector('button[aria-expanded="false"]');
    assert.ok(toggle, "collapsed service exposes an aria-expanded=\"false\" toggle");
    assert.match(toggle.textContent, /CRM/);
    assert.match(toggle.textContent, /1 op/);
    assert.equal(document.querySelector('input[aria-label="getCustomer"]'), null);
    await act(async () => Simulate.click(toggle));
    assert.equal(toggleCount, 1);
  } finally {
    await act(/** Dispose mounted effects before restoring the caller's document. */ async () => root.unmount());
    dom.window.close();
    globalThis.window = before.window; globalThis.document = before.document; globalThis.IS_REACT_ACT_ENVIRONMENT = before.act;
  }
});
