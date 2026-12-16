import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync, existsSync } from "node:fs";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";
import ts from "typescript";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { Simulate } from "react-dom/test-utils";
import { JSDOM } from "jsdom";
import * as permissions from "./current-actor-permissions.ts";
import * as pages from "./bounded-pages.ts";
import * as creation from "./secret-creation.ts";
import * as deployment from "./agent-deployment.ts";
import * as options from "./bucket-secret-options.ts";
import * as select from "../components/forms/Select.ts";
import * as labels from "../components/forms/FieldLabel.ts";

const require = createRequire(import.meta.url);
const appRoot = new URL("../", import.meta.url);
const card = {
  name: "Billing",
  supportedInterfaces: [
    {
      url: "http://127.0.0.1:8911/a2a",
      protocolBinding: "HTTP+JSON",
      protocolVersion: "1.0",
    },
  ],
  securitySchemes: { origin: { httpAuthSecurityScheme: { scheme: "bearer" } } },
  securityRequirements: [{ schemes: { origin: { list: [] } } }],
};

/** Compile production components and hooks while mocking only the authorized data transport and unrelated overlays. */
function components(dependencies) {
  const cache = new Map();
  /** Resolve each relative or app alias import against the same source tree as Vite. */
  function load(url) {
    const path = ["", ".tsx", ".ts"]
      .map(
        /** Component imports omit their source extensions. */ (extension) =>
          fileURLToPath(url) + extension
      )
      .find(existsSync);
    assert.ok(path, String(url));
    // Shared dependencies retain one module instance across the component tree.
    if (cache.has(path)) return cache.get(path);
    const exports = {};
    cache.set(path, exports);
    const compiled = ts.transpileModule(readFileSync(path, "utf8"), {
      compilerOptions: {
        module: ts.ModuleKind.CommonJS,
        target: ts.ScriptTarget.ES2022,
        jsx: ts.JsxEmit.ReactJSX,
      },
    }).outputText;
    /** Keep React and controls real while replacing network and unrelated assistance context. */
    function resolve(name) {
      // Explicit transport mocks are the only source of buckets and secret metadata in these tests.
      if (dependencies[name]) return dependencies[name];
      // Application aliases resolve from the UI app directory.
      if (name.startsWith("~/")) return load(new URL(name.slice(2), appRoot));
      // Relative component imports share the same loader cache.
      if (name.startsWith(".")) return load(new URL(name, `file://${path}`));
      return require(name);
    }
    new Function("require", "exports", compiled)(resolve, exports);
    return exports;
  }
  return load(new URL("components/agents/AgentDeploymentFields.tsx", appRoot));
}

