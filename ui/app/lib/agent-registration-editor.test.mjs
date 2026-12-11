import * as requiredLabels from "../components/forms/FieldLabel.ts";
import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import ts from "typescript";
import { act, createElement, useState } from "react";
import { createRoot } from "react-dom/client";
import { Simulate } from "react-dom/test-utils";
import { JSDOM } from "jsdom";
import * as drafts from "./agent-card-draft.ts";
import * as indentation from "./code-indentation.ts";
import * as differences from "./code-diff.ts";
import * as history from "./code-history.ts";

const require = createRequire(import.meta.url);
/** Syntax colors are decorative; preserve the real textarea, history, validity, and attachment handlers. */
function Highlighter() {
  return null;
}
Highlighter.registerLanguage =
  /** Token registration does not affect editing behavior in JSDOM. */ () => {};
const dependencies = {
    "~/components/forms/FieldLabel": requiredLabels,
  "~/lib/agent-card-draft": drafts,
  "~/lib/code-indentation": indentation,
  "~/lib/code-diff": differences,
  "~/lib/code-history": history,
  "react-syntax-highlighter/dist/esm/prism-light.js": { default: Highlighter },
};

/** Load production React components while replacing only decorative syntax tokenization. */
function component(path) {
  const compiled = ts.transpileModule(
    readFileSync(new URL(path, import.meta.url), "utf8"),
    {
      compilerOptions: {
        module: ts.ModuleKind.CommonJS,
        target: ts.ScriptTarget.ES2022,
        jsx: ts.JsxEmit.ReactJSX,
      },
    }
  ).outputText;
  const exports = {};
  /** Resolve authored components and helpers, leaving standard libraries intact. */
  function resolve(name) {
    // Language definitions are unnecessary when the highlighter itself is decorative.
    if (name.includes("/languages/prism/")) return { default: {} };
    return dependencies[name] ?? require(name);
  }
  new Function("require", "exports", compiled)(resolve, exports);
  return exports;
}
dependencies["~/components/code/TypeScriptEditor"] = component(
  "../components/code/TypeScriptEditor.tsx"
);
const { AgentCardEditor } = component(
  "../components/agents/AgentCardEditor.tsx"
);
const { RequiredAgentsPicker } = component(
  "../components/agents/RequiredAgentsPicker.tsx"
);

