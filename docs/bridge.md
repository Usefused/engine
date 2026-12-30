# Fused Bridge

Fused Bridge connects local network devices and protocols (such as MQTT) to a Fused Engine over an outbound authenticated gRPC channel (`50051`), letting teams inspect local inventories and expose Bridge capabilities safely to **Fused Apps**, **Execution Grants**, **Runtime SDKs**, and **`/mcp`** agents without exposing local infrastructure directly to the public internet.

## Pairing & Storage

- **Engine endpoints:** Configure `engine.public_url` (`FUSED_ENGINE_PUBLIC_URL`) for the HTTPS browser/OAuth origin and `engine.public_grpc_url` (`FUSED_ENGINE_PUBLIC_GRPC_URL`) for the externally reachable Bridge gRPC endpoint. Plain HTTP is restricted to loopback development. Multi-replica Engines share PostgreSQL and an external NATS broker configured with `max_payload: 4194304` (matching Engine's embedded broker).
- **Workspace-scoped OAuth pairing:** Pair from Bridge Studio using temporary OAuth consent requiring `bridge.manage` with `scope: workspace`. Engine stores only the hash of the installation credential; installation credentials cannot authenticate runtime execution or general control routes.
- **Protocol 1.1 profile inventory:** On each session generation, Bridge sends an authoritative sorted profile inventory before manifests or events. Deleted profiles are withdrawn cleanly; offline/stopped profiles retain their last known schemas for discovery while blocking live command dispatch (`state`: `online | offline | removed`).
- **Durable hot queue & bounded ingress:** Bridge persists local MQTT captures in `<bridge-install-directory>/data/hot` before upstream acknowledgement. Engine acknowledges an event only after committing its envelope and deduplication key to PostgreSQL, then forwards it to JetStream with at-least-once delivery (30-day retention). Pending Engine ingress is capped per pairing at 100,000 events / 256 MiB (1 MiB max payload, 2 MiB max manifest).

## Inspecting & Managing Bridges

Inspect paired Bridges under **Integrations → Bridges** in the Admin UI or via `fused-cli`:

```bash
fused-cli bridge list
fused-cli bridge show <pairing-id>
fused-cli bridge revoke <pairing-id>
```

Provider credentials and local device connections stay strictly inside Bridge; Engine snapshots exact accepted manifest hashes (`manifest_hash`) and rejects removed operations or drifted contracts fail-closed.

## Durable Calls & Instant Revocation

- **Durable idempotent Bridge calls (`Hello.durable_calls`):** When executing with an `Idempotency-Key`, Engine forwards the stable key over gRPC. A supporting Bridge atomically reserves the key in its fsync-backed JetStream journal before invoking the local connector and commits the result before replying — preventing duplicate local device commands on lost responses. Uncertain (`indeterminate`) outcomes are never automatically repeated; only a confirmed `not_started` state releases the key.
- **Instant revocation:** Revoking a Bridge installation (from **Access → Bridges** or `fused-cli bridge revoke <pairing-id>`) or revoking the originating OAuth consent terminates active and idle Bridge sessions immediately across all Engine replicas, fencing the session generation and blocking new calls, events, and reconnects. Re-pairing creates a fresh installation identity so old backlogs never migrate across pairings.

## Verification

Run the race-enabled Bridge integration suite against an isolated PostgreSQL server (`BRIDGE_TEST_DATABASE_URL` never falls back to `DATABASE_URL`):

```bash
BRIDGE_TEST_DATABASE_URL='postgres://fused@127.0.0.1:5432/bridge_test?sslmode=disable' \
  go test -race ./internal/engine/bridgehost
```
