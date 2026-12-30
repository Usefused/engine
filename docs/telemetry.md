# Telemetry & Audit Observability

Fused Engine exports traces, metrics, and logs via OpenTelemetry (OTLP/HTTP) when endpoints are configured. When no OTLP endpoint is set, traces and metrics run as no-op providers while structured logs write to stderr.

## Configuration

| Environment Variable | Purpose |
| --- | --- |
| `OTEL_SERVICE_NAME` | Service name attached to telemetry (typically `engine` or `fused`). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Shared OTLP/HTTP base endpoint (for example `http://collector:4318`). |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | Optional traces-specific endpoint (overrides shared endpoint). |
| `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | Optional metrics-specific endpoint (overrides shared endpoint). |
| `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` | Optional logs-specific endpoint (overrides shared endpoint). |
| `OTEL_LOGS_EXPORTER=none` | Disables OTLP log export (console logs still go to stderr; traces/metrics unaffected). |
| `FUSED_ENGINE_ENVIRONMENT` | Deployment label attached to telemetry (default `production`). |

Signal-specific environment endpoints take precedence over `OTEL_EXPORTER_OTLP_ENDPOINT`, which takes precedence over `observability.otel_target` in `engine.yaml`.

## What Is Recorded

Engine records bounded operational metadata and lineage on execution receipts, OTEL spans, and immutable audit events:

- **Authority & routing lineage:** `grant_id`, `grant_rev`, `token_id`, `parent_token_id` (nullable for root/depth-0 tokens), `bucket_id`, and `auth_connection_id`.
- **Execution metrics:** Route class, flat-catalog operation key, service/endpoint IDs, HTTP outcome/status labels, retry counts, pagination page counts, operation cache hit/stale/miss status, App admission wait/outcomes (`engine.unified_app.admission.wait`, `engine.unified_app.admission.requests`), and webhook verification outcomes.
- **Zero-secret & zero-PII invariant:** Bearer JWTs, static Execution Tokens, token hashes, OIDC assertions, `actor_token` JWTs, Grant allowlists, Bucket secrets, and raw request/response payloads are **never** written to logs, OTEL span attributes, metrics, or ordinary execution receipts.

## Registry Aggregate Reporting

Independent of OTLP export, Engine derives commercial usage from first-seen durable physical execution events, commits counters atomically alongside receipts, and transmits non-secret idempotent aggregates (report ID, closed-vocabulary metric, time bucket, count, and build identity) to Registry. Public-service insights report only bounded endpoint latency/retry aggregates — never payloads, headers, credentials, end-user references, local app identities, or raw failure text.

## `/mcp` Sessions & Reverse-Proxy Provenance

MCP session records retain bounded self-reported `initialize.clientInfo.name` / `version` and initial observed client IP for authorized Activity views (`audit.read`); they are excluded from OTEL traces, logs, and metrics.

Behind a reverse proxy, configure `FUSED_MCP_TRUSTED_PROXY_CIDRS` as a comma-separated list of trusted proxy CIDRs (for example `192.0.2.10/32,2001:db8:1::/64`). Engine walks `X-Forwarded-For` from the right and stops at the first untrusted hop, falling back to the direct peer on invalid headers or configuration.

## App Receipts & Private Diagnostics

- Ordinary Activity readers (`app.unified_app.read` + `audit.read`) inspect execution IDs, App version, total duration, execution phases, and bounded authored error messages (`error.message`) without viewing raw upstream bodies.
- Raw provider errors, stack traces, and private payloads remain gated behind explicit private diagnostics endpoints and permissions, encrypted at rest with per-record DEKs, and are never exported into OTLP signals.
