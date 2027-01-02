import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  detectEndpointOperationSurface,
  filterMcpItems,
  formatA2aOperationCallId,
  formatGrantOperationEntry,
  formatMcpOperationCallId,
  mcpCatalogPath,
  mcpItemKey,
  parseAllowOperationEntry,
  splitOperationTarget,
  synthesizeMcpCatalogCallIdMap,
  synthesizeMcpCatalogOperationNames,
} from "./mcp-catalog.ts";

// Search supports prompt arguments' surrounding metadata and resource URI discovery without schema noise.
test("catalog search matches metadata and URIs case insensitively", () => {
  const items = [{ name: "guide", description: "Team handbook", uri: "docs://handbook" }, { name: "search", inputSchema: { properties: { handbook: {} } } }];
  assert.deepEqual(filterMcpItems(items, " HANDBOOK "), [items[0]]);
  assert.equal(filterMcpItems(items, "docs://").length, 1);
  assert.equal(filterMcpItems(items, "").length, 2);
});

// Resources may share a display name while referring to different immutable upstream identities.
test("resource and template identities use their protocol URI", () => {
  assert.notEqual(mcpItemKey("resources", { name: "same", uri: "docs://a" }), mcpItemKey("resources", { name: "same", uri: "docs://b" }));
  assert.equal(mcpItemKey("resource_templates", { name: "issue", uriTemplate: "issues://{id}" }), "issues://{id}");
  assert.equal(mcpItemKey("tools", { name: "Search" }), "Search");
});

// Exact version IDs are encoded independently so route input cannot introduce another path segment.
test("catalog routes retain exact service and version boundaries", () => {
  assert.equal(mcpCatalogPath("service/one", "version?two"), "/workspace/services/service%2Fone/versions/version%3Ftwo/mcp-catalog");
  assert.equal(mcpCatalogPath("svc", "v1", "team/treasury"), "/workspace/services/svc/versions/v1/mcp-catalog?bucket=team%2Ftreasury");
});

// Synthesized MCP operation names keep raw tool names (zero cross-surface mcp_ prefixing) and only disambiguate prompts/resources within /mcp.
test("synthesizeMcpCatalogOperationNames keeps raw tool names, disambiguates intra-MCP prompt/resource collisions, and skips deferred catalogs", () => {
  assert.deepEqual(
    synthesizeMcpCatalogOperationNames({
      protocol_version: "deferred",
      server: { name: "stripe", version: "0" },
      supported: { tools: false, prompts: false, resources: false, resource_templates: false },
      tools: [],
      prompts: [],
      resources: [],
      resource_templates: [],
    }),
    [],
  );
  const catalog = {
    protocol_version: "2025-03-26",
    server: { name: "github-mcp", version: "1.0" },
    supported: { tools: true, prompts: true, resources: true, resource_templates: false },
    tools: [
      { name: "create_issue", description: "Create issue via MCP" },
      { name: "get_me", description: "Get authenticated user via MCP" },
    ],
    prompts: [
      { name: "get_me", description: "Prompt colliding with MCP tool get_me" },
      { name: "triage", description: "Triage issue" },
    ],
    resources: [
      { name: "triage", uri: "docs://github/triage" },
      { name: "Stripe Docs", uri: "docs://stripe/overview" },
    ],
    resource_templates: [],
  };
  const ops = synthesizeMcpCatalogOperationNames(catalog);
  // Tools keep raw names without any `mcp_` prefix; prompts/resources disambiguate only against earlier `/mcp` entries.
  assert.deepEqual(
    ops.map((o) => o.name),
    ["create_issue", "get_me", "prompt_get_me", "triage", "resource_triage", "Stripe_Docs"],
  );

  const callIdMap = synthesizeMcpCatalogCallIdMap("github-mcp", catalog);
  assert.equal(callIdMap.get("tools:get_me")?.callId, "github-mcp/mcp:get_me");
  assert.equal(callIdMap.get("prompts:get_me")?.callId, "github-mcp/mcp:prompt_get_me");
  assert.equal(callIdMap.get("resources:docs://github/triage")?.callId, "github-mcp/mcp:resource_triage");
});

