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
import * as describing from "./app-describe-contract.ts";
import * as builder from "./app-builder-contract.ts";
import * as sourceDraft from "./unified-app-source-draft.ts";
import * as sourceConfig from "./unified-app-source-config.ts";
import * as autocomplete from "./fused-call-autocomplete.ts";

/** Mounts the real CreateUnifiedApp route with isolated transport dependencies for browser-like behavioral tests. */
function createBuilderHarness(searchQuery) {
  const dom = new JSDOM('<div id="root"></div>', { url: "http://localhost" });
  const previous = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT };
  globalThis.window = dom.window;
  globalThis.document = dom.window.document;
  globalThis.IS_REACT_ACT_ENVIRONMENT = true;

  const starterTemplate = {
    id: "billing-starter",
    publisher: "fused",
    hash: "sha256:starter",
    public: true,
    is_owner: false,
    template: {
      schema_version: 1,
      slug: "fused-billing-customer",
      name: "fused-billing-customer",
      version: "1.0.0",
      category: "billing",
      requirements: [],
      description: "Find a billing customer",
      source: sourceConfig.renderStarterFusedAppSource("fused-billing-customer", "1.0.0"),
      services: { Stripe: { service_id: "stripe", service_version_id: "stripe-v1", version: "v1", operations: ["getCustomer"] } },
    },
  };
  const plans = [];
  const applied = [];
  const opens = [];
  let registeredEditor;
  let capturedPickerProps;
  const agent = {
    // The same editor bridge used by the assistant must stay connected after a presentation-only tab change.
    registerEditor: (value) => { registeredEditor = value; return /** Bridge cleanup has no external resource to release in this fixture. */ () => {}; },
    // Opening the conversation records intent without sending a model request during this test.
    open: (prompt) => opens.push(prompt),
  };
  const params = new URLSearchParams(searchQuery);
  const require = createRequire(import.meta.url);
  const dependencies = {
    "~/components/layout/PageBackLink": {
      // The route retains a real back destination without loading unrelated navigation chrome.
      PageBackLink: ({ to, children }) => createElement("a", { href: to }, children),
    },
    "~/components/apps/AppDetailChrome": {
      // Unauthorized fallback retains its normal back destination.
      AppDetailBackLink: ({ to }) => createElement("a", { href: to }, "Back to app"),
    },
    "~/components/apps/AppCredentialWarning": {
      // This reviewed fixture has no credential warnings to acknowledge.
      AppCredentialWarning: () => null,
    },
    "~/components/apps/AppExecutionEndpoint": {
      // Render a concise runtime endpoint marker on deployment confirmation.
      AppExecutionEndpoint: () => createElement("code", null, "/v1/execute"),
    },
    "@remix-run/react": {
      // Router state stays stable while the real route exercises its initial effects.
      useSearchParams: () => [params],
      useLocation: () => ({ hash: "" }),
      // Native anchors keep back and template destinations observable without mounting a router.
      Link: ({ to, ...props }) => createElement("a", { ...props, href: to }),
    },
    "~/lib/api": {
      api: {
        workspace: {
          // Return no background workspace services in this route-focused harness.
          getServices: async () => [],
        },
      },
    },
    "~/hooks/useEndpointSearch": {
      // Endpoint autocomplete transport is verified independently in dedicated tests.
      searchServiceEndpoints: async () => [],
    },
    "~/lib/unified-app-contract": contract,
    "~/lib/app-describe-contract": describing,
    "~/lib/app-builder-contract": builder,
    "~/lib/unified-app-source-config": sourceConfig,
    "~/lib/unified-app-source-draft": sourceDraft,
    "~/lib/fused-call-autocomplete": autocomplete,
    "~/lib/app-builder": {
      // Return deterministic workspace teams for owner-team autocomplete without network calls.
      listAppOwningTeams: async (search = "") => {
        const all = [
          { id: "team-1", name: "Platform", slug: "platform" },
          { id: "team-2", name: "Payments Core", slug: "payments" },
        ];
        const needle = String(search || "").trim().toLowerCase();
        // Mirror Engine's case-insensitive substring matching on team name or slug.
        const items = needle ? all.filter((team) => team.name.toLowerCase().includes(needle) || team.slug.toLowerCase().includes(needle)) : all;
        return { items, total: items.length };
      },
      // Record exact reviewed apply receipts without calling a live Engine.
      applyApp: async (kind, receipt) => {
        applied.push({ kind, input: builder.appApplyInput(receipt) });
        return { app_id: "created-app", app_family_id: "family-1" };
      },
    },
    "~/lib/unified-app-api": {
      // Supply the reviewed v1 template baseline without contacting Registry.
      listUnifiedTemplates: async () => ({ items: [structuredClone(starterTemplate)], total: 1 }),
      // Record exactly the strict fused/v1 configuration being reviewed without mutating state.
      planUnifiedApp: async (config) => {
        plans.push(config);
        return {
          plan_id: "plan-reviewed",
          plan_revision: plans.length,
          config_key: `unified_app:${String(config.name).toLowerCase()}:${config.version}`,
          source_hash: `sha256:reviewed-${plans.length}`,
          name: config.name,
          version: config.version,
          bundle_digest: "sha256:bundle",
          entries: ["run"],
          actions: [],
          warnings: [],
          blockers: [],
        };
      },
    },
    "~/components/access/CurrentActorAccess": {
      // Endpoint mocks still determine what data is returned; this fixture focuses on the authorized editor path.
      useCurrentActorAccess: () => ({ access: {} }),
    },
    "~/lib/current-actor-access": {
      // Creation and read gates admit this fixture actor.
      hasWorkspacePermission: () => true,
      hasAnyPermission: () => true,
      hasResourcePermission: () => true,
    },
    "~/components/agent/FusedAgentContext": {
      // Keep bridge identity stable so unrelated rerenders do not masquerade as navigation.
      useFusedAgent: () => agent,
    },
    "~/components/apps/useAppCredentialReview": {
      // Ready plans pass straight through to apply without opening a dialog.
      useAppCredentialReview: () => ({ review: async (reviewedPlan) => reviewedPlan, canManageBucket: () => false, warning: null, dialog: null }),
    },
    "~/components/apps/AppServiceBuilder": {
      // Catalogue discovery is independently tested; capture props to assert allowWebhooks is absent.
      AppOperationPicker: (props) => {
        capturedPickerProps = props;
        return createElement("div", null, "Selected Stripe operations");
      },
    },
    "~/components/code/TypeScriptEditor": {
      // Expose the production code wrapper's comparison baseline to detect remounts that would erase change review.
      TypeScriptEditor: ({ id, value, baseline, onChange, disabled }) =>
        createElement("textarea", {
          id,
          value,
          disabled,
          "aria-label": "TypeScript source",
          "data-baseline": baseline,
          onChange: /** Native edits still flow through the production wrapper's controlled source callback. */ (event) => onChange(event.target.value),
        }),
    },
  };
  const aliases = {
    "~/components/apps/UnifiedAppBuilderLayout": "../components/apps/UnifiedAppBuilderLayout.tsx",
    "~/components/apps/UnifiedAppCodeEditor": "../components/apps/UnifiedAppCodeEditor.tsx",
    "~/components/apps/UnifiedAppCompileAction": "../components/apps/UnifiedAppCompileAction.tsx",
    "~/components/apps/OwnerTeamAutocomplete": "../components/apps/OwnerTeamAutocomplete.tsx",
    "~/components/forms/FieldLabel": "../components/forms/FieldLabel.ts",
  };

  /** Resolves production authoring components and isolates transport dependencies. */
  function load(file) {
    const code = ts.transpileModule(readFileSync(new URL(file, import.meta.url), "utf8"), {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX },
    }).outputText;
    const exports = {};
    /** Keeps known production components real while unused external UI dependencies remain inert. */
    function resolve(name) {
      if (dependencies[name]) return dependencies[name];
      if (aliases[name]) return load(aliases[name]);
      if (name.startsWith("~/")) return {};
      return require(name);
    }
    new Function("require", "exports", code)(resolve, exports);
    return exports;
  }

  const CreateUnifiedApp = load("../routes/integrations.unified-apps.new.tsx").default;
  const root = createRoot(document.getElementById("root"));

  /** Tears down React and JSDOM globals cleanly after each scenario. */
  async function cleanup() {
    await act(async () => root.unmount());
    dom.window.close();
    globalThis.window = previous.window;
    globalThis.document = previous.document;
    globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }

  return {
    CreateUnifiedApp,
    root,
    starterTemplate,
    plans,
    applied,
    opens,
    getRegisteredEditor: () => registeredEditor,
    getCapturedPickerProps: () => capturedPickerProps,
    cleanup,
  };
}

