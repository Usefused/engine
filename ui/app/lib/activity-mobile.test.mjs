import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { URL } from "node:url";

// source reads a UI module relative to this test without depending on the
// process working directory used by the test runner.
function source(relativePath) {
  return readFileSync(new URL(relativePath, import.meta.url), "utf8");
}

// assertResponsivePair verifies that a narrow card list and wider table are
// both present so mobile support cannot silently regress to page scrolling.
function assertResponsivePair(contents, label) {
  assert.match(contents, /md:hidden/, `${label} must expose a mobile layout`);
  assert.match(contents, /hidden overflow-x-auto md:block/, `${label} must retain a desktop table`);
}

// Responsive invariants survive utility-class reordering and additional desktop alignment.
test("app Activity uses cards on mobile and tables on wider screens", () => {
  const requests = source("../components/activity/AppRequestsPanel.tsx");
  const overview = source("../components/activity/AppActivityOverview.tsx");

  assertResponsivePair(requests, "App receipts");
  assertResponsivePair(overview, "App service usage");
  const filters = requests.match(/className="([^"]*grid w-full grid-cols-1[^"]*)"/);
  assert.ok(filters, "Receipt filters must stack within the mobile card width");
  const classes = new Set(filters[1].split(/\s+/));
  // Every responsive utility is required, regardless of its order in the class list.
  for (const utility of ["grid", "w-full", "grid-cols-1", "gap-2", "sm:flex", "sm:w-auto"]) {
    assert.ok(classes.has(utility), `Receipt filters must retain ${utility}`);
  }
  assert.match(requests, /break-all font-mono text-\[11px\]/, "Provider paths must wrap inside mobile receipts");
});

// Nested activity tabs keep horizontal overflow bounded inside the shared app detail shell.
test("Activity tabs scroll locally without widening their page", () => {
  const tabs = source("../components/activity/NestedActivityTabs.tsx");
  const detailBody = source("../components/apps/AppDetailBody.tsx");

  assert.match(tabs, /max-w-full overflow-x-auto overscroll-x-contain/, "Nested tabs must own their horizontal overflow");
  assert.match(tabs, /\[scrollbar-width:none\]/, "Touch tabs must avoid a persistent mobile scrollbar");
  assert.match(detailBody, /min-w-0 max-w-full space-y-5 overflow-x-hidden/, "App Activity must contain child overflow at the page boundary");
});
