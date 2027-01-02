import assert from "node:assert/strict";
import test from "node:test";
import * as capabilityPublic from "../src/capability-public";
import * as rootIndex from "../src/index";
import {
  MAX_CACHE_TTL_MS,
  MAX_RETRY_ATTEMPTS,
  MAX_TIMEOUT_MS,
  auth,
  cache,
  defineServiceSource,
  isNativeOperationRef,
  lowerAuthPolicy,
  lowerServiceSourceAuth,
  lowerUseServiceAuth,
  normalizeServiceSourceFrom,
  registerNativeOperationDispatcher,
  retry,
  service,
  serviceSourceKinds,
  splitAndValidateHeaders,
  timeout,
  useService,
} from "../src/services-public";

// Verify Capability App facade stays strictly isolated from service authoring helpers and legacy v2 exports.
test("capability-public and root index do not leak service authoring or legacy v2 helpers", () => {
  const disallowed = [
    "auth",
    "defineServiceSource",
    "service",
    "useService",
    "cache",
    "retry",
    "timeout",
    "useBucket",
    "useMcp",
    "useSdk",
    "useConnect",
    "useWebhook",
  ];
  for (const key of disallowed) {
    assert.equal(key in capabilityPublic, false, `capability-public must not export ${key}`);
    assert.equal(key in rootIndex, false, `index must not export ${key}`);
  }
  assert.deepEqual(Object.keys(capabilityPublic).sort(), ["app", "useFunction", "usePii"]);
});

// Verify multi-surface defineServiceSource normalization, sorting, and error rejection.
test("defineServiceSource normalizes single-surface, multi-surface, ownerTeam, public, after, and cache", () => {
  const multi = defineServiceSource("acme-billing", {
    ownerTeam: "team-billing",
    public: false,
    from: { mcp: "https://mcp.acme.example", openapi: "./billing.yaml", a2a: "./agent.json" },
    headers: { "X-Api-Version": "2026-01" },
    after: [{ kind: "pii", fields: { email: true }, mcpOnly: true }],
    cache: "5m",
  });
  assert.equal(multi.kind, "service_source");
  assert.equal(multi.name, "acme-billing");
  assert.equal(multi.ownerTeam, "team-billing");
  assert.equal(multi.public, false);
  assert.deepEqual(multi.from, { kind: "openapi", location: "./billing.yaml" });
  // Attachments sort deterministically regardless of property declaration order.
  assert.deepEqual(multi.attach, [
    { kind: "a2a", location: "./agent.json" },
    { kind: "mcp", location: "https://mcp.acme.example" },
  ]);
  assert.deepEqual(serviceSourceKinds(normalizeServiceSourceFrom({ mcp: "https://mcp", openapi: "./a.yaml" })), ["openapi", "mcp"]);
  assert.deepEqual(multi.defaultHeaders, { "X-Api-Version": "2026-01" });
  assert.equal(multi.afterHooks?.length, 1);
  assert.equal(multi.cache, "5m");

  // Reject multi-surface sources with zero or two endpoint contracts.
  assert.throws(() => defineServiceSource("bad-attach", { from: { a2a: "./a.json", mcp: "./m.json" } }), /exactly one endpoint contract/);
  assert.throws(() => defineServiceSource("bad-two", { from: { openapi: "./a.yaml", graphql: "./g.graphql" } }), /exactly one endpoint contract/);
  // Reject invalid ownerTeam slugs, non-boolean public flags, and invalid after/cache fields fail-closed.
  assert.throws(() => defineServiceSource("bad-team", { ownerTeam: "../evil", from: { openapi: "./a.yaml" } }), /Invalid Fused app ownerTeam/);
  assert.throws(() => defineServiceSource("bad-pub", { public: "true" as unknown as boolean, from: { openapi: "./a.yaml" } }), /boolean/);
  assert.throws(() => defineServiceSource("bad-after", { after: ["not-an-object"], from: { openapi: "./a.yaml" } }), /plain hook descriptor/);
  assert.throws(() => defineServiceSource("bad-cache", { cache: {}, from: { openapi: "./a.yaml" } }), /non-empty config object/);
});

