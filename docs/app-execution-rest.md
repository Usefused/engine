# HTTP Runtime Execution API

Fused exposes **one workspace-level HTTP runtime surface** governed entirely by the presenting **Execution Token**—a revocable opaque root token (`fused-tok-...`) minted via OIDC token exchange (`POST /v1/tokens/exchange`), developer mint (`fused-cli grant mint`), or opt-in break-glass static issuance, or a depth-1 narrowed substitute token (`fused-sub-...` via `POST /v1/tokens/substitute`):

| Method & Route | Purpose |
| --- | --- |
| `POST /v1/execute` | Execute any flat-catalog operation (`<service>:<operation>`, `<service>/mcp:<tool>`, `<service>/a2a:<action>`, or `<app>:<function>`) authorized by the bearer token. |
| `GET /v1/catalog` | Discover the exact operations, JSON Schemas, idempotency modes, and webhook events visible to the bearer token. |
| `GET /v1/executions/{execution_id}` | Poll or inspect a durable execution receipt (using `X-Execution-Read-Handle` when returned). |
| `POST /v1/executions/{execution_id}/rerun` | Re-run a failed or `action_required` durable execution using its retained canonical input. |
| `POST /v1/connect/sessions` | Start an end-user OAuth connect session strictly within the presenting token's scope. |
| `GET /v1/connect/status` | Check end-user OAuth connection status within the presenting token's scope. |
| `POST /v1/tokens/exchange` | Exchange native workload OIDC assertions (+ optional `actor_token`) for short-lived revocable opaque tokens (`fused-tok-...`). |
| `POST /v1/tokens/substitute` | Derive a parent-only depth-1 narrowed opaque substitute token (`fused-sub-...`) from a delegable root token (`can_delegate = true`). |
| `POST /v1/tokens/revoke` | Self-revoke the presenting opaque token (`fused-tok-...` or `fused-sub-...`) immediately across replicas. |
| `GET /v1/events/stream` | Subscribe to verified inbound webhook deliveries over Server-Sent Events (SSE). |
| `POST /v1/events/ack` / `POST /v1/events/nack` | Acknowledge or negatively acknowledge a durable JetStream webhook event delivery. |

All runtime responses set `Cache-Control: no-store`. Unknown or ungranted operations fail closed.

## Execute (`POST /v1/execute`)

```http
POST /v1/execute HTTP/1.1
Host: engine.acme.internal
Authorization: Bearer <execution-token>
Content-Type: application/json
Idempotency-Key: refund-inv-123
Prefer: wait=10
```

```json
{
  "operation": "acme-billing:getInvoice",
  "input": {
    "invoiceId": "inv_123"
  },
  "selector": {
    "environment": "production",
    "end_user_ref": "cust_42",
    "auth_type": "oauth2",
    "auth_name": "acme_oauth",
    "resource_id": "9e751c48-4d16-4eb5-8880-f0f9accd6db4",
    "return_url": "https://app.acme.example/connected"
  },
  "pagination": {
    "max_pages": 3
  }
}
```

- **`operation`** names one canonical flat-catalog target:
  - Primary service operation (`<service-slug>:<operation-key>`, e.g., `acme-billing:getInvoice`) — dispatches directly in Go with zero JavaScript workers.
  - Upstream MCP tool (`<service-slug>/mcp:<tool>`, e.g., `github/mcp:get_me`) — dispatches through Engine's MCP runtime.
  - A2A agent action (`<service-slug>/a2a:<action>`, e.g., `dispute-agent/a2a:sendMessage`) — dispatches through Engine's A2A client.
  - Fused App function (`<app-slug>:<function-name>`, e.g., `billing-ops:refundInvoice`) — runs inside Engine's embedded WebAssembly sandbox with AST-sealed internal manifest grants.
- **`input`** defaults to `{}` and is bounded to 1 MiB of strict JSON (unknown top-level request fields are rejected).
- **`selector`** accepts only non-secret routing fields (`environment`, `end_user_ref`, `auth_type`, `auth_name`, `resource_id`, `return_url`). On `fixed`-binding tokens (including tokens minted with a verified `actor_token`), runtime `end_user_ref` overrides are rejected fail-closed.
- **`pagination`** optionally supplies `{ "max_pages": N }` bounded by Engine policy.
- **`Prefer`** supports RFC 7240 `respond-async` (returns HTTP `202` with a durable receipt immediately) and `wait=0..30` (bounded wait window in seconds).

