import assert from "node:assert/strict";
import test from "node:test";
import {
  buildDiscoveryAuthPayload,
  filterSearchableGroups,
  formatBucketOptionLabel,
  isDiscoveryAuthError,
  listEligibleDiscoveryCredentials,
  stripBucketSecretPrefix,
} from "./discovery-auth.ts";

// Verify prefix stripping handles both canonical "secret:" keys and plain names cleanly.
test("stripBucketSecretPrefix removes canonical secret: prefix once", () => {
  assert.equal(stripBucketSecretPrefix("secret:STRIPE_KEY"), "STRIPE_KEY");
  assert.equal(stripBucketSecretPrefix("PLAIN_KEY"), "PLAIN_KEY");
});

// Verify current-service credentials sort first, followed by bucket secrets and other single-token service secrets.
test("listEligibleDiscoveryCredentials prioritizes current service and excludes multi-key or expired secrets", () => {
  const now = Date.parse("2027-01-01T05:00:00Z");
  const secrets = [
    {
      id: "1",
      bucket_id: "b1",
      service_id: "other-svc",
      service_name: "Other API",
      key_name: "X-API-Key",
      key_names: ["X-API-Key"],
      credential_type: "api_key",
    },
    {
      id: "2",
      bucket_id: "b1",
      service_id: "00000000-0000-0000-0000-000000000000",
      key_name: "secret:MCP_TOKEN",
      key_names: ["secret:MCP_TOKEN"],
      credential_type: "bucket_secret",
    },
    {
      id: "3",
      bucket_id: "b1",
      service_id: "stripe-svc",
      service_name: "stripe",
      key_name: "bearerAuth",
      key_names: ["bearerAuth"],
      credential_type: "bearer",
    },
    {
      id: "4",
      bucket_id: "b1",
      service_id: "stripe-svc",
      service_name: "stripe",
      key_name: "oauth2",
      key_names: ["oauth2_client_id", "oauth2_client_secret"],
      credential_type: "oauth",
    },
    {
      id: "5",
      bucket_id: "b1",
      service_id: "stripe-svc",
      service_name: "stripe",
      key_name: "expiredBearer",
      key_names: ["expiredBearer"],
      credential_type: "bearer",
      expires_at: "2026-12-31T00:00:00Z",
    },
  ];

  const options = listEligibleDiscoveryCredentials(secrets, "stripe-svc", now);
  assert.deepEqual(
    options.map((opt) => opt.optionKey),
    [
      "service:stripe-svc:bearerAuth",
      "bucket:MCP_TOKEN",
      "service:other-svc:X-API-Key",
    ],
  );
  assert.equal(options[0].serviceID, "stripe-svc");
  assert.equal(options[0].secret, "bearerAuth");
  assert.equal(options[1].serviceID, undefined);
  assert.equal(options[1].secret, "MCP_TOKEN");
  assert.equal(options[2].defaultHeaderHint, "X-API-Key");
});

// Verify MCP, A2A, and generic HTTP 401/403 discovery errors trigger credential auto-expansion.
test("isDiscoveryAuthError recognizes MCP, A2A, and HTTP 401/403 auth errors", () => {
  assert.equal(isDiscoveryAuthError("This server requires authentication to discover its capabilities."), true);
  assert.equal(isDiscoveryAuthError("A2A Agent Card discovery authentication failed; check the configured discovery secret"), true);
  assert.equal(isDiscoveryAuthError("failed to fetch specification from URL: HTTP 401"), true);
  assert.equal(isDiscoveryAuthError("MCP discovery failed; check the endpoint"), false);
  assert.equal(isDiscoveryAuthError(""), false);
});

// Verify wire payload omits discovery_auth when disabled or empty and preserves service_id + header overrides when enabled.
test("buildDiscoveryAuthPayload builds minimal wire payload only when enabled with a secret", () => {
  assert.equal(buildDiscoveryAuthPayload({ enabled: false, bucketName: "default", secret: "bearerAuth" }), undefined);
  assert.equal(buildDiscoveryAuthPayload({ enabled: true, bucketName: "default", secret: "   " }), undefined);
  assert.deepEqual(
    buildDiscoveryAuthPayload({
      enabled: true,
      bucketName: "default",
      secret: "bearerAuth",
      serviceID: "stripe-svc",
      header: " Authorization ",
    }),
    {
      bucket: "default",
      secret: "bearerAuth",
      service_id: "stripe-svc",
      header: "Authorization",
    },
  );
});

// Verify bucket labels omit duplicate "(default)" suffix when the bucket is already named "default".
test("formatBucketOptionLabel avoids redundant default suffix", () => {
  assert.equal(formatBucketOptionLabel({ name: "default", is_default: true }), "default");
  assert.equal(formatBucketOptionLabel({ name: "prod", is_default: true }), "prod (default)");
  assert.equal(formatBucketOptionLabel({ name: "testing", is_default: false }), "testing");
});

// Verify searchable dropdown filtering narrows options case-insensitively and removes empty section headings.
test("filterSearchableGroups filters across labels, badges, and headings", () => {
  const groups = [
    {
      label: "This service",
      items: [{ value: "s1", label: "stripe · bearerAuth (Bearer)", searchText: "bearerAuth" }],
    },
    {
      label: "Bucket secrets",
      items: [{ value: "b1", label: "E2E_MCP_SECRET (Bucket secret)", searchText: "E2E_MCP_SECRET" }],
    },
  ];
  assert.equal(filterSearchableGroups(groups, "").length, 2);
  const filtered = filterSearchableGroups(groups, "mcp_secret");
  assert.equal(filtered.length, 1);
  assert.equal(filtered[0].label, "Bucket secrets");
  assert.deepEqual(filtered[0].items.map((item) => item.value), ["b1"]);
  assert.equal(filterSearchableGroups(groups, "does-not-exist").length, 0);
});