// Verify auth lowering for keyed maps, OAuth2 PKCE, OIDC derivation, security tuples, and useService selectors.
test("auth lowering enforces canonical Registry shapes and strict useService selector allowlists", () => {
  const oauth = lowerAuthPolicy({
    oauth2: {
      name: "acme_oauth",
      pkceRequired: true,
      scopesDelimiter: "space",
      tokenEndpointAuthMethod: "client_secret_post",
      flows: {
        authorizationCode: {
          authorizationUrl: "https://auth.acme.example/authorize",
          tokenUrl: "https://auth.acme.example/token",
          scopes: { "invoices:read": "Read" },
        },
      },
    },
  });
  assert.equal(oauth.authConfigs.length, 1);
  assert.equal(oauth.authConfigs[0].type, "oauth2");
  assert.equal(oauth.authConfigs[0].pkce_required, true);
  assert.deepEqual(oauth.securityRequirements, [{ schemes: [{ scheme: "acme_oauth", scopes: [] }] }]);

  const oidc = lowerAuthPolicy({ oidc: { issuerUrl: "https://idp.acme.example/" } });
  assert.equal(oidc.authConfigs[0].open_id_connect_url, "https://idp.acme.example/.well-known/openid-configuration");

  const basic = lowerAuthPolicy({ basic: { emptyPassword: true } });
  assert.equal(basic.authConfigs[0].basic_password_mode, "empty");

  assert.deepEqual(lowerUseServiceAuth({ type: "oauth2", name: "acme_oauth" }), { type: "oauth2", name: "acme_oauth" });
  assert.deepEqual(lowerUseServiceAuth({ ref: "acme_oauth" }), { ref: "acme_oauth" });
  assert.deepEqual(lowerUseServiceAuth({ type: "none" }), { mode: "none" });
  assert.deepEqual(lowerUseServiceAuth({ mode: "apiKey", in: "header", paramName: "X-Custom" }), {
    mode: "apiKey",
    location: "header",
    keyName: "X-Custom",
  });
  assert.deepEqual(lowerUseServiceAuth({ type: "http", scheme: "bearer" }), { type: "http", scheme: "bearer" });

  // Forged fields, unschemed http, blank refs, and unknown security scheme references fail closed.
  assert.throws(() => lowerUseServiceAuth({ type: "http" }), /requires scheme/);
  assert.throws(() => lowerUseServiceAuth({ ref: "a", extra: true }), /cannot be combined/);
  assert.throws(() => lowerUseServiceAuth({ mode: "none", name: "x" }), /cannot be combined/);
  assert.throws(() => lowerAuthPolicy({ bearer: true }, [["missing"]]), /unknown auth scheme/);
});

// Verify strict header validation blocks protected headers, auth smuggling, CRLF, secret literals, and bad templates.
test("header validation rejects protected, auth-smuggling, CRLF, secret-literal, and disallowed templates", () => {
  const split = splitAndValidateHeaders({
    "X-Api-Version": "2026-01",
    "X-Region": "${bucket.values.REGION}",
    "X-Cloud-Id": "${resource.cloudId}",
    Authorization: "Bearer secret",
    "X-Api-Key": "raw-key",
    "X-Bad-CRLF": "ok\r\nX-Injected: 1",
    "X-Secret-Leak": "sk_live_1234567890abcdef",
    "X-Bad-Template": "${process.env.HOME}",
  });
  assert.deepEqual(split.defaultHeaders, { "X-Api-Version": "2026-01" });
  assert.deepEqual(split.dynamicHeaders, {
    "X-Region": "${bucket.values.REGION}",
    "X-Cloud-Id": "${resource.cloudId}",
  });
  assert.equal(split.errors.length, 5);

  // defineServiceSource strictly forbids dynamic templates because contract imports only carry static defaults.
  assert.throws(
    () => defineServiceSource("acme-dyn", { from: { openapi: "./a.yaml" }, headers: { "X-Region": "${bucket.values.REGION}" } }),
    /static string literals/,
  );
});

