# MCP Authentication & End-User OAuth Connections

Fused v1 exposes **one workspace Streamable HTTP MCP endpoint** at `POST /mcp` (with session teardown via `DELETE /mcp`). Every MCP client presents a standard **Execution Token** (`Authorization: Bearer <token>`) authorized for the `mcp` transport — either a short-lived Ed25519 `fused-exec+jwt` minted via OIDC `POST /v1/tokens/exchange`, a depth-1 narrowed substitute token (`POST /v1/tokens/substitute`), or an opt-in break-glass static token.

## Connecting AI Agents & Coding Clients to `/mcp`

1. **Zero-secret agent orchestrators (recommended):**
   An orchestrator holding zero static Fused secrets calls `POST /v1/tokens/exchange` (or `fused.auth.mint({ allow: [...], transports: ['mcp'], actorToken, expiresIn: 300 })` in `@fused/runtime`, `fused-runtime`, or `github.com/Usefused/fused-go`) to mint a narrowly scoped 5–15 minute Ed25519 JWT strictly for the `mcp` transport and hands it to the MCP client:
   ```http
   POST /mcp HTTP/1.1
   Host: engine.acme.internal
   Authorization: Bearer <minted-ed25519-jwt>
   Content-Type: application/json
   Accept: application/json
   ```
2. **Depth-1 sub-agent narrowing:**
   An orchestrator holding a depth-0 delegable token (`can_delegate = true`) can call `POST /v1/tokens/substitute` with `"transports": ["mcp"]` to mint a strictly narrower depth-1 token (`can_delegate = false`) for a single agent session.
3. **Local developer workflow:**
   For local coding agents targeting an Execution Grant with `allow_developer_mint: true`, mint an ephemeral 10-minute JWT using your `fused-cli login` session:
   ```bash
   fused-cli grant mint dev-agent --transport mcp --expires-in 10m
   ```

## Cryptographic End-User OAuth Connection Routing

Upstream provider OAuth/OIDC credentials and connected user accounts live inside **Buckets** (`fused_connect_configs`, `fused_auth_connections`, `fused_connection_resources`). Never hand provider OAuth tokens to agents; bind the MCP session to a fixed end-user connection inside Engine instead:

### Recommended: Verified `actor_token` via `POST /v1/tokens/exchange`

Configure the Execution Grant with `actor_mode: "required"` and attach an `actorProvider` to its OIDC trust binding. When the orchestrator exchanges its workload OIDC `subject_token` together with the signed end-user `actor_token`:

1. Engine cryptographically verifies `actor_token` against the configured end-user IdP JWKS, expected audience, and `actor_claim_rules`.
2. Engine derives `end_user_ref` strictly from the verified JWT claim (default `sub`), resolves the user's connected upstream OAuth account inside the Grant's bound bucket, and seals the exact `(service_id, auth_name, auth_connection_id, resource_id)` rows into the minted JWT (`binding_mode = "fixed"`).
3. Any runtime attempt by an agent or prompt injection to supply a different `end_user_ref` or `resource_id` is rejected fail-closed. In fact, `/mcp`'s `execute` tool schema omits `end_user_ref` and `resource_id` altogether — exposing only non-identity routing controls (`auth_type`, `auth_name`, `environment`).

### Managed OAuth & Connected User Setup

Connect upstream user accounts into a Bucket via the Fused UI or CLI (`fused-cli connect <service> --bucket <bucket>`). If a required user OAuth connection is absent, expired without refresh, or requires selecting a provider resource, `/mcp` returns a sanitized error code (`connection_required`, `reconnect_required`, or `resource_selection_required`) without leaking credentials or raw provider payloads.

## Session Lifecycle, Revocation & PII Isolation

- **Session binding:** Initializing `/mcp` returns an `Mcp-Session-Id` header bound strictly to `(tokenID, parentTokenID, grantID)` with bounded active sessions (default 4,096) and idle timeout (default 30 minutes), capped by the token's `expires_at`.
- **Instant termination:** Revoking the Execution Grant (`fused-cli grant revoke`), withdrawing a team approval (`fused-cli grant revoke-approval`), self-revoking a JWT (`POST /v1/tokens/revoke`), or revoking a parent token immediately terminates all matching live `/mcp` sessions across Engine replicas via JetStream fan-out and purges their ephemeral session-scoped PII vault entries.
- **Explicit teardown:** Clients can close a session cleanly with `DELETE /mcp` and `Mcp-Session-Id: <id>`.
- **Control-plane separation:** Workspace management OAuth tokens (`/oauth/*`) cannot authenticate `/mcp`, and runtime Execution Tokens cannot call management routes or `/engine/graphql`.
