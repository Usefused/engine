import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { appActivityIssue } from "./app-activity-error.ts";

const unifiedAppRoutePath = fileURLToPath(import.meta.resolve("../routes/integrations.unified-apps.$id.tsx"));
const serviceActivityPath = fileURLToPath(import.meta.resolve("../components/AnalyticsTab.tsx"));
const nestedTabsPath = fileURLToPath(import.meta.resolve("../components/activity/NestedActivityTabs.tsx"));
const appDetailBodyPath = fileURLToPath(import.meta.resolve("../components/apps/AppDetailBody.tsx"));
const appIndexPath = fileURLToPath(import.meta.resolve("../routes/integrations.sdks._index.tsx"));
const runtimeStatusPath = fileURLToPath(import.meta.resolve("../components/apps/AppRuntimeStatus.tsx"));
const apiPath = fileURLToPath(import.meta.resolve("./api.ts"));
const appBuilderPath = fileURLToPath(import.meta.resolve("../components/apps/AppServiceBuilder.tsx"));
const appOverviewPath = fileURLToPath(import.meta.resolve("../components/activity/AppActivityOverview.tsx"));
const appRequestsPath = fileURLToPath(import.meta.resolve("../components/activity/AppRequestsPanel.tsx"));

// Missing local apps use workspace language while preserving the neutral availability state.
test("translates a missing local app without exposing an internal store error", () => {
  assert.deepEqual(appActivityIssue(new Error("app not found"), "sdk"), {
    message: "This app is not active in this Fused workspace, so local execution activity is unavailable.",
    tone: "neutral",
  });
  assert.deepEqual(appActivityIssue(new Error("app not found"), "mcp"), {
    message: "This MCP server is not active in this Fused workspace, so local execution activity is unavailable.",
    tone: "neutral",
  });
  assert.equal(appActivityIssue(new Error("database unavailable"), "sdk").tone, "error");
});

// Nested activity views share one subordinate underline treatment across service and app shells.
test("uses one subordinate underline treatment for nested activity views", async () => {
  const [serviceActivity, nestedTabs, appDetailBody] = await Promise.all([
    readFile(serviceActivityPath, "utf8"),
    readFile(nestedTabsPath, "utf8"),
    readFile(appDetailBodyPath, "utf8"),
  ]);

  assert.match(appDetailBody, /<NestedActivityTabs/);
  assert.match(serviceActivity, /<NestedActivityTabs/);
  assert.match(nestedTabs, /border-b-2/);
  assert.doesNotMatch(serviceActivity, />This Engine</);
  assert.doesNotMatch(serviceActivity, />Across Fused Engines</);
});

test("keeps aggregate service usage inside Outbound calls as a select option", async () => {
  const serviceActivity = await readFile(serviceActivityPath, "utf8");

  assert.match(serviceActivity, /aria-label="Outbound analytics source"/);
  assert.match(serviceActivity, /<option value="local">Workspace calls<\/option>/);
  assert.match(serviceActivity, /<option value="cross-engine">Aggregate usage<\/option>/);
  assert.match(serviceActivity, /No other Fused users have used this service in the last 30 days\./);
  assert.doesNotMatch(serviceActivity, /No cross-engine usage has been reported/);
});