/** Isolate browser globals so editor tests cannot leak mounted controls into neighboring tests. */
async function withDOM(run) {
  const dom = new JSDOM('<div id="root"></div>', { url: "http://localhost" });
  const previous = {
    window: globalThis.window,
    document: globalThis.document,
    act: globalThis.IS_REACT_ACT_ENVIRONMENT,
  };
  globalThis.window = dom.window;
  globalThis.document = dom.window.document;
  globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  const root = createRoot(document.getElementById("root"));
  try {
    await run(root, dom.window);
  } finally {
    await act(
      /** Flush cleanup before restoring the host environment. */ async () =>
        root.unmount()
    );
    dom.window.close();
    globalThis.window = previous.window;
    globalThis.document = previous.document;
    globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
}

// Attachment, paste formatting, conversion, and manual edits must share one reversible editor.
test("one card editor displays attachments, converts modes, and retains failed drafts", async () => {
  await withDOM(
    /** Exercise the full editor in a native form with controlled source state. */ async (
      root
    ) => {
      let latest = { source: "", format: "json" };
      /** Mirror the registration form's import lock while preserving a single source of truth. */
      function Harness() {
        const [value, setValue] = useState(latest);
        const [reading, setReading] = useState(false);
        return createElement(
          "form",
          null,
          createElement(AgentCardEditor, {
            value,
            disabled: reading,
            onReadingChange: setReading,
            onChange:
              /** Retain the document that registration would submit. */ (
                next
              ) => {
                latest = next;
                setValue(next);
              },
          }),
          createElement("button", { disabled: reading }, "Save")
        );
      }
      /** Select an in-memory attachment through the production input handler. */
      async function attach(file) {
        const input = document.querySelector('input[type="file"]');
        Object.defineProperty(input, "files", {
          configurable: true,
          value: [file],
        });
        await act(
          /** Flush both the file read and its controlled preview update. */ async () =>
            Simulate.change(input)
        );
      }
      /** Activate the exact format control without submitting the surrounding form. */
      async function mode(name) {
        const button = [...document.querySelectorAll("button")].find(
          /** Mode labels are unique within this editor. */ (item) =>
            item.textContent === name
        );
        await act(
          /** Flush the converted draft before inspecting its visible text. */ async () =>
            Simulate.click(button)
        );
      }
      await act(
        /** Mount the real code editor and attachment toolbar. */ async () =>
          root.render(createElement(Harness))
      );
      assert.equal(document.querySelectorAll("textarea").length, 1);
      assert.equal(document.querySelector("form").checkValidity(), false);
      const json = '{"name":"Billing","extensions":{"code":"001"}}';
      const formatted = JSON.stringify(JSON.parse(json), null, 2);
      await act(
        /** Pasting a compact JSON response should immediately create readable lines. */ async () =>
          Simulate.paste(document.querySelector("textarea"), {
            clipboardData: {
              getData:
                /** Supply clipboard text without touching the system clipboard. */ () =>
                  json,
            },
          })
      );
      assert.equal(document.querySelector("textarea").value, formatted);
      await act(
        /** Auto-formatting must remain one undoable paste rather than replacing edit history. */ async () =>
          Simulate.keyDown(document.querySelector("textarea"), {
            key: "z",
            ctrlKey: true,
          })
      );
      assert.equal(document.querySelector("textarea").value, "");
      await attach({
        name: "billing.json",
        size: json.length,
        text: /** Read the selected local JSON card. */ async () => json,
      });
      assert.equal(document.querySelector("textarea").value, formatted);
      assert.equal(document.querySelector("form").checkValidity(), true);
      await mode("YAML");
      assert.equal(latest.format, "yaml");
      assert.match(document.querySelector("textarea").value, /name: Billing/);
      await mode("JSON");
      assert.deepEqual(drafts.parseAgentCard(latest), JSON.parse(json));
      const yaml = "# Keep my comment\nname: Support\n";
      await attach({
        name: "support.yaml",
        size: yaml.length,
        text: /** YAML source, including comments, is shown without reformatting. */ async () =>
          yaml,
      });
      assert.equal(latest.format, "yaml");
      assert.equal(document.querySelector("textarea").value, yaml);
      await attach({
        name: "broken.json",
        size: 1,
        text: /** Malformed attachments must remain visible for repair. */ async () =>
          "{",
      });
      await mode("YAML");
      assert.equal(latest.format, "json");
      assert.equal(document.querySelector("textarea").value, "{");
      assert.match(
        document.querySelector('[role="alert"]').textContent,
        /JSON syntax/
      );
      await act(
        /** Repair the same editor rather than creating a second manual-input surface. */ async () =>
          Simulate.change(document.querySelector("textarea"), {
            target: { value: json },
          })
      );
      assert.equal(document.querySelector('[role="alert"]'), null);
      await attach({
        name: "too-big.json",
        size: 1048577,
        text: /** Oversized content must never be loaded. */ async () => {
          throw new Error("Unexpected read");
        },
      });
      assert.equal(document.querySelector("textarea").value, json);
      assert.match(
        document.querySelector('[role="alert"]').textContent,
        /1 MiB/
      );
    }
  );
});

// Catalogue browsing, filtering, and review must never silently change the submitted dependency set.
test("required-agent list preserves exact selections across search, review, and disabled states", async () => {
  await withDOM(
    /** Exercise the actual checkbox list and native form serialization. */ async (
      root,
      window
    ) => {
      const agents = [
        {
          id: "self",
          name: "support",
          environment: "dev",
          card: { name: "Support" },
        },
        {
          id: "billing",
          name: "billing",
          environment: "dev",
          card: { name: "Billing", description: "Invoice lookup" },
        },
        {
          id: "billing-prod",
          name: "billing",
          environment: "prod",
          card: { name: "Billing", description: "Production invoices" },
        },
      ];
      const value = {
        ...agents[0],
        requires_agents: [{ agent: "future", environment: "prod" }],
      };
      /** Preserve component state while locking and unlocking the surrounding registration form. */
      async function render(disabled = false) {
        await act(
          /** Mount the real picker with its saved pending declaration. */ async () =>
            root.render(
              createElement(
                "form",
                null,
                createElement(RequiredAgentsPicker, {
                  agents,
                  value,
                  disabled,
                })
              )
            )
        );
      }
      /** Use the same visible catalogue/review actions as the SDK builder. */
      async function click(text) {
        const button = [...document.querySelectorAll("button")].find(
          /** Match the deliberate action by its visible text. */ (item) =>
            item.textContent === text
        );
        assert.ok(button, text);
        await act(
          /** Flush the selected view before reading its rows. */ async () =>
            Simulate.click(button)
        );
      }
      /** Toggle the exact environment-specific checkbox, independently from its display name. */
      async function toggle(name) {
        const checkbox = document.querySelector(`input[aria-label="${name}"]`);
        assert.ok(checkbox, name);
        await act(
          /** Change the declaration through the native row handler. */ async () =>
            Simulate.change(checkbox)
        );
      }
      /** Search affects visible rows only, never hidden form values. */
      async function search(query) {
        await act(
          /** Apply the same controlled search used by keyboard input. */ async () =>
            Simulate.change(document.querySelector('input[type="search"]'), {
              target: { value: query },
            })
        );
      }
      await render();
      const form = document.querySelector("form");
      assert.deepEqual(new window.FormData(form).getAll("dependencies"), [
        "prod/future",
      ]);
      assert.equal(document.querySelector("select"), null);
      await click("Add agents");
      let preventedSubmit = false;
      await act(
        /** Pressing Enter in catalogue search must not trigger the enclosing registration submit. */ async () =>
          Simulate.keyDown(document.querySelector('input[type="search"]'), {
            key: "Enter",
            preventDefault:
              /** Observe the native submit prevention without faking a registration request. */ () => {
                preventedSubmit = true;
              },
          })
      );
      assert.equal(preventedSubmit, true);
      assert.equal(
        document.querySelector('input[aria-label="Support (dev/support)"]'),
        null
      );
      assert.ok(
        document.querySelector('input[aria-label="Billing (prod/billing)"]')
      );
      await toggle("Billing (dev/billing)");
      assert.deepEqual(new window.FormData(form).getAll("dependencies"), [
        "prod/future",
        "dev/billing",
      ]);
      await search("prod");
      assert.equal(
        document.querySelector('input[aria-label="Billing (dev/billing)"]'),
        null
      );
      assert.deepEqual(new window.FormData(form).getAll("dependencies"), [
        "prod/future",
        "dev/billing",
      ]);
      await search("no matching agent");
      assert.match(
        document.querySelector('[role="status"]').textContent,
        /No agents match/
      );
      await search("");
      await click("Done selecting");
      assert.equal(document.querySelector('input[type="search"]'), null);
      assert.equal(
        document.querySelector('input[aria-label="Billing (prod/billing)"]'),
        null
      );
      await toggle("future (prod/future)");
      assert.deepEqual(new window.FormData(form).getAll("dependencies"), [
        "dev/billing",
      ]);
      await render(true);
      assert.equal(
        document.querySelector('input[type="checkbox"]').disabled,
        true
      );
      await toggle("Billing (dev/billing)");
      assert.deepEqual(new window.FormData(form).getAll("dependencies"), [
        "dev/billing",
      ]);
      await render(false);
      await toggle("Billing (dev/billing)");
      assert.deepEqual(new window.FormData(form).getAll("dependencies"), []);
      assert.ok(document.querySelector('input[type="search"]'));
    }
  );
});
