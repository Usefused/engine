# Fused Python Runtime (`fused-runtime`)

`fused-runtime` is the zero-dependency static HTTP runtime SDK for Fused Engine on **Python 3.10+**. Built exclusively on the Python standard library (`urllib.request`, `threading`, `asyncio`, `subprocess`, `pathlib`), it exposes both synchronous (`create_fused`) and asynchronous (`create_async_fused`) clients over Engine's single `/v1/*` runtime surface and ships PEP 561 type metadata (`py.typed`).

## Installation

Install from the local package directory (zero third-party runtime dependencies):

```sh
pip install ./engine-release/runtime/sdk-python
```

## Zero-Secret OIDC Authentication (Recommended)

Use `auth=oidc(grant=...)` so workloads hold **zero static Fused secrets**. The SDK exchanges native workload OIDC assertions via `POST /v1/tokens/exchange` for short-lived revocable opaque runtime tokens (`fused-tok-...`), refreshes proactively in the background (`refreshLead = min(60s, floor(ttl * 0.20))`, `hardFloor = min(10s, floor(ttl * 0.05))`), coalesces concurrent cold-start refreshes (`threading.Lock` for sync, `asyncio.Lock` for async), and performs at most one bounded `401` recovery retry.

### Synchronous client (`create_fused`)

```python
import os
from fused_runtime import create_fused, oidc

with create_fused(
    engine_url=os.environ["FUSED_ENGINE_URL"],
    auth=oidc(grant="checkout-backend"),
) as fused:
    invoice_res = fused.call("acme-billing:getInvoice", {"invoiceId": "inv_123"})
    if invoice_res.status == "completed":
        refund_res = fused.call(
            "billing-ops:refundInvoice",
            {"invoiceId": invoice_res.output["id"], "reason": "duplicate_charge"},
            selector={
                "end_user_ref": "cust_42",
                "auth_name": "acme_oauth",
                "return_url": "https://app.example/oauth/done",
            },
            pagination={"max_pages": 3},
            wait_seconds=10,
        )
        if refund_res.status == "action_required" and refund_res.action_required:
            print("Connect user:", refund_res.action_required.authorize_url)
```

### Asynchronous client (`create_async_fused`)

```python
import os
from fused_runtime import create_async_fused, k8s_service_account, oidc

async with create_async_fused(
    engine_url=os.environ["FUSED_ENGINE_URL"],
    auth=oidc(
        grant="support-triage-agent",
        assertion=k8s_service_account(),
        actor_token=lambda: current_user_id_token(),
        narrow={
            "allow": ["acme-billing:getInvoice", "billing-ops:refundInvoice"],
            "transports": ["runtime"],
            "expires_in": 300,
            "rate_limit_rpm": 20,
        },
    ),
) as fused:
    invoice_res = await fused.call("acme-billing:getInvoice", {"invoiceId": "inv_123"})
    if invoice_res.status == "completed":
        print(invoice_res.output)
```

### Built-in Assertion Adapters

When `assertion` is omitted from `oidc(grant=...)`, the SDK auto-detects in order: Kubernetes projected ServiceAccount → GitHub Actions → GCP metadata (250ms probe) → AWS web identity → local `fused-cli grant mint` (dev only). You can also select any of the 6 adapters explicitly:

| Adapter | Source & Security Guardrails |
| --- | --- |
| `k8s_service_account(path=None)` | Re-reads projected ServiceAccount JWT file fresh on each refresh (checks `/var/run/secrets/tokens/fused-oidc` first, then `/var/run/secrets/kubernetes.io/serviceaccount/token`). |
| `github_actions(audience=None, request_url=None, request_token=None)` | Requests a short-lived JWT from `ACTIONS_ID_TOKEN_REQUEST_URL` using `ACTIONS_ID_TOKEN_REQUEST_TOKEN` with `?audience=<engine_url>`. Enforces HTTPS, no redirects, 32 KiB response cap, and 10s timeout. |
| `gcp_metadata(audience=None)` | Fetches an identity JWT from hardcoded `http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity` with `Metadata-Flavor: Google`, bypassing ambient proxies and blocking redirects. |
| `aws_web_identity(token_file=None)` | Re-reads `AWS_WEB_IDENTITY_TOKEN_FILE` (or explicit `token_file`) fresh on each refresh for EKS Pod Identity / IRSA with zero AWS SDK dependencies. |
| `cli_dev_auth(grant=None, binary_path=None)` | Local-dev-only provider executing `fused-cli grant mint <grant> --json` via `subprocess.run(..., shell=False)`. Disabled for non-loopback origins unless `FUSED_ALLOW_CLI_DEV_AUTH=1` is set. Cannot be combined with `narrow` or `actor_token`. |
| `custom(fn)` | Sync or async callable `(audience: str) -> str` for SPIRE, Vault OIDC, Okta, or tests, with strict printable-ASCII and 8192-byte validation. |

