<a id="engine-configuration"></a>

# Fused Engine Configuration

Start Fused Engine with `fused-engine start --config /path/to/engine.yaml`. A missing or empty config file retains environment-only startup behavior.

At startup, Engine validates YAML and bridges declared operator settings into the process environment before initializing telemetry, PostgreSQL, NATS, or runtime subsystems. Precedence is:

1. Explicit CLI flags (where supported)
2. Existing non-empty environment variables (including loaded `.env` values)
3. Explicit YAML values
4. Subsystem defaults

Omitted YAML keys never clear environment variables. Restart Engine to apply configuration changes.

```yaml
database:
  max_conns: 10
  max_conn_idle_time: 30m
server:
  http_port: 8081
  grpc_host: 127.0.0.1
  grpc_port: 50051
  webhook_port: ""
nats:
  url: nats://broker:4222
  rate_limit_replicas: 1
  credentials_file: /run/secrets/nats.creds
observability:
  environment: staging
  service_name: fused
  otel_target: http://collector:4318
engine:
  public_url: https://engine.acme.internal
  execution_result_retention_days: 7
  unified_apps:
    max_concurrency: 1
    max_worker_concurrency: 4
    queue_capacity: 256
    queue_timeout_seconds: 5
```

## Database, Public Origin & Listeners

| YAML field | Environment variable | Default / CLI flag |
| --- | --- | --- |
| `database.url` | `FUSED_DATABASE_URL` | `DATABASE_URL` alias also takes precedence over YAML |
| `database.max_conns` | `FUSED_DATABASE_MAX_CONNS` | `10` (positive integer) |
| `database.max_conn_idle_time` | `FUSED_DATABASE_MAX_CONN_IDLE_TIME` | `30m` (positive Go duration) |
| `engine.public_url` | `FUSED_ENGINE_PUBLIC_URL` | Canonical HTTPS origin for OIDC `expected_audience`, JWT `iss`, OAuth callbacks, and webhooks |
| `engine.public_grpc_url` | `FUSED_ENGINE_PUBLIC_GRPC_URL` | External Bridge gRPC endpoint |
| `server.http_port` | `FUSED_ENGINE_HTTP_PORT` | `8081`; `--port` (PaaS `PORT` acts as fallback over YAML) |
| `server.grpc_host` | `FUSED_ENGINE_GRPC_HOST` | `127.0.0.1`; `--grpc-host` |
| `server.grpc_port` | `FUSED_ENGINE_GRPC_PORT` | `50051`; `--grpc-port` |
| `server.webhook_port` | `FUSED_ENGINE_WEBHOOK_PORT` | Empty shares HTTP listener; `--webhook-port` |

Minimum pool connections stay `0` so idle Engine replicas release PostgreSQL connections cleanly.

## NATS

| YAML field | Environment variable |
| --- | --- |
| `nats.url` | `NATS_URL` |
| `nats.store_dir` | `FUSED_NATS_STORE_DIR` |
| `nats.rate_limit_replicas` | `FUSED_NATS_RATE_LIMIT_REPLICAS` |
| `nats.credentials_file` | `NATS_CREDS_FILE` |
| `nats.nkey_seed_file` | `NATS_NKEY_SEED_FILE` |
| `nats.tls.ca_file` | `NATS_TLS_CA_FILE` |
| `nats.tls.cert_file` | `NATS_TLS_CERT_FILE` |
| `nats.tls.key_file` | `NATS_TLS_KEY_FILE` |
| `nats.tls.server_name` | `NATS_TLS_SERVER_NAME` |

Omit `nats.url` to use Engine's embedded JetStream broker (`store_dir` applies to embedded mode). Multi-replica deployments require an external NATS JetStream cluster so Grant revocations, signing-key updates, operation cache generation bumps, and bucket webhook events fan out across all replicas. Token (`NATS_TOKEN`) and username/password (`NATS_USERNAME`, `NATS_PASSWORD`) environment credentials take precedence as a group over YAML credential files.

## Observability

| YAML field | Environment variable |
| --- | --- |
| `observability.environment` | `FUSED_ENGINE_ENVIRONMENT` (`--environment` wins) |
| `observability.service_name` | `OTEL_SERVICE_NAME` |
| `observability.otel_target` | `OTEL_EXPORTER_OTLP_ENDPOINT` |
| `observability.traces_endpoint` | `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` |
| `observability.metrics_endpoint` | `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` |
| `observability.logs_endpoint` | `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` |

See [Telemetry](telemetry.md) for signal precedence, `OTEL_LOGS_EXPORTER=none`, and secret-redaction invariants.

## App Admission & Retention

`engine.unified_apps.max_concurrency`, `max_worker_concurrency`, `queue_capacity`, and `queue_timeout_seconds` map directly to `FUSED_UNIFIED_APP_MAX_CONCURRENCY`, `FUSED_UNIFIED_APP_MAX_WORKER_CONCURRENCY`, `FUSED_UNIFIED_APP_QUEUE_CAPACITY`, and `FUSED_UNIFIED_APP_QUEUE_TIMEOUT_SECONDS`. Set `FUSED_UNIFIED_APP_WORKER_REQUIRED=true` to make `/health` return `503` if the QuickJS WASM sandbox readiness probe fails. Configure receipt retention with `engine.execution_result_retention_days` (default `7`; `0` disables expiry).

## Environment Variable Expansion in YAML

YAML scalar values may reference an existing environment variable via `${VARIABLE}`:

```yaml
database:
  url: "${DEPLOYMENT_DATABASE_URL}"
  max_conns: "${DEPLOYMENT_DATABASE_POOL_SIZE}"
```

Substitution runs in a single pass before validation (missing variables fail startup; values cannot inject YAML keys or trigger recursive expansion).

## Bundled Workspace Assistant (`engine.ai`)

The embedded UI includes an optional in-process pure-Go Harnest workspace assistant enabled by default (`engine.ai.enabled: true` or `FUSED_AGENT_ENABLED=true`; set `false` to disable). Optional configuration:

- Optional custom OpenAI-compatible gateway: `engine.ai.gateway.base_url` (`FUSED_AGENT_GATEWAY_URL`, HTTPS required except loopback), `model` (`FUSED_AGENT_MODEL`), and `api_key_env` (`FUSED_AGENT_API_KEY_ENV`, naming an environment variable rather than storing a literal key).
- Legacy `engine.ai.cache_dir` / `FUSED_AGENT_CACHE_DIR` and `engine.ai.runtime_archive` / `FUSED_AGENT_RUNTIME_ARCHIVE` settings remain accepted for configuration compatibility but are no longer used now that the agent runs in-process without external runtime downloads.
- Authenticated UI users can check readiness at `/agent/status`. Sensitive inputs and containers use `data-fused-visible="false"` (excluding values from assistant context) and `data-fused-editable="false"` (blocking immediate server-mutating toggles).

## Imported Upstream MCP Preview Gate

Importing external upstream MCP servers as workspace service surfaces is disabled by default. Set `FUSED_ENABLE_IMPORTED_MCP=true` in the Engine environment (and standalone UI server if run separately) and restart to opt in. This is an operator rollout gate, not an authorization grant; ordinary Fused `/mcp` execution over native services and Fused Apps is always available.