// Surface-qualified formatting, parsing, and Grant scope helpers enforce exact `<slug>[/mcp|/a2a]:<op>` grammar.
test("surface-qualified MCP and A2A formatting, parsing, and Grant scope helpers match Engine semantics", () => {
  assert.equal(formatMcpOperationCallId("stripe", "get_stripe_account_info"), "stripe/mcp:get_stripe_account_info");
  assert.equal(formatMcpOperationCallId("@acme/billing", "search_invoices"), "@acme/billing/mcp:search_invoices");
  assert.equal(formatMcpOperationCallId("stripe/mcp", "get_me"), "stripe/mcp:get_me");
  assert.equal(formatA2aOperationCallId("dispute-agent", "sendMessage"), "dispute-agent/a2a:sendMessage");
  assert.equal(formatA2aOperationCallId("@acme/agent", "getTask"), "@acme/agent/a2a:getTask");

  assert.deepEqual(splitOperationTarget("github-mcp/mcp"), { baseTarget: "github-mcp", surface: "mcp" });
  assert.deepEqual(splitOperationTarget("@acme/billing/a2a"), { baseTarget: "@acme/billing", surface: "a2a" });
  assert.equal(splitOperationTarget("github-mcp/graphql"), null);
  assert.equal(splitOperationTarget("github-mcp@1.0.0/mcp"), null);

  assert.deepEqual(parseAllowOperationEntry("github-mcp/mcp:get_me"), {
    target: "github-mcp/mcp",
    baseTarget: "github-mcp",
    surface: "mcp",
    operation: "get_me",
    isWildcard: false,
    canonical: "github-mcp/mcp:get_me",
  });
  assert.deepEqual(parseAllowOperationEntry("@acme/billing/a2a:*"), {
    target: "@acme/billing/a2a",
    baseTarget: "@acme/billing",
    surface: "a2a",
    operation: "*",
    isWildcard: true,
    canonical: "@acme/billing/a2a:*",
  });
  assert.equal(parseAllowOperationEntry("github-mcp/rest:get_me"), null);

  assert.equal(formatGrantOperationEntry("github-mcp", "*"), "github-mcp:*");
  assert.equal(formatGrantOperationEntry("github-mcp", "mcp:*"), "github-mcp/mcp:*");
  assert.equal(formatGrantOperationEntry("dispute-agent", "a2a:*"), "dispute-agent/a2a:*");
  assert.equal(formatGrantOperationEntry("github-mcp", ":get_me"), "github-mcp:get_me");
  assert.equal(formatGrantOperationEntry("github-mcp", "mcp:get_me"), "github-mcp/mcp:get_me");
  assert.equal(formatGrantOperationEntry("dispute-agent", "a2a:sendMessage"), "dispute-agent/a2a:sendMessage");
  assert.equal(formatGrantOperationEntry("github-mcp", "__manual_op__", "/mcp:search_repositories"), "github-mcp/mcp:search_repositories");

  assert.equal(detectEndpointOperationSurface({ provider_protocol: "mcp", name: "get_me" }), "mcp");
  assert.equal(detectEndpointOperationSurface({ resource_name: "a2a", name: "sendMessage" }), "a2a");
  assert.equal(detectEndpointOperationSurface({ path: "/mcp/tools/get_me", name: "get_me" }), "mcp");
  assert.equal(detectEndpointOperationSurface({ path: "/message:send", name: "sendMessage" }), "a2a");
  assert.equal(detectEndpointOperationSurface({ path: "/user", name: "get_me" }), "");

  // Confirm UI components wire canonical surface-qualified formatting helpers cleanly.
  const grantModalSource = readFileSync(new URL("../components/grants/CreateGrantModal.tsx", import.meta.url), "utf8");
  assert.match(grantModalSource, /formatGrantOperationEntry/);
  assert.match(grantModalSource, /WILDCARD_MCP_VALUE = "mcp:\*"/);
  assert.match(grantModalSource, /WILDCARD_A2A_VALUE = "a2a:\*"/);
  const mcpTabSource = readFileSync(new URL("../components/mcp/McpCatalogTab.tsx", import.meta.url), "utf8");
  assert.match(mcpTabSource, /synthesizeMcpCatalogCallIdMap/);
  const agentTabSource = readFileSync(new URL("../components/agents/ServiceAgentTab.tsx", import.meta.url), "utf8");
  assert.match(agentTabSource, /formatA2aOperationCallId/);
});
