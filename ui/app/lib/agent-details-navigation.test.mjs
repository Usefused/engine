import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync, existsSync } from "node:fs";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";
import ts from "typescript";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { JSDOM } from "jsdom";

const require = createRequire(import.meta.url);
const appRoot = new URL("../", import.meta.url);
const support = { id: "support-id", name: "support", environment: "development", owner: "demo", status: "active", revision: 1, card: { name: "Support", description: "Answers support questions.", version: "1.0.0", skills: [{ id: "help", name: "Help customers", description: "Answer questions", tags: [] }] }, requires_agents: [{ agent: "billing", environment: "development" }], upstream: { url: "http://localhost/support" } };
const billing = { ...support, id: "billing-id", name: "billing", card: { ...support.card, name: "Billing", description: "Find invoices." }, requires_agents: [] };

/** Load real routes and shared presentation while replacing only transport, authorization context, and the separately tested editor. */
function components(dependencies) {
  const cache = new Map();
  /** Resolve app imports exactly once so hooks and shared components retain module identity. */
  function load(url) {
    const path = ["", ".tsx", ".ts"].map(/** Vite imports omit source extensions. */ extension => fileURLToPath(url) + extension).find(existsSync);
    assert.ok(path, String(url));
    // Recursive imports share their module rather than creating another React component identity.
    if (cache.has(path)) return cache.get(path);
    const exports = {};
    cache.set(path, exports);
    const compiled = ts.transpileModule(readFileSync(path, "utf8"), { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
    /** Retain routing and DOM behavior while substituting deterministic boundary data. */
    function resolve(name) {
      // Explicit boundary fixtures take precedence over production network clients.
      if (dependencies[name]) return dependencies[name];
      // App and relative imports use the same resolution roots as the dashboard build.
      if (name.startsWith("~/")) return load(new URL(name.slice(2), appRoot));
      if (name.startsWith(".")) return load(new URL(name, `file://${path}`));
      return require(name);
    }
    new Function("require", "exports", compiled)(resolve, exports);
    return exports;
  }
  return load;
}

/** Exercise route changes with real links, shared chrome, and effect cleanup in an isolated browser document. */
async function withPage(run) {
  const dom = new JSDOM('<div id="integrations-back-navigation"></div><div id="root"></div>', { url: "http://localhost" });
  const previous = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT };
  globalThis.window = dom.window;
  globalThis.document = dom.window.document;
  globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  const root = createRoot(document.getElementById("root"));
  try {
    await run(root, dom.window);
  } finally {
    await act(/** Complete effect cleanup before restoring the host document. */ async () => root.unmount());
    dom.window.close();
    globalThis.window = previous.window;
    globalThis.document = previous.document;
    globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
}

/** Provide a compact editor boundary so routing tests never duplicate card parsing and attachment tests. */
function AgentCardForm({ onSave }) {
  return createElement("button", { onClick: /** Submit an already reviewed fixture through the route's real save callback. */ () => void onSave({ name: "support" }) }, "Save registration");
}

/** Keep the read permission boundary mounted while the test focuses on route identity rather than authentication setup. */
function WorkspacePermissionGate({ children }) { return children; }

/** Share deterministic transport fixtures across catalogue and independently loaded detail routes. */
function harness({ get, list = [support, billing] } = {}) {
  const reads = [], writes = [];
  const agents = {
    list: /** Catalogue metadata supplies relationship labels without selecting the detail identity. */ async () => list,
    get: /** Direct detail entry always requests its exact path identity. */ async id => {
      reads.push(id);
      // A deferred fixture exercises route changes while a previous request is in flight.
      if (get) return get(id);
      return id === support.id ? support : billing;
    },
    tokens: /** Token inventory never returns previously issued credential material. */ async () => [],
    grants: /** This directed edge supplies both incoming callers and dependency approval. */ async () => [{ caller: { kind: "agent", id: support.id }, target_id: billing.id, active: true }],
    create: /** Capture only the reviewed create payload and allocate its stable fixture identity. */ async input => { writes.push(input); return support; },
  };
  const load = components({
    "~/lib/api": { api: { agents, mcpGraphql: /** No app-family callers are needed for navigation assertions. */ async () => ({ apps: { items: [] } }) } },
    "~/lib/current-actor-access": { hasWorkspacePermission: /** Allow only the page permissions covered by this local management fixture. */ (_access, permission) => ["agent.read", "agent.manage"].includes(permission) },
    "~/components/access/CurrentActorAccess": { WorkspacePermissionGate, useCurrentActorAccess: /** A stable access context avoids authentication side effects. */ () => ({ access: {} }) },
    "~/components/Toast": { useToast: /** Registration success can navigate without a visual toast host. */ () => ({ success: /** Notifications do not alter route behavior. */ () => {}, confirm: /** This fixture never authorizes destructive mutations. */ async () => false }) },
    "~/components/agents/AgentCardForm": { AgentCardForm },
    "~/lib/service-navigation": { openServiceLink: /** Browser tab creation is covered by the shared navigation tests; preserve the real anchor here. */ () => {} },
  });
  const Catalogue = load(new URL("routes/integrations.agents.tsx", appRoot)).default;
  const Details = load(new URL("routes/integrations.agents_.$id.tsx", appRoot)).default;
  return { reads, writes, routes: [{ path: "/integrations/agents", element: createElement(Catalogue) }, { path: "/integrations/agents/:id", element: createElement(Details) }] };
}

// The catalogue must provide real detail URLs, and creating an agent must enter that same route.
test("agent catalogue links and registration open dedicated details", async () => {
  await withPage(/** Verify the rendered catalogue-to-detail contract through the real router. */ async root => {
    const fixture = harness();
    const router = createMemoryRouter(fixture.routes, { initialEntries: ["/integrations/agents"] });
    await act(/** Load catalogue effects before inspecting its links. */ async () => root.render(createElement(RouterProvider, { router })));
    const link = document.querySelector('a[href="/integrations/agents/support-id"]');
    assert.ok(link, "agent cards expose a stable detail URL");
    assert.equal(link.target, "_blank", "agents use the same detail-tab navigation as services");
    assert.doesNotMatch(document.body.textContent, /Allowed callers/);
    const register = [...document.querySelectorAll("button")].find(/** Locate the explicit catalogue creation action. */ button => button.textContent === "Register agent");
    await act(/** Open the same registration form used by the detail editor. */ async () => register.click());
    const save = [...document.querySelectorAll("button")].find(/** The fixture submits through the production catalogue save callback. */ button => button.textContent === "Save registration");
    await act(/** Successful creation navigates without requiring a catalogue selection. */ async () => save.click());
    assert.equal(router.state.location.pathname, "/integrations/agents/support-id");
    assert.deepEqual(fixture.writes, [{ name: "support" }]);
    assert.equal(document.querySelector("h1").textContent, "Support");
    assert.ok(document.querySelector('a[href="/integrations/agents"]'));
    assert.match(document.body.textContent, /Required agents/);
    assert.ok(document.querySelector('a[href="/integrations/agents/billing-id"]'));
    assert.deepEqual(fixture.reads, [support.id]);
    router.dispose();
  });
});

// Deep links and in-flight navigation must never show a different registration's actions or metadata.
test("agent detail deep links own their data and discard stale route responses", async () => {
  await withPage(/** Navigate before the previous detail request resolves to exercise keyed cleanup. */ async root => {
    let resolveSupport;
    const fixture = harness({ list: [], get: /** Hold the old route while allowing the new target to finish. */ id => id === support.id ? new Promise(/** Release stale metadata only after the new route is visible. */ resolve => { resolveSupport = resolve; }) : Promise.resolve(billing) });
    const router = createMemoryRouter(fixture.routes, { initialEntries: ["/integrations/agents/support-id"] });
    await act(/** A direct URL starts an independent item request. */ async () => root.render(createElement(RouterProvider, { router })));
    assert.match(document.body.textContent, /Loading agent/);
    await act(/** Switching targets remounts target-owned state instead of reusing a selected catalogue item. */ async () => router.navigate("/integrations/agents/billing-id"));
    assert.equal(document.querySelector("h1").textContent, "Billing");
    await act(/** Late completion must have no authority over the current page. */ async () => resolveSupport(support));
    assert.equal(document.querySelector("h1").textContent, "Billing");
    assert.equal(document.title, "Billing - Agent - Fused");
    assert.deepEqual(fixture.reads, [support.id, billing.id]);
    router.dispose();
  });
});
