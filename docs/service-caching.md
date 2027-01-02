# Service Policies, Caching & PII Post-Cache Isolation

Fused lets platform and domain teams package upstream API contracts alongside Go-compiled transport policies (`auth`, `headers`, `cache`, `retry`, `timeout`, rate limits, pagination), `ownerTeam` approval locks, and workspace-local `after() { usePii(...); }` hooks in declarative TypeScript modules under `fused/services/*.ts`.

## Authoring Service Modules (`fused/services/*.ts`)

Scaffold a service module with `fused-cli service init <service-name>` and import helpers from `@fused/services`:

```ts
// fused/services/acme-billing.ts
import { auth, service, usePii } from "@fused/services";

export default service("acme-billing", {
  from: { openapi: "../specs/acme-billing.yaml" },
  version: "1.0.0",
  ownerTeam: "team-billing",
  auth: auth.oauth2({ name: "acme_oauth", flows: { /* ... */ } }),
  headers: { "X-Api-Version": "2026-01" },
  // Serve fresh for 5m and allow stale-while-revalidate for 10m.
  cache: { ttl: "5m", stale: "10m" },
  executionPolicy: {
    timeout: "15s",
  },
  after() {
    // Workspace-local PII rules — evaluated AFTER cache retrieval, never published to Registry.
    usePii({
      fields: {
        "$.customer.phoneNumber": true,
        "$.customerEmail": true,
      },
    });
  },
});
```

Validate, plan, and apply service modules with `fused-cli service validate|plan|apply`.

## Publishing & Reading `fused_published_services`

`fused-cli service plan` and `fused-cli service apply` validate service modules through `POST /services/plan` and persist immutable releases via `POST /services/publish` into PostgreSQL's `fused_published_services` table:

- Immutable primary key: `(service_ref, version)` with canonical `source_hash` and `plan_digest` verification (re-publishing identical content is an idempotent no-op; drifted content or mismatched `ownerTeam` returns `409 Conflict`).
- Stores compiled `default_headers`, `dynamic_headers`, `auth_policy`, `retry_config`, `timeout_ms`, `cache_policy`, `operation_policies`, and `hook_bundle` linked to `(parent_service_id, parent_service_version_id)`.
- **Control-plane reads use Engine GraphQL (`/engine/graphql`):** query `publishedServices(service_ref)` or `publishedService(service_ref, version)` (supporting exact SemVer or matching range constraints such as `^1.0.0`).
- **Workspace-local `after()` PII hooks** are stored separately in `fused_workspace_execution_policies.after_hooks` and are never exported into public Registry snapshots.

## `cache(ttl, { stale, key, clearedBy, scope })` Semantics

At runtime, `NewPublishedServiceCachePolicyResolver` lowers published `cache_policy` and `operation_policies` into an `OperationCachePlan` evaluated directly in Go by `TokenPhysicalExecutor`:

| Option | Behavior |
| --- | --- |
| `ttl` | Freshness window (`fresh_until = now + ttl`). Cache hits inside `fresh_until` return immediately without contacting the upstream provider. |
| `stale` | Optional stale-while-revalidate window after `ttl` expires (`stale_until = fresh_until + stale`). Callers receive the cached entry immediately while one singleflight background refresh (bounded by a 30-second refresh lease) updates the entry asynchronously. |
| `key` | Optional explicit subset of canonical request parameter keys hashed into the cache key (omitted hashes the complete canonical parameter map). |
| `clearedBy` | Operation names or `useService` handles whose successful execution invalidates cached entries for this operation within the same connection scope. **`clearedBy` is an invalidation reference only — it never grants execution authority.** |
| `scope` | Isolation level (`global`, `user`, `tenant`) combined with server-verified auth/connection identity. |

### Server-verified cache keys & isolation

Raw credentials and bearer tokens are **never** stored in cache keys or cache rows. Engine derives deterministic SHA-256 digests (`cache_key_digest` and `connection_scope_key`) from server-verified dimensions only:

- `account_id`, `service_id`, `endpoint_id`, and `contract_digest`
- `policy_digest` (so publishing a new policy immediately isolates new entries)
- `connection_scope_key` (derived from resolved bucket, connection/credential identity hash, and `scope`)
- `environment`, canonical request parameters (or declared `key` subset), and pagination intent
- Current authoritative `generation` counter for `(connection_scope_key, operation_key)`

## Two-Tier Storage & Cross-Replica Generation Fencing

Engine runs a two-tier cache coordinator (`internal/engine/sandbox/operation_cache.go`) designed for horizontally replicated deployments:

1. **Per-process bounded LRU memory cache:** Fast-path hits in microseconds with strict memory ceilings (`DefaultOperationCacheMaxMemoryBytes = 64 MiB`, `DefaultOperationCacheMaxEntryBytes = 1 MiB`) and in-process singleflight miss coalescing.
2. **Envelope-encrypted PostgreSQL cache (`fused_operation_cache`):** Stores each cached response body encrypted at rest with a per-entry DEK wrapped by `FUSED_ENCRYPTION_KEY`, alongside `fresh_until`, `stale_until`, `generation`, and `refresh_lease_owner` / `refresh_lease_until` columns for cross-replica stale-refresh coordination.
3. **Authoritative cross-replica generations (`fused_operation_cache_generations`):**
   - When a write listed in `clearedBy` executes, Engine atomically increments `generation` in `fused_operation_cache_generations` for `(connection_scope_key, operation_key)`, evicts local entries, and publishes an `OperationCacheInvalidationEvent` on NATS core subject `engine.operation_cache.invalidate`.
   - Peer replicas immediately raise their in-memory `genFloors` and evict matching LRU entries.
   - Any concurrent in-flight read that began under a prior `generation` cannot repopulate the cache with stale data after a newer generation commits. If a PostgreSQL invalidation write fails, Engine blocks local reads for that scope fail-closed to prevent serving stale data.

## PII Post-Cache Isolation

Service response caching and PII tokenization (`after() { usePii(...); }`) compose strictly in **post-cache order** inside `TokenPhysicalExecutor`:

```text
Caller Input
  → 1. Detokenize caller {{pii:tok_...}} tokens into cloned dispatchInput (scoped to caller's PIIVault)
  → 2. OperationCache lookup / upstream provider dispatch (caches raw upstream JSON encrypted at rest)
  → 3. Evaluate workspace-local after() { usePii(...); } hooks for caller's Transport & (tokenID, sessionID)
  → Tokenized Output (for /mcp, or everywhere when mcpOnly: false)
```

This ordering guarantees three critical invariants:

1. **Zero pre-tokenized cache pollution:** `fused_operation_cache` stores raw upstream responses encrypted with `FUSED_ENCRYPTION_KEY`, never session-specific `{{pii:tok_...}}` placeholders.
2. **Per-transport enforcement (`mcpOnly`):** A response cached during an API backend call (`POST /v1/execute`, where `mcpOnly: true` hooks do not tokenize) is still tokenized before leaving Engine when a subsequent AI agent reads the exact same cache entry over `/mcp`.
3. **Strict per-session vault isolation:** Two different `/mcp` sessions (or different Execution Tokens) hitting the same cached read each receive distinct CSPRNG-generated `{{pii:tok_...}}` tokens isolated in their own `(tokenID, sessionID)` ephemeral `PIIVault` scope. Closing a session or revoking a Grant/token immediately purges that scope's vault entries without affecting cached provider data.