## Durable Execution Receipts, Inline OAuth `action_required` & Idempotency

Every `POST /v1/execute`, `GET /v1/executions/{execution_id}`, and `POST /v1/executions/{execution_id}/rerun` returns a canonical `RuntimeExecutionReceipt`:

```json
{
  "execution_id": "01944c2e-7b5e-7a10-9f43-8b1f2e3a4c5d",
  "operation": "billing-ops:refundInvoice",
  "kind": "app",
  "status": "completed",
  "status_code": 200,
  "output": {
    "invoiceId": "inv_123",
    "refundId": "re_987",
    "status": "succeeded"
  },
  "read_handle": "64-hex-char-caller-handle",
  "idempotency_key": "refund-inv-123",
  "replayed": false,
  "attempt": 1,
  "created_at": "2026-12-29T12:00:00Z",
  "completed_at": "2026-12-29T12:00:01Z"
}
```

- **Inline OAuth `action_required` flow:** Passing `selector.end_user_ref` on an OAuth-protected operation when that user has not yet connected (or must reconnect) automatically returns `status: "action_required"` with `action_required.authorize_url`, `action_required.expires_at`, `action_required.service`, and `read_handle`. Redirect the user to `authorize_url`, then call `POST /v1/executions/{execution_id}/rerun` with `X-Execution-Read-Handle` to resume without pre-registering the connection upfront.
- **Operator execution attribution & payloads:** Control-plane attribution (Grant, Bucket, Token, Parent Token, Connection), Engine vs. Provider latency breakdown, and `execution.payload.read`-gated request/response payloads are inspected via `fused-cli logs <execution-id> [--full]` or the **Activity** (`/integrations/activity`) and **Grant Analytics** Execution Receipt drawer.
- **Idempotency scoping:** `Idempotency-Key` (up to 256 printable-ASCII bytes) is scoped by `(principal_id, scope_fingerprint, operation, idempotency_key_hash)` in `fused_execution_requests`. Because `principal_id` is durable on the originating **Execution Grant**, retries and `GET /v1/executions/{execution_id}` polls work seamlessly across short-lived token rotations. Reusing the same key with different input or routing returns `409 idempotency_conflict`.
- **Sanitized errors:** Failures return bounded Fused error envelopes (`code`, `message`, `retryable`) without leaking provider secrets, bearer tokens, allowlists, or raw upstream response bodies. Authentication failures return `401`; unauthorized operations or transports return `403`; missing operations return `404`; cluster-wide quota exhaustion returns `429`.

## Catalog Discovery (`GET /v1/catalog`)

`GET /v1/catalog` returns only the flat-catalog operations and inbound webhook events authorized for the presenting bearer token (with `input_schema`, `output_schema`, `idempotency`, and `transports`). For zero-secret local type generation without minting a runtime token, run `fused-cli grant sync <name>` using your CLI login session.

## App Sandbox Isolation

Authored TypeScript Apps (`fused/apps/*.ts`) execute inside a capability-empty WebAssembly linear-memory sandbox (`wazero` + `quickjs-ng`) across Linux, macOS, and Windows with zero WASI filesystem, network, or environment imports:

- **Per-family bytecode caching & per-call isolation:** Engine compiles each immutable bundle once at load time and creates a fresh runtime and realm per invocation (64 MiB JS heap cap, 96 MiB WASM linear memory ceiling, 384 KiB call-stack cap, 30s execution deadline). Credentials and authorization remain strictly outside WASM memory.
- **Startup enforcement & cluster-wide Grant quotas:** Engine initializes its bounded in-process WASM runtime pool at startup (failing fast if initialization ever fails) and enforces `[token, parent, grant]` `rateLimitRpm` and `concurrencyLimit` ceilings across replicas via NATS JetStream KV (`FUSED_TOKEN_QUOTAS`) before starting authored code or provider calls.
