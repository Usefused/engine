# Try Sidebar & Interactive Execution Testing

The Fused Admin UI includes a shared **Try** sidebar for interactively testing deployed **Fused Apps** (`<app>:<function>`) and flat-catalog service operations directly against Engine's single `POST /v1/execute` runtime endpoint.

## How It Works

- **Schema-driven inputs:** The sidebar renders the target operation's exact JSON Schema (from the deployed App manifest or service version contract) using searchable selectors, field validation, and a JSON editor for complex payloads. Switching operations clears input, routing, and output; closing the sidebar clears session state immediately.
- **Bucket & credential readiness:** Before running, the UI inspects whether required static credentials or end-user OAuth connections exist in the target Bucket (requiring `bucket.read` and `credentials.metadata.read`; secret values are never returned to the browser). Missing credentials link directly to the Bucket editor in a new tab.
- **Zero-secret / short-lived execution credentials:**
  - Interactive runs authenticate strictly against `POST /v1/execute` with an `Authorization: Bearer <token>` header (management cookies are never sent to the runtime endpoint).
  - By default, authorized users with `token.manage` or Grant developer-mint access can mint a short-lived revocable opaque token (`fused-tok-...`, via `POST /v1/grants/{grant_id}/mint`) scoped to the selected operation, held strictly in component memory and revoked on close or navigation (`POST /v1/tokens/revoke`).
  - Alternatively, paste a caller-supplied Execution Token (**Use execution token**) to test an exact Grant or narrowed token scope; supplied tokens stay strictly in component memory, are cleared after each run or mode switch, and are never revoked by Try.

## Response & Diagnostics

- Requests are never automatically retried by the browser.
- The sidebar displays HTTP status, elapsed latency, `execution_id`, receipt `status`, and the sanitized JSON output or bounded error envelope, with a link to **Activity** for execution history.
- If a network interruption occurs mid-request, the UI marks the execution outcome uncertain and displays the `Idempotency-Key` / `execution_id` so the operator can inspect the durable receipt before re-running.
