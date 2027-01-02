# Execution Grants & OIDC Token Minting

Fused separates **long-lived, reviewed authorization** (**Execution Grants**) from **short-lived, revocable bearer credentials** (**opaque tokens `fused-tok-...` and depth-1 substitutes `fused-sub-...`**). By default, workloads, CI pipelines, backends, and agent orchestrators store **zero static Fused secrets**: they exchange native OIDC assertions at `POST /v1/tokens/exchange` for 5–15 minute revocable opaque runtime tokens.

## Execution Grants (`fused_execution_grants`)

An Execution Grant is a workspace authority object defining everything a caller may invoke across Fused's single runtime surface (`POST /v1/execute`, `POST /mcp`, `GET /v1/catalog`, `POST /v1/connect/*`, `GET /v1/events/stream`):

- **Durable identity & fencing:** Each Grant owns a stable `principal_id` (preserving `Idempotency-Key` deduplication and `GET /v1/executions/{id}` continuity across short-lived token rotations) and a monotonic `grant_rev` integer (used for instant-kill fencing).
- **Surface-qualified flat-catalog scope:** `allowed_operations` covers every surface under one consistent grammar:
  - Primary API contracts (OpenAPI, GraphQL, Postman, Google Discovery) and Fused Apps: `<service>:<operation>` / `<app>:<function>` (for example `acme-billing:getInvoice`, `billing-ops:refundInvoice`)
  - Upstream MCP tools/resources/prompts: `<service>/mcp:<operation>` or `@<provider>/<slug>/mcp:<operation>` (for example `github/mcp:get_me`)
  - A2A agent actions: `<service>/a2a:<action>` (`sendMessage`, `getTask`, `cancelTask`, for example `dispute-agent/a2a:sendMessage`)
  - Surface-scoped wildcards narrow monotonically: `<service>:*` covers `<service>:*`, `<service>/mcp:*`, and `<service>/a2a:*`, and can be narrowed to `<service>/mcp:*` or `<service>/a2a:*`.
- **Events, transports & version pins:** `allowed_events` (`service:event` or `service/webhook_name:event`), `allowed_transports` (`runtime`, `mcp`, `webhooks`), and optional `version_pins` keyed strictly on the base `<service>` slug (`acme-billing@1` or `acme-billing@1.0.0`).
- **Bucket bindings:** Default `bucket` plus optional per-service `service_buckets` and `webhook_buckets` maps keyed strictly on the base `<service>` slug (enabling org-level shared webhook buckets via `bucket.webhooks.subscribe` without granting outbound API credentials).
- **End-user, quota & delegation policy:** `binding_mode` (`dynamic` | `fixed`), `actor_mode` (`none` | `optional` | `required`), `default_ttl_sec` / `max_ttl_sec` (`60..3600`), `cap_ttl_to_subject_exp`, `rate_limit_rpm`, `concurrency_limit`, `can_delegate` (default `false`), `allow_developer_mint` (default `true` from `grant init`), and `allow_static_tokens` (default `false`).

### Declarative GitOps & CLI authoring

Scaffold a declarative Grant with `fused-cli grant init <name>` (creating `fused/grants/<name>.ts`) and configure it using `grant(...)` and `trust.{github, k8s, gcp, oidc}` from `@fused/runtime`. Use `fused-cli find --grant <name>` to browse workspace REST, bucket-synced MCP, A2A, and App operations interactively (`Space` to multi-select) and write selections directly into `allow: [...]`:

```ts
// fused/grants/checkout-backend.ts
import { grant, trust } from '@fused/runtime';

export default grant('checkout-backend', {
  ownerTeam: 'team-checkout',
  bucket: 'prod-billing',
  serviceBuckets: {
    github: 'github-oauth',
  },
  allow: [
    'acme-billing:getInvoice',
    'billing-ops:refundInvoice',
    'github:get_me',
    'github/mcp:get_me',
    'dispute-agent/a2a:sendMessage',
  ],
  transports: ['runtime', 'mcp'],
  actorMode: 'optional',
  defaultTtl: '10m',
  maxTtl: '15m',
  rateLimitRpm: 120,
  concurrencyLimit: 10,
  trust: [
    trust.k8s({
      name: 'checkout-pod',
      provider: 'prod-eks',
      namespace: 'payments',
      serviceAccount: 'checkout-worker',
      actorProvider: 'customer-oidc',
      actorClaimKey: 'sub',
    }),
  ],
});
```

Validate, plan, apply, and inspect Grants with `fused-cli grant`:

```bash
fused-cli grant init checkout-backend --bucket prod-billing --allow acme-billing:getInvoice,billing-ops:refundInvoice
fused-cli find --grant checkout-backend
fused-cli grant validate checkout-backend
fused-cli grant plan checkout-backend
fused-cli grant apply checkout-backend
fused-cli grant list
fused-cli grant show checkout-backend
```

## Trusted OIDC Providers (`fused_oidc_providers`)

Workspace administrators (`access.manage`) register trusted external OIDC issuers once per workspace using `fused-cli grant provider` (or `POST /v1/oidc-providers`):

```bash
# Built-in presets (github-actions, gcp) or explicit issuers (K8s, Okta, Entra ID, AWS Cognito)
fused-cli grant provider add github-actions --preset github-actions
fused-cli grant provider add gcp --preset gcp
fused-cli grant provider add prod-eks \
  --issuer https://oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE \
  --usage workload \
  --network-policy public_only

# Dry-run SSRF-safe discovery and JWKS verification
fused-cli grant provider test prod-eks
```

Security invariants enforced by Engine's stdlib-only verifier (`internal/engine/oidcverify`):

- **Usage separation:** Each provider declares `usage` as `workload`, `actor`, or `both` so consumer user IdPs cannot authenticate backend workloads (or vice versa).
- **Asymmetric-only algorithms:** Only `RS256/384/512`, `PS256/384/512`, `ES256/384/512`, and `EdDSA` are permitted (default `RS256`, `ES256`, `EdDSA`). `none`, `HS*`, symmetric `"kty": "oct"`, and header key-injection fields (`jwk`, `jku`, `x5u`, `x5c`, `crit`) are rejected at both Go validation and PostgreSQL `CHECK` layers.
- **SSRF-hardened JWKS transport:** Three explicit `network_policy` modes — `public_only` (default, blocking RFC1918, loopback, link-local, CGNAT, and cloud IMDS), `pinned_ca_private` (private clusters with mandatory `ca_bundle_pem`, still blocking IMDS/link-local), and `static_jwks` (air-gapped, zero outbound HTTP). Redirects are unconditionally rejected and responses are capped at 256 KiB with bounded singleflight JWKS caching and 30-second forced-refresh throttling on unknown `kid`.
- **Anti-confused-deputy claim predicates:** Bindings use a non-regex closed operator set (`eq`, `in`, `contains`, `prefix` with mandatory trailing delimiter, `exists`) over literal `claim` keys or nested `path` arrays. Engine enforces strong identity pinning per ecosystem (immutable `repository_owner_id`/`repository_id` for GitHub Actions, both namespace and service account with zero wildcards for Kubernetes, `sub` or verified `email` for GCP, tenant-pinned issuers for Entra ID).

## Token Exchange (`POST /v1/tokens/exchange`) & Opaque Execution Tokens

`POST /v1/tokens/exchange` accepts both **RFC 8693** form encoding (`application/x-www-form-urlencoded`) and **Fused JSON** (`application/json`), guarded by per-IP and per-`(provider, grant)` rate limits and `Cache-Control: no-store`.

### RFC 8693 form mode

```http
POST /v1/tokens/exchange HTTP/1.1
Host: engine.acme.internal
Content-Type: application/x-www-form-urlencoded

grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Atoken-exchange
&resource=support-triage-agent
&subject_token=<workload_oidc_jwt>
&subject_token_type=urn%3Aietf%3Aparams%3Aoauth%3Atoken-type%3Ajwt
&actor_token=<optional_end_user_oidc_jwt>
&actor_token_type=urn%3Aietf%3Aparams%3Aoauth%3Atoken-type%3Ajwt
&requested_token_type=urn%3Afused%3Aparams%3Aoauth%3Atoken-type%3Aexecution_token
&scope=op%3Aacme-billing%3AgetInvoice+transport%3Amcp
```

### Ergonomic Fused JSON mode

Used by `@fused/runtime`, `fused-runtime`, and `github.com/Usefused/fused-go` for structured narrowing (`allow`, `version_pins`, `events`, `transports`, `bindings`, `expires_in`, `rate_limit_rpm`, `concurrency_limit`):

```http
POST /v1/tokens/exchange HTTP/1.1
Host: engine.acme.internal
Content-Type: application/json

{
  "grant": "support-triage-agent",
  "subject_token": "<workload_oidc_jwt>",
  "actor_token": "<optional_end_user_oidc_jwt>",
  "allow": ["acme-billing:getInvoice", "billing-ops:refundInvoice"],
  "transports": ["mcp"],
  "expires_in": 300,
  "rate_limit_rpm": 20
}
```

