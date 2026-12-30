<a id="remote-engine-webhook-receivers"></a>

# Remote Fused Webhook Receivers (Broker Relay)

An app-level provider webhook can terminate at a **broker Fused Engine** while a self-hosted **consumer Fused Engine** owns the connected user's OAuth tokens. The broker verifies provider signatures through normal signed webhook ingress; the consumer pulls only its cryptographically authorized events over HTTPS and publishes them into its local bucket-isolated `WEBHOOKS` JetStream stream for consumption by **Execution Grant** SSE streams (`GET /v1/events/stream`) and decoupled **Triggers** (`fused_triggers`).

Self-hosted consumer Engines only need outbound HTTPS access to the advertised broker — no public inbound callback URL is required.

## Broker-Side Publication Policy

Configure the broker's signed bucket webhook registration (`fused_bucket_webhooks`) with a reviewed signature policy v2 (authenticating the complete raw body and fresh timestamp) plus provider-contract ownership extraction paths:

- `auth_name`: managed OAuth scheme name (for example `oauth2`)
- `token_resource_path` & `token_app_path`: literal paths extracted from the broker's own HTTPS OAuth token-exchange response (e.g., `team.id` and `app_id` for Slack)
- `event_resource_path`, `event_app_path`, and `event_id_path`: literal paths extracted from the verified provider webhook event (e.g., `team_id`, `api_app_id`, `event_id`)

Unsigned webhooks, plaintext digests, or header-only signatures cannot export resource claims. During OAuth code exchange, the broker binds those extracted claims to the authenticated consumer installation using opaque grant identity and token hashes; raw provider tokens remain encrypted strictly inside the consumer Engine.

## Consumer-Side Relay Subscription

Attach a bucket-owned remote receiver inside the consumer bucket holding the managed OAuth connection (`bucket.use` required on that bucket). Remote-only registrations hold no local provider signing secret and reject direct public HTTP ingress even if their opaque slug is known:

1. The consumer's relay worker authenticates to the broker over installation-authenticated HTTPS, presenting cryptographic proof of its active managed connection.
2. The broker verifies the proof hash, installation validity, revocation state, and exact `(app, resource)` match on every pull and acknowledgement.
3. Redirects are unconditionally rejected; cleartext HTTP is forbidden outside literal loopback test addresses.
4. Once received, the consumer publishes the event into its local JetStream subject (`webhooks.<account_id>.<bucket_id>.<service_id>.<webhook_name>.<event_name>`) with explicit `broker-verified` provenance metadata (withholding original broker headers, query params, and ingress slug), commits a durable receipt, and acknowledges the broker.

## Durability, Lifecycle & Consumption

- **At-least-once delivery:** Each remote receiver owns a durable JetStream cursor (capped at 128 active receivers per installation, 30-day stream retention) and cannot retrieve events preceding its provider-proof creation time. Downstream SSE consumers (`GET /v1/events/stream`) and triggered Apps (`fused_triggers`) must be idempotent.
- **Revocation & cleanup:** Removing the bucket webhook, deleting the managed connection, changing broker relay policy, or disabling managed auth stops outbound polling immediately and persists durable cleanup state until remote withdrawal is acknowledged.
- **Grant-scoped delivery:** Consumer workloads subscribe via Execution Grants (`webhook_buckets` + `events` + `transports: ["webhooks"]`) or decoupled App webhook triggers — identical to direct bucket webhooks.

## Verification

Run the race-enabled isolated PostgreSQL + JetStream relay integration suite:

```sh
DATABASE_URL='postgres://user@127.0.0.1:5432/test?sslmode=disable' \
  go test -race -tags headless ./internal/engine/webhookrelay
```

The test suite creates and removes its own UUID-named schemas and never resets a live Fused database.
