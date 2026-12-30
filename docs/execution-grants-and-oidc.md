# Execution Grants & OIDC Token Minting

Fused v1 separates **long-lived, reviewed authorization** (**Execution Grants**) from **short-lived, proof-of-identity bearer credentials** (**Ed25519 `fused-exec+jwt` tokens**). By default, workloads, CI pipelines, backends, and agent orchestrators store **zero static Fused secrets**: they exchange native OIDC assertions at `POST /v1/tokens/exchange` for 5–15 minute Engine-signed runtime tokens.

## Execution Grants (`fused_execution_grants`)

An Execution Grant is a workspace authority object defining everything a caller may invoke across Fused's single runtime surface (`POST /v1/execute`, `POST /mcp`, `GET /v1/catalog`, `GET /v1/events/stream`):

- **Durable identity & fencing:** Each Grant owns a stable `principal_id` (preserving `Idempotency-Key` deduplication and `GET /v1/executions/{id}` continuity across 10-minute token rotations) and a monotonic `grant_rev` integer (used for instant-kill fencing).
- **Flat-catalog scope:** `allowed_operations` (`service:operation` and `app:function`), `allowed_events` (`service:event` or `service/webhook_name:event`), `allowed_transports` (`runtime`, `mcp`, `webhooks`), and optional `version_pins` (`acme-billing@1` or `acme-billing@1.0.0`).
- **Bucket bindings:** Default `bucket` plus optional per-service `service_buckets` and `webhook_buckets` maps (enabling org-level shared webhook buckets via `bucket.webhooks.subscribe` without granting outbound API credentials).
- **End-user & delegation policy:** `binding_mode` (`dynamic` | `fixed`), `actor_mode` (`none` | `optional` | `required`), `default_ttl_sec` / `max_ttl_sec` (`60..3600`), `cap_ttl_to_subject_exp`, `rate_limit_rpm`, `concurrency_limit`, `can_delegate` (default `false`), `allow_developer_mint` (default `false`), and `allow_static_tokens` (default `false`).

### Declarative GitOps & CLI authoring

Scaffold a declarative Grant with `fused-cli grant init <name>` (creating `fused/grants/<name>.ts`) and configure it using `grant(...)` and `trust.{github, k8s, gcp, oidc}` from `@fused/runtime`:

```ts
// fused/grants/checkout-backend.ts
import { grant, trust } from '@fused/runtime';

export default grant('checkout-backend', {
  ownerTeam: 'team-checkout',
  bucket: 'prod-billing',
  allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
  transports: ['runtime', 'mcp'],
  actorMode: 'optional',
  defaultTtl: '10m',
  maxTtl: '15m',
  rateLimitRpm: 120,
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

Scaffold, validate, plan, apply, or manage grants directly from `fused-cli`:

```bash
# Scaffold fused/grants/checkout-backend.ts, then validate, plan, and apply:
fused-cli grant init checkout-backend
fused-cli grant validate
fused-cli grant plan
fused-cli grant apply

# Or create and bind imperatively:
fused-cli grant create checkout-backend \
  --bucket prod-billing \
  --allow acme-billing:getInvoice,billing-ops:refundInvoice \
  --transport runtime,mcp \
  --max-ttl 15m \
  --rate-limit-rpm 120

fused-cli grant bind-oidc checkout-backend \
  --name deploy-workflow \
  --provider github-actions \
  --claim repository_owner_id=12345678 \
  --claim repository=acme-corp/checkout-api \
  --claim environment=production

# Export any existing Grant as declarative TypeScript or reproducible CLI commands:
fused-cli grant export checkout-backend --format ts --out fused/grants/checkout-backend.ts
fused-cli grant export checkout-backend --format cli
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

## Token Exchange (`POST /v1/tokens/exchange`) & Ed25519 JWTs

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

When `actor_mode` is `required` (recommended for user-facing agents) or `optional` with an `actor_token` supplied, Engine verifies the end-user JWT against the binding's `actor_provider_id`, audience, and `actor_claim_rules`, derives `end_user_ref` strictly from `actor_end_user_ref_claim` (default `sub`), resolves the matching OAuth connection inside the Grant's bound bucket, and seals it into the minted JWT with `binding_mode = 'fixed'`. Self-asserted `end_user_ref` overrides are rejected (`403 actor_binding_mismatch`).

