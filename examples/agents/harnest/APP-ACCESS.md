# Call Support from an MCP or SDK app

This test-branch guide uses the registered `support` agent in `development` and an existing Fused app family. App access to Support and Support's own access to Billing are separate grants.

## Grant and select

An access manager uses the registered Support UUID and the stable `app_family_id` from `fused-cli app list --json`:

```sh
fused-cli agent grant "$SUPPORT_ID" app "$APP_FAMILY_ID"
```

App versions must also select Support. Keep the app's existing configuration, advance its version, and add:

```yaml
agents:
  support:
    agent: support
    environment: development
```

Use `kind: mcp` for the hosted MCP app or `kind: sdk` with `language: typescript` for the generated client. Publish through the existing workflow:

```sh
fused-cli app plan --file app.yaml --receipt-out app.plan.json --json
fused-cli app apply --file app.yaml --receipt app.plan.json --json
```

Save a newly issued execution token privately. Existing app-family tokens continue to work across versions; each immutable version retains its own selected scope. An app runtime token never contains Support's origin credential or its outbound agent token.

Planning without the agent grant returns HTTP **403**, `agent_access_denied`, before publication. A brand-new agent-only app currently needs an existing app family first; otherwise planning returns **409**, `agent_app_family_required`. The local smoke test creates baseline apps with one read-only local health operation, then publishes versions that select Support. Creating an app never approves its agent access implicitly.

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
fused-cli app download support-sdk-demo@1.1.0 --json
```

```typescript
import { FusedSDK } from './fused-sdks/support-sdk-demo/dist';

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
| App plan selecting Support | HTTP 403, `agent_access_denied` |

Restore the same `agent grant` to allow calls again; no token rotation or republishing is needed. A family grant cannot authorize Support in an older version that never selected it. Granting an app Support access also gives it no direct Billing access: Support uses its separate agent identity and Support → Billing grant for delegation.

## Local verification

The live tests created `support-mcp-demo@1.1.0` and `support-sdk-demo@1.1.0`. Both called Support through Fused; Support delegated to Billing and returned fictional invoice `INV-1001`, paid, GBP 49.00. Revoking each app's Support grant removed it from discovery and caused the denied results above with zero origin dispatches. Older `1.0.0` versions remained denied after the family grants were restored.

Local scripts, exact IDs, non-secret responses, and the consolidated verification report are under `.build/local/app-access/`. Credentials are stored separately in private, ignored files and are never embedded in the generated package or app YAML.
