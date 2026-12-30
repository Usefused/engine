# HTTP Runtime Execution API

Fused v1 exposes **one workspace-level HTTP runtime surface** governed entirely by the presenting **Execution Token** (an Ed25519 `fused-exec+jwt` minted via `POST /v1/tokens/exchange`, a depth-1 narrowed substitute token, or an opt-in break-glass static token):

| Method & Route | Purpose |
| --- | --- |
| `POST /v1/execute` | Execute any flat-catalog operation (`<service>:<operation>` or `<app>:<function>`) authorized by the bearer token. |
| `GET /v1/catalog` | Discover the exact operations, JSON Schemas, idempotency modes, and webhook events visible to the bearer token. |
| `GET /v1/executions/{execution_id}` | Poll or inspect a durable execution receipt (using `X-Execution-Read-Handle` when returned). |
| `POST /v1/executions/{execution_id}/rerun` | Re-run an existing durable execution using its retained canonical input. |
| `POST /v1/tokens/exchange` | Exchange native workload OIDC assertions (+ optional `actor_token`) for short-lived Ed25519 `fused-exec+jwt` tokens. |
| `POST /v1/tokens/substitute` | Derive a depth-1 narrowed substitute token from a delegable depth-0 token (`can_delegate = true`). |
| `POST /v1/tokens/revoke` | Self-revoke a minted runtime JWT immediately. |
| `GET /v1/events/stream` | Subscribe to verified inbound webhook deliveries over Server-Sent Events (SSE). |

All runtime responses set `Cache-Control: no-store`. Unknown or ungranted operations fail closed with zero fallback paths.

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
    "resource_id": "9e751c48-4d16-4eb5-8880-f0f9accd6db4"
  },
  "pagination": {
    "max_pages": 3
  }
}
```

- **`operation`** names one canonical flat-catalog target:
  - Native service operation (`<service-slug>:<operation-key>`, e.g., `acme-billing:getInvoice`) — dispatches directly in Go with zero JavaScript workers.
  - App function (`<app-slug>:<function-name>`, e.g., `billing-ops:refundInvoice`) — runs inside Engine's embedded QuickJS WebAssembly sandbox with AST-sealed internal manifest grants.
- **`input`** defaults to `{}` and is bounded to 1 MiB of strict JSON (unknown top-level request fields are rejected).
- **`selector`** accepts only the five non-secret routing fields (`environment`, `end_user_ref`, `auth_type`, `auth_name`, `resource_id`). On `fixed`-binding tokens (including tokens minted with a verified `actor_token`), runtime `end_user_ref` overrides are rejected fail-closed.
- **`pagination`** optionally supplies `{ "max_pages": N }` bounded by Engine policy.
- **`Prefer`** supports RFC 7240 `respond-async` (returns HTTP `202` with a durable receipt immediately) and `wait=0..30` (bounded wait window in seconds).

## Durable Execution Receipts & Idempotency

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
  "bucket_id": "047bcf05-723c-403d-a14f-b33dc050df66",
  "token_id": "01944c2e-7b5e-7a10-9f43-8b1f2e3a4c5d",
  "parent_token_id": null,
  "idempotency_key": "refund-inv-123",
  "created_at": "2026-12-29T12:00:00Z",
  "completed_at": "2026-12-29T12:00:01Z"
}
```

- **Idempotency scoping:** `Idempotency-Key` (up to 256 printable-ASCII bytes) is scoped by `(principal_id, scope_fingerprint, operation, idempotency_key_hash)` in `fused_execution_requests`. Because `principal_id` is durable on the originating **Execution Grant**, retries and `GET /v1/executions/{execution_id}` polls work seamlessly across 10-minute OIDC token rotations. Reusing the same key with different input or routing returns `409 idempotency_conflict`.
- **Sanitized errors:** Failures return bounded Fused error envelopes (`code`, `message`, `retryable`) without leaking provider secrets, bearer tokens, allowlists, or raw upstream response bodies. Authentication failures return `401`; unauthorized operations or transports return `403`; missing operations return `404`; quota exhaustion returns `429`.

## Catalog Discovery (`GET /v1/catalog`)

`GET /v1/catalog` returns only the flat-catalog operations and inbound webhook events authorized for the presenting bearer token (with `input_schema`, `output_schema`, `idempotency`, and `transports`). For zero-secret local type generation without minting a runtime token, run `fused-cli sync --grant <name>` using your CLI login session.

## App Sandbox & Engine-Wide Admission

Authored TypeScript Apps (`fused/apps/*.ts`) execute inside a capability-empty WebAssembly linear-memory sandbox (`wazero` + `quickjs-ng`) across Linux, macOS, and Windows with zero WASI filesystem, network, or environment imports:

- **Per-family bytecode caching & per-call isolation:** Engine compiles each immutable bundle once at load time and creates a fresh QuickJS runtime and realm per invocation (64 MiB JS heap cap, 96 MiB WASM linear memory ceiling, 384 KiB call-stack cap, 30s execution deadline). Credentials and authorization remain strictly outside WASM memory.
- **Health readiness:** `/health` reports `unified_app_worker_ready` from a live sandbox probe; set `FUSED_UNIFIED_APP_WORKER_REQUIRED=true` to return HTTP `503` if the sandbox probe fails.
- **Engine-wide admission budget:** All App executions share one bounded admission controller per Engine replica, configurable via `engine.yaml` or environment variables:

```yaml
engine:
  unified_apps:
    max_concurrency: 1
    max_worker_concurrency: 4
    queue_capacity: 256
    queue_timeout_seconds: 5
```

| Setting | Default | Allowed range |
| --- | --- | --- |
| `FUSED_UNIFIED_APP_MAX_CONCURRENCY` | `max(1, GOMAXPROCS - 1)` | 1–1024 |
| `FUSED_UNIFIED_APP_MAX_WORKER_CONCURRENCY` | 4 per family | 1–1024 |
| `FUSED_UNIFIED_APP_QUEUE_CAPACITY` | 256 waiting requests | 1–65536 |
| `FUSED_UNIFIED_APP_QUEUE_TIMEOUT_SECONDS` | 5 seconds | 1–300 |

Admission exhaustion returns terminal failure codes `execution_capacity_exceeded` (queue full) or `execution_queue_timeout` (wait expired) without starting authored code or provider calls. OpenTelemetry exports `engine.unified_app.admission.wait` and `engine.unified_app.admission.requests` with bounded outcome labels (`admitted`, `full`, `timeout`, `cancelled`).
