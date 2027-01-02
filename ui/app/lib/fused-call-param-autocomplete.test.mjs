import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import ts from "typescript";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { Simulate } from "react-dom/test-utils";
import { JSDOM } from "jsdom";
import * as callAutocomplete from "./fused-call-autocomplete.ts";
import * as paramAutocomplete from "./fused-call-param-autocomplete.ts";
import * as paramContracts from "./fused-call-param-contracts.ts";
import * as codeDiff from "./code-diff.ts";
import * as codeHistory from "./code-history.ts";
import * as codeIndentation from "./code-indentation.ts";

const {
  applyFusedCallParamCompletion,
  detectFusedCallParamsContext,
  filterFusedCallParamSuggestions,
} = paramAutocomplete;

const {
  extractParamsFromOperationContract,
  loadFusedCallOperationParams,
  resolveCallOperationTarget,
} = paramContracts;

/** Extracts clean source text and exact caret offset from a single `|` marker in a fixture string. */
function withCaret(template) {
  const index = template.indexOf("|");
  assert.notEqual(index, -1, "fixture must contain a | caret marker");
  return { source: template.slice(0, index) + template.slice(index + 1), cursor: index };
}

/** Returns the exact substring highlighted by a completion result's selection range. */
function selectedText(result) {
  return result.nextValue.slice(result.nextSelection.start, result.nextSelection.end);
}

// Detection recognizes empty, prefixed, comma-separated, multiline, and scoped fused.call second-arg object literals.
test("detectFusedCallParamsContext recognizes valid parameter key slots and rejects non-key contexts", () => {
  // Exact empty object literal (`{ | }`) triggers immediately for the first argument callId.
  const empty = withCaret('await fused.call("stripe:PostExternalAccountsId", { | });');
  const emptyCtx = detectFusedCallParamsContext(empty.source, empty.cursor);
  assert.ok(emptyCtx);
  assert.equal(emptyCtx.callId, "stripe:PostExternalAccountsId");
  assert.equal(emptyCtx.query, "");
  assert.equal(emptyCtx.hasColonAfter, false);
  assert.equal(emptyCtx.needsTrailingComma, false);
  assert.deepEqual(emptyCtx.usedKeys, []);

  // Prefix typing after an existing key reports both the active prefix and already-authored keys.
  const afterComma = withCaret('await fused.call("stripe:PostExternalAccountsId", { id: "ba_1", acc| });');
  const afterCtx = detectFusedCallParamsContext(afterComma.source, afterComma.cursor);
  assert.ok(afterCtx);
  assert.equal(afterCtx.query, "acc");
  assert.deepEqual(afterCtx.usedKeys, ["id"]);
  assert.equal(afterCtx.hasColonAfter, false);

  // Multiline call with generic type parameter and scoped provider slug preserves full callId.
  const multiline = withCaret("const out = await fused.call<Resp>(\n  '@local/stripe:PostExternalAccountsId',\n  {\n    id: input.id,\n    |\n  }\n);");
  const multiCtx = detectFusedCallParamsContext(multiline.source, multiline.cursor);
  assert.ok(multiCtx);
  assert.equal(multiCtx.callId, "@local/stripe:PostExternalAccountsId");
  assert.deepEqual(multiCtx.usedKeys, ["id"]);

  // Renaming an existing key sets hasColonAfter so completion preserves `: value` and excludes the key under edit.
  const rename = withCaret('await fused.call("stripe:PostExternalAccountsId", { acc|: "Jane", id: "ba_1" });');
  const renameCtx = detectFusedCallParamsContext(rename.source, rename.cursor);
  assert.ok(renameCtx);
  assert.equal(renameCtx.query, "acc");
  assert.equal(renameCtx.hasColonAfter, true);
  assert.deepEqual(renameCtx.usedKeys, ["id"]);

  // Inserting ahead of an existing property flags needsTrailingComma so syntax stays valid.
  const beforeExisting = withCaret('await fused.call("stripe:PostExternalAccountsId", { | id: "ba_1" });');
  const beforeCtx = detectFusedCallParamsContext(beforeExisting.source, beforeExisting.cursor);
  assert.ok(beforeCtx);
  assert.equal(beforeCtx.needsTrailingComma, true);
  assert.deepEqual(beforeCtx.usedKeys, ["id"]);

  // Value positions, nested objects/arrays/calls, 3rd options arg, comments, and non-fused receivers must not trigger.
  for (const fixture of [
    'await fused.call("stripe:PostExternalAccountsId", { id: | });',
    'await fused.call("stripe:PostExternalAccountsId", { id: input.| });',
    'await fused.call("stripe:PostExternalAccountsId", { id: "foo|" });',
    'await fused.call("stripe:PostExternalAccountsId", { id: "ba_1" | });',
    'await fused.call("stripe:PostExternalAccountsId", { metadata: { | } });',
    'await fused.call("stripe:PostExternalAccountsId", { expand: [|] });',
    'await fused.call("stripe:PostExternalAccountsId", { id: build(a, |) });',
    'await fused.call("stripe:PostExternalAccountsId", { id: "ba_1" }, { | });',
    '// await fused.call("stripe:PostExternalAccountsId", { | });',
    'await notfused.call("stripe:PostExternalAccountsId", { | });',
    'await fused.call("invalid-no-colon", { | });',
  ]) {
    const sample = withCaret(fixture);
    assert.equal(detectFusedCallParamsContext(sample.source, sample.cursor), null, `should ignore: ${fixture}`);
  }
});

