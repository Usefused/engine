# Testing the Fused agent registry

Use `codex/agent-service-registry` in all three repositories: Engine, CLI, and the root SDK generator. The worktree includes all three. Registration storage is Engine-local. SDK package generation also needs this branch's Registry/generator; direct A2A and MCP calls do not need package generation.

## Automated integration test

Use an empty PostgreSQL 17 test database. The test creates its own schema and removes that schema on completion. It does not use the Engine's normal database environment variable.

```sh
cd engine-release
export FUSED_AGENT_TEST_DATABASE_URL='postgres://USER@127.0.0.1:5432/fused_agents_test?sslmode=disable'
go test ./internal/engine/api -run TestRegisteredAgentsPostgresLifecycle -count=1 -v
```

This exercises real persistence, registration updates, directed grants, filtered discovery, allowed/denied A2A calls, task isolation, SDK and MCP app plan/apply, actual runtime tokens, revocation after planning, and immediate runtime denial after grant revocation. Other test packages cover MCP tool adaptation, card validation, CLI receipt integrity, and generated SDK clients.

## Build and run

Use the existing Engine development configuration with a **separate test database**, and a test Engine port. Follow the repository's normal startup instructions; the migration runs during startup. Build dependencies through the existing commands:

```sh
cd engine-release
make build
cd ../cli
go build -o /tmp/fused-cli-agent-test .
```

The CLI uses the normal saved login, `--engine-url`, `--key`, timeout, and request ID options. Point it at the test Engine. Open **Integrations → Agents** for registration, card descriptions, caller grants, and credentials.

## Two local agents

For real Harnest/ADK agents with model-driven delegation, authenticated origins, and a registration guide, use [the Support and Billing Harnest example](harnest/README.md). The standard-library fixture below is a smaller protocol-only test.

Run the fixture from the Engine checkout:

```sh
python3 examples/agents/server.py
```

In a second terminal, using the CLI built above:

```sh
/tmp/fused-cli-agent-test agent register --file examples/agents/billing.agent.yaml
/tmp/fused-cli-agent-test agent register --file examples/agents/support.agent.yaml
```

Save the returned registration UUIDs as `BILLING_ID` and `SUPPORT_ID`, then grant only the Support → Billing direction:

```sh
/tmp/fused-cli-agent-test agent grant "$BILLING_ID" agent "$SUPPORT_ID"
/tmp/fused-cli-agent-test agent token create "$SUPPORT_ID" support-local
/tmp/fused-cli-agent-test agent token create "$BILLING_ID" billing-local
```

Save the one-time tokens as `SUPPORT_TOKEN` and `BILLING_TOKEN`. Set `FUSED_ENGINE_URL` to your test Engine URL:

```sh
curl "$FUSED_ENGINE_URL/v1/agents/discover" -H "Authorization: Bearer $SUPPORT_TOKEN"
curl "$FUSED_ENGINE_URL/a2a/$BILLING_ID/message:send" \
  -H "Authorization: Bearer $SUPPORT_TOKEN" \
  -H 'Content-Type: application/a2a+json' -H 'A2A-Version: 1.0' \
  -d '{"message":{"messageId":"one","role":"ROLE_USER","parts":[{"text":"Invoice status?"}]}}'
```

The second response contains an opaque `fused_...` task handle. Use it with `GET /a2a/<billing-id>/tasks/<handle>` or `POST /a2a/<billing-id>/tasks/<handle>:cancel`. Reversing the caller/target without another grant returns 403. Revoking Support's grant also denies subsequent task calls and removes Billing from Support's discovery.

The fixture's loopback URLs work when Engine runs on the same host. A containerized Engine needs reachable HTTPS fixture URLs instead.

## Update and app selection

Add `id: <registered-UUID>` to a copy of the registration file to plan an update:

```sh
/tmp/fused-cli-agent-test agent plan --file billing.agent.yaml --receipt-out billing.plan.json --json
/tmp/fused-cli-agent-test agent apply --receipt billing.plan.json
/tmp/fused-cli-agent-test agent token list "$SUPPORT_ID"
```

Configuration holds card source, name, environment, owner, dependencies, and optional upstream connection settings. `accept_binding_change: true` acknowledges a connection change. Registration commands deliberately do not duplicate these fields as CLI flags. Agent review receipts use `agent plan/apply`; generic workspace/app plan discovery does not process these registration files.

To let an existing app call Billing, grant its family ID with `agent grant "$BILLING_ID" app "$APP_FAMILY_ID"`, then add this selection to a new app version:

```yaml
agents:
  billing:
    agent: billing
    environment: development
```

Use the existing app plan/apply workflow. MCP uses `search_docs` then `execute` with `operationId: agent:billing:sendMessage` and `params` containing the message. Generated SDKs expose the selected `agents` namespace. Grants permit whole agents; card skills remain descriptions.

This first version supports A2A 1.0 HTTP+JSON message sending, task reads, and cancellation. Streaming and push notifications are not advertised. The gateway protects calls sent through Fused; an origin that needs to forbid direct access must require its own gateway credential or network restriction.