// Verify end-to-end Token-Centric v1 service() authoring matching fused-demo/fused/services/acme-billing.ts.
test("service() composes ownerTeam, public, useService, per-operation cache/retry/timeout, and clearedBy handles", () => {
  const def = service("acme-billing-managed", { version: "1.0.1", ownerTeam: "team-billing", public: false }, () => {
    const billing = useService("acme-billing@1.0.0", {
      auth: { type: "oauth2", name: "acme_oauth" },
      headers: {
        "X-Billing-Profile": "managed",
        "X-Tenant-Region": "${bucket.values.REGION}",
      },
      policies: [timeout("20s")],
    });
    billing.getInvoice.use(cache("5m", { stale: "10m", clearedBy: [billing.createRefund], scope: "tenant" }), retry(3));
    billing.listInvoices.use(retry(2), timeout("15s"));
    return billing;
  });

  assert.equal(def.kind, "service");
  assert.equal(def.name, "acme-billing-managed");
  assert.equal(def.version, "1.0.1");
  assert.equal(def.ownerTeam, "team-billing");
  assert.equal(def.public, false);
  assert.equal(def.services.length, 1);
  // Operation-scoped and useService-scoped policies must not leak into top-level service policies.
  assert.equal(def.policies.length, 0);

  const billing = def.services[0];
  assert.equal(billing.ref, "acme-billing");
  assert.equal(billing.version, "1.0.0");
  assert.deepEqual(billing.authPolicy, { type: "oauth2", name: "acme_oauth" });
  assert.deepEqual(billing.defaultHeaders, { "X-Billing-Profile": "managed" });
  assert.deepEqual(billing.dynamicHeaders, { "X-Tenant-Region": "${bucket.values.REGION}" });
  assert.equal(isNativeOperationRef(billing.getInvoice), true);
  assert.equal(billing.getInvoice, billing.getInvoice);
  // Prototype and thenable keys stay undefined on the ServiceRef proxy.
  assert.equal((billing as Record<string, unknown>).then, undefined);
  assert.equal((billing as Record<string, unknown>).__proto__, undefined);
  assert.equal((billing as Record<string, unknown>).constructor, undefined);

  const opPolicies = billing.operationPolicies!;
  assert.equal(opPolicies.getInvoice.length, 2);
  assert.deepEqual(opPolicies.getInvoice[0], {
    category: "cache",
    ttlMs: 300_000,
    staleMs: 600_000,
    key: [],
    clearedBy: ["createRefund"],
    scope: "tenant",
  });
  assert.deepEqual(opPolicies.listInvoices, [
    { category: "retry", attempts: 2 },
    { category: "timeout", durationMs: 15_000 },
  ]);

  // Late mutation after service() freezes the build context fails closed.
  assert.throws(() => billing.getInvoice.use(opPolicies.listInvoices[0]), /frozen/);
  // Calling policy helpers outside service() setup also fails closed.
  assert.throws(() => retry(1), /inside service\(\) setup/);
});