// Filtering excludes already-used keys and ranks required path params ahead of optional body params.
test("filterFusedCallParamSuggestions excludes used keys and ranks required path params first", () => {
  const params = [
    { name: "metadata", type: "object", valueKind: "object", required: false, location: "body", description: "Key-value pairs" },
    { name: "account_holder_name", type: "string", valueKind: "string", required: false, location: "body", description: "Name on account" },
    { name: "id", type: "string", valueKind: "string", required: true, location: "path", description: "External account ID" },
    { name: "currency", type: "string", valueKind: "string", required: true, location: "body", description: "Three-letter ISO code" },
  ];

  assert.deepEqual(
    filterFusedCallParamSuggestions(params, "", []).map((item) => item.name),
    ["id", "currency", "account_holder_name", "metadata"],
  );
  assert.deepEqual(
    filterFusedCallParamSuggestions(params, "", ["id"]).map((item) => item.name),
    ["currency", "account_holder_name", "metadata"],
  );
  assert.deepEqual(
    filterFusedCallParamSuggestions(params, "acc", []).map((item) => item.name),
    ["account_holder_name"],
  );
});

// Applying parameter completions scaffolds typed placeholders, preserves existing colons, and quotes special keys.
test("applyFusedCallParamCompletion scaffolds typed value literals and handles renames and commas", () => {
  const empty = withCaret('await fused.call("stripe:PostExternalAccountsId", { | });');
  const emptyCtx = detectFusedCallParamsContext(empty.source, empty.cursor);

  const strResult = applyFusedCallParamCompletion(empty.source, emptyCtx, {
    name: "id", type: "string", valueKind: "string", required: true, location: "path",
  });
  assert.equal(strResult.nextValue, 'await fused.call("stripe:PostExternalAccountsId", { id: "" });');
  assert.equal(selectedText(strResult), '""');

  const boolResult = applyFusedCallParamCompletion(empty.source, emptyCtx, {
    name: "default_for_currency", type: "boolean", valueKind: "boolean", required: false, location: "body",
  });
  assert.equal(boolResult.nextValue, 'await fused.call("stripe:PostExternalAccountsId", { default_for_currency: false });');
  assert.equal(selectedText(boolResult), "false");

  const numResult = applyFusedCallParamCompletion(empty.source, emptyCtx, {
    name: "limit", type: "integer", valueKind: "number", required: false, location: "query",
  });
  assert.equal(numResult.nextValue, 'await fused.call("stripe:PostExternalAccountsId", { limit: 0 });');
  assert.equal(selectedText(numResult), "0");

  const arrResult = applyFusedCallParamCompletion(empty.source, emptyCtx, {
    name: "expand", type: "string[]", valueKind: "array", required: false, location: "body",
  });
  assert.equal(arrResult.nextValue, 'await fused.call("stripe:PostExternalAccountsId", { expand: [] });');
  assert.equal(selectedText(arrResult), "[]");

  // Non-identifier header keys are automatically quoted cleanly.
  const quotedResult = applyFusedCallParamCompletion(empty.source, emptyCtx, {
    name: "Stripe-Account", type: "string", valueKind: "string", required: false, location: "header",
  });
  assert.equal(quotedResult.nextValue, 'await fused.call("stripe:PostExternalAccountsId", { "Stripe-Account": "" });');

  // Renaming an existing key before `:` keeps the authored value intact.
  const rename = withCaret('await fused.call("stripe:PostExternalAccountsId", { acc|: "Jane" });');
  const renameCtx = detectFusedCallParamsContext(rename.source, rename.cursor);
  const renameResult = applyFusedCallParamCompletion(rename.source, renameCtx, {
    name: "account_holder_name", type: "string", valueKind: "string", required: false, location: "body",
  });
  assert.equal(renameResult.nextValue, 'await fused.call("stripe:PostExternalAccountsId", { account_holder_name: "Jane" });');

  // Inserting before an existing key appends a separating comma cleanly.
  const before = withCaret('await fused.call("stripe:PostExternalAccountsId", { | id: "ba_1" });');
  const beforeCtx = detectFusedCallParamsContext(before.source, before.cursor);
  const beforeResult = applyFusedCallParamCompletion(before.source, beforeCtx, {
    name: "metadata", type: "object", valueKind: "object", required: false, location: "body",
  });
  assert.equal(beforeResult.nextValue, 'await fused.call("stripe:PostExternalAccountsId", { metadata: {}, id: "ba_1" });');
  assert.equal(selectedText(beforeResult), "{}");
});

