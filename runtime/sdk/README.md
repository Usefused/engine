# Fused Runtime (`@fused/runtime`)

`@fused/runtime` is the zero-dependency universal HTTP runtime SDK and declarative Grant authoring library for Fused Engine. It targets Engine's single `/v1/*` runtime surface using standard Web APIs (`fetch`, `Headers`, `AbortController`, `ReadableStream`, `TextEncoder`, `TextDecoder`, `URL`, `crypto.randomUUID`), with zero runtime npm dependencies.

Both `@fused/runtime` and `@fused/runtime/http` expose the HTTP runtime client, OIDC authentication providers, and TypeScript types; `@fused/runtime` additionally exports `grant(...)` and `trust.*` builders for declarative `fused/grants/*.ts` authoring.

## Installation

Download the Engine-built npm archive with `fused-cli`, then install it in your project (requires Node 24+):

```sh
fused-cli app runtime-client --out ./vendor
npm install ./vendor/fused-runtime/fused-runtime-0.1.0.tgz
```

The tarball contains compiled ESM JavaScript and TypeScript declarations with zero runtime dependencies.

## Zero-Secret OIDC Authentication (Recommended)

Use `auth: oidc({ grant })` so workloads hold **zero static Fused secrets**. The SDK obtains short-lived workload OIDC assertions, exchanges them via `POST /v1/tokens/exchange` for short-lived revocable opaque runtime tokens (`fused-tok-...`), stores tokens strictly inside private closures, proactively refreshes in the background (`refreshLead = min(60s, floor(ttl * 0.20))`, `hardFloor = min(10s, floor(ttl * 0.05))`), coalesces concurrent cold-start refreshes with singleflight, and performs at most one bounded `401` re-exchange retry.

```ts
import { createFused, oidc } from '@fused/runtime';

// Auto-detects workload identity in order:
// 1. Kubernetes projected ServiceAccount token file
// 2. GitHub Actions OIDC env vars
// 3. GCP instance metadata identity endpoint
// 4. AWS_WEB_IDENTITY_TOKEN_FILE (EKS Pod Identity / IRSA)
// 5. Local `fused-cli grant mint` (loopback or FUSED_ALLOW_CLI_DEV_AUTH=1 only)
const fused = createFused({
  engineUrl: process.env.FUSED_ENGINE_URL!,
  auth: oidc({ grant: 'checkout-backend' }),
});

// Call native service operations ("service:op") and App functions ("app:fn")
// using one uniform flat-catalog standard returning a discriminated ExecutionReceipt.
const invoiceRes = await fused.call('acme-billing:getInvoice', { invoiceId: 'inv_123' });
if (invoiceRes.status !== 'completed') {
  throw new Error(invoiceRes.error?.message ?? invoiceRes.status);
}

const refundRes = await fused.call(
  'billing-ops:refundInvoice',
  { invoiceId: invoiceRes.output.id, reason: 'duplicate_charge' },
  {
    selector: {
      endUserRef: 'cust_42',
      authName: 'acme_oauth',
      returnUrl: 'https://app.example/oauth/done',
    },
    pagination: { maxPages: 3 },
    waitSeconds: 10,
  },
);
if (refundRes.status === 'action_required') {
  // Send the end user to refundRes.actionRequired.authorizeUrl, then resume with fused.executions.rerun(...)
} else if (refundRes.status === 'completed') {
  console.log(refundRes.output);
} else if (refundRes.status === 'failed') {
  console.error(refundRes.error.code, refundRes.error.message);
}
```

### Built-in Assertion Adapters

Pass an explicit `assertion` adapter into `oidc({ grant, assertion, ... })` (or pass `cliDevAuth({ grant })` directly as `auth` in local development):