### Cryptographic `actor_token` end-user derivation

When `actor_mode` is `required` (recommended for user-facing agents) or `optional` with an `actor_token` supplied, Engine verifies the end-user OIDC JWT against the binding's `actor_provider_id`, audience, and `actor_claim_rules`, derives `end_user_ref` strictly from `actor_end_user_ref_claim` (default `sub`), resolves the matching OAuth connection inside the Grant's bound bucket, and binds it onto the minted opaque token (`binding_mode = 'fixed'`). Self-asserted `end_user_ref` overrides are rejected (`403 actor_binding_mismatch`).

### Opaque token architecture, cluster-wide quotas & depth-1 delegation

Engine issues **opaque, revocable secrets** (`fused-tok-...` for root tokens, `fused-sub-...` for depth-1 substitute tokens) hashed at rest in Engine and verified strictly server-side:

- **Zero policy leakage on the wire:** Opaque tokens never embed allowlists, bucket UUIDs, or workspace internals in client-readable payloads.
- **3-tier cluster-wide quota accounting (`FUSED_TOKEN_QUOTAS`):** `TokenQuotaLimiter` enforces `[token, parent, grant]` `rateLimitRpm` and `concurrencyLimit` ceilings atomically across all Engine replicas via NATS JetStream KV (`FUSED_TOKEN_QUOTAS`) so spawning many pods or sub-agent tokens can never multiply the Grant's RPM or concurrency budget.
- **Depth-1 sub-agent narrowing (`POST /v1/tokens/substitute`):** A depth-0 minted token from a Grant with `can_delegate = true` may call `POST /v1/tokens/substitute` (via `fused.tokens.createSubstitute(...)` in Runtime SDKs) to mint a strictly narrower depth-1 opaque substitute token (`fused-sub-...`, `can_delegate = false`). Depth-2 calls fail closed (`403 token_delegation_forbidden`).

## Team-Owned Service & App Approvals

Services and Apps declare team ownership declaratively via `ownerTeam`:

- **Services (`fused/services/*.ts`):** `service("acme-billing", { ownerTeam: "team-billing", ... })` applied via `fused-cli service plan` / `fused-cli service apply` sets `owner_team_id` on the workspace service, requiring `team-billing` approval for any Grant referencing that service (directly or transitively via an App). Clearing `ownerTeam` unlocks the service to open access.
- **Apps (`fused/apps/*.ts`):** `app("billing-ops", { version: "1.0.0", ownerTeam: "team-billing" }, ...)` applied via `fused-cli app plan` / `fused-cli app apply` assigns team ownership on the App family so Grants invoking its functions require approval from that owning team.

### Approval lifecycle & zero-downtime staged widening

1. **Unlocked targets:** Grants touching only open services/apps activate immediately as `approved`.
2. **Team-locked targets:** Grants enter `pending_approval` with per-service / per-app approval gates bound to the exact `scope_digest` (which covers operations, events, buckets, TTLs, quotas, actor policy, **and** OIDC trust bindings). Approvers on the owning team auto-satisfy their own gates when creating a Grant; otherwise they review and decide:
   ```bash
   fused-cli grant show checkout-backend --approvals
   fused-cli grant approve checkout-backend --service acme-billing --reason "Reviewed prod workflow"
   fused-cli grant approve checkout-backend --app billing-ops
   fused-cli grant reject checkout-backend --service acme-billing --reason "Too broad"
   ```
3. **Pure tightening vs. staged widening:** Narrowing an approved Grant (removing ops/events, lowering quotas/TTLs, tightening `actor_mode`, removing trust bindings) applies immediately and bumps `grant_rev` so wider tokens stop immediately. Any **widening** diff (including adding or loosening an OIDC trust binding) is staged in `fused_grant_change_requests` with zero downtime — live workloads keep minting against `grant_rev = N` until all affected teams approve promotion to `grant_rev = N + 1`.

## Instant-Kill Revocation

Every revocation path executes atomically in PostgreSQL, synchronously evicts local caches and active sessions before returning HTTP `200`, and fans out across peer Engine replicas over JetStream:

