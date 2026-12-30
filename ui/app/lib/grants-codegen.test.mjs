import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  buildGateDecisionPayload,
  formatClaimRuleSummary,
  formatGrantDuration,
  generateGrantCLICommands,
  generateGrantTypeScriptFile,
  generateStaticTokenMintCommand,
  resolveStaticTokenStatus,
  shellSingleQuote,
  suggestGrantFilename,
} from "./grants-codegen.ts";

// Helper constructing a deterministic baseline ExecutionGrant fixture for codegen tests.
function baseGrant(overrides = {}) {
  return {
    id: "11111111-1111-4111-8111-111111111111",
    name: "billing-agent",
    principal_id: "22222222-2222-4222-8222-222222222222",
    grant_rev: 1,
    default_bucket_id: "33333333-3333-4333-8333-333333333333",
    service_buckets: {},
    webhook_buckets: {},
    allowed_operations: ["stripe:getInvoice", "slack:postMessage"],
    version_pins: {},
    allowed_events: [],
    allowed_transports: ["runtime", "mcp"],
    binding_mode: "dynamic",
    actor_mode: "none",
    default_ttl_sec: 600,
    max_ttl_sec: 900,
    cap_ttl_to_subject_exp: true,
    allow_static_tokens: false,
    allow_developer_mint: false,
    can_delegate: false,
    approval_status: "approved",
    scope_digest: "abcd1234",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    oidc_bindings: [],
    approvals: [],
    ...overrides,
  };
}