/** Independently parses the default exported Fused v1 `app(name, { version, ownerTeam? }, ...)` header with TypeScript. */
function parseAppHeaderWithTS(sourceText) {
  const parsed = ts.createSourceFile("app.ts", sourceText, ts.ScriptTarget.Latest, true);
  const statement = parsed.statements.find(/** Only the default exported app owns current metadata. */ (item) => ts.isExportAssignment(item));
  const call = statement.expression;
  const name = call.arguments[0].text;
  const options = {};
  for (const prop of call.arguments[1].properties) {
    options[prop.name.getText(parsed).replace(/^["']|["']$/g, "")] = prop.initializer.text;
  }
  return { name, ...options };
}

/** Runs the real authoring route with a v1 template, verifying two-way header sync, ownerTeam, and strict plan/apply. */
test("compact builder retains edits, Fused v1 app() header sync, and strict plan payloads across tabs", async () => {
  const harness = createBuilderHarness("template=billing-starter");
  /** Finds a tab by its accessible label instead of relying on toolbar order. */
  const tab = (label) => [...document.querySelectorAll('[role="tab"]')].find((element) => element.textContent.trim() === label);
  /** Changes controlled editor inputs through the same React event handlers used by a browser. */
  const change = async (element, value) => { await act(async () => Simulate.change(element, { target: { value } })); };
  /** Activates an action and flushes its loading and review-state updates. */
  const click = async (element) => { await act(async () => Simulate.click(element)); };

  try {
    await act(async () => harness.root.render(createElement(harness.CreateUnifiedApp)));
    assert.equal(tab("Config").getAttribute("aria-selected"), "true");
    assert.equal(harness.getCapturedPickerProps().allowWebhooks, undefined, "v1 App creation omits retired webhook attachments");
    const inputs = () => document.querySelectorAll('[aria-label="App settings"] input');
    assert.equal(inputs()[0].value, harness.starterTemplate.template.name);
    const source = document.getElementById("unified-app-source");
    const baseline = source.getAttribute("data-baseline");
    assert.equal(source.closest('[role="tabpanel"]').hidden, true);
    assert.deepEqual(parseAppHeaderWithTS(source.value), { name: "fused-billing-customer", version: "1.0.0" });
    assert.equal(document.querySelector("footer").closest('[role="tabpanel"]'), null);

    await click(tab("Code"));
    assert.equal(source.closest('[role="tabpanel"]').hidden, false);
    await change(source, `${source.value}\n// Reviewed change`);
    await act(async () => Simulate.keyDown(document.querySelector('[role="tablist"]'), { key: "ArrowLeft" }));
    assert.equal(document.activeElement, tab("Config"));
    assert.equal(source, document.getElementById("unified-app-source"), "switching tabs preserves the editor instance");
    assert.equal(source.getAttribute("data-baseline"), baseline, "change review retains the original source baseline");

    // Editing Version, Owner team, and Description in Config projects version + ownerTeam into app(...) without altering body.
    await change(inputs()[1], "1.0.3");
    await change(inputs()[2], "payments");
    await change(document.querySelector('[aria-label="App settings"] textarea'), "Updated customer lookup");
    assert.deepEqual(parseAppHeaderWithTS(source.value), {
      name: "fused-billing-customer",
      version: "1.0.3",
      ownerTeam: "payments",
    });

    await click([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Validate and compile")));
    assert.equal(harness.plans.length, 1);
    assert.deepEqual(harness.plans[0], {
      apiVersion: "fused/v1",
      kind: "unified_app",
      name: "fused-billing-customer",
      version: "1.0.3",
      description: "Updated customer lookup",
      owner_team: "payments",
      source: source.value,
    });
    assert.match(document.querySelector("footer").textContent, /Ready to deploy/);

    await click(tab("Code"));
    assert.match(document.querySelector("footer").textContent, /Ready to deploy/, "tab changes do not invalidate a reviewed plan");
    await change(source, `${source.value}\n// Another change`);
    assert.doesNotMatch(document.querySelector("footer").textContent, /Ready to deploy/);

    // Code edits to app(...) header sync version and ownerTeam back into the Config tab without rewriting the buffer.
    const changedSource = source.value.replace('{ version: "1.0.3", ownerTeam: "payments" }', '{ version: "1.0.4", ownerTeam: "billing" }');
    await change(source, changedSource);
    assert.equal(source.value, changedSource, "valid code edits retain the exact authored text");
    assert.equal(inputs()[1].value, "1.0.4");
    assert.equal(inputs()[2].value, "billing");

    await click([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Validate and compile")));
    assert.equal(harness.plans[1].version, "1.0.4");
    assert.equal(harness.plans[1].owner_team, "billing");
    assert.equal(harness.plans[1].source, changedSource);

    // Retired buildUnifiedApp source fails closed with v1 migration guidance and blocks compilation.
    const completeSource = source.value;
    await change(source, 'export default buildUnifiedApp({ config: {"version":"1.0.4"} });');
    assert.match(document.querySelector('[role="alert"]').textContent, /Config could not be synchronized/);
    assert.match(document.querySelector('[role="alert"]').textContent, /export default app/);
    assert.equal([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Validate and compile")).disabled, true);
    await change(source, completeSource);

    await click(tab("Config"));
    await click([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Ask Fused")));
    assert.equal(tab("Code").getAttribute("aria-selected"), "true", "assistant editing first reveals the connected source");
    assert.equal(harness.getRegisteredEditor().fieldID, source.id);
    assert.equal(harness.opens.length, 1);

    // Deploying submits the exact reviewed plan_id, plan_revision, and source_hash without skip_token.
    await click([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Validate and compile")));
    await click([...document.querySelectorAll("button")].find((button) => button.textContent.includes("Deploy App")));
    assert.deepEqual(harness.applied, [{ kind: "unified-app", input: { plan_id: "plan-reviewed", plan_revision: 3, source_hash: "sha256:reviewed-3" } }]);
    assert.match(document.body.textContent, /Your Unified App is ready/);
  } finally {
    await harness.cleanup();
  }
});

/** Blank creation starts immediately with an editable Fused v1 starter template, and successor versions lock family name. */
test("blank creation starts with Fused v1 starter source and successor-version mode locks family name", async () => {
  // Blank `/integrations/unified-apps/new` starts ready to edit immediately without requiring a template.
  const blank = createBuilderHarness("");
  try {
    await act(async () => blank.root.render(createElement(blank.CreateUnifiedApp)));
    const source = document.getElementById("unified-app-source");
    assert.ok(source, "Code editor must be immediately mounted for blank v1 app creation");
    assert.deepEqual(parseAppHeaderWithTS(source.value), { name: "my-app", version: "1.0.0" });
    assert.match(source.value, /useFunction\(/);
  } finally {
    await blank.cleanup();
  }

  // Successor version mode launched from `/integrations/unified-apps/$id` locks app name and pre-populates next patch version.
  const successor = createBuilderHarness("app=app-42&name=billing-ops&version=1.0.1&description=Billing+app");
  try {
    await act(async () => successor.root.render(createElement(successor.CreateUnifiedApp)));
    const inputs = document.querySelectorAll('[aria-label="App settings"] input');
    assert.equal(inputs[0].value, "billing-ops");
    assert.equal(inputs[0].disabled, true, "existing family name stays locked during successor version creation");
    assert.equal(inputs[1].value, "1.0.1");
    const source = document.getElementById("unified-app-source");
    assert.deepEqual(parseAppHeaderWithTS(source.value), { name: "billing-ops", version: "1.0.1" });
    // Attempting to rename the locked family in Code fails closed.
    await act(async () => Simulate.change(source, { target: { value: source.value.replace('"billing-ops"', '"renamed-app"') } }));
    assert.match(document.querySelector('[role="alert"]').textContent, /existing app's name cannot change/);
  } finally {
    await successor.cleanup();
  }
});

/** Existing Unified App details wire a permission-gated New version link targeting the v1 App editor. */
test("Unified App details route wires permission-gated New version creation to the Fused v1 editor", () => {
  const detailsSource = readFileSync(new URL("../routes/integrations.unified-apps.$id.tsx", import.meta.url), "utf8");
  const headerActionsSource = readFileSync(new URL("../components/apps/UnifiedAppHeaderActions.tsx", import.meta.url), "utf8");
  assert.match(detailsSource, /hasWorkspacePermission\(access, "app\.unified_app\.create"\)/);
  assert.match(detailsSource, /newVersionTo=\{newVersionTo\}/);
  assert.match(detailsSource, /\/integrations\/unified-apps\/new\?/);
  assert.match(headerActionsSource, /label: "New version"/);
});

/** Owner team combobox searches eligible teams, commits selected slugs into app() source, and shares FieldLabel alignment. */
test("Owner team field provides searchable team autocomplete and aligns with sibling FieldLabel inputs", async () => {
  const harness = createBuilderHarness("");
  try {
    await act(async () => harness.root.render(createElement(harness.CreateUnifiedApp)));

    // Verify App name, Version, and Owner team all use FieldLabel's uniform min-h-7 header so inputs align horizontally.
    const settingLabels = [...document.querySelectorAll('[aria-label="App settings"] label > span')].slice(0, 3);
    assert.equal(settingLabels.length, 3);
    for (const label of settingLabels) {
      assert.match(label.className, /\bmin-h-7\b/, `label "${label.textContent}" should use FieldLabel min-h-7 height`);
    }

    const combobox = document.querySelector('[aria-label="App settings"] input[role="combobox"]');
    assert.ok(combobox, "Owner team input should expose combobox semantics");
    await act(async () => {
      Simulate.focus(combobox);
    });
    // Flush the immediate listAppOwningTeams promise resolution triggered by focusing the combobox.
    await act(async () => {
      await Promise.resolve();
    });

    const options = [...document.querySelectorAll('[role="listbox"] [role="option"]')];
    assert.equal(options.length, 2, "Focusing Owner team should load eligible teams");
    assert.match(options[0].textContent, /Platform/);
    assert.match(options[1].textContent, /Payments Core/);

    // Typing narrows suggestions immediately before picking a team option.
    await act(async () => {
      Simulate.change(combobox, { target: { value: "pay" } });
    });
    const narrowed = [...document.querySelectorAll('[role="listbox"] [role="option"]')];
    assert.equal(narrowed.length, 1);
    assert.match(narrowed[0].textContent, /payments/);

    // Selecting via mouseDown commits the slug into both the input and app() TypeScript source.
    await act(async () => {
      Simulate.mouseDown(narrowed[0]);
    });
    assert.equal(combobox.value, "payments");
    assert.equal(document.querySelector('[role="listbox"]'), null, "Dropdown closes after selecting a team");
    const source = document.getElementById("unified-app-source");
    assert.deepEqual(parseAppHeaderWithTS(source.value), {
      name: "my-app",
      version: "1.0.0",
      ownerTeam: "payments",
    });

    // Clearing via the clear button removes ownerTeam from both input and source cleanly.
    const clearButton = document.querySelector('button[aria-label="Clear owner team"]');
    assert.ok(clearButton, "Clear button appears when an owner team is selected");
    await act(async () => {
      Simulate.mouseDown(clearButton);
    });
    assert.equal(combobox.value, "");
    assert.deepEqual(parseAppHeaderWithTS(source.value), { name: "my-app", version: "1.0.0" });
  } finally {
    await harness.cleanup();
  }
});
