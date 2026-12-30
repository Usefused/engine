# License Key

`FUSED_LICENSE_KEY` is required to start Fused Engine.

Fused is source-available under the PolyForm Noncommercial License 1.0.0. Commercial or production use requires a separate written agreement with Fused in addition to a valid license key.

The license key identifies the licensed account/workspace served by this Engine instance. On startup, Engine calls Registry `/api/engine/handshake`, receives the account ID and workspace name, mirrors that workspace in local PostgreSQL, and stores only the key's hash as the local bootstrap Owner credential.

## What Happens Without a Key

Engine exits during startup before serving HTTP, `/mcp`, webhook, or Bridge gRPC traffic. There is no unsupported offline mode that bypasses Registry verification.

## What the License Key Is Used For

Engine uses the license key strictly for Engine-owned Registry communication:

- Startup handshake and signed heartbeat checks keeping the workspace verified
- Signed aggregate commercial usage and public-service insight reports
- Service contract acquisition during workspace activation and refresh
- Service changelog polling and Registry-owned catalog/import proxy calls

For caller-initiated control-plane requests proxied to Registry, Engine authenticates and authorizes the local control credential first, strips it from the outbound request, and authenticates to Registry with the license key. Local control credentials, Bucket secrets, and Execution Tokens are never forwarded to Registry.

Runtime execution (`POST /v1/execute`, `POST /mcp`, `GET /v1/events/stream`, inbound webhooks) never uses the license key to fetch missing contracts dynamically — it resolves strictly from exact Engine-local service-version snapshots and compiled App manifests, failing closed if local state is missing.

## Runtime Verification & Cutoff

When heartbeats are required, Registry supplies the heartbeat interval and `heartbeat_stale_after_seconds` grace period (defaulting to a 1-minute interval and 5-minute grace period). After a successful startup handshake, Engine seeds its local lease and resets it on every successful heartbeat.

If the grace period expires without a successful heartbeat, Engine detects lease expiry within five seconds and blocks runtime entry points until a heartbeat succeeds:

- HTTP runtime routes (`POST /v1/execute`, `POST /mcp`, `POST /v1/tokens/exchange`, `POST /v1/tokens/substitute`, `GET /v1/events/stream`, and inbound webhook ingress) return HTTP `503` with `license verification expired`.
- Bridge gRPC calls return `Unavailable` with `license verification expired`.
- `/health`, authentication, and administrative control-plane routes remain available for diagnosis and recovery.

Registry account suspension acts as a separate immediate gate blocking every non-recovery route.

## Storage & Resolution Order

The license key resolves in this order:

1. `--license-key` CLI flag
2. `FUSED_LICENSE_KEY` in the local `.env`
3. `engine.license_key` in `engine.yaml`
4. Inherited `FUSED_LICENSE_KEY` environment variable

`FUSED_API_KEY` is never read as a license key source. Store production keys in your deployment secret manager and do not commit them to `engine.yaml`.
