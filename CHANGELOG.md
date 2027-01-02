# Changelog

## Unreleased

- Consolidate execution runtime around single workspace `POST /v1/execute`, `GET /v1/catalog`, `GET/POST /v1/executions/{id}`, `POST /v1/connect/sessions`, `GET /v1/connect/status`, `GET /v1/events/stream`, `POST /v1/events/ack|nack`, and `POST /mcp`.
- Issue revocable opaque execution tokens (`fused-tok-...` via OIDC token exchange or developer/break-glass mint, and depth-1 `fused-sub-...` substitutes) backed by cluster-wide NATS JetStream quota accounting (`FUSED_TOKEN_QUOTAS`).
- Support surface-qualified multi-surface targets (`<service>:<operation>`, `<service>/mcp:<tool>`, `<service>/a2a:<action>`, `<app>:<function>`) with bucket-scoped MCP catalog sync and inline OAuth `action_required` receipts.
- Add `execution.payload.read`-gated execution logs (`fused-cli logs <execution-id> [--full]`), Workspace Activity (`/integrations/activity`), and Grant Analytics.
- Embed the WebAssembly Fused App sandbox directly inside the single Engine binary across Linux, macOS, and Windows.
- Serve stateless MCP tool discovery and documentation search directly from the authorized catalog without spawning execution sandboxes.
