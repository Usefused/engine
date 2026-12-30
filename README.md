<a id="fused-engine"></a>

# <img src=".github/readme/engine.svg" width="30" height="30" alt=""> Fused Engine

**Fused — Token-Centric API & Agent Runtime**

Bring internal, partner, and third-party APIs into Fused once. Author pure TypeScript Services and Fused Apps without hardcoding secrets, bind credentials and inbound webhooks per environment in Buckets, and authorize workloads, backends, and AI agents through **Execution Grants** over a single Engine runtime.

[How it works](#how-it-works) · [Install and start](#install-and-start) · [One-click deploy](#one-click-deploy) · [Quickstart](#quickstart) · [Runtime SDKs](#runtime-sdks) · [Documentation](#documentation)

## How it works

Fused v1 separates **capability authoring** from **environment credentials** and **runtime authority** into four primitives behind one Engine runtime:

| Primitive | Responsibility | Holds secrets? |
| --- | --- | --- |
| **Service** (`fused/services/*.ts`) | Upstream API contract (OpenAPI, GraphQL, MCP, A2A, Google Discovery, Postman, AsyncAPI), Go-compiled transport policies (`auth`, `headers`, `cache`, `retry`, `timeout`), optional `ownerTeam` approval locking, and workspace-local `after: [usePii(...)]` hooks. | No |
| **App** (`fused/apps/*.ts`) | Pure composed or guarded TypeScript workflows (`app()`, `useFunction()`, `usePii()`) running in Engine's embedded QuickJS WebAssembly sandbox with AST-inferred internal operation grants. | No |
| **Bucket** | Environment, project, or tenant boundary holding encrypted secrets & static values, end-user OAuth/OIDC connections, and named inbound webhooks (`fused_bucket_webhooks`). | Yes (AES-256-GCM at rest) |
| **Execution Grant** (`fused/grants/*.ts`) | Team-approvable authority scoping exact flat-catalog operations (`service:operation`, `app:function`), webhook events, transports (`runtime`, `mcp`, `webhooks`), bound Bucket(s), TTL bounds, and OIDC trust bindings. | No (mints short-lived Ed25519 JWTs) |

### Single Engine runtime & control plane

- **HTTP Execution (`POST /v1/execute`)**: Runs any authorized flat-catalog operation (`acme-billing:getInvoice` natively in Go, or `billing-ops:refundInvoice` inside QuickJS WASM), with durable idempotency and async receipts (`GET /v1/executions/{id}`, `POST /v1/executions/{id}/rerun`).
- **Single MCP Endpoint (`POST /mcp`, `DELETE /mcp`)**: Streamable HTTP endpoint serving a token-filtered `search_docs` and `execute` catalog directly in Go, with instant session teardown on revocation or expiry.
- **Zero-Secret OIDC Token Exchange (`POST /v1/tokens/exchange`)**: Exchanges native workload OIDC assertions (Kubernetes projected ServiceAccounts, GitHub Actions, GCP metadata, AWS web identity, Okta, Entra ID) plus optional end-user `actor_token` JWTs for short-lived Ed25519 `fused-exec+jwt` runtime tokens (`GET /.well-known/jwks.json`). Supports RFC 8693 form encoding and Fused JSON mode, plus depth-1 sub-agent narrowing (`POST /v1/tokens/substitute`).
- **Catalog Discovery & Event Streams (`GET /v1/catalog`, `GET /v1/events/stream`)**: Token-filtered schemas for local type generation and verified inbound webhook Server-Sent Events.
- **Engine GraphQL Control Plane (`/engine/graphql`)**: All control-plane reads — Execution Grants (`executionGrants`, `executionGrant`, `executionGrantApprovals`, `executionGrantTokens`), OIDC providers (`oidcProviders`, `oidcProvider`), signing keys (`signingKeys`), service ownership (`workspaceServiceOwner`), published services (`publishedServices`, `publishedService`), Buckets, connections, RBAC, Apps, and audit activity — are served over `/engine/graphql`.
- **Admin UI (`/integrations/grants`)**: Embedded web console for reviewing Execution Grants, OIDC trust providers, team approvals, reproducible TypeScript/CLI exports, opt-in break-glass static tokens, Buckets, Webhooks, and Activity.

## Install and start

For a local install on macOS or Linux, have these ready:

- **PostgreSQL 16+** for workspace data, encrypted credentials, durable execution receipts, and operation caching.
- **A [Fused license key](https://usefused.com/signup)** to start Engine.
- **Node.js 24.x (`>= 24.22.3`)** for compiling TypeScript Apps during `plan`/`apply`. Docker images include it; runtime execution itself runs natively in Go and QuickJS WebAssembly.

### 1. Install Engine and the CLI

```bash
curl -fsSL https://raw.githubusercontent.com/Usefused/engine/main/install.sh | bash
curl -fsSL https://raw.githubusercontent.com/Usefused/cli/main/install.sh | bash
export PATH="$HOME/.local/bin:$PATH"
```

### 2. Start Engine

Generate a 32-byte encryption key once with `openssl rand -base64 32`. Keep the same key across restarts so Engine can decrypt stored credentials, signing keys, and cached responses.

```bash
export FUSED_DATABASE_URL='postgres://fused:password@localhost:5432/fused?sslmode=disable'
export FUSED_LICENSE_KEY='<your-license-key>'
export FUSED_ENCRYPTION_KEY='<your-generated-encryption-key>'
fused-engine start
```

Open the **[Admin UI](http://localhost:8081)** (including **`/integrations/grants`**). Engine applies its schema migrations and starts embedded NATS automatically. The Bridge gRPC listener defaults to port `50051`.

### 3. Connect from a second terminal

```bash
fused-cli config set engine-url http://localhost:8081
fused-cli login
fused-cli whoami
```

<details>
<summary><strong>File configuration and Docker deployments</strong></summary>

**Configuration file.** Copy [engine.yaml](engine.yaml), replace its placeholders, and remove the local `cloud_registry_endpoint` override to use the default Fused Cloud Registry (set `registry_endpoint` only when connecting an Enterprise Engine to a self-hosted Local Registry). Start Engine with `fused-engine start --config /path/to/engine.yaml`. Existing environment variables take precedence over YAML defaults. See the [configuration reference](docs/engine-configuration.md).

**Docker and hosted setup.** Follow the [Docker guide](docs/docker.md). Fused Apps execute inside Engine's embedded QuickJS WebAssembly sandbox and work under Docker's default seccomp profile with no custom host security profiles or separate worker binary. Set `FUSED_UNIFIED_APP_WORKER_REQUIRED=true` to enforce readiness and verify that `/health` reports `unified_app_worker_ready: true`.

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
- **Hostlier**: Hostlier v2 `.hostlier` manifests with managed PostgreSQL or bundled PostgreSQL 16 sidecar and native gRPC support in [deploy/hostlier](deploy/hostlier/README.md).

## Quickstart

### 1. Onboard a Service and store credentials in a Bucket

Import an OpenAPI, GraphQL, MCP, A2A, or Google Discovery contract (or scaffold a TypeScript service module with `fused-cli service init`):

```bash
fused-cli import plan --url https://api.example.com/openapi.yaml --name "Acme Billing" --slug acme-billing
fused-cli import apply
fused-cli service add acme-billing
fused-cli connect acme-billing --bucket default
```

### 2. Author a Fused App (optional)

Create an App only when you want composed or guarded multi-step workflows across services (pass optional `--owner-team <team-slug>` to assign team ownership and require approval on Grants):

```bash
fused-cli app init billing-ops
fused-cli app plan -f fused/apps/billing-ops.ts
fused-cli app apply -f fused/apps/billing-ops.ts
```

### 3. Create an Execution Grant and bind workload OIDC trust

```bash
# Register an OIDC provider once per workspace (for example GitHub Actions, Kubernetes, or GCP).
fused-cli grant provider add github-actions --preset github-actions

# Create an Execution Grant spanning native service operations and App functions.
fused-cli grant create checkout-backend \
  --bucket default \
  --allow acme-billing:getInvoice,billing-ops:refundInvoice \
  --transport runtime,mcp \
  --allow-developer-mint

# Bind the Grant to a specific workload identity.
fused-cli grant bind-oidc checkout-backend \
  --name deploy-workflow \
  --provider github-actions \
  --claim repository_owner_id=12345678 \
  --claim repository=acme-corp/checkout-api \
  --claim environment=production
```

Or scaffold grants declaratively with `fused-cli grant init <name>` (creating `fused/grants/<name>.ts`) using `grant(...)` and `trust.*` from `@fused/runtime` and deploy with `fused-cli grant plan` and `fused-cli grant apply`.

### 4. Sync local static types and call Engine

```bash
fused-cli sync --grant checkout-backend --language typescript
```

```ts
import { createFused, oidc } from '@fused/runtime';

const fused = createFused({
  engineUrl: process.env.FUSED_ENGINE_URL!,
  auth: oidc({ grant: 'checkout-backend' }),
});

const invoice = await fused.call('acme-billing:getInvoice', { invoiceId: 'inv_123' });
const refund = await fused.call('billing-ops:refundInvoice', {
  invoiceId: invoice.id,
  reason: 'duplicate_charge',
});
```

## Runtime SDKs

Fused v1 eliminates per-app hosted SDK package builds in favor of **one zero-dependency static Runtime SDK per language** plus deterministic local type generation via `fused-cli sync`:

| Language | Package / Module | Local type sync command | Guide |
| --- | --- | --- | --- |
| **TypeScript / Node 24+ / Edge / Browser** | `@fused/runtime` | `fused-cli sync --grant <name> --language typescript` | [runtime/sdk/README.md](runtime/sdk/README.md) |
| **Python 3.10+** (sync & async) | `fused-runtime` | `fused-cli sync --grant <name> --language python` | [runtime/sdk-python/README.md](runtime/sdk-python/README.md) |
| **Go 1.24+** | `github.com/Usefused/fused-go` | `fused-cli sync --grant <name> --language go` | [runtime/sdk-go/README.md](runtime/sdk-go/README.md) |
| **App & Service DSL** | `@fused/unified-app` (`./services`) | Compiled during `fused-cli app plan` / `fused-cli plan` | [runtime/execution/README.md](runtime/execution/README.md) |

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
- [Fused Bridge](docs/bridge.md)
- [Engine Configuration](docs/engine-configuration.md) · [Docker](docs/docker.md) · [One-Click Deploy](docs/one-click-deploy.md) · [License Key](docs/license-key.md) · [Telemetry](docs/telemetry.md)
