# Two Harnest agents registered with Fused

These are independently runnable Harnest/ADK agents using native A2A 1.0 HTTP+JSON. Use the Fused Engine and CLI from `codex/agent-service-registry`; this registry feature is not on the release branch yet. The examples were tested with the local Harnest 2.6.1 source and Python 3.12. Install a compatible Harnest CLI using the [Harnest documentation](https://usefused.com/docs/harnest).

| Agent | What it does | What it can call |
| --- | --- | --- |
| Billing, port 8911 | Looks up fictional invoices `INV-1001` and `INV-1002`; explains amounts and payment status | No other agent |
| Support, port 8912 | Receives a support question and delegates billing questions | Billing, only after a Fused grant |

```text
Approved app → Fused → Support → Fused discovery + A2A → Billing
                      └ own runtime token              └ sample invoice tool

Billing → Fused → Support: denied unless separately granted
```

Agent skills describe behavior. Fused grants access to the whole registered agent. `requires_agents` records a requested dependency; it does **not** grant access. API-service permissions remain separate.

## 1. Configure the model and start the agents

Run these commands from this `harnest` directory. Both agents need an OpenAI-compatible model with tool calling. Copy `.env.example` into a private file, fill in your provider settings, and source it. Harnest does not load dotenv automatically. Live questions use your configured model provider; automated tests use a scripted model and make no paid model calls.

Give each agent a different random `AGENT_ORIGIN_TOKEN`, generated with `openssl rand -hex 32`. Keep those values private; Fused will use the same values from its secret bucket. In each terminal, set that agent's secret and the model settings:

```sh
export OPENAI_MODEL='your-tool-capable-model'
export OPENAI_BASE_URL='https://your-model-provider.example/v1'
export OPENAI_API_KEY='your-provider-key'
export AGENT_ORIGIN_TOKEN='the-private-origin-secret-for-this-agent'
```

Start Billing in one terminal:

```sh
harnest serve billing --port 8911
```

Start Support in another terminal, initially without a Fused runtime token:

```sh
harnest serve support --port 8912
```

Cards are public; agent execution requires the origin bearer token. Support can start before registration but cannot delegate until step 4 is complete.

```sh
curl --fail http://127.0.0.1:8911/.well-known/agent-card.json
curl --fail http://127.0.0.1:8912/.well-known/agent-card.json
```

These addresses require Engine and the agents to run on the same host. For containers or remote hosting, change each `agent-card.yaml` interface to the reachable HTTPS deployment URL, and update its registration `card_url`. The card's URL path controls Harnest's A2A route. Publish the A2A interface behind your normal HTTPS ingress; keep the origin authentication hook enabled.

## 2. Give Fused the origin credentials

In your management terminal, use your normal Fused CLI login with the **test Engine**. Its default HTTP port is 8081; use your configured port if different:

```sh
export FUSED_ENGINE_URL='http://127.0.0.1:8081'
fused-cli whoami
fused-cli bucket create agent-demo
fused-cli bucket secret set BILLING_ORIGIN_TOKEN --bucket agent-demo
fused-cli bucket secret set SUPPORT_ORIGIN_TOKEN --bucket agent-demo
```

The last two commands prompt for the secret values. Enter the matching `AGENT_ORIGIN_TOKEN` for each process. Copy the bucket's UUID from `bucket create` or `bucket show agent-demo`.

Two distinct credential types are involved:

| Credential | Lives in | Purpose |
| --- | --- | --- |
| Origin secret | Agent environment and Fused bucket | Lets Fused authenticate to that hosted agent |
| `fused_agent_…` runtime token | Calling agent's environment | Identifies the calling agent to Fused for discovery and authorization |

The calling agent's runtime token is never forwarded to the target origin. This demo trusts Fused as the origin principal; Fused enforces caller grants and task ownership.

## 3. Register the Agent Cards

Copy the templates so local deployment values stay untracked:

```sh
cp registration/billing.agent.yaml registration/billing.local.yaml
cp registration/support.agent.yaml registration/support.local.yaml
```

Replace `REPLACE_WITH_BUCKET_UUID` in both copies. Keep the `${bucket.secrets.…}` expressions as written: these are secret references, not token values or shell substitutions.

```sh
fused-cli agent register --file registration/billing.local.yaml
fused-cli agent register --file registration/support.local.yaml
```

The CLI fetches each card and uploads its contents. Save the returned registration `id` values as `BILLING_ID` and `SUPPORT_ID` in the management terminal. Registering a card does not deploy an agent or issue a runtime token.

For review before creation, use the existing file/receipt workflow instead of `register`:

```sh
fused-cli agent plan --file registration/billing.local.yaml --receipt-out registration/billing.plan.json --json
fused-cli agent apply --receipt registration/billing.plan.json
```

Apply uses the saved card contents. Do not run both creation paths for the same name/environment. Management needs `agent.manage`, bucket use needs `bucket.use`, and approving callers needs `access.manage`.

## 4. Approve Support → Billing and issue runtime identities

```sh
fused-cli agent grant "$BILLING_ID" agent "$SUPPORT_ID"
fused-cli agent token create "$SUPPORT_ID" support-local
fused-cli agent token create "$BILLING_ID" billing-local
```

Save the one-time token values privately as `SUPPORT_TOKEN` and `BILLING_TOKEN` in the management terminal. The Billing token is only needed for the reverse-call denial test below. Normal Billing operation needs no outbound Fused token.

Stop Support with Ctrl-C, then restart it in its own terminal with its existing model settings and origin secret plus:

```sh
export FUSED_ENGINE_URL='http://127.0.0.1:8081'
export FUSED_AGENT_TOKEN='the-one-time-token-issued-for-support'
export FUSED_AGENT_ENVIRONMENT='development'
harnest serve support --port 8912
```

Never put your Fused management key or Billing's token in Support's runtime environment.

## 5. Check discovery, an allowed call, and a denied call

In the management terminal, Support should discover Billing; Billing should discover no agents:

```sh
curl --fail "$FUSED_ENGINE_URL/v1/agents/discover" -H "Authorization: Bearer $SUPPORT_TOKEN"
curl --fail "$FUSED_ENGINE_URL/v1/agents/discover" -H "Authorization: Bearer $BILLING_TOKEN"
```

Support's identity can send an A2A request to Billing:

```sh
curl --fail-with-body "$FUSED_ENGINE_URL/a2a/$BILLING_ID/message:send" \
  -H "Authorization: Bearer $SUPPORT_TOKEN" \
  -H 'A2A-Version: 1.0' -H 'Content-Type: application/a2a+json' \
  -d '{"message":{"messageId":"allowed-one","role":"ROLE_USER","parts":[{"text":"What is the status of INV-1001?"}]}}'
```

The response normally contains an agent `message`: the fictional invoice is paid, GBP 49.00. Wording depends on your model. The reverse direction returns HTTP **403** before Support executes:

```sh
curl -i "$FUSED_ENGINE_URL/a2a/$SUPPORT_ID/message:send" \
  -H "Authorization: Bearer $BILLING_TOKEN" \
  -H 'A2A-Version: 1.0' -H 'Content-Type: application/a2a+json' \
  -d '{"message":{"messageId":"denied-one","role":"ROLE_USER","parts":[{"text":"Hello Support"}]}}'
```

To exercise the complete Support model → tool → Fused → Billing model path as the local operator, call Support using **its origin secret**:

```sh
curl --fail-with-body http://127.0.0.1:8912/a2a/message:send \
  -H "Authorization: Bearer $SUPPORT_ORIGIN_TOKEN" \
  -H 'A2A-Version: 1.0' -H 'Content-Type: application/a2a+json' \
  -d '{"message":{"messageId":"support-one","role":"ROLE_USER","parts":[{"text":"Please ask Billing whether INV-1002 has been paid."}]}}'
```

Set `SUPPORT_ORIGIN_TOKEN` to Support's private origin secret in that terminal first. This operator smoke check enters Support directly; the next section shows how ordinary apps enter through Fused. Support's outgoing request still uses only its Fused runtime identity.

Revoke the dependency with `fused-cli agent revoke "$BILLING_ID" agent "$SUPPORT_ID"`. Billing disappears from Support's discovery and subsequent direct A2A requests through Fused return 403. Support reports unavailable access instead of falling back to Billing's origin. Restore the same directed grant to continue testing.

## 6. Let an MCP or SDK app call Support

Create an agent-only app from `apps/support-mcp.yaml` or `apps/support-sdk.yaml` using the normal app plan/apply commands. The app needs no bucket, service, or existing app. Add an app bucket if you later select service operations. Then grant its new **app family ID** access:

```sh
fused-cli agent grant "$SUPPORT_ID" app "$APP_FAMILY_ID"
```

```yaml
agents:
  support:
    agent: support
    environment: development
```

The `agents` section above is also how an existing app adds Support in a new version. Creation and selection do not grant runtime access: discovery and calls stay blocked until approval. MCP calls `execute` with `operationId: agent:support:sendMessage` and `params` containing the A2A message. A generated TypeScript SDK calls `sdk.agents.support.sendMessage(...)`. The app gets access to Support; it does not inherit Support's grant to Billing. See the [tested app access guide](APP-ACCESS.md) for grants, complete requests, discovery, revocation, and denied results.

## Register or update your own agent

1. Host it wherever you choose. Publish a card with an A2A 1.0 `HTTP+JSON` interface reachable by Engine. For Harnest, author `agent-card.yaml` and serve the agent; Harnest publishes JSON at `/.well-known/agent-card.json`.
2. Create a `kind: agent` registration file like the templates, using a unique name/environment. List requested targets under `requires_agents`. You can omit `upstream` when registering. For a bearer-protected agent, configure the bucket ID and secret reference together before callers can discover or call it. Set them before publishing an app that uses the agent, since changing the credential binding requires a new app version.
3. Run `fused-cli agent register --file your-agent.agent.yaml`. Approve each caller→target relationship explicitly and issue runtime tokens only to agents making outbound Fused calls.

To **upload a local card**, use `card_file` in place of `card_url`. Fused's CLI accepts JSON here; Harnest's authored card is YAML, so fetch its published JSON first:

```sh
curl --fail https://your-agent.example/.well-known/agent-card.json > your-agent-card.json
```

```yaml
kind: agent
name: my-agent
environment: development
owner: platform
card_file: ./your-agent-card.json
requires_agents: []
upstream:
  bucket_id: your-bucket-uuid
  secret_ref: ${bucket.secrets.MY_AGENT_ORIGIN_TOKEN}
```

The card path is relative to the registration file. Use exactly one card source. Keep registration files outside the automatic `.fused` app/workspace discovery tree.

To update a registered card while retaining identity, grants, and runtime tokens:

```sh
fused-cli agent update "$AGENT_ID" --file your-agent.agent.yaml
```

For a reviewed update, add `id: <registered UUID>` to the file and use `agent plan` / `agent apply`. Endpoint or origin credential changes also require `accept_binding_change: true` in the registration file; review them because they invalidate old app bindings and task handles. A CLI update does not redeploy your hosted agent.

## Build and verify

With model environment variables configured, compile standalone directories and run the authored unit tests:

```sh
harnest compile billing --output .build/billing
harnest compile support --output .build/support
harnest test billing
harnest test support
```

The cross-project tests use a Python 3.12 environment containing `harnest[adk,test]`:

```sh
python -m pytest tests -q
```

They compile and serve both agents with Harnest's actual A2A adapter and an offline scripted ADK model. They verify public cards, origin authentication, real tool execution, grant filtering, runtime denial without retries, and refusal to send credentials to a card's foreign host, port, or path. Gateway responses in the client boundary tests are simulated; the [Engine integration test](../README.md#automated-integration-test) verifies actual persistence and authorization.

This demo stores conversations/tasks in process memory and reads fictional invoices. Use durable Harnest storage and your own authorized billing service for a production agent. The Fused test branch supports finite message sends, task reads, and cancellation; streaming is disabled in these cards. Slow models may exceed Fused's 45-second dispatch deadline. For long work, send `configuration: {"returnImmediately": true}`, then fetch the returned task using its **Fused** handle; do not retry a timed-out send automatically.
