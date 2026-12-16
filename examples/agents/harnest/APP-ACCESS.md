# Call Support from an MCP or SDK app

This test-branch guide creates a new MCP or SDK app containing only the registered `support` agent in `development`. No API service or existing app is required. App access to Support and Support's own access to Billing are separate grants.

## Create, then grant access

Start with [the MCP config](apps/support-mcp.yaml) or [the SDK config](apps/support-sdk.yaml). Both omit `services` and `bucket`. The SDK example uses one agent.

```yaml
apiVersion: fused/v1
kind: sdk
name: support-sdk-only
version: 1.0.0
language: typescript
generate: true
agents:
  support:
    agent: support
    environment: development
```

For MCP, use `kind: mcp`, include a description, and omit `language` and `generate`. Publish through the existing workflow, replacing `app.yaml` with your chosen file:

```sh
fused-cli app plan --file app.yaml --receipt-out app.plan.json --json
fused-cli app apply --file app.yaml --receipt app.plan.json --json
```

Save a newly issued execution token privately. Existing app-family tokens continue to work across versions; each immutable version retains its own selected scope. An app runtime token never contains Support's origin credential or its outbound agent token.

The app is created with a stable family ID and its selected agent bindings, but it cannot discover or call Support yet. An access manager uses the registered Support UUID and the new `app_family_id` from `fused-cli app list --json`:

```sh
fused-cli agent grant "$SUPPORT_ID" app "$APP_FAMILY_ID"
```

The same published app and token can now call Support. No republishing is needed. In the dashboard, select agents in **Create App**, create the app, then approve it under **Agents → Allowed callers**. An existing app can add agent selections in a new version using the same flow.

Planning requires `agent.read` and permission to create the app. For an agent-only app, omit the bucket. Fused uses the credentials on Support’s registration and checks its caller grant on every discovery and call. Selecting any service also requires an authorized app bucket, including when the app keeps Support. Existing configs that explicitly specify a bucket still need permission to use it.

## MCP call

Connect to the Streamable HTTP URL returned by apply, using the MCP app's execution token. The tested registered-agent surface uses MCP `2026-07-28`.

Every POST uses these headers:

```text
Authorization: Bearer <app execution token>
Content-Type: application/json
Accept: application/json, text/event-stream
MCP-Protocol-Version: 2026-07-28
Mcp-Method: tools/call
Mcp-Name: execute
```

First call `search_docs` with `{"query":"support agent"}` and matching `Mcp-Name: search_docs`. This exposes the currently authorized message and task methods. Send a discovered method through `execute`:

```json
{
  "jsonrpc": "2.0",
  "id": "support-question-1",
  "method": "tools/call",
  "params": {
    "_meta": {
      "io.modelcontextprotocol/protocolVersion": "2026-07-28",
      "io.modelcontextprotocol/clientCapabilities": {}
    },
    "name": "execute",
    "arguments": {
      "operationId": "agent:support:sendMessage",
      "params": {
        "message": {
          "messageId": "unique-message-id",
          "role": "ROLE_USER",
          "parts": [{"text": "Please ask Billing for the status of demo invoice INV-1001."}]
        }
      }
    }
  }
}
```

Successful replies contain the A2A message or task in `result.structuredContent`, with a matching text representation. The advertised output schema admits those A2A results. Use a fresh message ID for each new request; uncertain work must not be replayed automatically.

## Generated TypeScript SDK call

Download the exact published version, install its declared dependencies, and build the package using its generated README. For the local test app:

```sh
fused-cli app download support-sdk-only@1.0.0 --json
```

```typescript
import { FusedSDK } from './fused-sdks/support-sdk-only/dist';

const sdk = new FusedSDK({
  engineUrl: 'http://127.0.0.1:8081',
  grpcUrl: 'http://127.0.0.1:50051',
  token: process.env.FUSED_APP_TOKEN!,
});

try {
  const result = await sdk.agents.support.sendMessage({
    message: {
      messageId: crypto.randomUUID(),
      role: 'ROLE_USER',
      parts: [{ text: 'Please ask Billing for the status of demo invoice INV-1001.' }],
    },
  });
  console.log(result);
} finally {
  // Release the generated client's shared channel when this caller finishes.
  sdk.close();
}
```

`GET /v1/apps/<immutable-version-id>/agents`, authenticated with this same app token, lists selected agents that remain authorized.

## Denial and revocation

```sh
fused-cli agent revoke "$SUPPORT_ID" app "$APP_FAMILY_ID"
```

The existing app version and token remain valid, but Support disappears from discovery and new calls are blocked before origin dispatch:

| Surface | Denied result |
| --- | --- |
| MCP `execute` | HTTP 200 carrying `result.isError: true`; the tool reports failed or denied access |
| Generated SDK | Throws `AgentExecutionError` with `status === 403` |
| SDK execution HTTP endpoint | HTTP 403 |

Restore the same `agent grant` to allow calls again; no token rotation or republishing is needed. A family grant cannot authorize Support in an older version that never selected it. Granting an app Support access also gives it no direct Billing access: Support uses its separate agent identity and Support → Billing grant for delegation.

## Local verification

The agent-only smoke test creates `support-mcp-only@1.0.0` and `support-sdk-only@1.0.0` directly from these configs. Before grants, discovery is empty and calls are denied. After grants, both can call Support; revocation blocks them again without changing packages or tokens. The invoice question exercises Support's separate grant to Billing using fictional invoice `INV-1001`, paid, GBP 49.00.

The dashboard submit flow also created `support-ui-only@1.0.0` with just Support selected and token generation off; that UI fixture has no caller grant. The SDK form enables creation with only Support selected.

Local scripts, exact IDs, non-secret responses, and `verification.json` are under `.build/local/agent-only/`. Credentials are stored separately in private, ignored files and are never embedded in the generated package or app YAML.
