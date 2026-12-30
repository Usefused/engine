import test from 'node:test';
import assert from 'node:assert/strict';
import ts from 'typescript';
import { mkdtempSync, mkdirSync, symlinkSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const SDK_ROOT = fileURLToPath(new URL('../..', import.meta.url));

/** Compile an isolated temporary TypeScript fixture against the built `@fused/runtime` package. */
function compileTypeFixture(
  files: Readonly<Record<string, string>>,
  compilerOptions: ts.CompilerOptions,
): string[] {
  const dir = mkdtempSync(join(tmpdir(), 'fused-runtime-types-'));
  try {
    mkdirSync(join(dir, 'node_modules', '@fused'), { recursive: true });
    symlinkSync(SDK_ROOT, join(dir, 'node_modules', '@fused', 'runtime'));

    const entryFiles: string[] = [];
    for (const [relativePath, content] of Object.entries(files)) {
      const fullPath = join(dir, relativePath);
      const parentDir = join(fullPath, '..');
      mkdirSync(parentDir, { recursive: true });
      writeFileSync(fullPath, content, 'utf8');
      entryFiles.push(fullPath);
    }

    const program = ts.createProgram(entryFiles, compilerOptions);
    const diagnostics = ts.getPreEmitDiagnostics(program);
    return diagnostics.map(diag => {
      const message = ts.flattenDiagnosticMessageText(diag.messageText, '\n');
      // Include file name when available so unexpected type errors pinpoint the failing fixture line.
      return diag.file ? `${diag.file.fileName}: ${message}` : message;
    });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

// Verify `declare module "@fused/runtime"` mirrors fused-demo/fused/generated/index.d.ts and examples/runtime-caller.ts.
test('declare module "@fused/runtime" augments FusedCatalog with strict input/output typing', () => {
  const diagnostics = compileTypeFixture(
    {
      'fused/generated/acme-billing.d.ts': `
        export interface AcmeBillingCatalog {
          readonly "acme-billing:createRefund": {
            input: { body: { amountCents?: number; reason: string }; invoiceId: string };
            output: { refundId: string; status: string };
          };
          readonly "acme-billing:getInvoice": {
            input: { invoiceId: string };
            output: { amountCents: number; customerEmail: string; id: string; status: string };
          };
          readonly "acme-billing:listInvoices": {
            input?: { status?: "open" | "paid" | "void" };
            output: { items: Array<{ amountCents: number; id: string; status: string }> };
          };
        }
      `,
      'fused/generated/billing-ops.d.ts': `
        export interface BillingOpsCatalog {
          readonly "billing-ops:refundInvoice": {
            input: { invoiceId: string; reason: string };
            output: { invoiceId: string; customerEmail: string; refundId: string; status: string };
          };
          readonly "billing-ops:summarizeOpenInvoices": {
            input: Record<string, never>;
            output: { count: number; totalAmountCents: number; invoiceIds: string[] };
          };
        }
      `,
      'fused/generated/index.d.ts': `
        import type { AcmeBillingCatalog } from "./acme-billing.js";
        import type { BillingOpsCatalog } from "./billing-ops.js";

        export * from "./acme-billing.js";
        export * from "./billing-ops.js";

        export interface FusedDemoCatalog extends AcmeBillingCatalog, BillingOpsCatalog {}

        declare module "@fused/runtime" {
          export interface FusedCatalog extends FusedDemoCatalog {}
        }
      `,
      'examples/runtime-caller.ts': `
        import { createFused } from "@fused/runtime";
        import "../fused/generated/index.js";

        const fused = createFused({
          engineUrl: "http://127.0.0.1:28081",
          token: "fused-root-token",
        });

        export async function happyPaths() {
          const { items } = await fused.call("acme-billing:listInvoices", { status: "open" });
          const allItems = await fused.call("acme-billing:listInvoices");
          const invoice = await fused.call("acme-billing:getInvoice", { invoiceId: "inv_1" });
          const amount: number = invoice.amountCents;
          const refund = await fused.call("billing-ops:refundInvoice", {
            invoiceId: invoice.id,
            reason: "duplicate_charge",
          });
          const refundId: string = refund.refundId;
          const summaryOmitted = await fused.call("billing-ops:summarizeOpenInvoices");
          const summaryEmpty = await fused.call("billing-ops:summarizeOpenInvoices", {});
          const rawReceipt = await fused.executeRaw("billing-ops:refundInvoice", {
            invoiceId: "inv_1",
            reason: "dup",
          });
          const rawEmail: string | undefined = rawReceipt.output?.customerEmail;
          const sub = await fused.tokens.createSubstitute({
            name: "support-agent-cust_42",
            allow: [
              "acme-billing:getInvoice",
              "acme-billing:listInvoices",
              "billing-ops:refundInvoice",
              "billing-ops:summarizeOpenInvoices",
              "acme-billing:*",
            ],
            versionPins: { "acme-billing": "1.0.0" },
            events: [],
            transports: ["mcp"],
            bindings: [{ service: "acme-billing", authName: "acme_oauth", endUserRef: "cust_42" }],
            expiresIn: 900,
            rateLimitRpm: 20,
          });
          const subAbs = await fused.tokens.createSubstitute({
            name: "support-agent-abs",
            allow: ["acme-billing:getInvoice"],
            expiresAt: "2026-12-29T00:00:00Z",
          });
          const rerun = await fused.executions.rerun("exec_1", { readHandle: "rh_1" });
          const canDelegate: false = sub.canDelegate;
          const pinned: Readonly<Record<string, string>> | undefined = subAbs.versionPins;
          return { items, allItems, amount, refundId, summaryOmitted, summaryEmpty, rawEmail, canDelegate, pinned, rerun };
        }

        export async function negativeStrictChecks() {
          // @ts-expect-error required input cannot be omitted
          await fused.call("acme-billing:getInvoice");
          // @ts-expect-error invalid input property must be rejected
          await fused.call("acme-billing:getInvoice", { wrongKey: "inv_1" });
          // @ts-expect-error invalid union literal must be rejected
          await fused.call("acme-billing:listInvoices", { status: "cancelled" });
          // @ts-expect-error extra keys are rejected on Record<string, never>
          await fused.call("billing-ops:summarizeOpenInvoices", { unexpected: true });
          // @ts-expect-error unknown operation names must fail when FusedCatalog is augmented
          await fused.call("unregistered:op", {});
        }

        // Explicit empty catalog generic still allows opting into dynamic calls in an augmented project.
        export async function explicitDynamicOptOut() {
          const dynamicClient = createFused<Record<string, never>>({
            engineUrl: "https://engine.example",
            token: "fused-root-token",
          });
          const out = await dynamicClient.call<{ ok: boolean }>("ad-hoc:ping", { a: 1 });
          const ok: boolean = out.ok;
          return ok;
        }
      `,
    },
    {
      target: ts.ScriptTarget.ES2023,
      module: ts.ModuleKind.NodeNext,
      moduleResolution: ts.ModuleResolutionKind.NodeNext,
      strict: true,
      noEmit: true,
      skipLibCheck: true,
    },
  );

  assert.deepEqual(diagnostics, []);
});

// Verify dynamic/untyped mode works cleanly when FusedCatalog has no augmented keys.
test('unaugmented FusedCatalog supports dynamic calls and explicit output generics', () => {
  const diagnostics = compileTypeFixture(
    {
      'dynamic-caller.ts': `
        import { createFused } from "@fused/runtime/http";

        const fused = createFused({
          engineUrl: "https://engine.example",
          token: "fused-token",
        });

        export async function dynamicUsage() {
          const untyped = await fused.call("acme-billing:getInvoice", { invoiceId: "inv_1" });
          const typed = await fused.call<{ id: string; amountCents: number }>(
            "acme-billing:getInvoice",
            { invoiceId: "inv_1" },
          );
          const omittedInput = await fused.call("acme-billing:listInvoices");
          const raw = await fused.executeRaw<{ ok: boolean }>("svc:ping", { v: 1 });
          const amount: number = typed.amountCents;
          const ok: boolean | undefined = raw.output?.ok;
          return { untyped, amount, omittedInput, ok };
        }
      `,
    },
    {
      target: ts.ScriptTarget.ES2023,
      module: ts.ModuleKind.NodeNext,
      moduleResolution: ts.ModuleResolutionKind.NodeNext,
      strict: true,
      noEmit: true,
      skipLibCheck: true,
    },
  );

  assert.deepEqual(diagnostics, []);
});

// Verify both `@fused/runtime` and `@fused/runtime/http` compile in pure browser/Edge environments with zero `@types/node` or gRPC types.
test('@fused/runtime and @fused/runtime/http compile cleanly under pure DOM/Edge libs without @types/node', () => {
  const diagnostics = compileTypeFixture(
    {
      'edge-generated.d.ts': `
        export interface EdgeCatalog {
          readonly "acme-billing:getInvoice": {
            input: { invoiceId: string };
            output: { id: string; status: string };
          };
        }

        declare module "@fused/runtime" {
          export interface FusedCatalog extends EdgeCatalog {}
        }

        declare module "@fused/runtime/http" {
          export interface FusedCatalog extends EdgeCatalog {}
        }
      `,
      'edge-worker.ts': `
        import {
          createFused as createRootFused,
          FusedRuntimeError as RootError,
          oidc,
          custom,
          githubActions,
          gcpMetadata,
          k8sServiceAccount,
          awsWebIdentity,
          cliDevAuth,
        } from "@fused/runtime";
        import { createFused, FusedRuntimeError, validateEngineOrigin } from "@fused/runtime/http";
        import "./edge-generated.js";

        export async function handle() {
          const origin = validateEngineOrigin("https://engine.example");
          const rootClient = createRootFused({
            engineUrl: origin,
            auth: oidc({
              grant: "edge-grant",
              assertion: custom(({ audience }) => audience),
              narrow: { allow: ["acme-billing:getInvoice"], transports: ["runtime"] },
            }),
          });
          const rootInvoice = await rootClient.call("acme-billing:getInvoice", { invoiceId: "inv_1" });
          const minted = await rootClient.auth.mint({ allow: ["acme-billing:getInvoice"], transports: ["mcp"] });
          const fused = createFused({ engineUrl: origin, token: "fused-edge-token" });
          const invoice = await fused.call("acme-billing:getInvoice", { invoiceId: "inv_42" });
          const status: string = invoice.status;
          // @ts-expect-error unknown operation fails on augmented root entry
          await rootClient.call("unknown:op", {});
          // @ts-expect-error unknown operation fails on augmented /http subpath
          await fused.call("unknown:op", {});
          return {
            rootId: rootInvoice.id,
            mintedToken: minted.accessToken,
            status,
            FusedRuntimeError,
            RootError,
            adapters: [githubActions, gcpMetadata, k8sServiceAccount, awsWebIdentity, cliDevAuth],
          };
        }
      `,
    },
    {
      target: ts.ScriptTarget.ES2023,
      lib: ['lib.es2023.d.ts', 'lib.dom.d.ts'],
      module: ts.ModuleKind.ESNext,
      moduleResolution: ts.ModuleResolutionKind.Bundler,
      types: [],
      strict: true,
      noEmit: true,
      skipLibCheck: false,
    },
  );

  assert.deepEqual(diagnostics, []);
});
