import assert from "node:assert/strict";
import test from "node:test";

import { routeTitle } from "./route-title.ts";

// Primary route titles keep the Fused v1 information architecture visible in the browser chrome.
test("titles every primary Engine route", () => {
  const routes = new Map([
    ["/login", "Sign in - Fused"],
    ["/privacy-policy", "Privacy Policy - Fused"],
    ["/terms-of-service", "Terms of Service - Fused"],
    ["/integrations", "Services - Fused"],
    ["/integrations/apps", "Apps - Fused"],
    ["/integrations/access/people", "People - Fused"],
    ["/integrations/access/teams", "Teams - Fused"],
    ["/integrations/access/authorized-apps", "Authorized Apps - Fused"],
    ["/integrations/buckets", "Buckets - Fused"],
    ["/integrations/grants", "Grants - Fused"],
    ["/integrations/activity", "Activity - Fused"],
    ["/integrations/settings", "Settings - Fused"],
    ["/integrations/settings/oauth-clients", "OAuth Clients - Fused"],
  ]);
  for (const [path, title] of routes) assert.equal(routeTitle(path), title);
});

// Detail and creation routes distinguish Apps, Grants, and Services explicitly.
test("titles route-specific creation and detail pages", () => {
  assert.equal(routeTitle("/integrations/unified-apps/new"), "Create App - Fused");
  assert.equal(routeTitle("/integrations/unified-apps/app-id"), "App details - Fused");
  assert.equal(routeTitle("/integrations/unified-apps/templates"), "App templates - Fused");
  assert.equal(routeTitle("/integrations/grants/grant-id"), "Grant details - Fused");
  assert.equal(routeTitle("/integrations/stripe"), "Service details - Fused");
  assert.equal(routeTitle("/integrations/acme/stripe"), "Service details - Fused");
});
