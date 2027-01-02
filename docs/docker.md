# Docker

Fused publishes two container image variants built from the single multi-stage `Dockerfile`:

- `ghcr.io/usefused/engine:<version>`: Fused Engine with the embedded Admin UI (including `/integrations/grants` and `/integrations/activity`).
- `ghcr.io/usefused/engine:<version>-headless`: Fused Engine API and runtime compiled with `-tags headless` (no embedded UI).

The moving tags `latest` and `headless` are convenient for testing; production deployments should pin an immutable version tag.

```bash
docker pull ghcr.io/usefused/engine:v1.0.0
docker pull ghcr.io/usefused/engine:v1.0.0-headless
```

## Local Builds

```bash
make docker-build
make docker-build-headless
```

### What Is Inside the Image

- **Single Go binary (`fused-engine`):** Built with Go `1.27.4` (`CGO_ENABLED=0`). Serves the single `/v1/*` runtime API, pure-Go `/mcp` Streamable HTTP endpoint, `/v1/tokens/exchange`, `/v1/tokens/substitute`, `/v1/tokens/revoke`, `/v1/connect/*`, `/v1/events/stream`, `/engine/graphql`, inbound webhook ingress, and embedded NATS JetStream (when `NATS_URL` is unset).
- **Embedded WebAssembly sandbox:** Fused Apps execute in-process inside a capability-empty `wazero` + `quickjs-ng` WASM sandbox under Docker's default seccomp profile — no separate worker binary, custom seccomp profile, or Node MCP runtime is required.
- **Pinned App compiler (`/app/runtime/execution/dist/src/cli.js`):** Node.js 24 (`node:24.22.3-bookworm-slim`) is included strictly to run the bundle-only TypeScript compiler during `plan`/`apply`. Tenant sandboxes receive only compiled JavaScript bytecode.
- **Exposed port:** `8081` (HTTP UI, runtime API, `/mcp`, SSE, `/engine/graphql`, OAuth callbacks, webhooks).

## Runtime Environment Variables

Required in every deployment:

- `FUSED_LICENSE_KEY`: Workspace license key.
- `FUSED_DATABASE_URL`: PostgreSQL 16+ DSN. Engine creates and upgrades its schema automatically on startup.
- `FUSED_ENCRYPTION_KEY`: 32-byte base64 master key (`openssl rand -base64 32`) used to wrap per-record DEKs for Bucket secrets, OAuth connections, encrypted operation cache entries (`fused_operation_cache`), execution payloads, and webhook diagnostics. Keep the exact same key across restarts and restores.

Recommended for production & multi-replica setups:

- `FUSED_ENGINE_PUBLIC_URL`: Canonical external HTTPS origin used as the default OIDC `expected_audience`, OAuth callback base URL, advertised webhook callback base URL, and UI links.
- `FUSED_DATABASE_MAX_CONNS` (default `10`) and `FUSED_DATABASE_MAX_CONN_IDLE_TIME` (default `30m`).
- `FUSED_REGISTRY_ENDPOINT`: Set only when connecting an Enterprise Engine to a self-hosted Local Registry (leave unset for Fused Cloud Registry).
- **External NATS JetStream (required for horizontal scaling):** Set `NATS_URL` without embedded credentials, plus exactly one auth method (`NATS_CREDS_FILE`, `NATS_NKEY_SEED_FILE`, `NATS_TOKEN`, or paired `NATS_USERNAME`/`NATS_PASSWORD`) and optional TLS (`NATS_TLS_CA_FILE`, paired `NATS_TLS_CERT_FILE`/`NATS_TLS_KEY_FILE`, `NATS_TLS_SERVER_NAME`). Mount credential and TLS files read-only via your container orchestrator's secret store. External JetStream coordinates cluster-wide Grant/token `rateLimitRpm` and `concurrencyLimit` quotas (`FUSED_TOKEN_QUOTAS`), instant revocation fan-out, and durable webhook streams.
