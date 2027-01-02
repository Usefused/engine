# Slack managed OAuth and signed-event acceptance

Live managed Slack OAuth and signed webhook relay between two independently running Fused Engine deployments (broker and consumer) verifies broker signature verification, installation-bound relay into the consumer's `WEBHOOKS` JetStream stream, and authorized runtime delivery across `POST /v1/execute`, `GET /v1/events/stream`, and `POST /mcp`.

## Architecture & ownership

- The **Fused broker** owns the Slack application's OAuth client pair and webhook signing secret in private bucket records.
- The **consumer Fused Engine** owns its encrypted Slack installation tokens and uses broker-assisted OAuth exchange and refresh. The signing secret is never exposed to the consumer.
- Slack sends Events API requests to the broker's public HTTPS webhook URL. Signed ingress verifies the request using [signature policy v2](webhook-signature-policy-v2.md) before answering a challenge or admitting an event.
- Authorized events relay over installation-authenticated outbound HTTPS pull ([Remote Fused Webhook Receivers](webhook-remote-receivers.md)) into the consumer's bucket-isolated JetStream subject (`webhooks.<account_id>.<bucket_id>.<service_id>.<webhook_name>.<event_name>`).

## Provider evidence and contract mapping

| Official evidence | Required behavior | Fused representation |
| --- | --- | --- |
| [Request verification](https://docs.slack.dev/authentication/verifying-requests-from-slack/) | HMAC-SHA256 over literal `v0`, request timestamp and untouched body, separated by colons; signature has `v0=` prefix; check timestamp freshness | Generic signature recipe with constant input and timestamp validation; app secret remains a bucket reference |
| [URL verification](https://docs.slack.dev/reference/events/url_verification/) | Verify authenticity before returning the challenge | Authenticated challenge response in the same verification policy |
| [HTTP Events API](https://docs.slack.dev/apis/events-api/using-http-request-urls/) | Public app-level request endpoint, prompt acknowledgment and retries | Bucket-owned webhook ingress (`POST /v1/buckets/{bucket_id}/webhooks`) and installation-bound remote receiver pull |
| [OAuth installation](https://docs.slack.dev/authentication/installing-with-oauth/) | HTTPS redirect, comma-separated scopes, `oauth.v2.access` exchange, distinct bot/user grants | Reviewed OAuth contract; start with a bot grant and one event scope |
| [Token rotation](https://docs.slack.dev/authentication/using-token-rotation/) | Rotation depends on app configuration | Verify the test app's setting before requiring refresh tokens; do not change production app settings |

## Acceptance sequence

1. Use a dedicated Slack app and test workspace. Obtain its client ID, client secret, and signing secret through private local input. Confirm token rotation settings and expose HTTPS routes for the consumer callback (`/workspace/connect/callback`) and broker ingress.
2. Prove signature verification locally: valid request, altered raw body, wrong signature, missing/duplicate timestamp or signature headers, stale/future timestamp, and authenticated versus unauthenticated challenge. Invalid requests and challenges must never publish events.
3. Launch separate broker and consumer Fused Engine processes with separate PostgreSQL databases, separate NATS listeners, and normal Registry enrollment. Register the Slack app on the broker via `PUT /managed-auth/broker/admin/apps/{serviceID}/{authName}` and attach the broker bucket webhook (`POST /v1/buckets/{bucket_id}/webhooks`) with signature policy v2.
4. Connect the consumer workspace through managed OAuth (`--auth-ref '${fused.bucket.auth.slack.oauth2}'`); confirm client/signing secrets remain broker-only and provider tokens remain consumer-owned.
5. Declare and apply an Execution Grant (`fused/grants/*.ts`) authorizing `slack:auth.test` and `events: ["slack:app_mention"]` with `transports: ["runtime", "mcp", "webhooks"]`.
6. Configure the Slack Events API Request URL and complete its signed challenge. Turn Socket Mode off so Slack uses the HTTP Request URL and subscribe to `app_mention`.
7. Verify execution and event delivery:
   - Call `slack:auth.test` via `@fused/runtime` (`POST /v1/execute`) and via `POST /mcp` (`search_docs` + `execute`), checking `ok: true` without logging identity data or credentials.
   - Stream the fresh `app_mention` event over `GET /v1/events/stream` (`fused.streamEvents`) and acknowledge it durably (`POST /v1/events/ack`).
   - Verify delivery only to the authorized consumer installation, durable recovery after receiver restart, rejection of unauthorized tokens (`401`/`403`), and clean teardown on Grant revocation (`fused-cli grant revoke`).
8. If token rotation is enabled, force a test connection due and verify the consumer refresh worker renews it through the broker. Test `fused-cli workspace managed-auth disable` and `enable` while confirming the consumer retains its local encrypted connection.

Do not log message bodies, OAuth tokens, signatures, or secrets in acceptance evidence.
