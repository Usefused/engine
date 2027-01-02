# Fused workspace agent

This package runs the Fused workspace assistant in-process inside Fused Engine using
the pure-Go Harnest embedded runtime (`harnest.dev/harnest/embedded`). It provides
session history, authenticated actor isolation, progressive skills, and suspended
frontend-tool and human-approval continuations without a Python interpreter or child
process.

The bundled agent is enabled by default. Operators can disable it with
`engine.ai.enabled: false` in Engine configuration or `FUSED_AGENT_ENABLED=false`.
An explicit environment value overrides YAML. Model inference uses Registry by
default, or an operator-configured OpenAI-compatible gateway.

## Request flow

1. The browser uses its normal Fused session and CSRF protection to call `/agent`.
2. Engine verifies the workspace actor and forwards only allowlisted conversation
   routes to the embedded Harnest HTTP handler over an in-memory round-tripper,
   authenticating the internal agent session with a short-lived, agent-only
   HS256 token that cannot authorize general Engine API calls or runtime execution.
3. Harnest runs the Go Fused agent with embedded `instructions.md` and `skills/`.
   It owns conversation history and checkpoints in memory, and loads full skill
   instructions on demand through `load_skill`.
4. Model calls use Registry's licensed `/api/ai/v1/chat/completions` (Cloud) or
   `/agent/v1/chat/completions` (Enterprise Local) gateway by default, or the
   configured custom OpenAI-compatible gateway. Outbound requests disable redirects
   and ambient proxy variables, serialize tool calls (`parallel_tool_calls: false`),
   and send `X-API-Key` only for Registry gateways.
5. A frontend tool suspends the response. The browser validates the current page
   revision, field visibility, and existing API permissions, then submits the result
   to `/agent/client-tools/{id}`. Harnest resumes the same response.

## Fused invariants

- Replies use visible names or slugs. UUIDs stay in tool arguments and link
  destinations unless the user explicitly asks to see an ID.
- All 13 agent tools are declarative client tools executed in the browser under the
  signed-in user's existing permissions; there are no server-side execution, submit,
  deploy, provider-execution, or permission-changing tools.
- Navigation, non-sensitive draft edits, and validation/compilation run directly.
  Saving, submitting, creating, deleting, and deploying remain manual user actions.
  The transport supports Harnest human approval for future protected tools; it never
  treats an approval as permission to invoke an undeclared frontend action.
- Secret values remain hidden and uneditable.
- `identity.go` verifies Engine-issued HS256 identities using Fused's actor and
  workspace scope.
- `gateway.go` isolates model credentials and connections per embedded runtime. It
  never reads unrelated Engine configuration or ambient provider credentials.
- Session and checkpoint storage is in-memory and resets when Engine restarts; Engine
  database and encryption credentials are never exposed to the agent runtime.

## Testing

Run the embedded runtime unit and continuation tests directly without external
runtime downloads:

```bash
go test ./fused-agent ./internal/agentbundle ./cmd/engine/cmd -run 'Test.*Agent|TestEmbedded|TestVerify|TestGateway|TestSkill|TestClientTools'
```

For a deterministic browser check, build the UI and run
`node ui/scripts/fused-agent-revision-fixture.mjs`, then open
`http://127.0.0.1:18210/integrations/unified-apps/new?edit=fixture-checkout`.
