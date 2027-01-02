# App & Service Authoring DSL (`@fused/unified-app`)

This package contains Fused's TypeScript authoring DSL and bundle-only esbuild compiler for both **Fused Apps** (`@fused/unified-app`) and **reusable Service modules** (`@fused/services`).

## Package Exports

| Export Path | Purpose | Key Symbols |
| --- | --- | --- |
| `@fused/unified-app` | Environment-agnostic App authoring & WebAssembly runtime DSL | `app(name, { version, ownerTeam? }, factory)`, `useFunction(...)`, `usePii(value, { mcpOnly? })`, `FusedCatalog` |
| `@fused/unified-app/services` | Reusable Service source & Go-compiled policy DSL (`fused/services/*.ts`) | `defineServiceSource(...)`, `service(...)`, `useService(...)`, `cache(ttl, { stale, key, clearedBy, scope })`, `retry(attempts)`, `timeout(duration)` |
| `@fused/unified-app/capability-bundle` | Engine compiler & AST manifest bundler helpers | Bundle-only compiler hooks invoked by `dist/src/cli.js` |

## Fused Apps (`@fused/unified-app`)

Fused Apps author environment-agnostic composed workflows in `fused/apps/*.ts`. Authors call downstream flat-catalog operations (`<service>:<op>`, `<service>/mcp:<tool>`, `<service>/a2a:<action>`, or `<app>:<fn>`) through the injected `fused.call(...)` runtime client, optionally assign `ownerTeam` to require owning-team approval on Execution Grants referencing the app, and explicitly mark sensitive outputs with `usePii(value, { mcpOnly? })` (default `mcpOnly: true`):

```ts
// fused/apps/billing-ops.ts
import * as z from "zod/mini";
import { app, useFunction, usePii } from "@fused/unified-app";

export default app("billing-ops", { version: "1.0.0", ownerTeam: "team-billing" }, () => {
  const refundInvoice = useFunction({
    description: "Verify an invoice exists and issue a refund for its exact amount.",
    input: z.object({ invoiceId: z.string(), reason: z.string() }),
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
        // Explicitly mark sensitive values for reversible session-scoped PII tokenization.
        customerEmail: usePii(invoice.customerEmail),
        refundId: receipt.refundId,
        status: receipt.status,
      };
    },
  });

  return { refundInvoice };
});
```

- `ownerTeam` pins the App to a workspace team slug so Execution Grants referencing it require that team's approval.
- `usePii(value, { mcpOnly?: boolean })` preserves exact Zod `output` schema typing while signaling Engine to tokenize the marked value into an opaque `{{pii:tok_...}}` token at egress (defaulting to `/mcp` only; set `{ mcpOnly: false }` to also tokenize `/v1/execute` responses). Upstream service `after() { usePii(...); }` values are additionally value-taint-tracked automatically across returned objects.

## Service Authoring (`@fused/unified-app/services`)

Reusable service modules in `fused/services/*.ts` define upstream contracts, `ownerTeam` locking, default `auth`/`headers`, workspace-local `after` PII hooks, and Go-compiled transport policies (`cache`, `retry`, `timeout`) published to `fused_published_services`:

```ts
// fused/services/acme-billing.ts
import {
  cache,
  defineServiceSource,
  retry,
  service,
  timeout,
  useService,
} from "@fused/unified-app/services";

export const acmeBillingSource = defineServiceSource("acme-billing", {
  ownerTeam: "team-billing",
  from: { openapi: "../specs/acme-billing.yaml" },
  auth: { bearer: { scheme: "bearer" } },
  headers: { "X-Api-Version": "2026-01" },
});

export function useAcmeBilling() {
  const billing = useService("acme-billing@1.0.0", {
    auth: { type: "bearer" },
    headers: { "X-Billing-Profile": "managed" },
  });
  billing.getInvoice.use(
    cache("5m", { stale: "10m", clearedBy: [billing.createRefund] }),
    retry(3),
  );
  billing.listInvoices.use(retry(2), timeout("15s"));
  return billing;
}

export default service("acme-billing-managed", { version: "1.0.1", ownerTeam: "team-billing" }, () =>
  useAcmeBilling(),
);
```

- `defineServiceSource(slug, spec)`: registers primary and optional multi-surface contracts (`openapi`, `swagger2`, `graphql`, `googleDiscovery`, `postman`, `asyncapi`, `mcp`, `a2a`), `ownerTeam`, `auth`, `security`, `headers`, `cache`, and workspace-local `after` PII hooks.
- `service(name, { version, ownerTeam?, public?, description? }, factory)`: packages immutable reusable policy releases compiled into `fused_published_services`.
- `cache(ttl, { stale?, key?, clearedBy?, scope? })`: declares read-through caching with stale-while-revalidate and write-triggered generation invalidation (`clearedBy` never grants execution authority). See [`docs/service-caching.md`](../../docs/service-caching.md).
- `retry(attempts)` and `timeout(duration)`: configure bounded Go transport retries and per-call deadlines.

## Build & Verification

Build, enforce the cyclomatic complexity gate, and run tests locally:

```sh
npm run build
npm test
```

The compiled CLI entrypoint at `dist/src/cli.js` is invoked by Engine in `--bundle-only` mode during App planning; emitted bundles are inspected strictly inside the QuickJS WebAssembly sandbox before publication.
