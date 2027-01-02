import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { URL } from "node:url";

// Reads colocated UI source so lifecycle placement remains covered without a browser-only assertion.
function source(relativePath) {
  return readFileSync(new URL(relativePath, import.meta.url), "utf8");
}

const history = source("../components/apps/AppVersionHistory.tsx");
const unifiedDetails = source("../routes/integrations.unified-apps.$id.tsx");

// Unified App version controls require exact family management and use the shared deactivation route.
test("Unified App details expose Changes and delete one immutable family version", () => {
  assert.match(unifiedDetails, /api\.sdks\.deactivate\(version\.id\)/);
  assert.match(unifiedDetails, /hasResourcePermission\(access, "app\.unified_app\.manage", "APP", app\.app_family_id\)/);
  assert.match(unifiedDetails, /<AppVersionSelect/);
  assert.match(unifiedDetails, /canDelete=\{canManage\}/);
});

// Version history never renders destructive controls without an explicit manage grant.
test("version history hides destructive controls without family management", () => {
  assert.match(history, /\{canDelete \? \(/);
  assert.match(history, /disabled=\{Boolean\(deletingVersionId\)\}/);
  assert.match(history, /aria-label=\{`Delete version \$\{version\.version\}`\}/);
  assert.match(history, /version\.id === currentId/);
});
