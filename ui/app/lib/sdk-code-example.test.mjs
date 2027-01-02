import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { URL } from "node:url";

import {
  catalogOperationRef,
  catalogServiceTarget,
  runtimeCallExample,
} from "./sdk-code-example.ts";

const endpoint = {
  id: "endpoint",
  service_id: "service",
  name: "3dsChallengeResultPost",
  description: "Inform challenge result",
  resource: "profiles",
  version: "1",
  method: "POST",
  path: "/profiles/{profileId}/3dsecure/challenge-result",
  parameters: [
    { name: "profileId", in: "path", required: true, type: "integer", description: "" },
    { name: "X-External-Correlation-Id", in: "header", required: false, type: "string", description: "" },
  ],
  responses: {},
  spec_hash: "hash",
  created_at: "",
  updated_at: "",
  status: "active",
};

const endpointSidebarSource = readFileSync(
  new URL("../components/EndpointDetailsSidebar.tsx", import.meta.url),
  "utf8"
);

// Verify flat-catalog target normalization preserves scoped canonical refs and slugifies plain service names.
test("renders a Fused v1 fused.call example with exact parameter keys", () => {
  assert.equal(catalogServiceTarget("@acme/transfer-wise"), "@acme/transfer-wise");
  assert.equal(catalogOperationRef("Transfer Wise", endpoint), "transfer-wise:3dsChallengeResultPost");
  assert.equal(
    runtimeCallExample("Transfer Wise", endpoint),
    `const result = await fused.call("transfer-wise:3dsChallengeResultPost", {
  "profileId": 123,
  "X-External-Correlation-Id": "string", // optional
});`
  );
});

// Verify structured request bodies appear under `body: { ... }` and root array payloads under `body: []`.
test("includes required request body fields and array payload roots under body", () => {
  assert.match(
    runtimeCallExample("@acme/wise", endpoint, {
      type: "object",
      required: ["challengeResult"],
      properties: { challengeResult: { type: "string" } },
    }),
    /fused\.call\("@acme\/wise:3dsChallengeResultPost",[\s\S]*body: \{[\s\S]*"challengeResult": "string"/
  );
  assert.match(
    runtimeCallExample("wise", { ...endpoint, parameters: [] }, { type: "array", items: { type: "string" } }),
    /fused\.call\("wise:3dsChallengeResultPost", \{\n {2}body: \[\],\n\}\);/
  );
});

// Verify EndpointDetailsSidebar exposes Operation ID and the v1 Runtime SDK example without legacy generated SDK references.
test("endpoint details labels operationId and renders the Fused v1 runtime example", () => {
  assert.match(endpointSidebarSource, /\["Operation ID", endpoint\.name\]/);
  assert.match(endpointSidebarSource, /<RuntimeSDKExample/);
  assert.match(endpointSidebarSource, /Copy runtime SDK example/);
  assert.match(endpointSidebarSource, /runtimeCallExample\(serviceRef, endpoint, requestSchema\)/);
  assert.doesNotMatch(endpointSidebarSource, /Generated SDK/);
});

// Verify inbound webhook events render a durable event-stream subscription instead of an outbound fused.call.
test("webhook examples subscribe via fused.events.subscribe instead of calling a service", () => {
  const code = runtimeCallExample("square", {
    ...endpoint,
    isWebhook: true,
    name: "booking.custom_attribute.owned.deleted",
  }, {
    type: "object",
    required: ["customerSecret"],
    properties: { customerSecret: { type: "string" } },
  });
  assert.match(code, /for await \(const event of fused\.events\.subscribe\(\{/);
  assert.match(code, /events: \["square:booking\.custom_attribute\.owned\.deleted"\]/);
  assert.match(code, /await event\.ack\(\);/);
  assert.doesNotMatch(code, /fused\.call|FusedWebhooks|FUSED_SDK_TOKEN|profileId|customerSecret/);
});

// Empty incoming contracts still expose status, and known shapes retain the webhook observation context when expanded.
test("webhook schema sections retain pending and observation guidance", () => {
  assert.match(endpointSidebarSource, /endpoint\.isWebhook && webhookSchemaPending\(schema\)/);
  assert.match(endpointSidebarSource, /Event body schema pending/);
  assert.match(endpointSidebarSource, /incoming webhook events in real time/);
  assert.match(endpointSidebarSource, /isWebhookEvent=\{endpoint\.isWebhook\}/);
});

// MCP and A2A operations emit surface-qualified `<service>/mcp:<op>` and `<service>/a2a:<action>` examples.
test("MCP and A2A runtime examples use surface-qualified call identifiers", () => {
  const mcpOp = { ...endpoint, name: "get_me", provider_protocol: "mcp", path: "/mcp/tools/get_me", parameters: [] };
  const a2aOp = { ...endpoint, name: "sendMessage", provider_protocol: "a2a", path: "/message:send", parameters: [] };
  assert.equal(catalogOperationRef("github-mcp", mcpOp), "github-mcp/mcp:get_me");
  assert.equal(catalogOperationRef("@acme/billing", mcpOp), "@acme/billing/mcp:get_me");
  assert.equal(catalogOperationRef("dispute-agent", a2aOp), "dispute-agent/a2a:sendMessage");
  assert.equal(runtimeCallExample("github-mcp", mcpOp), `const result = await fused.call("github-mcp/mcp:get_me", {});`);
  assert.equal(runtimeCallExample("dispute-agent", a2aOp), `const result = await fused.call("dispute-agent/a2a:sendMessage", {});`);
});