### Compact Ed25519 `fused-exec+jwt` format & signing keys

Engine signs minted tokens with an envelope-encrypted workspace Ed25519 key (`fused_signing_keys`, `alg: "EdDSA"`, `typ: "fused-exec+jwt"`):

- **Zero Postgres writes on mint & zero DB queries on hot path:** Un-narrowed tokens (~310 bytes) carry only opaque `iss`, `aud`, `jti`, `sub`, `gid`, `grev`, `prn`, `iat`, `nbf`, `exp`, and `del` — never allowlists or bucket UUIDs on the wire. Optional narrowing (`nrw`), fixed bindings (`fbd`), verified actor fingerprint (`act`), and depth-1 parent lineage (`ptid`, `pexp`, `prpm`, `pcon`) are included only when used (hard-capped at 4096 bytes).
- **3-tier atomic quota accounting:** `TokenQuotaLimiter` enforces `[token, parent, grant]` limits atomically so spawning many pods or sub-agent tokens can never multiply the Grant's RPM or concurrency budget.
- **Depth-1 sub-agent narrowing:** A depth-0 minted token from a Grant with `can_delegate = true` may call `POST /v1/tokens/substitute` to mint a strictly narrower depth-1 Ed25519 JWT (`del: false`, `ptid: parent.jti`). Depth-2 calls always fail closed (`403 token_delegation_forbidden`).
- **Public JWKS & key rotation:** Active and retiring public keys are served at `GET /.well-known/jwks.json`. Rotate keys with zero downtime via `POST /v1/signing-keys/rotate`, or immediately revoke a compromised key via `DELETE /v1/signing-keys/{kid}`.

## Team-Owned Service & App Approvals

Services and Apps declare team ownership declaratively via `ownerTeam`:

- **Services (`fused/services/*.ts`):** `defineServiceSource("acme-billing", { ownerTeam: "team-billing", ... })` applied via `fused-cli plan` / `fused-cli apply` sets `owner_team_id` on the workspace service, requiring `team-billing` approval for any Grant referencing that service (directly or transitively via an App). Clearing `ownerTeam` unlocks the service to open access.
- **Apps (`fused/apps/*.ts`):** `app("billing-ops", { version: "1.0.0", ownerTeam: "team-billing" }, ...)` applied via `fused-cli app plan` / `fused-cli app apply` assigns team ownership on the App family so Grants invoking its functions require approval from that owning team.

### Approval lifecycle & zero-downtime staged widening

1. **Unlocked targets:** Grants touching only open services/apps activate immediately as `approved`.
2. **Team-locked targets:** Grants enter `pending_approval` with per-service / per-app approval gates bound to the exact `scope_digest` (which covers operations, events, buckets, TTLs, quotas, actor policy, **and** OIDC trust bindings). Approvers on the owning team auto-satisfy their own gates when creating a Grant; otherwise they review and decide:
   ```bash
   fused-cli grant approvals checkout-backend
   fused-cli grant approve checkout-backend --service acme-billing --reason "Reviewed prod workflow"
   fused-cli grant approve checkout-backend --app billing-ops
   fused-cli grant reject checkout-backend --service acme-billing --reason "Too broad"
   ```
3. **Pure tightening vs. staged widening:** Narrowing an approved Grant (removing ops/events, lowering quotas/TTLs, tightening `actor_mode`, removing trust bindings) applies immediately and bumps `grant_rev` so older wider JWTs expire immediately. Any **widening** diff (including adding or loosening an OIDC trust binding) is staged in `fused_grant_change_requests` with zero downtime — live workloads keep minting against `grant_rev = N` until all affected teams approve promotion to `grant_rev = N + 1`.

## Instant-Kill Revocation

Every revocation path executes atomically in PostgreSQL, synchronously evicts local caches and active sessions before returning HTTP `200`, and fans out across peer Engine replicas over JetStream:

| Action | Route / CLI | Immediate Effect |
| --- | --- | --- |
| **Revoke Grant** | `POST /v1/grants/{grant_id}/revoke` · `fused-cli grant revoke <grant>` | Bumps `grant_rev`, marks Grant `revoked`, rejects all minted JWTs & static tokens under the Grant, terminates live `/mcp` sessions and `/v1/events/stream` SSE connections, purges ephemeral PII vault scopes. |
| **Withdraw Team Approval** | `POST /v1/grants/{grant_id}/approvals/revoke` (or `/{service_id}/revoke`) · `fused-cli grant revoke-approval <grant> --service <slug>` / `--app <slug>` | Identical instant-kill fan-out across all replicas by bumping `grant_rev` and marking the Grant `revoked`. |
| **Self-Revoke Minted JWT** | `POST /v1/tokens/revoke` (`Authorization: Bearer <jwt>`) | Inserts `jti` into bounded `fused_revoked_tokens` (auto-pruned after expiry) and kills that token + any depth-1 children (`ptid == jti`). |
| **Revoke Static Token** | `DELETE /v1/tokens/{token_id}` · `fused-cli grant revoke-token <token-id>` | Revokes the static token and cascades immediately to any derived substitute tokens. |

## Developer Mint & Opt-In Break-Glass Static Tokens

- **Zero-secret local development (`allow_developer_mint: true`):** Eligible developers (`token.manage`, Grant owner, or member of `owner_team_id`) mint short-lived Ed25519 JWTs to stdout using their `fused-cli login` session via `POST /v1/grants/{grant_id}/mint`:
  ```bash
  fused-cli grant mint checkout-backend-dev --json
  ```
  All three Runtime SDKs' `cliDevAuth` adapters call this command directly without shell interpolation (restricted to loopback Engine origins or explicit `FUSED_ALLOW_CLI_DEV_AUTH=1`).
- **Break-glass static tokens (`allow_static_tokens: true`):** Disabled by default. When a legacy workload cannot present OIDC assertions, enable `allowStaticTokens: true` on the Grant (a widening change requiring team re-approval on locked targets), then issue and manage static tokens bound to that Grant:
  ```bash
  fused-cli grant mint legacy-sync --static --name "cron-runner-2026" --expires-in 30d
  fused-cli grant tokens legacy-sync
  fused-cli grant revoke-token <token-id>
  ```

## Control-Plane Reads via `/engine/graphql` & `/integrations/grants` UI

All control-plane **reads** for Execution Grants, OIDC providers, signing keys, and service ownership live exclusively on Engine GraphQL (`POST /engine/graphql`), while REST endpoints handle mutations (`POST`/`PUT`/`DELETE`) and runtime token exchange/revocation (and `fused-cli sync --grant <name>` fetches grant-scoped schemas using your CLI login):

| GraphQL Query (`/engine/graphql`) | Returns |
| --- | --- |
| `executionGrants(status)` | List of Execution Grants visible to the actor (admins or owning/approving team members) |
| `executionGrant(ref)` | Single Execution Grant with `oidc_bindings`, `fixed_bindings`, `approvals`, and `pending_change_request` |
| `executionGrantApprovals(grant)` | Live approval gates and any pending staged widening change request |
| `executionGrantTokens(grant, include_revoked, include_expired)` | Metadata summaries (without token values) for break-glass static tokens under a Grant |
| `oidcProviders` / `oidcProvider(ref)` | Registered external OIDC providers and network/algorithm policies |
| `signingKeys` | Public metadata and JWKs for Engine's Ed25519 signing keys (zero private material) |
| `workspaceServiceOwner(service)` | Team ownership lock status (`owner_team_id`, `owner_team_slug`, `owner_team_name`) for a workspace service |

In the embedded Admin UI, open **`/integrations/grants`** to:
- Browse and filter Execution Grants by status (`pending_approval`, `approved`, `rejected`, `revoked`), create new Grants, and manage workspace OIDC providers under the **OIDC Providers** tab.
- Open any Grant detail page (`/integrations/grants/<id>`) to inspect **Overview**, manage **OIDC bindings**, approve/reject/withdraw gates in **Approvals**, issue or revoke break-glass tokens in **Static tokens**, or copy declarative `fused/grants/*.ts` and reproducible `fused-cli` commands from the **Code Export** panel.