// Contract extraction flattens parameters + object body properties and supports payload_parameter, non-object bodies, $refs, and >8KB pagination.
test("extractParamsFromOperationContract and loadFusedCallOperationParams flatten small, $ref, and paginated contracts", async () => {
  const inline = extractParamsFromOperationContract(
    [{ name: "id", in: "path", required: true, type: "string", description: "Account ID" }],
    {
      default_media_type: "application/x-www-form-urlencoded",
      required: true,
      representations: [{
        media_type: "application/x-www-form-urlencoded",
        schema: {
          raw: {
            type: "object",
            required: ["account_holder_name"],
            properties: {
              account_holder_name: { type: "string", description: "Holder name" },
              account_holder_type: { type: "string", enum: ["company", "individual"] },
              default_for_currency: { type: "boolean" },
            },
          },
        },
      }],
    },
  );
  assert.deepEqual(
    inline.map((p) => [p.name, p.location, p.required, p.type]),
    [
      ["account_holder_name", "body", true, "string"],
      ["account_holder_type", "body", false, '"company" | "individual"'],
      ["default_for_currency", "body", false, "boolean"],
      ["id", "path", true, "string"],
    ],
  );

  // Explicit payload_parameter wraps the body under its declared key; array body wraps under `body`.
  const wrapped = extractParamsFromOperationContract([], {
    payload_parameter: "payload",
    required: true,
    representations: [{ media_type: "application/json", schema: { raw: { type: "object" } } }],
  });
  assert.deepEqual(wrapped.map((p) => [p.name, p.required]), [["payload", true]]);

  const arrayBody = extractParamsFromOperationContract([], {
    required: true,
    representations: [{ media_type: "application/json", schema: { raw: { type: "array", items: { type: "string" } } } }],
  });
  assert.deepEqual(arrayBody.map((p) => [p.name, p.type, p.valueKind]), [["body", "string[]", "array"]]);

  const workspaceServices = [
    { serviceId: "svc-stripe", serviceSlug: "stripe", serviceName: "Stripe", canonicalRef: "@local/stripe", version: "2026-09-30.endive" },
  ];
  assert.equal(resolveCallOperationTarget("stripe:PostExternalAccountsId", workspaceServices)?.version, "2026-09-30.endive");
  assert.equal(resolveCallOperationTarget("@local/stripe:PostExternalAccountsId", workspaceServices)?.serviceId, "svc-stripe");

  // Simulate a large (>8 KB) paginated Stripe request_content returning properties across multiple pages.
  const paginatedReader = async (_pin, path, offset = 0) => {
    if (path === "/0/parameters") {
      return { page: { complete: true, value: [{ name: "id", in: "path", required: true, type: "string", description: "External account ID" }] } };
    }
    if (path === "/0/request_content") {
      return {
        page: {
          complete: false,
          kind: "object",
          entries: [
            { key: "default_media_type", value: "application/x-www-form-urlencoded" },
            { key: "required", value: false },
            { key: "representations", path: "/0/request_content/representations", requires_read: true },
          ],
        },
      };
    }
    if (path === "/0/request_content/representations/0/schema/raw") {
      return {
        page: {
          complete: false,
          kind: "object",
          entries: [
            { key: "properties", path: "/0/request_content/representations/0/schema/raw/properties", requires_read: true },
            { key: "type", value: "object" },
          ],
        },
      };
    }
    if (path === "/0/request_content/representations/0/schema/raw/properties" && offset === 0) {
      return {
        page: {
          complete: false,
          kind: "object",
          entries: [
            { key: "account_holder_name", value: { type: "string", description: "The name of the person or business" } },
            { key: "default_for_currency", value: { type: "boolean" } },
          ],
          next_offset: 2,
        },
      };
    }
    if (path === "/0/request_content/representations/0/schema/raw/properties" && offset === 2) {
      return {
        page: {
          complete: false,
          kind: "object",
          entries: [{ key: "metadata", path: "/0/.../metadata", requires_read: true }],
        },
      };
    }
    throw new Error(`unexpected path: ${path}@${offset}`);
  };

  const loaded = await loadFusedCallOperationParams("stripe:PostExternalAccountsId", workspaceServices, undefined, paginatedReader);
  assert.deepEqual(
    loaded.map((p) => [p.name, p.location, p.required, p.type]),
    [
      ["account_holder_name", "body", false, "string"],
      ["default_for_currency", "body", false, "boolean"],
      ["metadata", "body", false, "unknown"],
      ["id", "path", true, "string"],
    ],
  );
});