// Catalogue pagination filters App families server-side while details retain exact immutable identities.
test("reads grouped app families and exact detail versions from the Engine catalogue", async () => {
  const [appIndex, unifiedAppRoute, runtimeStatus] = await Promise.all([
    readFile(appIndexPath, "utf8"),
    readFile(unifiedAppRoutePath, "utf8"),
    readFile(runtimeStatusPath, "utf8"),
  ]);
  assert.match(appIndex, /\.mcpGraphql<\{ appFamilies: AppPage \}>/);
  assert.match(appIndex, /appFamilies\(kind: \$kind, search: \$search, archived: \$archived, limit: \$limit, offset: \$offset\)/);
  assert.match(appIndex, /kind: CAPABILITY_APP_KIND,/);
  assert.match(appIndex, /app_id: latest_version_id/);
  assert.match(appIndex, /app_family_id/);
  assert.match(appIndex, /status: latest_status/);
  assert.doesNotMatch(appIndex, /delivery_mode|hosted_mcp|downloads/);
  assert.match(appIndex, /query Applications\(\$kind: String!, \$search: String!, \$archived: Boolean!, \$limit: Int!, \$offset: Int!\)/);
  assert.doesNotMatch(appIndex, /apps\(kind: "sdk"/);
  assert.match(appIndex, /<AppPagination page=\{page\} total=\{total\}/);
  assert.doesNotMatch(appIndex, /artifactSnapshots/);
  assert.match(appIndex, /<AppRuntimeStatus className="mt-0\.5" status=\{app\.status\}/);
  assert.match(unifiedAppRoute, /app\(app_id:/);
  assert.match(unifiedAppRoute, /appVersions\(app_family_id:/);
  assert.match(unifiedAppRoute, /appServices\(app_id:/);
  assert.match(unifiedAppRoute, /schema_version/);
  assert.match(unifiedAppRoute, /appConnectedServiceSelections\(data\.app\.selections, data\.appServices\)/);
  assert.match(unifiedAppRoute, /data\.app\?\.kind !== "unified_app"/);
  assert.doesNotMatch(unifiedAppRoute, /artifactSnapshot|sdkAnalytics|sdkSelectionResources/);
  assert.match(runtimeStatus, /status === "deprecated"/);
  assert.match(runtimeStatus, /Deprecated/);
});

// Archive discovery and lifecycle mutations preserve Engine-owned routes without legacy SDK package downloads.
test("uses only exact Engine app lifecycle and package routes", async () => {
	const [appIndex, api, appBuilder] = await Promise.all([
		readFile(appIndexPath, "utf8"),
		readFile(apiPath, "utf8"),
		readFile(appBuilderPath, "utf8"),
	]);

	assert.doesNotMatch(api, /\/sdks\/\$\{id\}\/download/);
	assert.ok(api.includes('deactivate: (appId: string) => req<void>(`/apps/${appId}/`'));
	assert.ok(api.includes('archiveFamily: (appFamilyId: string) => req<void>(`/app-families/${appFamilyId}`'));
	assert.match(appIndex, /archived: state === "archive"/);
	assert.match(appIndex, /type="checkbox"[\s\S]*checked=\{archived\}/);
	assert.match(appIndex, /if \(state === "archive"\) return "Search archived apps\.\.\."/);
	assert.match(appIndex, /placeholder=\{appSearchPlaceholder\(state\)\}/);
	assert.doesNotMatch(appIndex, /aria-label="App lifecycle"/);
	assert.match(appIndex, /<CreateAppMenu/);
	assert.match(appIndex, /Its name becomes reusable and its historical identity remains in Archive/);
	assert.doesNotMatch(api, /upgrade_from|upgradeAsync|generateAsync|\/sdk-config\/\$\{id\}/);
	assert.doesNotMatch(appIndex, /Upgrade SDK|onUpgrade|api\.sdks\.delete/);
	assert.doesNotMatch(appBuilder, /upgrade_from|upgradeFrom|lockedSelections|lockedWebhookSelections/);
});

// SDK and REST share receipts for the selected version without leaking sibling-version activity.
test("groups generated SDK and direct REST receipts under the same app", async () => {
	const [overview, requests, api] = await Promise.all([
		readFile(appOverviewPath, "utf8"),
		readFile(appRequestsPath, "utf8"),
		readFile(apiPath, "utf8"),
	]);
	assert.match(overview, /getAppExecutionAnalytics\(\{ appId, includeAllVersions: false \}\)/);
	assert.match(requests, /includeAllVersions: false/);
	assert.match(requests, /transport: transport === "mcp" \? "mcp" : undefined/);
	assert.match(api, /transport: "sdk" \| "mcp" \| "rest" \| "webhook"/);
});
