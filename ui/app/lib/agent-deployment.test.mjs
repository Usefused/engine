import assert from "node:assert/strict";
import test from "node:test";
import { agentConnection, agentUpstream } from "./agent-deployment.ts";
import { bucketSecretOptions } from "./bucket-secret-options.ts";

/** Produce a complete origin card with one supported bearer-authenticated interface. */
export function originCard(url = "http://127.0.0.1:8911/a2a") {
  return {
    name: "Billing",
    description: "Invoices",
    version: "1",
    supportedInterfaces: [
      { url, protocolBinding: "HTTP+JSON", protocolVersion: "1.0" },
    ],
    skills: [
      {
        id: "billing",
        name: "Billing",
        description: "Invoices",
        tags: ["billing"],
      },
    ],
    defaultInputModes: ["text/plain"],
    defaultOutputModes: ["text/plain"],
    securitySchemes: {
      origin: { httpAuthSecurityScheme: { scheme: "bearer" } },
    },
    securityRequirements: [{ schemes: { origin: { list: [] } } }],
  };
}
/** Serialize fixtures through the same draft shape used by the registration editor. */
function draft(card) {
  return { source: JSON.stringify(card), format: "json" };
}

// Endpoint choices come from supported interfaces, with the same remote and loopback URL restrictions as Engine.
test("agent connection derives the endpoint and bearer requirement from the card", () => {
  const card = originCard();
  card.supportedInterfaces.push({
    url: "https://agent.example/a2a/",
    protocolBinding: "HTTP+JSON",
    protocolVersion: "1.0",
  });
  card.supportedInterfaces.push({
    url: "http://untrusted.example/a2a",
    protocolBinding: "HTTP+JSON",
    protocolVersion: "1.0",
  });
  card.supportedInterfaces.push({
    url: "https://agent.example/rpc",
    protocolBinding: "JSONRPC",
    protocolVersion: "1.0",
  });
  assert.deepEqual(agentConnection(draft(card)), {
    endpoints: ["http://127.0.0.1:8911/a2a", "https://agent.example/a2a"],
    requiresSecret: true,
    error: "",
  });
  assert.equal(
    agentConnection({ source: "{broken", format: "json" }).endpoints.length,
    0
  );
  card.securitySchemes.origin = {
    apiKeySecurityScheme: { in: "header", name: "X-Key" },
  };
  assert.match(agentConnection(draft(card)).error, /does not support/);
});

// Registration permits deferred authentication, but a chosen bucket must always identify an exact token.
test("agent upstream rejects arbitrary endpoints and partial credentials, and clears optional authentication", () => {
  const card = originCard();
  const data = new globalThis.FormData();
  data.set("endpoint", "http://127.0.0.1:8911/a2a");
  assert.deepEqual(agentUpstream(data, draft(card)), { url: data.get("endpoint") });
  data.set("bucket", "bucket-one");
  assert.throws(
    /** The empty pair is optional, while a partial credential cannot be saved. */ () =>
      agentUpstream(data, draft(card)),
    /bucket and bearer/
  );
  data.set("secret", "${bucket.secrets.ORIGIN_TOKEN}");
  assert.deepEqual(agentUpstream(data, draft(card)), {
    url: "http://127.0.0.1:8911/a2a",
    bucket_id: "bucket-one",
    secret_ref: "${bucket.secrets.ORIGIN_TOKEN}",
  });
  data.set("endpoint", "https://other.example/a2a");
  assert.throws(
    /** An arbitrary field value cannot override the publisher's declared interfaces. */ () =>
      agentUpstream(data, draft(card)),
    /endpoint from/
  );
  data.set("endpoint", "http://127.0.0.1:8911/a2a");
  data.delete("bucket");
  data.delete("secret");
  card.securityRequirements = [];
  assert.deepEqual(agentUpstream(data, draft(card)), {
    url: "http://127.0.0.1:8911/a2a",
  });
});

// Metadata, including later grouped keys, supplies names without reading credentials or changing saved reference spelling.
test("secret choices exclude service credentials and retain the exact saved reference", () => {
  const metadata = [
    { service_id: "", key_name: "secret:ORIGIN_TOKEN" },
    {
      service_id: "00000000-0000-0000-0000-000000000000",
      key_name: "",
      key_names: ["secret:SECOND", "secret:ORIGIN_TOKEN"],
    },
    { service_id: "service-one", key_name: "secret:SERVICE_KEY" },
    { service_id: "", key_name: "secret:bad.name" },
  ];
  assert.deepEqual(
    bucketSecretOptions(metadata, "${bucket.agents.secret.ORIGIN_TOKEN}"),
    [
      {
        name: "ORIGIN_TOKEN",
        reference: "${bucket.agents.secret.ORIGIN_TOKEN}",
      },
      { name: "SECOND", reference: "${bucket.secrets.SECOND}" },
    ]
  );
});
