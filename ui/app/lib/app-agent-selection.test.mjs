import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync, existsSync } from "node:fs";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";
import ts from "typescript";
import { act, createElement as h, useState } from "react";
import { createRoot } from "react-dom/client";
import { Simulate } from "react-dom/test-utils";
import { MemoryRouter } from "react-router-dom";
import { JSDOM } from "jsdom";

const require = createRequire(import.meta.url);
const appRoot = new URL("../", import.meta.url);
const support = { id: "support-dev", name: "support", environment: "development", status: "active", revision: 1, card: { name: "Support", description: "Answers support questions.", version: "1.0.0", skills: [{ id: "help", name: "Help customers", description: "Answer questions" }] } };
const production = { ...support, id: "support-prod", environment: "production" };

/** Compile the actual selectors, replacing only the network boundary so tests cover their shared React behavior. */
function components(list) {
  const cache = new Map();
  /** Resolve shared modules once to preserve component and hook identity between renders. */
  function load(url) {
    const path = ["", ".tsx", ".ts"].map(/** Match extensionless dashboard imports. */ ext => fileURLToPath(url) + ext).find(existsSync);
    assert.ok(path, String(url));
    // Cached modules retain shared component identity across nested imports.
    if (cache.has(path)) return cache.get(path);
    const exports = {};
    cache.set(path, exports);
    const compiled = ts.transpileModule(readFileSync(path, "utf8"), { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
    /** Keep presentation real while restricting the test API to read-only catalogue discovery. */
    function resolve(name) {
      // Any attempted grant, app write, or token issuance fails because only listing is available.
      if (name === "~/lib/api") return { api: { agents: { list } } };
      // Resolve app aliases and relative modules using the dashboard's source roots.
      if (name.startsWith("~/")) return load(new URL(name.slice(2), appRoot));
      if (name.startsWith(".")) return load(new URL(name, `file://${path}`));
      return require(name);
    }
    new Function("require", "exports", compiled)(resolve, exports);
    return exports;
  }
  return {
    ...load(new URL("components/apps/AgentPicker.tsx", appRoot)),
    ...load(new URL("components/apps/AppIntegrationPicker.tsx", appRoot)),
    ...load(new URL("components/apps/AppSelection.tsx", appRoot)),
    EndpointSelectionList: load(new URL("components/EndpointSelectionList.tsx", appRoot)).default,
  };
}

/** Mount selectors in an isolated document and always clean up pending catalogue effects. */
async function withPage(run) {
  const dom = new JSDOM('<div id="root"></div>', { url: "http://localhost" });
  const previous = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT };
  globalThis.window = dom.window;
  globalThis.document = dom.window.document;
  globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  const root = createRoot(document.getElementById("root"));
  try { await run(root); }
  finally {
    await act(/** Unmount while the test document still owns its effects. */ async () => root.unmount());
    dom.window.close();
    globalThis.window = previous.window;
    globalThis.document = previous.document;
    globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
}

/** Find the named control without coupling assertions to visual styling. */
function button(text) {
  const found = [...document.querySelectorAll("button")].find(/** Labels are the accessible selection contract. */ node => node.textContent === text);
  assert.ok(found, `Missing button: ${text}`);
  return found;
}

/** Exercise browser click semantics, including native disabled checkbox behavior. */
async function click(node) { await act(/** Flush any state and catalogue effects before the next assertion. */ async () => node.click()); }

/** Change a controlled search field without relying on jsdom's input event implementation. */
async function fill(node, value) { await act(/** React owns both the input value and its filtered result. */ async () => Simulate.change(node, { target: { value } })); }

/** Expand a deployment by its metadata rather than its shared display name. */
async function expand(environment) {
  const control = [...document.querySelectorAll("button[aria-expanded]")].find(/** Environment distinguishes same-name registrations. */ node => node.textContent.includes(`support · ${environment}`));
  assert.ok(control);
  await click(control);
}

// Selecting only an agent must leave the service scope empty, and tab changes must retain each selector's state.
test("shared integration picker preserves service and agent scope independently", async () => {
  await withPage(/** Render real service operation rows alongside the real agent picker. */ async root => {
    const { AgentPicker, AppIntegrationPicker, AppSelectionCard, EndpointSelectionList } = components(/** This fixture permits only catalogue reads. */ async () => [support, production]);
    let draft;
    /** Keep selections in the same parent-owned shape as the creation page. */
    function Draft() {
      const [agents, setAgents] = useState({});
      const [operations, setOperations] = useState(new Set());
      draft = { agents, operations };
      return h(AppIntegrationPicker, {
        agentCount: Object.keys(agents).length, serviceCount: Number(operations.size > 0),
        agents: h(AgentPicker, { value: agents, onChange: setAgents, disabled: false }),
        services: h(AppSelectionCard, { name: "Health", reference: "health", selectedCount: operations.size, expanded: true, onExpand: /** This fixture keeps its service contract visible. */ () => {} }, h(EndpointSelectionList, {
          endpoints: [{ id: "health", method: "GET", path: "/health", name: "Health", resource: "Health" }], selectedIds: operations,
          getId: /** Preserve operation identity through the shared checkbox row. */ ep => ep.id,
          onToggle: /** A service operation never writes agent scope. */ (id, selected) => setOperations(selected ? new Set([id]) : new Set()),
        })),
      });
    }
    await act(/** Complete the catalogue read before using the picker. */ async () => root.render(h(MemoryRouter, null, h(Draft))));
    await click(button("Agents"));
    await fill(document.querySelector('[aria-label="Search agents"]'), "Support");
    // The checkbox is immediately available. Inspecting the card and narrowing results are separate actions.
    const useSupport = document.querySelector('[aria-label="Use Support (development)"]');
    assert.equal(document.querySelector('a[href="/integrations/agents/support-dev"]'), null);
    await click(useSupport);
    assert.deepEqual(draft.agents, { agent_support: { agent: "support", environment: "development" } });
    assert.equal(draft.operations.size, 0, "agent-only scope requires no placeholder service");
    assert.equal(document.querySelectorAll('[aria-label^="Use Support"]').length, 2, "one choice keeps the other deployment available");
    assert.equal(document.querySelector('[aria-label="Search agents"]').value, "Support");
    assert.match(document.body.textContent, /An access manager must approve agent access/);
    await expand("development");
    assert.equal(useSupport.checked, true, "inspecting capabilities must leave the selection intact");
    assert.ok(document.querySelector('a[href="/integrations/agents/support-dev"]'));
    await click(button("Selected"));
    assert.equal(document.querySelectorAll('[aria-label^="Use Support"]').length, 1, "explicit review filters to selected deployments");
    await click(button("Services"));
    await fill(document.querySelector('[placeholder="Search operations..."]'), "health");
    await click(document.querySelector('input[type="checkbox"]'));
    assert.deepEqual([...draft.operations], ["health"]);
    await click(button("Agents1"));
    assert.equal(document.querySelector('[aria-label="Use Support (development)"]').checked, true);
    await click(button("Add agents"));
    assert.equal(document.querySelector('[aria-label="Search agents"]').value, "Support", "tab changes preserve catalogue search");
    await click(button("Services1"));
    assert.equal(document.querySelector('[placeholder="Search operations..."]').value, "health");
    await click(document.querySelector('input[type="checkbox"]'));
    assert.equal(draft.operations.size, 0);
    assert.equal(Object.keys(draft.agents).length, 1);
  });
});

// Exact aliases and environment identity must survive the shared UI, including removal of inactive existing scope.
test("agent picker preserves authored aliases and prevents new inactive selections", async () => {
  await withPage(/** Start from a saved deployment reference with a colliding generated alias. */ async root => {
    const { AgentPicker } = components(/** The inactive deployment is still discoverable as metadata. */ async () => [{ ...support, status: "disabled" }, production]);
    let draft;
    /** Match the builder's parent-owned draft without creating any runtime grants. */
    function Draft() {
      const [value, setValue] = useState({ agent_support: { agent: "support", environment: "development" } });
      draft = value;
      return h(AgentPicker, { value, onChange: setValue, disabled: false });
    }
    await act(/** Load the saved scope's catalogue. */ async () => root.render(h(MemoryRouter, null, h(Draft))));
    await click(button("Add agents"));
    await expand("production");
    await click(document.querySelector('[aria-label="Use Support (production)"]'));
    assert.deepEqual(draft, { agent_support: { agent: "support", environment: "development" }, agent_support_2: { agent: "support", environment: "production" } });
    await expand("development");
    const inactive = document.querySelector('[aria-label="Use Support (development)"]');
    assert.equal(inactive.disabled, false, "existing inactive scope remains removable");
    await click(inactive);
    assert.deepEqual(draft, { agent_support_2: { agent: "support", environment: "production" } });
    assert.equal(inactive.disabled, true, "removed inactive scope cannot be re-added");
    await click(inactive);
    assert.equal(Object.keys(draft).length, 1);
  });
});

// Failed reads must never silently remove saved references or misrepresent them as unavailable registrations.
test("agent catalogue retry preserves scope and unavailable references remain removable", async () => {
  await withPage(/** Fail the first catalogue request and explicitly retry through the rendered recovery action. */ async root => {
    let reads = 0, draft;
    const { AgentPicker } = components(/** Recover to an empty authorized catalogue without fabricating registrations. */ async () => {
      // The first failure must retain the selected reference until a successful read establishes availability.
      if (++reads === 1) throw new Error("unavailable");
      return [];
    });
    /** Retain saved scope across catalogue request state transitions. */
    function Draft() {
      const [value, setValue] = useState({ custom_support: { agent: "support", environment: "development" } });
      draft = value;
      return h(AgentPicker, { value, onChange: setValue, disabled: false });
    }
    await act(/** Allow the failed discovery request to reach its explicit error state. */ async () => root.render(h(MemoryRouter, null, h(Draft))));
    assert.match(document.querySelector('[role="alert"]').textContent, /Unable to load/);
    assert.doesNotMatch(document.body.textContent, /Registration unavailable/);
    assert.equal(Object.keys(draft).length, 1);
    await click(button("Try again"));
    assert.equal(reads, 2);
    assert.match(document.body.textContent, /Registration unavailable/);
    await click(document.querySelector('[aria-label="Remove unavailable agent support (development)"]'));
    assert.deepEqual(draft, {});
    assert.match(document.body.textContent, /No registered agents available/);
  });
});

// Busy submission locks scope, while callers without agent catalogue permission retain ordinary service navigation.
test("busy agent selection cannot mutate scope and hidden agent access leaves services reachable", async () => {
  await withPage(/** Keep disclosure available while all draft mutations are locked. */ async root => {
    const { AgentPicker, AppIntegrationPicker } = components(/** Supply an active deployment to exercise the busy guard. */ async () => [support]);
    let writes = 0;
    await act(/** Mount the same disabled prop used during review and app creation. */ async () => root.render(h(MemoryRouter, null, h(AgentPicker, { value: {}, disabled: true, onChange: /** Count any unauthorized draft mutation. */ () => writes++ }))));
    await expand("development");
    const checkbox = document.querySelector('[aria-label="Use Support (development)"]');
    assert.equal(checkbox.disabled, true);
    await click(checkbox);
    assert.equal(writes, 0);
    await act(/** Removing agent catalogue visibility must leave the service selector available. */ async () => root.render(h(AppIntegrationPicker, { services: h("p", null, "Available services"), serviceCount: 0, agentCount: 1 })));
    assert.equal(document.querySelector('[role="tablist"]'), null);
    assert.equal(document.querySelector('[hidden]'), null);
    assert.match(document.body.textContent, /Available services/);
  });
});
