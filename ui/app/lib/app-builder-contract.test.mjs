import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { fileURLToPath } from "node:url";

import {
  APP_BUILDER_OPERATIONS,
  preferredAppBucket,
  unactivatedBuilderServices,
  appApplyInput,
  appConfigKey,
  appPlanInput,
  effectiveAppBuilderServiceURL,
} from "./app-builder-contract.ts";

const appBuilderPath = fileURLToPath(import.meta.resolve("../components/apps/AppServiceBuilder.tsx"));

function sourceSection(source, start, end) {
  const startIndex = source.indexOf(start);
  const endIndex = source.indexOf(end, startIndex + start.length);
  assert.notEqual(startIndex, -1, `missing section start: ${start}`);
  assert.notEqual(endIndex, -1, `missing section end: ${end}`);
  return source.slice(startIndex, endIndex);
}

test("uses exact owner-team and authorized selector GraphQL contracts", () => {
  assert.match(APP_BUILDER_OPERATIONS.owningTeams, /appOwningTeams\(search: \$search, limit: \$limit, offset: \$offset\)/);
  assert.match(APP_BUILDER_OPERATIONS.owningTeams, /items \{ id name slug \}/);
	assert.match(APP_BUILDER_OPERATIONS.selectors, /\$ownerTeamId: ID/);
  assert.match(APP_BUILDER_OPERATIONS.selectors, /\$resourceType: AppSelectorResourceType!/);
  assert.match(APP_BUILDER_OPERATIONS.selectors, /appBuildSelectors\(owner_team_id: \$ownerTeamId, resource_type: \$resourceType, search: \$search, limit: \$limit, offset: \$offset\)/);
  for (const field of ["resource_type", "resource_id", "display_name"]) {
    assert.match(APP_BUILDER_OPERATIONS.selectors, new RegExp(`\\b${field}\\b`));
  }
  assert.doesNotMatch(APP_BUILDER_OPERATIONS.selectors, /actor_allowed|team_allowed|missing/);
});

// Plan identity stays strictly scoped to the Unified App kind, name, and version.
test("derives plan identity without embedding ownership in declarative config", () => {
  const config = { name: "support", version: "1.2.0", owner_team_id: "must-not-be-read" };
  assert.equal(appConfigKey("unified-app", config), "unified_app:support:1.2.0");
});

// Strict fused/v1 plan envelopes place owner_team inside config, strip retired fields, and pin apply to plan_revision + source_hash.
test("places ownership in strict v1 plan config and pins apply to plan_revision and source_hash", () => {
  const config = {
    name: "Support",
    version: "1.2.0",
    description: "Support helper",
    source: 'export default app("support", { version: "1.2.0" }, () => ({}));',
    bucket: "retired-bucket",
    services: { stripe: { version: "v1" } },
    runtime_buckets: ["retired-bucket"],
    webhook_attachment: "retired-webhook",
    bundle_digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    owner_team_id: "must-not-be-read",
  };
  const planned = appPlanInput("unified-app", " support ", config);
  assert.deepEqual(planned, {
    config_key: "unified_app:support:1.2.0",
    config: {
      apiVersion: "fused/v1",
      kind: "unified_app",
      name: "Support",
      version: "1.2.0",
      description: "Support helper",
      source: 'export default app("support", { version: "1.2.0" }, () => ({}));',
      owner_team: "support",
    },
  });
  assert.equal("owner_team" in planned, false);
  assert.equal("source_hash" in planned, false);

  const applied = appApplyInput({
    plan_id: "plan-1",
    plan_revision: 3,
    config_key: "unified_app:support:1.2.0",
    source_hash: "sha256:abc",
  });
  assert.deepEqual(applied, { plan_id: "plan-1", plan_revision: 3, source_hash: "sha256:abc" });
  assert.equal("owner_team" in applied, false);
  assert.equal("skip_token" in applied, false);
  assert.throws(() => appApplyInput({ plan_id: "plan-1", plan_revision: 0, config_key: "unified_app:support:1.2.0", source_hash: "sha256:abc" }), /reviewed plan receipt/);

  assert.deepEqual(appPlanInput("unified-app", "", { name: "support", version: "1.2.0", source: 'export default app("support", { version: "1.2.0" }, () => ({}));' }), {
    config_key: "unified_app:support:1.2.0",
    config: {
      apiVersion: "fused/v1",
      kind: "unified_app",
      name: "support",
      version: "1.2.0",
      source: 'export default app("support", { version: "1.2.0" }, () => ({}));',
    },
  });
  // Non-ASCII names omit optional config_key so Engine's Go Unicode case folding stays authoritative.
  const unicodePlanned = appPlanInput("unified-app", "", { name: "Straße", version: "1.0.0", source: 'export default app("support", { version: "1.2.0" }, () => ({}));' });
  assert.equal("config_key" in unicodePlanned, false);
});