| Adapter | Source & Security Guardrails |
| --- | --- |
| `k8sServiceAccount({ path? })` | Reads a projected Kubernetes ServiceAccount JWT file fresh on every refresh (checks `/var/run/secrets/tokens/fused-oidc` first, then `/var/run/secrets/kubernetes.io/serviceaccount/token`). Validates bounded printable ASCII (`<= 8192` bytes). |
| `githubActions({ audience?, requestUrl?, requestToken?, fetch? })` | Requests a short-lived JWT from `ACTIONS_ID_TOKEN_REQUEST_URL` using `ACTIONS_ID_TOKEN_REQUEST_TOKEN` with `?audience=<engineUrl>`. Enforces HTTPS, no redirects, 32 KiB response cap, and 10s timeout. |
| `gcpMetadata({ audience?, fetch? })` | Fetches an identity JWT from the hardcoded link-local endpoint `http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity?audience=<audience>&format=full` with `Metadata-Flavor: Google`, no redirects, and bounded reads. |
| `awsWebIdentity({ tokenFile? })` | Re-reads `AWS_WEB_IDENTITY_TOKEN_FILE` (or explicit `tokenFile`) fresh on every refresh for EKS Pod Identity / IRSA with zero AWS SDK dependencies. |
| `cliDevAuth({ grant?, binaryPath? })` | Local-dev-only adapter invoking `fused-cli grant mint <grant> --json` via `execFile` (no shell). Disabled for non-loopback `engineUrl` unless `FUSED_ALLOW_CLI_DEV_AUTH=1` is set. Cannot be combined with `narrow` or `actorToken`. |
| `custom(({ audience, signal }) => jwt)` | Arbitrary sync/async workload assertion supplier (SPIRE, Vault OIDC, Okta, test doubles) with `AbortSignal` propagation and wire token validation. |

```ts
import {
  awsWebIdentity,
  cliDevAuth,
  createFused,
  custom,
  gcpMetadata,
  githubActions,
  k8sServiceAccount,
  oidc,
} from '@fused/runtime';

// Explicit Kubernetes projected ServiceAccount + end-user actorToken + narrowing
const agentClient = createFused({
  engineUrl: 'https://engine.acme.internal',
  auth: oidc({
    grant: 'support-triage-agent',
    assertion: k8sServiceAccount({ path: '/var/run/secrets/tokens/fused-oidc' }),
    actorToken: () => currentUserIdToken(),
    narrow: {
      allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
      transports: ['runtime'],
      expiresIn: 300,
      rateLimitRpm: 20,
    },
  }),
});

// Explicit GitHub Actions, GCP, AWS, local CLI dev, or custom SPIRE/Vault adapters:
const ci = createFused({ engineUrl: 'https://engine.acme.internal', auth: oidc({ grant: 'release', assertion: githubActions() }) });
const gcp = createFused({ engineUrl: 'https://engine.acme.internal', auth: oidc({ grant: 'worker', assertion: gcpMetadata() }) });
const aws = createFused({ engineUrl: 'https://engine.acme.internal', auth: oidc({ grant: 'worker', assertion: awsWebIdentity() }) });
const dev = createFused({ engineUrl: 'http://127.0.0.1:8081', auth: cliDevAuth({ grant: 'dev-grant' }) });
const spire = createFused({
  engineUrl: 'https://engine.acme.internal',
  auth: oidc({
    grant: 'mesh-service',
    assertion: custom(async ({ audience, signal }) => fetchSpireJwt(audience, signal)),
  }),
});
```

> **Break-glass static tokens:** `createFused({ engineUrl, token })` remains supported when an Execution Grant explicitly enables `allowStaticTokens: true`. Supplying both `auth` and `token` throws synchronously.

## One-Off Token Minting, Substitute Delegation & Event Streams

### One-off narrowed token minting (`fused.auth.mint`)

Mint a narrowed short-lived token (for example to hand off to an `/mcp` agent session acting on behalf of a verified end user) without mutating the client's cached session token:

```ts
const mcpCred = await fused.auth.mint({
  allow: ['acme-billing:getInvoice'],
  transports: ['mcp'],
  actorToken: req.userIdToken,
  expiresIn: 300,
  rateLimitRpm: 20,
});
```

### Depth-1 substitute token delegation (`fused.tokens.createSubstitute`)

When a Grant enables `canDelegate: true`, a depth-0 token can derive a depth-1 narrowed substitute token (`canDelegate: false`) via `POST /v1/tokens/substitute`:

```ts
const substitute = await fused.tokens.createSubstitute({
  name: 'triage-agent-session-4821',
  allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
  versionPins: { 'acme-billing': '1.0.0' },
  events: [],
  transports: ['mcp'],
  bindings: [{ service: 'acme-billing', authName: 'acme_oauth', endUserRef: 'cust_42' }],
  expiresIn: 900,
  rateLimitRpm: 20,
  concurrencyLimit: 4,
});
```

### Async receipts, reruns & end-user OAuth connect (`fused.executions`, `fused.connect`)