// Verify 2-arg service() form, team/ownerTeam conflict detection, policy bounds, and setup invocation guard.
test("service() enforces 2-arg form, ownerTeam conflicts, policy bounds, and setup execution guards", async () => {
  const minimal = service("acme-simple", { version: "1.0.0", ownerTeam: "team-core", public: true });
  assert.equal(minimal.exports, undefined);
  assert.equal(minimal.ownerTeam, "team-core");
  assert.equal(minimal.public, true);

  // Conflicting ownerTeam vs legacy team options fail closed.
  assert.throws(
    () => service("acme-conflict", { version: "1.0.0", ownerTeam: "team-a", team: "team-b" }),
    /conflicts with opts\.team/,
  );

  // Policy bounds enforce ceilings and reject setup-time live invocation.
  assert.throws(
    () => service("bad-retry", { version: "1.0.0" }, () => retry(MAX_RETRY_ATTEMPTS + 1)),
    /retry attempts/,
  );
  assert.throws(
    () => service("bad-timeout", { version: "1.0.0" }, () => timeout(MAX_TIMEOUT_MS + 1)),
    /timeout/,
  );
  assert.throws(
    () => service("bad-cache", { version: "1.0.0" }, () => cache(MAX_CACHE_TTL_MS + 1)),
    /cache ttl/,
  );

  let capturedHandle: any;
  service("inv-check", { version: "1.0.0" }, () => {
    const svc = useService("acme-billing@1.0.0");
    capturedHandle = svc.getInvoice;
    return svc;
  });
  // Invoking without a registered host bridge fails closed cleanly.
  registerNativeOperationDispatcher(null);
  await assert.rejects(() => capturedHandle({ id: "inv_1" }), /host bridge is unavailable/);
});

// Verify all 6 auth.* builders produce frozen tagged declarations that lower identically to plain objects.
test("auth.* builders cover bearer, basic, apiKey, oauth2, oidc, and mtls for single and array declarations", () => {
  assert.equal(Object.isFrozen(auth), true);

  // Zero-arg parameterless builders emit minimal frozen tagged declarations.
  const bareBearer = auth.bearer();
  const bareBasic = auth.basic();
  const bareMtls = auth.mtls();
  assert.deepEqual(bareBearer, { type: "bearer" });
  assert.deepEqual(bareBasic, { type: "basic" });
  assert.deepEqual(bareMtls, { type: "mtls" });
  assert.equal(Object.isFrozen(bareBearer), true);
  assert.equal(Object.isFrozen(bareBasic), true);
  assert.equal(Object.isFrozen(bareMtls), true);

  // Parameterized builders retain all scheme options and lower identically to plain-object declarations.
  const oauthBuilder = auth.oauth2({
    name: "acme_oauth",
    pkceRequired: true,
    scopesDelimiter: "space",
    tokenEndpointAuthMethod: "client_secret_post",
    flows: {
      authorizationCode: {
        authorizationUrl: "https://auth.acme.example/authorize",
        tokenUrl: "https://auth.acme.example/token",
        scopes: { "invoices:read": "Read" },
      },
    },
  });
  const apiKeyPrimary = auth.apiKey({ name: "hdr_key", in: "header", paramName: "X-Acme-Key" });
  const apiKeyCompat = auth.apiKey({ name: "qry_key", location: "query", keyName: "api_key" });
  const basicEmpty = auth.basic({ name: "key_basic", emptyPassword: true });
  const mtlsNamed = auth.mtls({ name: "client_cert" });

  assert.deepEqual(lowerServiceSourceAuth(bareBearer), {
    authConfigs: [{ name: "bearer_0", type: "http", scheme: "bearer" }],
    securityRequirements: [{ schemes: [{ scheme: "bearer_0", scopes: [] }] }],
  });
  assert.deepEqual(lowerServiceSourceAuth(basicEmpty), lowerServiceSourceAuth({ basic: { name: "key_basic", emptyPassword: true } }));
  assert.deepEqual(lowerServiceSourceAuth(apiKeyPrimary), lowerServiceSourceAuth({ apiKey: { name: "hdr_key", in: "header", paramName: "X-Acme-Key" } }));
  assert.deepEqual(lowerServiceSourceAuth(apiKeyCompat), {
    authConfigs: [{ name: "qry_key", type: "apiKey", location: "query", key_name: "api_key" }],
    securityRequirements: [{ schemes: [{ scheme: "qry_key", scopes: [] }] }],
  });
  assert.deepEqual(lowerServiceSourceAuth(mtlsNamed), lowerServiceSourceAuth({ mtls: { name: "client_cert" } }));

  // Multi-scheme arrays compose builders in author order and match explicit security tuples.
  const multi = lowerServiceSourceAuth([oauthBuilder, auth.bearer({ name: "fallback_bearer" })], [
    { acme_oauth: ["invoices:read"] },
    ["fallback_bearer"],
  ]);
  assert.equal(multi.authConfigs.length, 2);
  assert.equal(multi.authConfigs[0].name, "acme_oauth");
  assert.equal(multi.authConfigs[1].name, "fallback_bearer");
  assert.deepEqual(multi.securityRequirements, [
    { schemes: [{ scheme: "acme_oauth", scopes: ["invoices:read"] }] },
    { schemes: [{ scheme: "fallback_bearer", scopes: [] }] },
  ]);
});

