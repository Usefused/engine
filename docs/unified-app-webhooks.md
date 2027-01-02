# Bucket-Owned Webhooks & Webhook Triggers

**Inbound named webhooks belong inside Buckets** (`fused_bucket_webhooks`), alongside the signing secrets, API credentials, and connected end-user OAuth accounts that verify and manage them. Reactive App handlers are decoupled from App source code as **Triggers** (`fused_triggers`), and backend services can also stream verified webhook events directly over Server-Sent Events (`GET /v1/events/stream`).

## Why Webhooks Live Inside Buckets

- **Atomic environment switching:** Switching an Execution Grant or Trigger from `staging` to `prod` bucket switches both outbound credentials and inbound webhook ingress atomically.
- **Zero complexity for small teams:** Register default webhooks per service inside the `default` bucket (`default/acme-billing`, `default/github`).
- **Multi-webhook & org/project isolation:** A bucket supports multiple independently owned named webhooks per service (`UNIQUE(bucket_id, service_id, name)`, default name `"default"`), each protected by `owning_config_key` so Team A editing one webhook cannot prune Team B's webhook in a shared bucket.
- **Strict NATS subject isolation:** Every verified inbound event publishes onto:
  ```text
  webhooks.<account_id>.<bucket_id>.<service_id>.<webhook_name>.<event_name>
  ```
- **Org-level shared webhook buckets:** An org-level bucket (`org-github`) can hold one GitHub organization webhook registration while child-project Execution Grants bind `webhook_buckets: { "github": "org-github" }` using `bucket.webhooks.subscribe` — receiving `github:push` events without ever gaining outbound `github:*` API access or secret visibility.

## 1. Register a Bucket-Owned Webhook

Use the Bucket Webhooks control-plane API (or Fused UI):

```http
POST   /v1/buckets/{bucket_id}/webhooks
GET    /v1/buckets/{bucket_id}/webhooks
DELETE /v1/buckets/{bucket_id}/webhooks/{webhook_id}
```

```json
{
  "service_id": "d7346c62-6c74-4fc9-b769-7380f0b6a08d",
  "service_version_id": "22222222-2222-4222-8222-222222222222",
  "name": "default",
  "event_extraction_path": "type",
  "secret_ref": "${bucket.prod-billing.secret.stripe_webhook_secret}",
  "callback_url": "https://engine.acme.internal"
}
```

Literal signing secrets are unconditionally rejected; `secret_ref` must be a symbolic `${bucket.<bucket>.secret.<key>}` pointer validated on write.

## 2. Consume Events: App Triggers vs. SSE Stream

### Option A — Decoupled App Webhook Trigger (`POST /v1/triggers`)

Bind a verified bucket webhook event to any deployed App function (`useFunction`) without modifying or redeploying App code:

```http
POST /v1/triggers HTTP/1.1
Content-Type: application/json

{
  "name": "handle-invoice-paid",
  "kind": "webhook",
  "bucket_webhook_id": "33333333-3333-4333-8333-333333333333",
  "event_name": "invoice.paid",
  "app_slug": "billing-ops",
  "entry_name": "onInvoicePaid",
  "execution_token_id": "550e8400-e29b-41d4-a716-446655440000",
  "enabled": true
}
```

The App entry (`fused/apps/billing-ops.ts`) receives the normalized webhook event payload (`body`, `headers`, `query`, `path`) validated against its Zod `input` schema:

```ts
import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("billing-ops", { version: "1.0.0" }, () => {
  const onInvoicePaid = useFunction({
    description: "Reconcile a paid invoice event.",
    input: z.object({
      body: z.object({ data: z.object({ object: z.object({ id: z.string() }) }) }),
    }),
    output: z.object({ invoiceId: z.string() }),
    async execute({ body }, { fused }) {
      const invoiceId = body.data.object.id;
      await fused.call("acme-billing:getInvoice", { invoiceId });
      return { invoiceId };
    },
  });

  return { onInvoicePaid };
});
```

### Option B — Stream Verified Events to Runtime SDKs (`GET /v1/events/stream`)

Grant a backend workload `"transports": ["webhooks"]` and `"events": ["acme-billing:invoice.paid"]` (or `"github/repo-a:push"` when disambiguating multiple named webhooks) on its **Execution Grant**, then consume events directly over Server-Sent Events using `@fused/runtime` (`fused.streamEvents(...)` with `ackEvent`/`nackEvent`), `fused-runtime` (`fused.stream_events(...)`), or `github.com/Usefused/fused-go` (`client.StreamEvents(...)`), with optional `Last-Event-ID` resumption and durable acknowledgement via `POST /v1/events/ack` and `POST /v1/events/nack`.

## Delivery & Revocation Guarantees

- **Durable JetStream delivery:** Events retain durable consumer cursors across Engine restarts and multi-replica failovers with at-least-once delivery; handlers should remain idempotent.
- **Instant teardown:** Revoking an Execution Grant, withdrawing team approval, or revoking a token immediately closes all matching live `/v1/events/stream` SSE connections via JetStream fan-out and halts trigger dispatch.
- **Explicit end-user mapping:** Engine never infers an end-user OAuth connection from untrusted webhook payload fields; App code must map trusted provider account identifiers explicitly.
