import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import test from "node:test";
import ts from "typescript";
import { apiErrorMessage, normalizeAPIErrorPayload } from "./authorization-error.ts";

const require = createRequire(import.meta.url);

// loadRequireNewServiceImportPlan transpiles the route file with minimal stubs
// so tests execute the production guard without mounting React or Remix.
function loadRequireNewServiceImportPlan() {
  const source = readFileSync(new URL("../routes/integrations._index.tsx", import.meta.url), "utf8");
  const output = ts.transpileModule(source, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX },
  }).outputText;
  const module = { exports: {} };
  // Provide inert module stubs because this helper test never renders the route component.
  const stubs = new Proxy({}, { get: () => () => null });
  new Function("require", "module", "exports", output)(
    // Resolve local aliases and React dependencies to stubs while leaving Node modules alone.
    (name) => (name.startsWith("~/") || name === "react" || name === "@remix-run/react" || name === "lucide-react" ? stubs : require(name)),
    module,
    module.exports,
  );
  return module.exports.requireNewServiceImportPlan;
}

test("Define a service drawer sends create_only on both planImport and startDiscovery", () => {
  const source = readFileSync(new URL("../routes/integrations._index.tsx", import.meta.url), "utf8");
  const specSection = source.slice(source.indexOf("async function handleSpecificationImport"), source.indexOf("function handleChangeImportSource"));
  const docsSection = source.slice(source.indexOf("async function handleDocsImport"), source.indexOf("async function handleAddWorkspace"));
  assert.match(specSection, /\bcreate_only:\s*true\b/);
  assert.match(specSection, /\brequireNewServiceImportPlan\(plan\)/);
  assert.match(docsSection, /\bcreate_only:\s*true\b/);
});

test("requireNewServiceImportPlan accepts only new service creation plans", () => {
  const requireNewServiceImportPlan = loadRequireNewServiceImportPlan();
  const created = { is_new_service: true, action: "create_service", plan_id: "p1", review_hash: "h1", source_hash: "s1", name: "Widgets", target_version: "1.0", diff: { added: 1, changed: 0, removed: 0 } };
  assert.equal(requireNewServiceImportPlan(created), created);
  // Reject implicit update or new-version plans returned by older Registries.
  for (const plan of [
    { ...created, is_new_service: false, action: "update_version" },
    { ...created, is_new_service: false, action: "create_version" },
    { ...created, is_new_service: true, action: "update_version" },
  ]) {
    assert.throws(() => requireNewServiceImportPlan(plan), /slug already exists/i);
  }
});

test("existing service update flows never set create_only", () => {
  const updateFiles = [
    "../components/integration-details/ServiceEndpointImport.tsx",
    "../components/agents/ServiceAgentTab.tsx",
    "../components/mcp/McpCatalogTab.tsx",
    "../components/webhooks/useWebhookEditor.ts",
    "../routes/integrations.$id.tsx",
  ];
  // Every existing-service update flow must continue planning updates without create_only.
  for (const relPath of updateFiles) {
    const source = readFileSync(new URL(relPath, import.meta.url), "utf8");
    assert.doesNotMatch(source, /\bcreate_only\b/, `${relPath} must not send create_only`);
  }
});

test("import_service_already_exists conflict formats message and remediation", () => {
  const payload = normalizeAPIErrorPayload({
    error: {
      code: "import_service_already_exists",
      message: "A service with this slug already exists in your account.",
      category: "validation",
      retryable: false,
      remediation: "Choose a different slug, or open the existing service to update it.",
    },
  });
  assert.equal(payload.code, "import_service_already_exists");
  const message = apiErrorMessage(409, payload);
  assert.equal(
    message,
    "A service with this slug already exists in your account. Choose a different slug, or open the existing service to update it.",
  );
});