// The actual form, picker hooks, bucket modal, and secret dialog must compose without exposing values or submitting registration.
test("deployment uses card endpoints, selects stored secrets, and creates buckets and secrets in place", async () => {
  const dom = new JSDOM('<div id="root"></div>', { url: "http://localhost" });
  const previous = {
    window: globalThis.window,
    document: globalThis.document,
    act: globalThis.IS_REACT_ACT_ENVIRONMENT,
  };
  globalThis.window = dom.window;
  globalThis.document = dom.window.document;
  globalThis.IS_REACT_ACT_ENVIRONMENT = true;
  // React's legacy input-event fallback expects these methods when imported before a browser exists.
  dom.window.HTMLElement.prototype.attachEvent =
    /** JSDOM inputs dispatch their real synthetic change events in this harness. */ () => {};
  dom.window.HTMLElement.prototype.detachEvent =
    /** Cleanup mirrors the legacy listener shim without retaining handlers. */ () => {};
  const root = createRoot(document.getElementById("root"));
  const access = {
    workspace_id: "workspace",
    grants: [
      "bucket.use",
      "bucket.manage",
      "credentials.metadata.read",
      "credentials.manage",
    ].map(
      /** Grant only the finite permissions exercised by this registration fixture. */ (
        permission
      ) => ({
        permission,
        resource_type: "WORKSPACE",
        resource_id: "workspace",
      })
    ),
  };
  const buckets = [
    { id: "one", name: "billing" },
    { id: "two", name: "support" },
  ];
  const metadata = {
    one: [{ key_name: "secret:BILLING_TOKEN", service_id: "" }],
    two: [{ key_name: "secret:SUPPORT_TOKEN", service_id: "" }],
  };
  const writes = [];
  let releaseOldRead;
  let delayOne = true;
  const api = {
    /** Respond with metadata only, retaining one delayed response to test bucket-switch races. */
    async mcpGraphql(query, variables) {
      assert.doesNotMatch(query, /\bvalue\b|encrypted|reveal/i);
      // The first bucket read deliberately finishes after another bucket has been selected.
      if (variables.bucketId === "one" && delayOne) {
        delayOne = false;
        return new Promise(
          /** Resolve the old response only after the next bucket's metadata is visible. */ (
            resolve
          ) => {
            releaseOldRead = resolve;
          }
        );
      }
      const items = metadata[variables.bucketId] ?? [];
      return { secretMetaPage: { items, total: items.length } };
    },
    workspace: {
      /** Create one named fixture bucket through the real modal's save path. */
      async createBucket(name) {
        const bucket = { id: "created", name };
        buckets.push(bucket);
        metadata.created = [];
        writes.push(["bucket", name]);
        return bucket;
      },
      /** Store only the explicit dialog payload, then expose its name through metadata. */
      async upsertBucketSecret(input) {
        writes.push(["secret", input]);
        metadata[input.bucketId].push({
          key_name: `secret:${input.keyName}`,
          service_id: "",
        });
      },
    },
  };
  const deps = {
    "~/lib/api": { api },
    "~/lib/current-actor-access": {
      ...permissions,
      loadCurrentActorAccess:
        /** Refresh the same explicit grants after in-place creation. */ async () =>
          access,
    },
    "~/components/access/CurrentActorAccess": {
      useCurrentActorAccess:
        /** The shared creation button reads this same authorized actor. */ () => ({
          access,
        }),
    },
    "~/lib/buckets": {
      readBuckets:
        /** Return fresh catalogue arrays so newly created buckets become selectable. */ async () => ({
          bucketSummaries: [...buckets],
          total: buckets.length,
        }),
    },
    "~/lib/bounded-pages": pages,
    "~/lib/secret-creation": creation,
    "~/lib/agent-deployment": deployment,
    "~/lib/bucket-secret-options": options,
    "~/components/forms/Select": select,
    "~/components/forms/FieldLabel": labels,
    "~/components/agent/FusedAgentContext": {
      useFusedAgent:
        /** Keep unrelated assistance closed while exercising the production dialogs. */ () =>
          null,
    },
    "~/lib/workspace-dialog-host": {
      workspaceDialogHost:
        /** Portal dialogs must remain outside the registration form. */ () =>
          document.body,
    },
    "~/components/forms/AnchoredPopover": {
      AnchoredPopover:
        /** This fixture uses the real centered modal, not its optional anchored presentation. */ () =>
          null,
      focusPopoverAnchor: /** No anchor is supplied in this flow. */ () => {},
    },
  };
  const { AgentDeploymentFields } = components(deps);
  /** Dispatch a native field change and flush its asynchronous metadata effects. */
  async function change(selector, value) {
    await act(async () => {
      /* Exercise the production controlled change handler. */ Simulate.change(
        document.querySelector(selector),
        { target: { value } }
      );
    });
  }
  /** Choose an explicit UI action without submitting the outer registration form. */
  async function click(text) {
    const button = [...document.querySelectorAll("button")].find(
      /** Visible action names identify the same controls users select. */ (
        item
      ) => item.textContent.trim() === text
    );
    assert.ok(button, text);
    await act(async () => {
      /* Flush modal state changes after a deliberate click. */ Simulate.click(
        button
      );
    });
  }
  try {
    await act(async () => {
      /* Render the complete deployment section with its card-driven authentication requirement. */ root.render(
        createElement(
          "form",
          { id: "registration" },
          createElement(AgentDeploymentFields, {
            draft: { source: JSON.stringify(card), format: "json" },
            disabled: false,
          })
        )
      );
    });
    const form = document.getElementById("registration");
    assert.equal(
      new dom.window.FormData(form).get("endpoint"),
      "http://127.0.0.1:8911/a2a"
    );
    assert.equal(form.querySelector('input[type="url"]'), null);
    assert.equal(form.querySelector('[name="accept"]'), null);
    // A protected card can be saved before setup, with visible guidance about runtime availability.
    assert.equal(form.querySelector('select[id$="-bucket"]').required, false);
    assert.match(form.textContent, /You can register now/);
    assert.equal(form.checkValidity(), true);
    await change('select[id$="-bucket"]', "one");
    await change('select[id$="-bucket"]', "two");
    await act(async () => {
      /* A late result from the old bucket must not overwrite the current secret list. */ releaseOldRead(
        { secretMetaPage: { items: metadata.one, total: 1 } }
      );
    });
    assert.doesNotMatch(
      form.querySelector('select[id$="-secret"]').textContent,
      /BILLING_TOKEN/
    );
    await change('select[id$="-secret"]', "${bucket.secrets.SUPPORT_TOKEN}");
    assert.equal(new dom.window.FormData(form).get("bucket"), "two");
    assert.equal(
      new dom.window.FormData(form).get("secret"),
      "${bucket.secrets.SUPPORT_TOKEN}"
    );
    await click("Create bucket");
    await change('[role="dialog"] input', "agent-runtime");
    await act(async () => {
      /* Submit only the shared bucket dialog, preserving the outer card draft. */ Simulate.submit(
        document.querySelector('form[role="dialog"]')
      );
    });
    assert.equal(new dom.window.FormData(form).get("bucket"), "created");
    assert.equal(new dom.window.FormData(form).get("secret"), "");
    await click("Create secret");
    await change(
      '[role="dialog"] input[placeholder="stripe_signing_key"]',
      "ORIGIN_TOKEN"
    );
    await change(
      '[role="dialog"] input[type="password"]',
      "private-test-value"
    );
    await act(async () => {
      /* The production dialog writes once and returns only its reference and bucket identity. */ Simulate.submit(
        document.querySelector('form[role="dialog"]')
      );
    });
    assert.equal(document.querySelector('[role="dialog"]'), null);
    assert.equal(
      new dom.window.FormData(form).get("secret"),
      "${bucket.agent-runtime.secret.ORIGIN_TOKEN}"
    );
    assert.doesNotMatch(form.textContent, /private-test-value/);
    assert.equal(writes.length, 2);
    assert.equal(writes[1][1].bucketId, "created");
    assert.equal(
      form.querySelector('select[id$="-secret"]').selectedOptions[0]
        .textContent,
      "ORIGIN_TOKEN"
    );
    const saved = {
      upstream: {
        url: "http://127.0.0.1:8911/a2a",
        bucket_id: "created",
        secret_ref: "${bucket.agent-runtime.secret.ORIGIN_TOKEN}",
      },
      owner: "owner",
    };
    /** Reopen an existing registration while keeping the same draft state across later card revisions. */
    async function renderSaved(url) {
      const next = {
        ...card,
        supportedInterfaces: [{ ...card.supportedInterfaces[0], url }],
      };
      await act(async () => {
        /* Retain one editing session so connection changes reset only its acknowledgement. */ root.render(
          createElement(
            "form",
            { id: "registration" },
            createElement(AgentDeploymentFields, {
              key: "saved",
              draft: { source: JSON.stringify(next), format: "json" },
              value: saved,
              disabled: false,
            })
          )
        );
      });
    }
    await renderSaved(saved.upstream.url);
    assert.equal(form.querySelector('[name="accept"]'), null);
    await renderSaved("https://billing.example/a2a");
    assert.equal(form.querySelector('[name="accept"]').required, true);
    await act(async () => {
      /* Review one exact changed destination. */ form
        .querySelector('[name="accept"]')
        .click();
    });
    assert.equal(form.querySelector('[name="accept"]').checked, true);
    await renderSaved("https://billing-next.example/a2a");
    assert.equal(form.querySelector('[name="accept"]').checked, false);

    const anonymous = { ...card, securityRequirements: [] };
    await act(async () => {
      /* Server-side nil UUIDs must reopen as anonymous connections, without a phantom credential selection. */ root.render(
        createElement(
          "form",
          { id: "registration" },
          createElement(AgentDeploymentFields, {
            key: "anonymous",
            draft: { source: JSON.stringify(anonymous), format: "json" },
            value: {
              ...saved,
              upstream: {
                url: card.supportedInterfaces[0].url,
                bucket_id: "00000000-0000-0000-0000-000000000000",
              },
            },
            disabled: false,
          })
        )
      );
    });
    assert.equal(form.querySelector('[name="bucket"]').value, "");
    assert.equal(form.querySelector('[name="secret"]').value, "");
    assert.equal(form.querySelector('[name="accept"]'), null);
  } finally {
    await act(async () => {
      /* Retire all pending hooks before restoring host globals. */ root.unmount();
    });
    dom.window.close();
    globalThis.window = previous.window;
    globalThis.document = previous.document;
    globalThis.IS_REACT_ACT_ENVIRONMENT = previous.act;
  }
});