| Action | Route / CLI | Immediate Effect |
| --- | --- | --- |
| **Revoke Grant** | `POST /v1/grants/{grant_id}/revoke` · `fused-cli grant revoke <grant>` | Bumps `grant_rev`, marks Grant `revoked`, rejects all minted `fused-tok-...` & `fused-sub-...` tokens and static tokens under the Grant, terminates live `/mcp` sessions and `/v1/events/stream` SSE connections, purges ephemeral PII vault scopes. |
| **Withdraw Team Approval** | `POST /v1/grants/{grant_id}/approvals/revoke` (or `/{service_id}/revoke`) · `fused-cli grant revoke <grant> --approval --service <slug>` / `--app <slug>` | Identical instant-kill fan-out across all replicas by bumping `grant_rev` and marking the Grant `revoked`. |
| **Self-Revoke Opaque Token** | `POST /v1/tokens/revoke` (`Authorization: Bearer <fused-tok-or-fused-sub>`) | Revokes that token and cascades immediately to any derived depth-1 `fused-sub-...` children across all replicas. |
| **Revoke Token by ID** | `DELETE /v1/tokens/{token_id}` · `fused-cli grant revoke --token <token-id>` | Revokes that token and cascades immediately to any derived depth-1 `fused-sub-...` substitute tokens. |

## Developer Mint & Opt-In Break-Glass Static Tokens

- **Zero-secret local development (`allow_developer_mint: true`):** Eligible developers (`token.manage`, Grant owner, or member of `owner_team_id`) mint short-lived revocable opaque tokens (`fused-tok-...`) to stdout using their `fused-cli login` session via `POST /v1/grants/{grant_id}/mint`:
  ```bash
  fused-cli grant mint checkout-backend-dev --json
  ```
  All three Runtime SDKs' `cliDevAuth` adapters call this command directly without shell interpolation (restricted to loopback Engine origins or explicit `FUSED_ALLOW_CLI_DEV_AUTH=1`).
- **Break-glass static tokens (`allow_static_tokens: true`):** Disabled by default. When a non-OIDC workload cannot present OIDC assertions, enable `allowStaticTokens: true` on the Grant (a widening change requiring team re-approval on locked targets), then issue and manage static tokens bound to that Grant:
  ```bash
  fused-cli grant mint batch-sync --static --name "cron-runner-2026" --expires-in 30d
  fused-cli grant show batch-sync --tokens
  fused-cli grant revoke --token <token-id>
  ```

## Control-Plane Reads via `/engine/graphql`, Activity & `/integrations/grants` UI

All control-plane **reads** for Execution Grants, OIDC providers, service ownership, execution logs, and analytics live on Engine GraphQL (`POST /engine/graphql`), while REST endpoints handle mutations (`POST`/`PUT`/`DELETE`), runtime token exchange/revocation, and grant catalog sync (`GET /v1/grants/{grant}/catalog` used by `fused-cli grant sync <name>`):

| GraphQL Query (`/engine/graphql`) | Returns |
| --- | --- |
| `executionGrants(status)` | List of Execution Grants visible to the actor (admins or owning/approving team members) |
| `executionGrant(ref)` | Single Execution Grant with `oidc_bindings`, `fixed_bindings`, `approvals`, and `pending_change_request` |
| `executionGrantApprovals(grant)` | Live approval gates and any pending staged widening change request |
| `executionGrantTokens(grant, include_revoked, include_expired)` | Metadata summaries (without token values) for static tokens under a Grant |
| `oidcProviders` / `oidcProvider(ref)` | Registered external OIDC providers and network/algorithm policies |
| `workspaceServiceOwner(service)` | Team ownership lock status (`owner_team_id`, `owner_team_slug`, `owner_team_name`) for a workspace service |
| `executionLog(execution_id)` / `executionLogPayload(execution_id)` | Control-plane execution metadata, attribution, latency breakdown (`audit.read`), and raw request/response payloads (`audit.read` + `execution.payload.read`) backing `fused-cli logs <execution-id> [--full]` |

In the embedded Admin UI, open **`/integrations/grants`** and **`/integrations/activity`** to:
- Browse and filter Execution Grants by status (`pending_approval`, `approved`, `rejected`, `revoked`), create new Grants, and manage workspace OIDC providers under the **OIDC Providers** tab.
- Open any Grant detail page (`/integrations/grants/<id>`) to inspect **Overview**, **Analytics** (`Requests` (`runtime` / `mcp`), `Failed`, `Action required`, `Average latency` (`P95`), `Usage breakdown`, and clickable `Recent executions` receipts), **OIDC bindings**, **Approvals**, **Static tokens**, and copy declarative `fused/grants/*.ts` from the **Code Export** panel.
- Open **`/integrations/activity`** for workspace-wide metrics, leaders (`Most-used Grant`, `Most-used Service / App`, `Most-failed Service / App`, `Most-used Bucket`), `Usage breakdown`, and clickable `Recent executions` receipt drawers showing Engine vs. Provider latency and `execution.payload.read`-gated payloads.