test("resolves the executable URL from an imported service contract", () => {
  assert.equal(effectiveAppBuilderServiceURL({ base_url: " https://api.example.test/v2 " }), "https://api.example.test/v2");
  assert.equal(effectiveAppBuilderServiceURL({
    base_url: "",
    servers: [
      { url: "https://sandbox.example.test" },
      { url: "https://api.example.test", is_default: true },
    ],
  }), "https://api.example.test");
  assert.equal(effectiveAppBuilderServiceURL({ base_url: null, servers: [] }), "");
});

// Source boundaries use declarations so presentation comments do not affect contract coverage.
test("hydrates the effective URL for catalog, expansion, and version changes", async () => {
  const source = await readFile(appBuilderPath, "utf8");
  const sections = [
    sourceSection(source, "async function loadRegistryServicesByIDs", "function emptyServiceCopy"),
    sourceSection(source, "async function loadBuilderVersionContract", "async function loadRegistryServicesByIDs"),
    sourceSection(source, "const webhookRes = await api.graphql", "const bootstrap = builderBootstrapRows"),
  ];

  for (const section of sections) {
    assert.match(section, /\bbase_url\b/);
    assert.match(section, /servers\s*\{\s*url\b/);
  }
  assert.match(source, /effectiveAppBuilderServiceURL\(\{\s*base_url,\s*servers\s*\}\)/);
});

// Missing authority, pending membership, and existing app sources must not expose speculative activation controls.
test("activation controls require authenticated service access and authoritative membership", () => {
  const enabled = new Set(["present"]);
  assert.deepEqual(unactivatedBuilderServices(false, true, true, true, ["present", "missing"], enabled), ["missing"]);
  for (const flags of [[true, true, true, true], [false, false, true, true], [false, true, false, true], [false, true, true, false]]) {
    assert.deepEqual(unactivatedBuilderServices(...flags, ["missing"], enabled), []);
  }
});

// Credential defaults must come only from usable selectors and preserve deliberate choices.
test("prefers the authorized default bucket without overriding user choices", () => {
  const defaultBucket = { resource_type: "BUCKET", resource_id: "default-id", display_name: "Renamed default", is_default: true };
  const other = { resource_type: "BUCKET", resource_id: "other-id", display_name: "default", is_default: false };
  assert.equal(preferredAppBucket([other, defaultBucket]), "default-id");
  assert.equal(preferredAppBucket([other, defaultBucket], "other-id"), "other-id");
  assert.equal(preferredAppBucket([other], "revoked-id"), "other-id");
  assert.equal(preferredAppBucket([other, { ...other, resource_id: "third-id" }]), "");
  assert.equal(preferredAppBucket([]), "");
});

// App builder catalogue paginates 10 services per page across unfiltered and searched lists without leaking off-page selections.
test("paginates Create a Fused App services at 10 per page across navigation and search", async () => {
  const source = await readFile(appBuilderPath, "utf8");
  assert.match(source, /const BUILDER_SERVICES_PAGE_SIZE = 10;/);
  assert.match(source, /const limit = BUILDER_SERVICES_PAGE_SIZE;/);
  assert.match(source, /if \(props\.loading \|\| props\.totalPages <= 1\) return null;/);
  assert.doesNotMatch(source, /if \(props\.loading \|\| props\.query \|\| props\.totalPages <= 1\)/);
  assert.doesNotMatch(source, /if \(page > 1\)/);
  assert.match(source, /const \[pageServiceIds, setPageServiceIds\] = useState<string\[\]>\(\[\]\);/);
  assert.match(source, /const rows = browsing \? pageRows : selected;/);
  assert.match(source, /Done selecting \(\$\{props\.selectedCount\}\)/);
});
