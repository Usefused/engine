import assert from "node:assert/strict";
import test from "node:test";
import {
  readUnifiedAppSourceConfig,
  renderStarterFusedAppSource,
  unifiedAppSourceView,
} from "./unified-app-source-config.ts";
import { unifiedMetadata } from "./unified-app-contract.ts";

const starterBody = renderStarterFusedAppSource("billing-ops", "1.0.2");

/** Starter template renders valid Fused v1 app() + useFunction() TypeScript with optional ownerTeam. */
test("renderStarterFusedAppSource emits valid Fused v1 starter TypeScript", () => {
  const defaultStarter = renderStarterFusedAppSource();
  assert.match(defaultStarter, /import \* as z from "zod\/mini";/);
  assert.match(defaultStarter, /import \{ app, useFunction \} from "@fused\/unified-app";/);
  assert.match(defaultStarter, /export default app\("my-app", \{ version: "1\.0\.0" \}, \(\) => \{/);
  assert.match(defaultStarter, /const run = useFunction\(\{/);
  // Starter must bind `{ fused: _fused }` without `void fused;` so Engine's AST compiler accepts it out of the box.
  assert.match(defaultStarter, /async execute\(_input, \{ fused: _fused \}\) \{/);
  assert.doesNotMatch(defaultStarter, /\bvoid\s+fused\b/);
  assert.deepEqual(readUnifiedAppSourceConfig(defaultStarter), { name: "my-app", version: "1.0.0" });

  const teamStarter = renderStarterFusedAppSource("billing-ops", "2.1.0", "payments");
  assert.match(teamStarter, /export default app\("billing-ops", \{ version: "2\.1\.0", ownerTeam: "payments" \}, \(\) => \{/);
  assert.deepEqual(readUnifiedAppSourceConfig(teamStarter), {
    name: "billing-ops",
    version: "2.1.0",
    ownerTeam: "payments",
  });
});

/** Form edits update name, version, and optional ownerTeam in app(...) while leaving body, strings, and comments intact. */
test("form changes update only the Fused v1 app(...) header without altering body or comments", () => {
  const original = [
    "// Top header comment",
    'import * as z from "zod/mini";',
    'import { app, useFunction } from "@fused/unified-app";',
    "",
    'export default app("billing-ops", { version: "1.0.0" }, () => {',
    "  // Keep body indentation and strings untouched",
    "  const run = useFunction({",
    '    description: "Run billing { keep me }.",',
    "    input: z.object({}),",
    "    output: z.object({ ok: z.boolean() }),",
    '    idempotency: "off",',
    "    async execute(_input, { fused: _fused }) {",
    '      const re = /"/;',
    "      void re;",
    "      return { ok: true };",
    "    },",
    "  });",
    "  return { run };",
    "});",
  ].join("\n");

  const updated = unifiedAppSourceView(original, { name: "billing-v2", version: "1.2.0", ownerTeam: "payments" });
  assert.equal(updated.error, "");
  assert.deepEqual(readUnifiedAppSourceConfig(updated.source), {
    name: "billing-v2",
    version: "1.2.0",
    ownerTeam: "payments",
  });
  assert.ok(updated.source.startsWith("// Top header comment\n"));
  assert.match(updated.source, /description: "Run billing \{ keep me \}\."/);
  assert.match(updated.source, /const re = \/"\/;/);

  // Removing ownerTeam drops the optional property cleanly while preserving the body.
  const withoutOwner = unifiedAppSourceView(updated.source, { name: "billing-v2", version: "1.2.1", ownerTeam: "" });
  assert.equal(withoutOwner.error, "");
  assert.deepEqual(readUnifiedAppSourceConfig(withoutOwner.source), { name: "billing-v2", version: "1.2.1" });
  assert.doesNotMatch(withoutOwner.source, /ownerTeam/);
});

/** Commented or quoted examples cannot hijack header discovery or trigger retired-API false positives. */
test("header parsing ignores comments, template examples, and body-only unclosed strings", () => {
  const examples = [
    '/* export default buildUnifiedApp({ config: {} }); */',
    '// export default app("wrong", { version: "0.0.1" }, () => ({}));',
    'const sample = `export const fusedConfig = {};`;',
    "",
  ].join("\n");
  const source = `${examples}export default app(\n  /* name */ 'billing-ops',\n  { /* keep */ version: '1.0.2', ownerTeam: 'payments' },\n  () => {\n    // mid-edit call string without closing quote yet:\n    const x = fused.call("stripe:\n    return {};\n  },\n);`;

  assert.deepEqual(readUnifiedAppSourceConfig(source), {
    name: "billing-ops",
    version: "1.0.2",
    ownerTeam: "payments",
  });
  // Equivalent metadata preserves exact single quotes, comments, and multiline formatting untouched.
  assert.deepEqual(
    unifiedAppSourceView(source, { name: "billing-ops", version: "1.0.2", ownerTeam: "payments" }),
    { source, error: "" },
  );
  // Updating only version preserves inline comments inside the options object.
  const bumped = unifiedAppSourceView(source, { name: "billing-ops", version: "1.0.3", ownerTeam: "payments" });
  assert.equal(bumped.error, "");
  assert.match(bumped.source, /\/\* keep \*\//);
  assert.equal(readUnifiedAppSourceConfig(bumped.source).version, "1.0.3");
});

/** Retired buildUnifiedApp and export const fusedConfig declarations fail closed with v1 migration guidance. */
test("retired buildUnifiedApp and fusedConfig fail closed with v1 migration instructions", () => {
  const legacyCases = [
    'export default buildUnifiedApp({ config: { name: "billing", version: "1.0.0" } });',
    `export const fusedConfig = { name: "billing" };\n${starterBody}`,
    'export const fusedConfig = {};\nexport default buildUnifiedApp({});',
  ];
  for (const source of legacyCases) {
    assert.throws(
      () => readUnifiedAppSourceConfig(source),
      /Use export default app\("<name>", \{ version: "1\.0\.0" \}, \(\) => \{ \.\.\. \}\) from "@fused\/unified-app"\./,
    );
    const result = unifiedAppSourceView(source, { name: "billing", version: "1.0.0" });
    assert.equal(result.source, source);
    assert.match(result.error, /no longer supported/);
    assert.match(result.error, /Use export default app\("<name>"/);
  }
});

/** Malformed, dynamic, or disallowed app() options fail closed without overwriting the buffer. */
test("malformed and disallowed app() headers block synchronization", () => {
  const invalidSources = [
    'export default app(dynamicName, { version: "1.0.0" }, () => ({}));',
    'export default app("billing", { version: getVersion() }, () => ({}));',
    'export default app("billing", { version: "1.0.0", bucket: "default" }, () => ({}));',
    'export default app("billing", { version: "1.0.0", description: "nope" }, () => ({}));',
    'export default app("billing", { version: "1.0.0", ownerTeam: "" }, () => ({}));',
    'export default app("billing", { version: "1.0.0", version: "2.0.0" }, () => ({}));',
    'export default app("billing", { version: "1.0.0", ...extra }, () => ({}));',
    'export default app("billing", { version: ',
    'export default app("a", { version: "1.0.0" }, () => ({}));\nexport default app("b", { version: "1.0.0" }, () => ({}));',
  ];
  for (const source of invalidSources) {
    const result = unifiedAppSourceView(source, { name: "billing", version: "1.0.0" });
    assert.equal(result.source, source);
    assert.match(result.error, /Config could not be synchronized/);
  }
  assert.deepEqual(unifiedAppSourceView("", { name: "billing", version: "1.0.0" }), { source: "", error: "" });
});

/** Form metadata projection emits strictly Fused v1 header keys without retired bucket or service fields. */
test("unifiedMetadata projects strictly name, version, and optional ownerTeam", () => {
  const draft = {
    name: "billing-ops",
    description: "Billing app",
    source: starterBody,
    services: { Stripe: { service_id: "stripe", service_version_id: "stripe-v1", version: "v1", operations: ["getCustomer"] } },
  };
  assert.deepEqual(unifiedMetadata(draft, " billing-ops ", " 1.0.2 ", " payments "), {
    name: "billing-ops",
    version: "1.0.2",
    ownerTeam: "payments",
  });
  assert.deepEqual(unifiedMetadata(draft, "billing-ops", "1.0.2"), {
    name: "billing-ops",
    version: "1.0.2",
  });
});
