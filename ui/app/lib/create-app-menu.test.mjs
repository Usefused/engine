import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { fileURLToPath } from "node:url";

const menuPath = fileURLToPath(import.meta.resolve("../components/apps/CreateAppMenu.tsx"));
const cataloguePath = fileURLToPath(import.meta.resolve("../routes/integrations.sdks._index.tsx"));

// The menu contract exposes the Fused v1 Unified App creation destination without legacy SDK or per-app MCP routes.
test("offers the Unified App creation option from one accessible create menu", async () => {
  const menu = await readFile(menuPath, "utf8");

  assert.match(menu, /aria-haspopup="menu"/);
  assert.match(menu, /role="menu"/);
  assert.match(menu, /service \? "Use in App" : "Create App"/);
  assert.doesNotMatch(menu, />\s*Create app\s*</);
  assert.match(menu, /mode: "unified_app"/);
  assert.match(menu, /\/integrations\/unified-apps\/new/);
  assert.doesNotMatch(menu, /\/integrations\/builder\?tab=/);
});

// Empty and populated catalogues must expose the same creation choices and query app families server-side.
test("reuses the create menu in populated and empty app catalogue states", async () => {
  const catalogue = await readFile(cataloguePath, "utf8");
  const occurrences = catalogue.match(/<CreateAppMenu/g) ?? [];

  assert.equal(occurrences.length, 2);
  assert.doesNotMatch(catalogue, /<Link\s+to="\/integrations\/builder"/);
  // The Engine filters before pagination so the reported total matches visible App families.
  assert.match(catalogue, /appFamilies\(kind: \$kind, search: \$search, archived: \$archived, limit: \$limit, offset: \$offset\)/);
  assert.match(catalogue, /const CAPABILITY_APP_KIND = "unified_app"/);
});