// Verify auth.oidc discovery URL precedence, defineServiceSource integration, and useService compatibility.
test("auth.oidc supports issuerUrl, openIdConnectUrl, discoveryUrl, and url across defineServiceSource and useService", () => {
  const viaIssuer = lowerServiceSourceAuth(auth.oidc({ name: "my_oidc", issuerUrl: "https://auth.example.com/" }));
  assert.deepEqual(viaIssuer, lowerServiceSourceAuth({ oidc: { name: "my_oidc", issuerUrl: "https://auth.example.com/" } }));
  assert.equal(viaIssuer.authConfigs[0].open_id_connect_url, "https://auth.example.com/.well-known/openid-configuration");

  const viaExplicit = lowerServiceSourceAuth(
    auth.oidc({
      name: "explicit_oidc",
      openIdConnectUrl: "https://auth.example.com/custom-discovery",
      issuerUrl: "https://ignored.example.com",
    }),
  );
  assert.equal(viaExplicit.authConfigs[0].open_id_connect_url, "https://auth.example.com/custom-discovery");

  const viaDiscovery = lowerServiceSourceAuth(auth.oidc({ discoveryUrl: "https://auth.example.com/disc" }));
  assert.equal(viaDiscovery.authConfigs[0].open_id_connect_url, "https://auth.example.com/disc");

  const viaUrl = lowerServiceSourceAuth(auth.oidc({ url: "https://auth.example.com/oidc-meta" }));
  assert.equal(viaUrl.authConfigs[0].open_id_connect_url, "https://auth.example.com/oidc-meta");

  // defineServiceSource accepts single auth.* builders and multi-scheme arrays cleanly.
  const src = defineServiceSource("oidc-svc", {
    from: { openapi: "./oidc.yaml" },
    auth: auth.oidc({ name: "svc_oidc", issuerUrl: "https://idp.example.com" }),
  });
  assert.equal(src.authPolicy?.authConfigs[0].type, "openIdConnect");
  assert.equal(src.authPolicy?.authConfigs[0].open_id_connect_url, "https://idp.example.com/.well-known/openid-configuration");

  // useService accepts auth.* builders both as direct selectors (bearer/mtls) and full declarations (oidc/array).
  const svcDef = service("builder-consumer", { version: "1.0.0" }, () => {
    const a = useService("svc-a@1.0.0", { auth: auth.bearer({ name: "a_bearer" }) });
    const b = useService("svc-b@1.0.0", { auth: auth.oidc({ name: "b_oidc", discoveryUrl: "https://idp.example.com/disc" }) });
    const c = useService("svc-c@1.0.0", { auth: [auth.basic(), auth.mtls()] });
    return { a, b, c };
  });
  assert.deepEqual(svcDef.services[0].authPolicy, { type: "bearer", name: "a_bearer" });
  assert.equal((svcDef.services[1].authPolicy as { authConfigs: Array<{ open_id_connect_url?: string }> }).authConfigs[0].open_id_connect_url, "https://idp.example.com/disc");
  assert.equal((svcDef.services[2].authPolicy as { authConfigs: unknown[] }).authConfigs.length, 2);
});

