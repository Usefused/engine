# App Authoring (`fused/apps/*.ts`)

A **Fused App** authors pure, environment-agnostic composed or guarded workflows (`useFunction`). Callers that only need native provider endpoints receive them directly via **Execution Grants** without creating an App.

## Pure TypeScript Authoring

Scaffold a new App with `fused-cli app init <app-name>` (which creates `fused/apps/<app-name>.ts`; pass optional `--owner-team <team-slug>` to assign team ownership) and author functions using `app()`, `useFunction()`, and optional `usePii()` from `@fused/unified-app`:

```ts
// fused/apps/billing-ops.ts
import * as z from "zod/mini";
import { app, useFunction, usePii } from "@fused/unified-app";

export default app("billing-ops", { version: "1.0.0", ownerTeam: "team-billing" }, () => {
  // Verify an invoice exists and is refundable before issuing a refund for its exact amount.
  const refundInvoice = useFunction({
    description: "Verify an invoice exists and issue a refund for its exact invoice amount.",
    input: z.object({
      invoiceId: z.string(),
      reason: z.string(),
    }),
    output: z.object({
      invoiceId: z.string(),
      customerEmail: z.string(),
      refundId: z.string(),
      status: z.string(),
    }),
    idempotency: "required",
    async execute({ invoiceId, reason }, { fused }) {
      const invoice = await fused.call("acme-billing:getInvoice", { invoiceId });
      if (invoice.status === "void") {
        throw new Error(`Invoice ${invoice.id} is void and cannot be refunded.`);
      }
      const receipt = await fused.call("acme-billing:createRefund", {
        invoiceId: invoice.id,
        body: { reason, amountCents: invoice.amountCents },
      });
      return {
        invoiceId: invoice.id,
        // Mark sensitive outputs for reversible session-scoped PII tokenization (mcpOnly defaults to true).
        customerEmail: usePii(invoice.customerEmail),
        refundId: receipt.refundId,
        status: receipt.status,
      };
    },
  });

  return { refundInvoice };
});
```

## Key Architectural Properties

1. **Environment-agnostic:** Fused Apps never embed credential buckets, secrets, or delivery wrappers. Deploy `billing-ops` once and execute it against `staging`, `prod`, or per-tenant buckets purely via the **Execution Grant** / **Execution Token** presented at runtime.
2. **Unified flat-catalog calling standard:** Inside `useFunction`, `context.fused.call("<service>:<op>" | "<service>/mcp:<tool>" | "<service>/a2a:<action>" | "<app>:<fn>", input, opts)` mirrors `@fused/runtime` identically through Engine's in-sandbox runtime client without bundling an HTTP client or token inside the function. Use `fused-cli find --app <name> [--fn <fn>]` (multi-select with `Space`) and `fused-cli app sync <name>` to insert operations and generate local `fused/generated/index.d.ts` autocomplete types.
3. **Compile-time AST manifest & privilege attenuation:**
   - During `fused-cli app plan`, Engine bundles the TypeScript in Node (`--bundle-only`) and inspects declarations strictly inside the WebAssembly sandbox without executing authored logic.
   - Static AST analysis infers the exact set of internal `fused.call(...)` operations used by each `useFunction` entry and seals them into the immutable schema-`1` App manifest.
   - Calling `billing-ops:refundInvoice` authorizes invoking the function entry point only; private downstream operations such as `acme-billing:createRefund` cannot be called directly by a token that only holds `billing-ops:refundInvoice`, nor borrowed across sibling entries in the same App.
4. **Team ownership (`ownerTeam`):** Setting `ownerTeam: "team-billing"` in `app(name, { version, ownerTeam }, ...)` assigns team ownership to the App family so Execution Grants referencing its functions require `team-billing` approval before minting tokens.
5. **PII protection & value-based taint tracking:**
   - Internal `fused.call(...)` calls inside `useFunction` return raw values so deterministic business logic works normally.
   - Simultaneously, Engine taint-tracks PII values produced by upstream service `after() { usePii(...); }` hooks.
   - At function egress, Engine tokenizes both explicitly wrapped `usePii(value, { mcpOnly? })` nodes and any returned values matching upstream tainted values (regardless of output property key name).
6. **Composable nested App calls:** A `useFunction` may call another deployed App function via `fused.call("other-app:fn", input)`. Ancestor cycles are rejected fail-closed; nested calls are bounded to 32 host calls and 8 call levels within the parent deadline and concurrency budget.

## Plan, Apply & Grant Access

```bash
fused-cli app init billing-ops --owner-team team-billing
fused-cli find --app billing-ops
fused-cli app sync billing-ops
fused-cli app validate billing-ops
fused-cli app plan billing-ops
fused-cli app apply billing-ops

# Authorize workloads or agents to invoke the deployed App function
fused-cli grant init checkout-backend \
  --bucket prod-billing \
  --allow billing-ops:refundInvoice
fused-cli grant plan checkout-backend
fused-cli grant apply checkout-backend
```

## Execution Errors & Payload Inspection

- Authored exceptions (`throw new Error("Invoice is void")`) surface as bounded, caller-facing error envelopes (`code`, `message`, `retryable`, `execution_id`) without exposing stack traces, credentials, or raw upstream provider bodies.
- Control-plane attribution and Engine vs. Provider latency are available via `fused-cli logs <execution-id>` or the **Activity** / **Grant Analytics** Execution Receipt drawer (`audit.read`), while raw request inputs and response outputs (`fused-cli logs <execution-id> --full` or **Reveal payload**) require explicit `execution.payload.read` and never enter OpenTelemetry spans or ordinary runtime receipts.
- Missing bucket credentials return actionable, redacted error codes identifying the target service and bucket so operators can configure them via `fused-cli connect <service> --bucket <bucket>`.
