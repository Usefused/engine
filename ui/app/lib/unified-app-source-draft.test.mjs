import assert from "node:assert/strict";
import test from "node:test";
import { unifiedAppDraftFromSource } from "./unified-app-source-draft.ts";

const pin = { service_id: "crm", service_version_id: "crm-v1", version: "v1", operations: ["getCustomer"] };
const draft = { name: "customer-ops", description: "Existing description", source: "before", services: { crm: pin } };

/** Source edits hydrate v1 name, version, and optional ownerTeam while preserving description and picker selections. */
test("source edits hydrate Fused v1 identity without expecting retired bucket or services fields", () => {
  const result = unifiedAppDraftFromSource(
    draft,
    'export default app("customer-ops", { version: "1.0.2", ownerTeam: "growth" }, () => ({}));',
    { name: "customer-ops", version: "1.0.2", ownerTeam: "growth" },
  );
  assert.equal(result.name, "customer-ops");
  assert.equal(result.version, "1.0.2");
  assert.equal(result.ownerTeam, "growth");
  assert.equal(result.draft.ownerTeam, "growth");
  assert.equal(result.draft.description, "Existing description");
  assert.deepEqual(result.draft.services, { crm: pin });
  assert.equal(draft.source, "before");

  // Omitting ownerTeam clears prior team ownership cleanly.
  const cleared = unifiedAppDraftFromSource(result.draft, "updated source", { name: "customer-ops", version: "1.0.3" });
  assert.equal(cleared.ownerTeam, "");
  assert.equal(cleared.draft.ownerTeam, undefined);
  assert.equal(cleared.version, "1.0.3");
});

/** Locked family identity and retired v0 keys fail closed without mutating the current valid draft. */
test("invalid or retired metadata leaves the valid draft untouched", () => {
  const invalidCases = [
    { name: "renamed-app", version: "1.0.1", ownerTeam: "growth" },
    { name: "customer-ops", version: "1.0.1", ownerTeam: "other-team" },
    { name: "customer-ops", version: "1.0.1", ownerTeam: "" },
    { name: "customer-ops", version: "1.0.1", bucket: "default" },
    { name: "customer-ops", version: "1.0.1", services: { crm: { version: "v1" } } },
    { name: "customer-ops", version: "1.0.1", source: "recursive" },
    { name: "customer-ops", version: "1.0.1", kind: "sdk" },
  ];
  for (const metadata of invalidCases) {
    assert.throws(() =>
      unifiedAppDraftFromSource(draft, "invalid source", metadata, { name: "customer-ops", ownerTeam: "growth" }),
    );
  }
  assert.equal(draft.name, "customer-ops");
  assert.equal(draft.source, "before");
});