// Verify all auth.* builders fail closed on invalid options, missing required config, or forged type overrides.
test("auth.* builders fail closed on invalid arguments and conflicting type overrides", () => {
  assert.throws(() => auth.bearer(null as unknown as undefined), /plain object/);
  assert.throws(() => auth.bearer("tok" as unknown as undefined), /plain object/);
  assert.throws(() => auth.bearer([] as unknown as undefined), /plain object/);
  assert.throws(() => auth.bearer({ type: "basic" } as unknown as undefined), /cannot override type/);
  assert.throws(() => auth.bearer({ scheme: "basic" } as unknown as undefined), /scheme must be "bearer"/);
  assert.throws(() => auth.basic({ type: "bearer" } as unknown as undefined), /cannot override type/);
  assert.throws(() => auth.basic({ scheme: "bearer" } as unknown as undefined), /scheme must be "basic"/);
  assert.throws(() => auth.mtls({ type: "oidc" } as unknown as undefined), /cannot override type/);

  assert.throws(() => (auth.apiKey as () => unknown)(), /requires an options object/);
  assert.throws(() => auth.apiKey({ type: "bearer", in: "header", paramName: "X-Key" } as unknown as Parameters<typeof auth.apiKey>[0]), /cannot override type/);
  assert.throws(() => auth.apiKey({ in: "body", paramName: "X-Key" } as unknown as Parameters<typeof auth.apiKey>[0]), /requires in/);
  assert.throws(() => auth.apiKey({ in: "header", paramName: "   " }), /non-empty paramName/);

  assert.throws(() => (auth.oauth2 as () => unknown)(), /requires an options object/);
  assert.throws(() => auth.oauth2({ flows: {} }), /at least one flow/);
  assert.throws(() => auth.oauth2({ type: "oidc", flows: { implicit: {} } } as unknown as Parameters<typeof auth.oauth2>[0]), /cannot override type/);

  assert.throws(() => (auth.oidc as () => unknown)(), /requires an options object/);
  assert.throws(() => auth.oidc({ name: "no_url" } as unknown as Parameters<typeof auth.oidc>[0]), /requires one of openIdConnectUrl/);
  assert.throws(() => auth.oidc({ issuerUrl: "   " }), /requires one of openIdConnectUrl/);
  assert.throws(() => auth.oidc({ type: "oauth2", issuerUrl: "https://auth.example.com" } as unknown as Parameters<typeof auth.oidc>[0]), /cannot override type/);
});

// Verify declarative workspace/service options (serviceId, versions, executionPolicy, connectionProfiles, deprecations) on service().
test("service() accepts declarative serviceId, versions, executionPolicy, connectionProfiles, and deprecations without requiring from", () => {
  const def = service("stripe", {
    serviceId: "00000000-0000-4000-8000-000000000001",
    ownerTeam: "team-payments",
    public: true,
    versions: [
      "2026-08-01",
      {
        version: "2026-09-30.endive",
        serviceVersionId: "10000000-0000-4000-8000-000000000001",
        public: false,
        executionPolicy: { timeoutMs: 30_000, baseUrl: "https://api.stripe.com" },
        connectionProfiles: [{ authType: "oauth", profile: { auth_type: "oauth", oauth2_flow: "authorizationCode" } }],
      },
    ],
    executionPolicy: { public: true, timeoutMs: 45_000, serverVariables: { region: "us" } },
    connectionProfiles: [{ auth_type: "oauth", reset: true }],
    deprecations: [{ version: "2026-08-01", deletionDate: "2026-12-31", reason: "Upgrade to endive" }],
  });

  assert.equal(def.kind, "service");
  assert.equal(def.name, "stripe");
  assert.equal(def.serviceId, "00000000-0000-4000-8000-000000000001");
  assert.equal(def.version, undefined);
  assert.equal(def.versions?.length, 2);
  assert.equal(def.executionPolicy?.timeoutMs, 45_000);
  assert.equal(def.connectionProfiles?.length, 1);
  assert.equal(def.deprecations?.length, 1);

  // Blank explicit version or serviceId strings still fail closed.
  assert.throws(() => service("stripe", { version: "   " }), /service opts\.version/);
  assert.throws(() => service("stripe", { serviceId: "  " }), /service opts\.serviceId/);
});
