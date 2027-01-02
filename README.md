<a id="fused-engine"></a>

# <img src=".github/readme/engine.svg" width="30" height="30" alt=""> Fused Engine

**Fused — Token-Centric API & Agent Runtime**

Bring internal, partner, and third-party APIs into Fused once. Author pure TypeScript Services and Fused Apps without hardcoding secrets, bind credentials and inbound webhooks per environment in Buckets, and authorize workloads, backends, and AI agents through **Execution Grants** over a single Engine runtime.

[How it works](#how-it-works) · [Install and start](#install-and-start) · [One-click deploy](#one-click-deploy) · [Quickstart](#quickstart) · [Runtime SDKs](#runtime-sdks) · [Documentation](#documentation)

## How it works

Fused separates **capability authoring** from **environment credentials** and **runtime authority** into four primitives behind one Engine runtime:

| Primitive | Responsibility | Holds secrets? |
| --- | --- | --- |
| **Service** (`fused/services/*.ts`) | Upstream API contract (OpenAPI, GraphQL, MCP, A2A, Google Discovery, Postman, AsyncAPI), Go-compiled transport policies (`auth`, `headers`, `cache`, `retry`, `timeout`, rate limits, pagination), optional `ownerTeam` approval locking, and workspace-local `after() { usePii(...); }` hooks. | No |
| **App** (`fused/apps/*.ts`) | Pure composed or guarded TypeScript workflows (`app()`, `useFunction()`, `fused.call()`, `usePii()`) running in Engine's embedded WebAssembly sandbox with AST-inferred internal operation grants. | No |
| **Bucket** | Environment, project, or tenant boundary holding encrypted secrets & static values, end-user OAuth/OIDC connections, per-bucket synced MCP catalogs, and named inbound webhooks (`fused_bucket_webhooks`). | Yes (AES-256-GCM at rest) |
| **Execution Grant** (`fused/grants/*.ts`) | Team-approvable authority scoping exact flat-catalog operations (`<service>:<op>`, `<service>/mcp:<tool>`, `<service>/a2a:<action>`, `<app>:<fn>`), webhook events, transports (`runtime`, `mcp`, `webhooks`), bound Bucket(s), cluster-wide NATS JetStream quotas (`rateLimitRpm`, `concurrencyLimit`), TTL bounds, and OIDC trust bindings. | No (mints revocable opaque tokens `fused-tok-...`) |

### Single Engine runtime & control plane

- **HTTP Execution (`POST /v1/execute`)**: Runs any authorized flat-catalog operation (`acme-billing:getInvoice`, `github/mcp:get_me`, `dispute-agent/a2a:sendMessage`, or `billing-ops:refundInvoice`), returning a clean `ExecutionReceipt` (`status`, `execution_id`, `output`, `action_required`, `read_handle`) with durable idempotency, inline OAuth `action_required` connect URLs, and async receipts (`GET /v1/executions/{id}`, `POST /v1/executions/{id}/rerun`).
- **Single MCP Endpoint (`POST /mcp`, `DELETE /mcp`)**: Streamable HTTP endpoint serving a token-filtered `search_docs` and `execute` catalog directly in Go, with instant session teardown on revocation or expiry.
- **Zero-Secret OIDC Token Exchange (`POST /v1/tokens/exchange`)**: Exchanges native workload OIDC assertions (Kubernetes projected ServiceAccounts, GitHub Actions, GCP metadata, AWS web identity, Okta, Entra ID) plus optional end-user `actor_token` JWTs for short-lived revocable opaque runtime tokens (`fused-tok-...`). Supports RFC 8693 form encoding and Fused JSON mode, parent-only depth-1 narrowed substitute tokens (`POST /v1/tokens/substitute` -> `fused-sub-...`), and instant self-revocation (`POST /v1/tokens/revoke`).
- **End-User OAuth Connect (`POST /v1/connect/sessions`, `GET /v1/connect/status`)**: Explicit connect session creation and status inspection within the presenting Execution Token's scope, complementing inline `action_required` receipts on `POST /v1/execute`.
- **Catalog Discovery & Durable Event Streams (`GET /v1/catalog`, `GET /v1/events/stream`, `POST /v1/events/ack`, `POST /v1/events/nack`)**: Token-filtered schemas for local type generation and verified inbound webhook Server-Sent Events with JetStream acknowledgement.
- **Engine GraphQL Control Plane (`/engine/graphql`)**: Control-plane reads — Execution Grants, OIDC providers, service ownership, Buckets, connections, RBAC, Apps, execution logs (`fused-cli logs <execution-id> [--full]`), and Activity / Grant Analytics — are served over `/engine/graphql`.
- **Admin UI (`/integrations/grants`, `/integrations/activity`)**: Embedded web console for reviewing Execution Grants, OIDC trust providers, team approvals, TypeScript `.ts` exports, opt-in break-glass static tokens, Buckets, Webhooks, Workspace Activity (`Requests`, `Failed`, `Action required`, `Average latency`/`P95`, leaders, `Usage breakdown`, clickable `Recent executions` receipts), and Grant Analytics.

## Install and start

For a local install on macOS or Linux, have these ready:

- **PostgreSQL 16+** for workspace data, encrypted credentials, durable execution receipts, and operation caching.
- **A [Fused license key](https://usefused.com/signup)** to start Engine.
- **Node.js 24.x (`>= 24.22.3`)** for compiling TypeScript Apps during `plan`/`apply`. Docker images include it; runtime execution itself runs natively in Go and WebAssembly.

### 1. Install Engine and the CLI

```bash
curl -fsSL https://raw.githubusercontent.com/Usefused/engine/main/install.sh | bash
curl -fsSL https://raw.githubusercontent.com/Usefused/cli/main/install.sh | bash
export PATH="$HOME/.local/bin:$PATH"
```

### 2. Start Engine

Generate a 32-byte encryption key once with `openssl rand -base64 32`. Keep the same key across restarts so Engine can decrypt stored credentials, execution payloads, and cached responses.

```bash
export FUSED_DATABASE_URL='postgres://fused:password@localhost:5432/fused?sslmode=disable'
export FUSED_LICENSE_KEY='<your-license-key>'
export FUSED_ENCRYPTION_KEY='<your-generated-encryption-key>'
fused-engine start
```

Open the **[Admin UI](http://localhost:8081)** (including **`/integrations/grants`** and **`/integrations/activity`**). Engine applies its schema migrations and starts embedded NATS JetStream automatically.

### 3. Connect from a second terminal

```bash
fused-cli config set engine-url http://localhost:8081
fused-cli login
fused-cli whoami
```

<details>
<summary><strong>File configuration and Docker deployments</strong></summary>

**Configuration file.** Copy [engine.yaml](engine.yaml), replace its placeholders, and remove the local `cloud_registry_endpoint` override to use the default Fused Cloud Registry (set `registry_endpoint` only when connecting an Enterprise Engine to a self-hosted Local Registry). Start Engine with `fused-engine start --config /path/to/engine.yaml`. Existing environment variables take precedence over YAML defaults. See the [configuration reference](docs/engine-configuration.md).

**Docker and hosted setup.** Follow the [Docker guide](docs/docker.md). Fused Apps execute inside Engine's embedded WebAssembly sandbox and work under Docker's default seccomp profile with no custom host security profiles or separate worker binary. Verify readiness with `curl --fail http://localhost:8081/health`.

</details>

## One-click deploy

Deploy the published `ghcr.io/usefused/engine` container directly to your preferred host. See the [one-click deployment guide](docs/one-click-deploy.md) for platform capabilities, PostgreSQL requirements, and secret setup.

<p>
  <a href="https://deploy.workers.cloudflare.com/?url=https://github.com/Usefused/engine/tree/main/deploy/cloudflare&paid=true"><img src="https://deploy.workers.cloudflare.com/button?paid=true" alt="Deploy to Cloudflare" height="32"></a>
  <a href="https://vercel.com/new/clone?repository-url=https%3A%2F%2Fgithub.com%2FUsefused%2Fengine%2Ftree%2Fmain%2Fdeploy%2Fvercel&project-name=fused-engine&repository-name=fused-engine&env=FUSED_DATABASE_URL,FUSED_LICENSE_KEY,FUSED_ENCRYPTION_KEY&envDescription=PostgreSQL%2016%2B%20DSN%2C%20Fused%20license%20key%2C%20and%2032-byte%20base64%20encryption%20key%20(openssl%20rand%20-base64%2032)&envLink=https%3A%2F%2Fgithub.com%2FUsefused%2Fengine%2Fblob%2Fmain%2Fdocs%2Fengine-configuration.md"><img src="https://vercel.com/button" alt="Deploy with Vercel" height="32"></a>
  <a href="deploy/railway/README.md"><img src="https://railway.com/button.svg" alt="Deploy on Railway" height="32"></a>
  <a href="deploy/coolify/README.md"><img src=".github/readme/deploy-coolify.svg" alt="Deploy on Coolify" height="32"></a>
  <a href="deploy/pxxl/README.md"><img src=".github/readme/deploy-pxxl.svg" alt="Deploy on Pxxl" height="32"></a>
  <a href="deploy/hostlier/README.md"><img src=".github/readme/deploy-hostlier.svg" alt="Deploy on Hostlier" height="32"></a>
</p>

- **Railway**: Managed PostgreSQL 16 + Engine template, `railway.json`, and `.railway/railway.ts` IaC in [deploy/railway](deploy/railway/README.md).
- **Coolify**: Ready-to-deploy Compose stack with bundled PostgreSQL 16 in [deploy/coolify](deploy/coolify/README.md).
- **Pxxl (`pxxl.app`)**: Web Service Dockerfile and `pxxl.toml` template in [deploy/pxxl](deploy/pxxl/README.md).
- **Hostlier**: Hostlier v2 `.hostlier` manifests with managed PostgreSQL or bundled PostgreSQL 16 sidecar in [deploy/hostlier](deploy/hostlier/README.md).

## Quickstart

### 1. Onboard a Service and store credentials in a Bucket

Scaffold a declarative TypeScript service module under `fused/services/*.ts` (supporting OpenAPI, GraphQL, Postman, Google Discovery, MCP, and A2A surfaces), apply it, and store provider credentials in a bucket:

```bash
fused-cli service init acme-billing --openapi https://api.example.com/openapi.yaml
fused-cli service plan acme-billing
fused-cli service apply acme-billing
fused-cli connect acme-billing --bucket default
```

### 2. Author a Fused App (optional)

Create a Fused App when you want composed or guarded multi-step workflows across services (pass optional `--owner-team <team-slug>` to assign team ownership and require approval on Grants; use `fused-cli find --app billing-ops` to search and insert typed operations interactively):

```bash
fused-cli app init billing-ops
fused-cli app plan billing-ops
fused-cli app apply billing-ops
```

### 3. Declare an Execution Grant and bind workload OIDC trust

```bash
# Register an OIDC provider once per workspace (for example GitHub Actions, Kubernetes, or GCP).
fused-cli grant provider add github-actions --preset github-actions

# Scaffold a declarative Execution Grant at fused/grants/checkout-backend.ts.
fused-cli grant init checkout-backend \
  --bucket default \
  --allow acme-billing:getInvoice,billing-ops:refundInvoice

# Optionally browse and add multi-surface operations interactively (Space to multi-select):
fused-cli find --grant checkout-backend

# Add trust.github(...) / trust.k8s(...) rules in fused/grants/checkout-backend.ts, then plan & apply:
fused-cli grant plan checkout-backend
fused-cli grant apply checkout-backend
```

### 4. Sync local static types and call Engine

```bash
fused-cli grant sync checkout-backend --language typescript
```

```ts
import { createFused, oidc } from '@fused/runtime';
import './fused/generated';

const fused = createFused({
  engineUrl: process.env.FUSED_ENGINE_URL!,
  auth: oidc({ grant: 'checkout-backend' }),
});

const invoiceRes = await fused.call('acme-billing:getInvoice', { invoiceId: 'inv_123' });
if (invoiceRes.status === 'completed') {
  const refundRes = await fused.call('billing-ops:refundInvoice', {
    invoiceId: invoiceRes.output.id,
    reason: 'duplicate_charge',
  });
  console.log(refundRes.status, refundRes.executionId);
}
```

## Runtime SDKs

Fused ships **one zero-dependency static Runtime SDK per language** plus deterministic local type generation via `fused-cli grant sync` and `fused-cli app sync`:

| Language | Package / Module | Local type sync command | Guide |
| --- | --- | --- | --- |
| **TypeScript / Node 24+ / Edge / Browser** | `@fused/runtime` | `fused-cli grant sync <name> --language typescript` | [runtime/sdk/README.md](runtime/sdk/README.md) |
| **Python 3.10+** (sync & async) | `fused-runtime` | `fused-cli grant sync <name> --language python` | [runtime/sdk-python/README.md](runtime/sdk-python/README.md) |
| **Go 1.24+** | `github.com/Usefused/fused-go` | `fused-cli grant sync <name> --language go` | [runtime/sdk-go/README.md](runtime/sdk-go/README.md) |
| **App & Service DSL** | `@fused/unified-app` (`@fused/services`) | `fused-cli app sync [app]` / `fused-cli service plan` | [runtime/execution/README.md](runtime/execution/README.md) |

## Documentation

- [Execution Grants, OIDC Token Minting & Team Approvals](docs/execution-grants-and-oidc.md)
- [Service Policies, Caching & PII Post-Cache Isolation](docs/service-caching.md)
- [HTTP Execution API (`POST /v1/execute`, Catalog & Receipts)](docs/app-execution-rest.md)
- [MCP Agent Execution (`/mcp`)](docs/mcp-agent-execution.md)
- [MCP Authentication & End-User OAuth Connections](docs/mcp-oauth-connections.md)
- [App Authoring (`fused/apps/*.ts`)](docs/unified-app-configuration.md)
- [Durable Receipts, Idempotency & Reruns](docs/unified-app-recovery.md)
- [Bucket-Owned Webhooks & Webhook Triggers](docs/unified-app-webhooks.md)
- [Scheduled Triggers](docs/unified-app-schedules.md)
- [Remote Webhook Receivers (Broker Relay)](docs/webhook-remote-receivers.md)
- [Webhooks UI & Private Diagnostics](docs/webhooks-ui.md)
- [Workspace & Resource Permissions](docs/app-type-permissions.md)
- [Engine Configuration](docs/engine-configuration.md) · [Docker](docs/docker.md) · [One-Click Deploy](docs/one-click-deploy.md) · [License Key](docs/license-key.md) · [Telemetry](docs/telemetry.md)
