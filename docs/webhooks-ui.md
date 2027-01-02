# Webhooks in the Fused UI

Open **Webhooks** in the Fused Admin UI sidebar to inspect bucket-owned named webhook registrations (`fused_bucket_webhooks`) by bucket, name, service, and verification status. Open any row to copy its receiving URL, review signing-secret references, or inspect Analytics and received Events.

URL discovery requires `service.read` for the target service (enforced on `/engine/graphql` as well as in the UI). Discovery reports signing-secret presence without exposing raw secret bytes. Broker-relayed remote receivers are labeled separately and do not advertise a public provider callback URL.

## Registering & Updating Bucket Webhooks

- Creating or updating a named webhook inside a Bucket (`POST /v1/buckets/{bucket_id}/webhooks`) requires bucket management (`bucket.manage`) and service access. Each row is uniquely keyed by `(bucket_id, service_id, name)` with an explicit `owning_config_key` so teams sharing a bucket never prune each other's registrations.
- **Signing-secret references:** Webhooks store symbolic `${bucket.<bucket>.secret.<key>}` pointers — never literal secret values. Clicking **Manage secret** navigates directly to the referenced Bucket secret when the caller holds both `bucket.read` and `credentials.metadata.read`; rotating the value requires `credentials.manage`.
- **Advertised callback URL:** Engine uses an explicitly registered `callback_url` unchanged, and uses `engine.public_url` / `FUSED_ENGINE_PUBLIC_URL` when omitted. Untrusted request `Host` or forwarding headers never invent a provider destination.

## Registration Analytics & Received Events

- **Analytics & Events tabs** require `service.read` on the service and workspace `audit.read` (ordinary service readers retain setup visibility without seeing event history).
- Analytics summarizes received, delivered, failed, and signature-rejected counts alongside average and P95 latency directly from `fused_engine_execution_events`, filtered in SQL by account, service, exact `webhook_id`, event type, and UTC date bounds.
- Receipt details expose service, outcome, verification state, failure code/category, attempts/retries, payload size, latency, timestamps, and trace/span/message/registration correlation IDs — never raw headers, query strings, credentials, or body hashes.

## Private Webhook Message Inspection

Viewing a captured raw webhook payload requires the explicit service-scoped permission **`service.webhook.diagnostics.read`** in addition to `service.read` and `audit.read`. Ordinary read/manage and Admin roles do not inherit diagnostic payload access implicitly; runtime Execution Tokens can never access private diagnostics.

- Engine captures the pre-normalization request body (up to 64 KiB, excluding headers, cookies, auth/signature headers, and query params) encrypted with a per-record DEK, retained for 7 days by default, and cleaned up in bounded retention batches.
- Payloads are fetched only on explicit expansion with `Cache-Control: no-store`, zero client-side persistence, cancellation on collapse or navigation, and automatic exclusion from workspace assistant context (`data-fused-visible="false"`).