```python
from fused_runtime import (
    aws_web_identity,
    cli_dev_auth,
    create_fused,
    custom,
    gcp_metadata,
    github_actions,
    k8s_service_account,
    oidc,
)

k8s = create_fused("https://engine.acme.internal", auth=oidc("checkout", assertion=k8s_service_account()))
ci = create_fused("https://engine.acme.internal", auth=oidc("release", assertion=github_actions()))
gcp = create_fused("https://engine.acme.internal", auth=oidc("worker", assertion=gcp_metadata()))
aws = create_fused("https://engine.acme.internal", auth=oidc("worker", assertion=aws_web_identity()))
dev = create_fused("http://127.0.0.1:8081", auth=cli_dev_auth("dev-grant"))
mesh = create_fused("https://engine.acme.internal", auth=oidc("mesh", assertion=custom(lambda aud: fetch_jwt(aud))))
```

> **Break-glass static tokens:** `create_fused(engine_url, token=...)` / `create_async_fused(engine_url, token=...)` remain supported when a Grant explicitly enables `allow_static_tokens`. Passing both `token` and `auth` raises `ValueError`.

## Minting, Delegation, Receipts & Webhook Event Streams

### One-off narrowed token minting (`fused.auth.mint`)

Mint a narrowed short-lived token (for example for an `/mcp` agent acting for a verified user) without mutating the client's cached token:

```python
# Sync (or `await fused.auth.mint(...)` on AsyncFusedClient)
mcp_cred = fused.auth.mint(
    {
        "allow": ["acme-billing:getInvoice"],
        "transports": ["mcp"],
        "actor_token": user_id_token,
        "expires_in": 300,
        "rate_limit_rpm": 20,
    }
)
```

### Depth-1 substitute token delegation (`fused.tokens.create_substitute`)

```python
substitute = fused.tokens.create_substitute(
    {
        "name": "triage-agent-session-4821",
        "allow": ["acme-billing:getInvoice", "billing-ops:refundInvoice"],
        "version_pins": {"acme-billing": "1.0.0"},
        "events": [],
        "transports": ["mcp"],
        "bindings": [{"service": "acme-billing", "auth_name": "acme_oauth", "end_user_ref": "cust_42"}],
        "expires_in": 900,
        "rate_limit_rpm": 20,
        "concurrency_limit": 4,
    }
)
```

### Durable receipts, reruns, end-user OAuth connect & catalog discovery

```python
pending = fused.call(
    "billing-ops:refundInvoice",
    {"invoiceId": "inv_123", "reason": "duplicate_charge"},
    async_mode=True,
    wait_seconds=0,
)
latest = fused.executions.get(pending.execution_id, read_handle=pending.read_handle)
rerun = fused.executions.rerun(pending.execution_id, read_handle=pending.read_handle)

# Optional explicit OAuth status check and connect session start
status = fused.connect.status({"service": "github", "end_user_ref": "user_42"})
if not status.connected:
    started = fused.connect.start({"service": "github", "end_user_ref": "user_42", "return_url": "https://app.example/done"})
    print(started.authorize_url)

catalog = fused.catalog()
```

### Inbound webhook event streaming (`fused.stream_events`)

Subscribe to verified provider webhook deliveries over Server-Sent Events (`GET /v1/events/stream`):

```python
# Synchronous iterator
for ev in fused.stream_events(events=["github:push"], last_event_id=saved_cursor):
    print(ev.id, ev.event, ev.data)

# Asynchronous iterator (AsyncFusedClient)
async for ev in async_fused.stream_events(events=["github:push"], last_event_id=saved_cursor):
    print(ev.id, ev.event, ev.data)
```

## Static Type Stubs (`fused-cli grant sync`)

Generate deterministic `.pyi` overload stubs scoped strictly to an Execution Grant:

```sh
# Emits fused/generated/fused_catalog.pyi
fused-cli grant sync checkout-backend --language python

# Verify no catalog drift in CI without writing files
fused-cli grant sync checkout-backend --language python --check
```

## Security & Runtime Invariants

- **TLS required:** `validate_engine_origin` requires `https://` except for explicit loopback IP literals (`127.x.x.x` and `::1`), rejecting embedded credentials, queries, fragments, and non-root paths.
- **Fail-closed redirects & bounded reads:** Custom `urllib.request.OpenerDirector` registers only HTTP/HTTPS handlers, rejects all 3xx redirects (`RUNTIME_REDIRECT_REJECTED`), enforces strict JSON/SSE media types, and bounds response bytes (`max_response_bytes`, default 4 MiB).
- **Secret redaction & sanitized errors:** Bearer tokens live strictly in closures; `FusedClient`, `AsyncFusedClient`, `MintedToken`, `CreateSubstituteTokenResponse`, `ExecutionReceipt.read_handle`, and `MintTokenRequest` redact secrets and allowlists from `repr()`. `FusedRuntimeError` carries only bounded `code`, `status`, `retryable`, and safe `execution_id`.
- **No silent replay:** `Idempotency-Key` is auto-generated per execution via `uuid.uuid4()` unless passed explicitly or disabled with `idempotency=False`.

## Local Testing

Run the unit and loopback HTTP test suite from `engine-release/runtime/sdk-python`:

```sh
PYTHONPATH=src python3 -m unittest discover -s tests -v
```
