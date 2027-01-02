# Workspace & Resource Permissions

Fused enforces fine-grained RBAC across workspace-wide and resource-scoped boundaries (`workspace`, `service`, `bucket`, and `app`). Control-plane access is cleanly separated from runtime execution authority, which is governed exclusively by **Execution Grants** and revocable opaque **Execution Tokens** (`fused-tok-...`, `fused-sub-...`).

## Permission Catalogue

| Domain | Permissions | Grantable Scopes |
| --- | --- | --- |
| **Workspace** | `workspace.read`, `workspace.update` | `workspace` |
| **Services & Webhooks** | `service.read`, `service.consume`, `service.manage`, `service.webhook.diagnostics.read` | `workspace`, `service` |
| **Buckets & Credentials** | `bucket.read`, `bucket.values.read`, `bucket.use`, `bucket.manage`, `bucket.webhooks.subscribe`, `credentials.metadata.read`, `credentials.manage`, `credentials.reveal`, `connection.read`, `connection.manage` | `workspace`, `bucket` |
| **Apps** | `app.unified_app.read`, `app.unified_app.use`, `app.unified_app.create`, `app.unified_app.manage` | `workspace`, `app` |
| **Execution Grants & Tokens** | `token.read`, `token.manage` | `workspace` |
| **Catalogue & Registry** | `catalogue.read`, `catalogue.import`, `catalogue.manage`, `catalogue.cloud.read`, `catalogue.cloud.publish` | `workspace` |
| **Access, Audit & Payloads** | `access.read`, `access.manage`, `audit.read`, `execution.payload.read`, `account.read`, `account.manage`, `billing.read`, `billing.manage`, `notification.update` | `workspace` |

## Key Authorization Invariants

1. **App permissions (`app.unified_app.*`):** Fused Apps are granted through `app.unified_app.{read,use,create,manage}`. Internal dispatch template names (`app.read`, `app.use`, `app.create`, `app.manage`) are never accepted as external role grants or OAuth scopes.
2. **Execution Grants & OIDC administration:**
   - Creating, updating, revoking, or minting break-glass static tokens on Execution Grants requires `token.manage` alongside `bucket.use` (for outbound buckets), `bucket.webhooks.subscribe` (for inbound webhook-only buckets), and `service.consume` (or narrow `fused_operation_grants`) / `app.unified_app.use` for referenced targets.
   - Registering or deleting external OIDC providers requires `access.manage`.
   - Reading Grants and approvals via `/engine/graphql` admits both workspace `token.read`/`access.manage` readers and members of owning or approving teams (with fail-closed existence-oracle suppression for unauthorized actors).
   - Approving, rejecting, or withdrawing team approval on a locked service or App requires membership in the target's `owner_team_id` with `service.manage` (for services) or `app.unified_app.manage` (for Apps).
3. **Bucket webhook subscription isolation (`bucket.webhooks.subscribe`):** Lets a project's Execution Grant subscribe to inbound events from an org-level shared webhook bucket without granting `bucket.use`, outbound API operations, or secret metadata visibility.
4. **Execution payload inspection (`execution.payload.read`):** Reading execution metadata, attribution, and Engine vs. Provider latency (`fused-cli logs <execution-id>` or the **Activity** / **Grant Analytics** Execution Receipt drawer) requires workspace `audit.read`. Revealing raw captured request inputs and response outputs (`fused-cli logs <execution-id> --full` or **Reveal payload**) additionally requires explicit workspace `execution.payload.read` and is never reachable by delegated OAuth clients or runtime execution tokens.
5. **Private webhook diagnostics (`service.webhook.diagnostics.read`):** Raw captured inbound webhook payloads require an explicit service-scoped grant plus `service.read` and `audit.read`; ordinary readers and admins do not inherit it implicitly.
6. **Zero hot-path team RBAC on runtime calls:** Runtime calls (`POST /v1/execute`, `POST /mcp`, `GET /v1/events/stream`) authorize strictly against the verified opaque Execution Token, its Grant revision fence (`grant_rev`), and sealed App manifests — never running control-plane team RBAC queries on the execution hot path.

## OAuth Control-Plane Consent & Caching

Management OAuth clients must request an explicit non-empty scope subset from the concrete permissions above. Effective authority is bounded by the intersection of the client's registered scopes, consented scopes, and the user's live RBAC grants. Authorization snapshots are cached by `(credential_id, auth_revision)` so two OAuth clients belonging to the same user never share effective snapshots, and revoking a token or bumping authorization revision evicts cached snapshots immediately.
