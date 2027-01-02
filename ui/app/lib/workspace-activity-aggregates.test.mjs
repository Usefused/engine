import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { URL } from "node:url";

const activityRoute = readFileSync(new URL("../routes/integrations.activity.tsx", import.meta.url), "utf8");
const activityPanel = readFileSync(new URL("../components/IntegrationsAnalyticsTab.tsx", import.meta.url), "utf8");
const grantAnalyticsPanel = readFileSync(new URL("../components/grants/GrantAnalyticsTab.tsx", import.meta.url), "utf8");
const analyticsPrimitives = readFileSync(new URL("../components/activity/ExecutionAnalyticsPrimitives.tsx", import.meta.url), "utf8");
const notificationsPanel = readFileSync(new URL("../components/notifications/NotificationsContent.tsx", import.meta.url), "utf8");
const apiSource = readFileSync(new URL("./api.ts", import.meta.url), "utf8");

// Confirms fixed date presets become exact ISO bounds shared across analytics and recent executions.
test("workspace Activity supports bounded reporting windows on the unified v1 GraphQL contract", () => {
  assert.match(activityPanel, /"24h" \| "7d" \| "30d" \| "90d"/);
  assert.match(activityRoute, /useState<WorkspaceActivityRange>\("7d"\)/);
  assert.match(activityRoute, /startDate:\s*startDate\.toISOString\(\),\s*endDate:\s*endDate\.toISOString\(\)/);
  assert.match(activityRoute, /useMemo\(\(\) => workspaceActivityRange\(range\), \[range\]\)/);
  assert.match(activityRoute, /api\.grants[\s\S]*\.getAnalytics\(windowBounds\)/);
  assert.match(activityRoute, /startDate=\{windowBounds\.startDate\}/);
  assert.match(activityRoute, /endDate=\{windowBounds\.endDate\}/);
});

// Ensures legacy pre-v1 workspace telemetry queries and banners are retired cleanly.
test("workspace Activity retires legacy pre-v1 telemetry queries and banners", () => {
  assert.doesNotMatch(apiSource, /workspaceExecutionAnalytics|WorkspaceExecutionAnalytics|getWorkspaceExecutionAnalytics/);
  assert.doesNotMatch(activityRoute, /getWorkspaceExecutionAnalytics|WorkspaceExecutionAnalytics/);
  assert.doesNotMatch(activityPanel, /Most-used SDK|Inbound traffic overview|failed calls/);
});

// Verifies the shared Grant and Workspace GraphQL queries expose optional scope, window bounds, and leader breakdowns.
test("shared execution analytics and log queries support both Grant and Workspace scopes", () => {
  assert.match(apiSource, /query GetExecutionAnalytics\(\$grant: String, \$startDate: String, \$endDate: String\)/);
  assert.match(apiSource, /grantExecutionAnalytics\(grant: \$grant, start_date: \$startDate, end_date: \$endDate\)/);
  for (const field of ["by_service", "by_operation", "by_transport", "by_grant", "by_bucket", "most_failed_service"]) {
    assert.match(apiSource, new RegExp(`\\b${field}\\b`));
  }
  assert.match(apiSource, /query ListExecutionLogs\(\$grant: String, \$startDate: String, \$endDate: String, \$status: String, \$search: String, \$limit: Int, \$offset: Int\)/);
  assert.match(apiSource, /grantExecutionLogs\(grant: \$grant, start_date: \$startDate, end_date: \$endDate, status: \$status, search: \$search, limit: \$limit, offset: \$offset\)/);
});

// Confirms Workspace Activity and Grant Analytics share v1 primitives without duplicating components.
test("workspace Activity and Grant Analytics reuse shared Fused v1 primitives", () => {
  assert.match(activityPanel, /from "~\/components\/activity\/ExecutionAnalyticsPrimitives"/);
  assert.match(grantAnalyticsPanel, /from "~\/components\/activity\/ExecutionAnalyticsPrimitives"/);
  assert.match(grantAnalyticsPanel, /\.replace\(\/\\\/\(mcp\|a2a\)\$\/, ""\)/);
  assert.match(activityPanel, /label="Most-used Grant"/);
  assert.match(activityPanel, /label="Most-used Service \/ App"/);
  assert.match(activityPanel, /label="Most-failed Service \/ App"/);
  assert.match(activityPanel, /label="Most-used Bucket"/);
  assert.match(activityPanel, /buttonLabel: "By grant"/);
  assert.match(activityPanel, /buttonLabel: "By bucket"/);
  assert.match(activityPanel, /<RecentExecutionsCard[\s\S]*showGrantColumn/);
  assert.match(analyticsPrimitives, /"Execution Grant"/);
  assert.match(analyticsPrimitives, /Search operation, service, grant, ID…/);
  assert.match(analyticsPrimitives, /count === 1 \? "request" : "requests"/);
});

// Activity tabs own horizontal overflow while filters and responsive tables stay bounded on phones.
test("workspace Activity panels use bounded mobile layouts", () => {
  assert.match(activityRoute, /fused-tabs-scroll w-full/);
  assert.match(activityPanel, /grid w-full gap-1\.5[^"]+sm:flex sm:w-auto/);
  assert.match(analyticsPrimitives, /divide-y divide-slate-100 md:hidden/);
  assert.match(analyticsPrimitives, /hidden overflow-x-auto md:block/);
  assert.match(notificationsPanel, /fused-tabs-scroll w-full gap-1/);
  assert.match(notificationsPanel, /hidden items-center gap-1 sm:flex/);
  assert.match(notificationsPanel, /min-\[380px\]:flex-row/);
});