/** Mounts the real UnifiedAppCodeEditor + TypeScriptEditor in JSDOM to verify interactive param autocomplete end-to-end. */
test("UnifiedAppCodeEditor surfaces and inserts operation parameters inside fused.call second argument", async () => {
  const dom = new JSDOM('<div id="root"></div>', { url: "http://localhost" });
  const prev = { window: globalThis.window, document: globalThis.document, act: globalThis.IS_REACT_ACT_ENVIRONMENT, Event: globalThis.Event };
  globalThis.window = dom.window;
  globalThis.document = dom.window.document;
  globalThis.Event = dom.window.Event;
  globalThis.IS_REACT_ACT_ENVIRONMENT = true;

  const contractCalls = [];
  const require = createRequire(import.meta.url);
  /** Stubs syntax highlighting without loading prism browser styles during JSDOM behavioral tests. */
  const HighlighterStub = ({ children }) => createElement("pre", null, children);
  HighlighterStub.registerLanguage = () => {};

  const deps = {
    "react-syntax-highlighter/dist/esm/prism-light.js": { default: HighlighterStub },
    "react-syntax-highlighter/dist/esm/languages/prism/yaml.js": { default: {} },
    "react-syntax-highlighter/dist/esm/languages/prism/json.js": { default: {} },
    "react-syntax-highlighter/dist/esm/languages/prism/typescript.js": { default: {} },
    "~/components/forms/FieldLabel": { RequiredIndicator: () => null },
    "~/lib/code-diff": codeDiff,
    "~/lib/code-history": codeHistory,
    "~/lib/code-indentation": codeIndentation,
    "~/lib/fused-call-autocomplete": callAutocomplete,
    "~/lib/fused-call-param-autocomplete": paramAutocomplete,
    "~/lib/fused-call-param-contracts": paramContracts,
    "~/hooks/useEndpointSearch": { searchServiceEndpoints: async () => [] },
    "~/lib/api": {
      api: {
        workspace: {
          getServices: async () => [{
            id: "ws-1",
            service_id: "svc-stripe",
            service_version_id: "ver-1",
            version: "2026-09-30.endive",
            service_name: "Stripe",
            service_slug: "stripe",
            canonical_ref: "@local/stripe",
          }],
        },
      },
    },
    "~/lib/fused-agent-contracts": {
      readAgentContracts: async (pin, path) => {
        contractCalls.push({ pin, path });
        if (path === "/0/parameters") {
          return { page: { complete: true, value: [{ name: "id", in: "path", required: true, type: "string", description: "External account ID" }] } };
        }
        return {
          page: {
            complete: true,
            value: {
              default_media_type: "application/x-www-form-urlencoded",
              required: false,
              representations: [{
                media_type: "application/x-www-form-urlencoded",
                schema: {
                  raw: {
                    type: "object",
                    properties: {
                      account_holder_name: { type: "string", description: "Name on account" },
                      default_for_currency: { type: "boolean", description: "Use as default" },
                    },
                  },
                },
              }],
            },
          },
        };
      },
    },
  };
  const aliases = {
    "~/components/code/TypeScriptEditor": "../components/code/TypeScriptEditor.tsx",
  };
  /** Transpiles and loads real editor components while keeping network dependencies mocked. */
  function load(file) {
    const code = ts.transpileModule(readFileSync(new URL(file, import.meta.url), "utf8"), {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX },
    }).outputText;
    const exports = {};
    /** Resolves local production components recursively and returns test stubs for external transports. */
    function resolve(name) {
      if (deps[name]) return deps[name];
      if (aliases[name]) return load(aliases[name]);
      return require(name);
    }
    new Function("require", "exports", code)(resolve, exports);
    return exports;
  }

  const { UnifiedAppCodeEditor } = load("../components/apps/UnifiedAppCodeEditor.tsx");
  const root = createRoot(document.getElementById("root"));
  let currentSource = 'await fused.call("stripe:PostExternalAccountsId", {  });';
  /** Controlled wrapper mirroring the live Code tab state updates. */
  function Host({ value }) {
    return createElement(UnifiedAppCodeEditor, {
      source: value,
      onSource: (next) => {
        currentSource = next;
        root.render(createElement(Host, { value: next }));
      },
    });
  }

  try {
    await act(async () => {
      root.render(createElement(Host, { value: currentSource }));
    });
    // Flush workspaceServices mount hydration.
    await act(async () => { await Promise.resolve(); });

    const textarea = document.getElementById("unified-app-source");
    const caret = currentSource.indexOf("{  }") + 2;
    textarea.selectionStart = caret;
    textarea.selectionEnd = caret;
    await act(async () => {
      Simulate.select(textarea);
    });
    // Flush readAgentContracts promises triggered by entering `{ | }`.
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    assert.equal(contractCalls.length, 2, "Should fetch /0/parameters and /0/request_content via existing agentOperationContracts");
    const listbox = document.querySelector('[role="listbox"][aria-label="Operation parameter completions"]');
    assert.ok(listbox, "Parameter completion popover must open inside fused.call second arg");
    const options = [...listbox.querySelectorAll('[role="option"]')];
    assert.deepEqual(
      options.map((el) => el.querySelector("span.font-mono").textContent),
      ["id", "account_holder_name", "default_for_currency"],
    );

    // Pressing Enter inserts the top required parameter (`id: ""`) cleanly.
    await act(async () => {
      Simulate.keyDown(textarea, { key: "Enter" });
    });
    assert.equal(currentSource, 'await fused.call("stripe:PostExternalAccountsId", { id: "" });');

    // Moving caret after a comma excludes `id` and offers remaining body parameters.
    currentSource = 'await fused.call("stripe:PostExternalAccountsId", { id: "ba_1",  });';
    await act(async () => { root.render(createElement(Host, { value: currentSource })); });
    const nextCaret = currentSource.indexOf(",  }") + 2;
    textarea.selectionStart = nextCaret;
    textarea.selectionEnd = nextCaret;
    await act(async () => { Simulate.select(textarea); });
    const remainingOptions = [...document.querySelectorAll('[role="listbox"] [role="option"]')];
    assert.deepEqual(
      remainingOptions.map((el) => el.querySelector("span.font-mono").textContent),
      ["account_holder_name", "default_for_currency"],
    );

    // Escape dismisses the popover and Ctrl+Space re-opens it cleanly.
    await act(async () => { Simulate.keyDown(textarea, { key: "Escape" }); });
    assert.equal(document.querySelector('[role="listbox"]'), null);
    await act(async () => { Simulate.keyDown(textarea, { key: " ", code: "Space", ctrlKey: true }); });
    assert.ok(document.querySelector('[role="listbox"][aria-label="Operation parameter completions"]'));
  } finally {
    await act(async () => root.unmount());
    dom.window.close();
    globalThis.window = prev.window;
    globalThis.document = prev.document;
    globalThis.Event = prev.Event;
    globalThis.IS_REACT_ACT_ENVIRONMENT = prev.act;
  }
});
