# MCP Execution for Agents (`/mcp`)

Fused serves **one workspace Streamable HTTP MCP endpoint** at `POST /mcp` (and `DELETE /mcp` for explicit session close), implemented natively in Go (`internal/engine/sandbox/mcp_token_runtime.go`).

Every MCP session shares the exact same flat-catalog resolver, bucket credential resolver, WebAssembly App executor, response cache, PII vault, and 3-tier `[token, parent, grant]` cluster-wide NATS JetStream quota limiter (`FUSED_TOKEN_QUOTAS`) as `POST /v1/execute`.

## Static Two-Tool Surface

`tools/list` always returns the same compact two-tool contract — keeping agent context overhead tiny and strictly filtered to the presenting Execution Token's authorized flat catalog (`<service>:<operation>`, `<service>/mcp:<tool>`, `<service>/a2a:<action>`, and `<app>:<function>`):

| Tool | Purpose |
| --- | --- |
| `search_docs` | Searches only the flat-catalog operations and JSON Schemas authorized by the presenting Execution Token (for OAuth MCP services, intersected with the connected user's live OAuth `tools/list` permissions). |
| `execute` | Invokes one authorized flat-catalog operation (`<service>:<op>`, `<service>/mcp:<tool>`, `<service>/a2a:<action>`, or `<app>:<fn>`) with validated inputs. |

### 1. Discover authorized operations (`search_docs`)

```json
{
  "query": "invoice",
  "target": "acme-billing",
  "kind": "service",
  "limit": 10
}
```

- All four arguments are optional: `query` (substring match across operation keys, targets, and descriptions), `target` (service or App slug filter), `kind` (`"service"` or `"app"`), and `limit` (`1..100`, default `25`).
- Operations outside the token's allowlist — including private internal service operations called inside an authorized App's sealed manifest — are completely invisible to `search_docs` and fail closed if called via `execute`.
- `search_docs` charges the shared `[token, parent, grant]` quota limiter so runaway discovery loops cannot bypass token limits.

### 2. Execute a flat-catalog operation (`execute`)

```json
{
  "operation": "billing-ops:refundInvoice",
  "input": {
    "invoiceId": "inv_123",
    "reason": "duplicate_charge"
  },
  "selector": {
    "auth_name": "acme_oauth",
    "environment": "production"
  },
  "pagination": {
    "max_pages": 3
  },
  "idempotency_key": "refund-inv-123"
}
```

- **`operation`** (required): canonical `<service>:<operation>`, `<service>/mcp:<tool>`, `<service>/a2a:<action>`, or `<app>:<function>` key from `search_docs`.
- **`input`** (optional, default `{}`): JSON object matching the operation's `input_schema`.
- **`selector`** (optional): strictly non-identity routing controls (`auth_type`, `auth_name`, `environment`). Identity fields (`end_user_ref`, `resource_id`) are omitted from the MCP tool schema and enforced from the token's fixed bindings or verified `actor_token`.
- **`pagination`** (optional): `{ "max_pages": N }` ceiling bounded by Engine's service pagination policy.
- **`idempotency_key`** (optional, max 256 bytes): scopes durable deduplication cleanly across retries without repeating provider mutations.

## Reversible Session-Scoped PII Tokenization

When an upstream service declares workspace-local `after() { usePii(...); }` hooks (default `mcpOnly: true`) or an App returns `usePii(value)` / tainted upstream values:

1. Engine substitutes sensitive fields with opaque CSPRNG tokens (`{{pii:tok_<hex>}}`) stored in an in-memory `PIIVault` scoped strictly to `(tokenID, sessionID)` — preventing raw PII from entering the model's context window.
2. When the agent passes `{{pii:tok_...}}` back into a subsequent `execute` tool call during the same session, Engine automatically detokenizes it in memory before dispatching upstream or entering the WebAssembly sandbox.
3. Closing the session (`DELETE /mcp`), letting the session idle-expire, or revoking the Grant/token immediately purges all vaulted PII entries for that scope.

## Error Semantics & Session Lifecycle

- **Sanitized JSON-RPC errors:** Application errors map cleanly to bounded codes without leaking upstream payloads, credentials, or allowlists (`-32001` unauthorized, `-32003` forbidden, `-32004` not found, `-32029` rate/concurrency limited, `-32602` invalid params). Upstream HTTP failures return `upstream_http_error`; missing or expired OAuth connections trigger MCP URL elicitation (`-32042`) when advertised by the client, or return `connection_required`, `reconnect_required`, or `resource_selection_required`.
- **No silent mutation retries:** Failed or uncertain writes are never automatically retried; agents should reconcile with reads or supply an explicit `idempotency_key`.
- **Instant revocation:** Revoking the originating Execution Grant, withdrawing a team approval, or revoking the token/parent immediately terminates active `/mcp` sessions across all Engine replicas via JetStream fan-out.