// Helper constructing a deterministic GrantOIDCBinding fixture for preset reconstruction tests.
function baseBinding(overrides = {}) {
  return {
    id: "44444444-4444-4444-8444-444444444444",
    grant_id: "11111111-1111-4111-8111-111111111111",
    oidc_provider_id: "55555555-5555-4555-8555-555555555555",
    provider_name: "github-actions",
    provider_issuer: "https://token.actions.githubusercontent.com",
    name: "ci-deploy",
    claim_rules: [
      { claim: "repository_owner_id", op: "eq", value: "12345" },
      { claim: "repository", op: "eq", value: "acme/billing" },
    ],
    actor_end_user_ref_claim: "sub",
    enabled: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

test("shellSingleQuote neutralizes shell metacharacters and embedded single quotes", () => {
  assert.equal(shellSingleQuote("billing-agent"), "'billing-agent'");
  assert.equal(shellSingleQuote("o'brien $(rm -rf /) `id`; echo hi"), "'o'\\''brien $(rm -rf /) `id`; echo hi'");
});

test("formatGrantDuration emits concise h/m/s duration literals", () => {
  assert.equal(formatGrantDuration(3600), "1h");
  assert.equal(formatGrantDuration(900), "15m");
  assert.equal(formatGrantDuration(600), "10m");
  assert.equal(formatGrantDuration(90), "90s");
  assert.equal(formatGrantDuration(0), "0s");
});

test("generateGrantCLICommands emits shell-safe grant create and bind-oidc commands", () => {
  const grant = baseGrant({
    owner_team_id: "66666666-6666-4666-8666-666666666666",
    service_buckets: { stripe: "77777777-7777-4777-8777-777777777777" },
    webhook_buckets: { github: "88888888-8888-4888-8888-888888888888" },
    allowed_events: ["github:push"],
    allowed_transports: ["runtime", "webhooks"],
    version_pins: { stripe: "2024-06" },
    actor_mode: "optional",
    default_ttl_sec: 300,
    max_ttl_sec: 1800,
    rate_limit_rpm: 120,
    concurrency_limit: 5,
    allow_static_tokens: true,
    allow_developer_mint: true,
    can_delegate: true,
    oidc_bindings: [
      baseBinding(),
      baseBinding({
        id: "44444444-4444-4444-8444-444444444445",
        name: "k8s-prod",
        provider_name: "eks-prod",
        provider_issuer: "https://oidc.eks.us-east-1.amazonaws.com/id/abc",
        claim_rules: [
          { path: ["kubernetes.io", "namespace"], op: "eq", value: "payments" },
          { path: ["kubernetes.io", "serviceaccount", "name"], op: "eq", value: "worker" },
        ],
        actor_provider_name: "okta",
        actor_expected_audience: "https://engine.example.com",
        actor_end_user_ref_claim: "email",
      }),
    ],
  });

  const cli = generateGrantCLICommands(grant, {
    bucketNamesById: {
      "33333333-3333-4333-8333-333333333333": "production",
      "77777777-7777-4777-8777-777777777777": "stripe-prod",
      "88888888-8888-4888-8888-888888888888": "hooks-prod",
    },
    teamSlugsById: {
      "66666666-6666-4666-8666-666666666666": "platform-team",
    },
  });

  assert.match(cli, /fused-cli grant create 'billing-agent'/);
  assert.match(cli, /--owner-team 'platform-team'/);
  assert.match(cli, /--bucket 'production'/);
  assert.match(cli, /--service-bucket 'stripe=stripe-prod'/);
  assert.match(cli, /--webhook-bucket 'github=hooks-prod'/);
  assert.match(cli, /--allow 'stripe:getInvoice'/);
  assert.match(cli, /--event 'github:push'/);
  assert.match(cli, /--transport 'runtime'/);
  assert.match(cli, /--transport 'webhooks'/);
  assert.match(cli, /--version-pin 'stripe=2024-06'/);
  assert.match(cli, /--actor-mode 'optional'/);
  assert.match(cli, /--default-ttl '5m'/);
  assert.match(cli, /--max-ttl '30m'/);
  assert.match(cli, /--rate-limit-rpm 120/);
  assert.match(cli, /--concurrency-limit 5/);
  assert.match(cli, /--allow-static-tokens/);
  assert.match(cli, /--allow-developer-mint/);
  assert.match(cli, /--can-delegate/);
  assert.match(cli, /fused-cli grant bind-oidc 'billing-agent'/);
  assert.match(cli, /--claim 'repository_owner_id=12345'/);
  assert.match(cli, /--claim 'repository=acme\/billing'/);
  assert.match(cli, /--claim-rules-json '\[\{"path":\["kubernetes\.io","namespace"\],"op":"eq","value":"payments"\}/);
  assert.match(cli, /--actor-provider 'okta'/);
  assert.match(cli, /--actor-audience 'https:\/\/engine\.example\.com'/);
  assert.match(cli, /--actor-claim-key 'email'/);
});

test("generateGrantTypeScriptFile reconstructs trust.github, trust.k8s, trust.gcp, and trust.oidc cleanly", () => {
  const grant = baseGrant({
    allow_static_tokens: true,
    can_delegate: true,
    max_child_ttl_sec: 300,
    cap_ttl_to_subject_exp: false,
    oidc_bindings: [
      baseBinding({
        name: "gh-ci",
        claim_rules: [
          { claim: "repository_owner_id", op: "eq", value: "999" },
          { claim: "repository", op: "eq", value: "acme/app" },
          { claim: "environment", op: "eq", value: "prod" },
        ],
      }),
      baseBinding({
        name: "eks-worker",
        provider_name: "eks-cluster",
        provider_issuer: "https://oidc.eks.us-west-2.amazonaws.com/id/123",
        claim_rules: [
          { path: ["kubernetes.io", "namespace"], op: "eq", value: "billing" },
          { path: ["kubernetes.io", "serviceaccount", "name"], op: "eq", value: "invoicer" },
        ],
        max_ttl_override_sec: 300,
      }),
      baseBinding({
        name: "gcp-run",
        provider_name: "gcp",
        provider_issuer: "https://accounts.google.com",
        claim_rules: [
          { claim: "email", op: "eq", value: "bot@my-proj.iam.gserviceaccount.com" },
          { claim: "email_verified", op: "eq", value: true },
        ],
      }),
      baseBinding({
        name: "custom-idp",
        provider_name: "okta-workloads",
        provider_issuer: "https://acme.okta.com",
        claim_rules: [
          { claim: "sub", op: "prefix", value: "svc:" },
          { claim: "groups", op: "contains", value: "billing-runners" },
        ],
      }),
    ],
  });

  const ts = generateGrantTypeScriptFile(grant, {
    bucketNamesById: { "33333333-3333-4333-8333-333333333333": "production" },
  });

  assert.match(ts, /import \{ grant, trust \} from "@fused\/runtime";/);
  assert.match(ts, /export default grant\("billing-agent", \{/);
  assert.match(ts, /bucket: "production",/);
  assert.match(ts, /capTtlToSubjectExp: false,/);
  assert.match(ts, /allowStaticTokens: true,/);
  assert.match(ts, /canDelegate: true,/);
  assert.match(ts, /maxChildTtl: "5m",/);
  assert.match(ts, /trust\.github\(\{/);
  assert.match(ts, /ownerId: "999",/);
  assert.match(ts, /repo: "acme\/app",/);
  assert.match(ts, /env: "prod",/);
  assert.match(ts, /trust\.k8s\(\{/);
  assert.match(ts, /namespace: "billing",/);
  assert.match(ts, /serviceAccount: "invoicer",/);
  assert.match(ts, /maxTtl: "5m",/);
  assert.match(ts, /trust\.gcp\(\{/);
  assert.match(ts, /email: "bot@my-proj\.iam\.gserviceaccount\.com",/);
  assert.match(ts, /trust\.oidc\(\{/);
  assert.match(ts, /claimRules: \[/);
  assert.match(ts, /\{ claim: "sub", op: "prefix", value: "svc:" \}/);
});

test("generateGrantTypeScriptFile omits trust import when no OIDC bindings exist", () => {
  const ts = generateGrantTypeScriptFile(baseGrant());
  assert.match(ts, /import \{ grant \} from "@fused\/runtime";/);
  assert.doesNotMatch(ts, /trust\./);
});

test("generateStaticTokenMintCommand reproduces narrowed static token configuration safely", () => {
  const cmd = generateStaticTokenMintCommand("billing-agent", {
    name: "ci's break-glass $(prod)",
    allow: ["stripe:getInvoice"],
    events: ["stripe:invoice.paid"],
    transports: ["runtime"],
    rate_limit_rpm: 30,
    concurrency_limit: 2,
    can_delegate: true,
    created_at: "2026-01-01T00:00:00Z",
    expires_at: "2026-01-01T01:00:00Z",
  });

  assert.equal(
    cmd,
    "fused-cli grant mint 'billing-agent' --static --name 'ci'\\''s break-glass $(prod)' --allow 'stripe:getInvoice' --event 'stripe:invoice.paid' --transport 'runtime' --expires-in '1h' --rate-limit-rpm 30 --concurrency-limit 2 --can-delegate"
  );

  // Also accept allowed_operations / allowed_events / allowed_transports aliases on revoked tokens.
  const revokedCmd = generateStaticTokenMintCommand("billing-agent", {
    name: "revoked-worker",
    allowed_operations: ["stripe:listInvoices"],
    allowed_events: ["stripe:invoice.created"],
    allowed_transports: ["runtime", "mcp"],
    can_delegate: false,
    created_at: "2026-01-01T00:00:00Z",
    revoked_at: "2026-01-02T00:00:00Z",
  });
  assert.equal(
    revokedCmd,
    "fused-cli grant mint 'billing-agent' --static --name 'revoked-worker' --allow 'stripe:listInvoices' --event 'stripe:invoice.created' --transport 'runtime' --transport 'mcp'"
  );
});

test("status, filename, and claim-rule helpers classify and format edge cases cleanly", () => {
  assert.equal(suggestGrantFilename("Billing Agent / Prod"), "fused/grants/billing-agent-prod.ts");
  assert.equal(resolveStaticTokenStatus({ revoked_at: "2026-01-01T00:00:00Z" }), "revoked");
  assert.equal(
    resolveStaticTokenStatus({ expires_at: "2026-01-01T00:00:00Z" }, Date.parse("2026-01-02T00:00:00Z")),
    "expired"
  );
  assert.equal(
    resolveStaticTokenStatus({ expires_at: "2026-01-03T00:00:00Z" }, Date.parse("2026-01-02T00:00:00Z")),
    "active"
  );
  assert.equal(formatClaimRuleSummary({ claim: "sub", op: "exists" }), "sub exists");
  assert.equal(formatClaimRuleSummary({ path: ["k8s", "ns"], op: "in", values: ["a", "b"] }), 'k8s.ns in ["a", "b"]');
});

test("Grants UI wires reads via Engine GraphQL, marks minted secrets sensitive, and omits server reissue", () => {
  const apiSource = readFileSync(new URL("./api.ts", import.meta.url), "utf8");
  const staticTokensSource = readFileSync(
    new URL("../components/grants/GrantStaticTokensTab.tsx", import.meta.url),
    "utf8"
  );

  // All 6 Grant and OIDC provider read queries must use static Engine GraphQL documents.
  for (const queryName of [
    "LIST_EXECUTION_GRANTS_QUERY",
    "GET_EXECUTION_GRANT_QUERY",
    "LIST_EXECUTION_GRANT_TOKENS_QUERY",
    "GET_EXECUTION_GRANT_APPROVALS_QUERY",
    "LIST_OIDC_PROVIDERS_QUERY",
    "GET_OIDC_PROVIDER_QUERY",
  ]) {
    assert.ok(apiSource.includes(queryName), `api.ts must define ${queryName}`);
  }
  assert.doesNotMatch(apiSource, /reissueToken|\/reissue/);
  // Minted static token secrets must always set sensitive={true} on CopyValue so data-fused-visible="false" is enforced.
  assert.match(staticTokensSource, /<CopyValue[\s\S]*?sensitive=\{true\}/);
  assert.doesNotMatch(staticTokensSource, /\breissue\b/i);

  // OIDC provider Test JWKS must remain gated behind access.manage alongside Delete.
  const oidcTabSource = readFileSync(
    new URL("../components/grants/OIDCProvidersTab.tsx", import.meta.url),
    "utf8"
  );
  assert.match(
    oidcTabSource,
    /\{canManage && \([\s\S]*?Test JWKS[\s\S]*?Delete[\s\S]*?\)\}/
  );
});

test("generateGrantTypeScriptFile preserves enabled: false on disabled OIDC bindings and omits enabled: true", () => {
  const ts = generateGrantTypeScriptFile(
    baseGrant({
      oidc_bindings: [
        baseBinding({ name: "active-gh", enabled: true }),
        baseBinding({ name: "paused-gh", enabled: false }),
      ],
    })
  );
  const activeStart = ts.indexOf('name: "active-gh"');
  const pausedStart = ts.indexOf('name: "paused-gh"');
  assert.ok(activeStart > 0 && pausedStart > activeStart);
  const activeBlock = ts.slice(activeStart, pausedStart);
  const pausedBlock = ts.slice(pausedStart);
  // Active bindings rely on Engine's enabled=true default without clutter.
  assert.doesNotMatch(activeBlock, /\benabled:/);
  // Disabled bindings must explicitly emit enabled: false so applying exported TS never re-enables them.
  assert.match(pausedBlock, /\benabled: false,/);
});

test("buildGateDecisionPayload emits strictly mutually-exclusive canonical UUID target selectors", () => {
  const servicePayload = buildGateDecisionPayload(
    {
      service_id: "11111111-1111-4111-8111-111111111111",
      approving_team_id: "99999999-9999-4999-8999-999999999999",
    },
    "  Looks good  ",
    "22222222-2222-4222-8222-222222222222"
  );
  assert.deepEqual(servicePayload, {
    service: "11111111-1111-4111-8111-111111111111",
    change_request_id: "22222222-2222-4222-8222-222222222222",
    reason: "Looks good",
  });
  assert.equal("team" in servicePayload, false);
  assert.equal("app" in servicePayload, false);

  const appPayload = buildGateDecisionPayload(
    {
      app_family_id: "33333333-3333-4333-8333-333333333333",
      approving_team_id: "99999999-9999-4999-8999-999999999999",
    },
    "   "
  );
  assert.deepEqual(appPayload, {
    app: "33333333-3333-4333-8333-333333333333",
  });
  assert.equal("team" in appPayload, false);
  assert.equal("service" in appPayload, false);

  const teamPayload = buildGateDecisionPayload(
    {
      approving_team_id: "99999999-9999-4999-8999-999999999999",
    },
    "Team revoke"
  );
  assert.deepEqual(teamPayload, {
    team: "99999999-9999-4999-8999-999999999999",
    reason: "Team revoke",
  });
  assert.equal("service" in teamPayload, false);
  assert.equal("app" in teamPayload, false);
});