```ts
const pending = await fused.call(
  'billing-ops:refundInvoice',
  { invoiceId: 'inv_123', reason: 'duplicate_charge' },
  { async: true, waitSeconds: 0 },
);

const latest = await fused.executions.get(pending.executionId, {
  readHandle: pending.readHandle,
});
const rerun = await fused.executions.rerun(pending.executionId, {
  readHandle: pending.readHandle,
});

// Optional explicit OAuth status check and connect session start (no bucket_id required)
const connStatus = await fused.connect.status({ service: 'github', endUserRef: 'user_42' });
if (!connStatus.connected) {
  const { authorizeUrl } = await fused.connect.start({
    service: 'github',
    endUserRef: 'user_42',
    returnUrl: 'https://app.example/integrations',
  });
  console.log(authorizeUrl);
}

const catalog = await fused.catalog();
```

### Inbound webhook event streaming (`fused.streamEvents`)

Subscribe to verified provider webhook events over Server-Sent Events (`GET /v1/events/stream`) using the client's auth session (or an explicit per-stream `auth` override):

```ts
const controller = new AbortController();

for await (const event of fused.streamEvents({
  events: ['github:push', 'acme-billing:invoice.paid'],
  lastEventId: savedCursor,
  signal: controller.signal,
})) {
  console.log(event.id, event.event, JSON.parse(event.data));
}
```

## Declarative Execution Grants (`grant` & `trust.*`)

Author GitOps-reviewed Execution Grants in `fused/grants/*.ts` using `grant(...)` and anti-confused-deputy `trust.{github, k8s, gcp, oidc}` builders, then apply with `fused-cli grant plan` and `fused-cli grant apply`:

```ts
// fused/grants/checkout-backend.ts
import { grant, trust } from '@fused/runtime';

export default grant('checkout-backend', {
  ownerTeam: 'team-checkout',
  bucket: 'prod-billing',
  allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
  events: ['acme-billing:invoice.paid'],
  transports: ['runtime', 'webhooks'],
  actorMode: 'none',
  defaultTtl: '10m',
  maxTtl: '15m',
  rateLimitRpm: 120,
  trust: [
    trust.github({
      name: 'prod-release-workflow',
      ownerId: '12345678',
      repo: 'acme-corp/checkout-api',
      env: 'production',
    }),
    trust.k8s({
      name: 'checkout-pod',
      provider: 'prod-eks',
      namespace: 'payments',
      serviceAccount: 'checkout-worker',
    }),
    trust.gcp({
      name: 'billing-cloudrun',
      email: 'billing-worker@acme-prod.iam.gserviceaccount.com',
    }),
    trust.oidc({
      name: 'okta-orchestrator',
      provider: 'corp-okta',
      claims: { sub: '00u1234567890' },
      claimRules: [{ claim: 'groups', op: 'contains', value: 'eng-payments-prod' }],
      actorProvider: 'customer-oidc',
      actorClaimKey: 'sub',
    }),
  ],
});
```

All `trust.*` builders enforce Engine's fail-closed anti-confused-deputy rules locally at authoring time (immutable `ownerId`/`repoId` for GitHub, both `namespace` and `serviceAccount` without wildcards for Kubernetes, `sub` or verified `email` for GCP, non-regex operators `eq | in | contains | prefix | exists`).

## Static Type Sync (`fused-cli grant sync`)

Generate compile-time flat-catalog autocomplete and strict input/output types directly from your Execution Grant (zero static tokens required):

```sh
# Emits fused/generated/index.d.ts augmenting `declare module "@fused/runtime"`
fused-cli grant sync checkout-backend --language typescript

# Verify no catalog drift in CI without writing files
fused-cli grant sync checkout-backend --language typescript --check
```

## Security & Runtime Invariants

- **TLS required:** `engineUrl` must use `https:`. Plaintext `http:` is rejected except for explicit loopback IP literals (`127.x.x.x` and `::1`). Embedded credentials, query strings, fragments, and non-root paths are rejected.
- **No redirects:** All requests enforce `redirect: 'manual'` / `redirect: 'error'` and fail closed on 3xx responses so bearer tokens and OIDC assertions can never be forwarded across origins.
- **Closure-only secrets & sanitized errors:** Cached minted opaque tokens (`fused-tok-...` / `fused-sub-...`) and static tokens live strictly in private closures and never appear in client properties, `JSON.stringify`, or `FusedRuntimeError` (which exposes only bounded `code`, `status`, `retryable`, and safe `executionId`).
- **No silent replay:** `Idempotency-Key` is auto-generated per execution via `crypto.randomUUID()` unless supplied explicitly or opted out with `idempotency: false`. Ambiguous network failures never auto-retry.

## Development & Packaging

Run tests and build the release tarball from `engine-release/runtime/sdk`:

```sh
npm ci && npm test
npm run pack
```

`npm run pack` writes `dist/package/fused-runtime-0.1.0.tgz` and `dist/package/manifest.json` with SHA-256 provenance digests.
