package executionappvm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/executionappvm/qjswasm"
)

// vmRunner abstracts Goja and QuickJS WASM so every integration assertion executes identically on both runtimes.
type vmRunner struct {
	name    string
	inspect func(context.Context, []byte) (executionappvm.CapabilityAppManifest, error)
	run     func(context.Context, []byte, string, []byte, executionappvm.CapabilityEntryManifest, executionappvm.CapabilityEntryHost, executionappvm.RunControl) (executionappvm.RunResult, error)
}

// billingCatalogHost simulates Acme Billing downstream catalog operations and records every admitted call.
type billingCatalogHost struct {
	mu          sync.Mutex
	calls       []executionappvm.CatalogCallRequest
	voidInv     bool
	badResp     bool
	callDelay   time.Duration
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

// CallCatalog responds to approved Acme Billing operations with deterministic fixture JSON.
func (h *billingCatalogHost) CallCatalog(ctx context.Context, req executionappvm.CatalogCallRequest) (json.RawMessage, error) {
	// Track live peak concurrency so MaxParallel regression tests can assert upper bounds.
	cur := h.inFlight.Add(1)
	for {
		prev := h.maxInFlight.Load()
		// Keep updating peak concurrency until no higher concurrent overlap wins the CAS.
		if cur <= prev || h.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer h.inFlight.Add(-1)

	h.mu.Lock()
	h.calls = append(h.calls, req)
	voidInv := h.voidInv
	badResp := h.badResp
	delay := h.callDelay
	h.mu.Unlock()

	// Optionally delay responses so concurrent Promise.all calls overlap for MaxParallel verification.
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	// Route each flat-catalog operation to its mock Acme Billing response.
	switch req.Operation {
	case "acme-billing:getInvoice":
		var in struct {
			InvoiceID string `json:"invoiceId"`
		}
		_ = json.Unmarshal(req.Input, &in)
		status := "paid"
		// Simulate a void invoice when testing business-logic rejection before createRefund.
		if voidInv {
			status = "void"
		}
		return json.RawMessage(fmt.Sprintf(
			`{"id":%q,"customerEmail":"ada@example.com","amountCents":4250,"status":%q}`,
			in.InvoiceID, status,
		)), nil

	case "acme-billing:createRefund":
		// Return malformed fields when testing Zod output_validation diagnostics.
		if badResp {
			return json.RawMessage(`{"refundId":12345,"status":null}`), nil
		}
		return json.RawMessage(`{"refundId":"re_9001","status":"succeeded"}`), nil

	case "acme-billing:listInvoices":
		return json.RawMessage(`{"items":[{"id":"inv_1","amountCents":1500,"status":"open"},{"id":"inv_2","amountCents":2750,"status":"open"}]}`), nil

	default:
		return nil, fmt.Errorf("unexpected downstream operation %s", req.Operation)
	}
}

// recordedCalls returns a thread-safe snapshot of all admitted CatalogCallRequests.
func (h *billingCatalogHost) recordedCalls() []executionappvm.CatalogCallRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]executionappvm.CatalogCallRequest(nil), h.calls...)
}

// memStorageHost implements CapabilityStorageHost in memory for explicit opt-in storage tests.
type memStorageHost struct {
	mu   sync.Mutex
	data json.RawMessage
}

// DBGet returns the latest stored JSON document or null when unset.
func (m *memStorageHost) DBGet(context.Context) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Mirror Engine storage semantics by returning JSON null before any write occurs.
	if len(m.data) == 0 {
		return json.RawMessage(`null`), nil
	}
	return append([]byte(nil), m.data...), nil
}

// DBSet overwrites the stored JSON document in memory.
func (m *memStorageHost) DBSet(_ context.Context, data json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = append([]byte(nil), data...)
	return nil
}

// newBothRunners initializes both the Goja and real QuickJS WASM runners with automatic cleanup.
func newBothRunners(t *testing.T) []vmRunner {
	t.Helper()
	eng, err := qjswasm.NewEngine(context.Background(), 8)
	// QuickJS WASM initialization must succeed with the rebuilt multi-entry worker module.
	if err != nil {
		t.Fatalf("qjswasm.NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })

	return []vmRunner{
		{
			name:    "Goja",
			inspect: executionappvm.InspectCapabilityApp,
			run:     executionappvm.RunCapabilityEntry,
		},
		{
			name:    "QuickJS_WASM",
			inspect: eng.InspectCapabilityAppSource,
			run:     eng.RunCapabilityEntrySource,
		},
	}
}

// loadBillingOpsFixture reads the real compiler-emitted billing-ops capability bundle fixture.
func loadBillingOpsFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "billing_ops.bundle.js"))
	// The compiled billing-ops fixture must exist in testdata for offline Go-only verification.
	if err != nil {
		t.Fatalf("read billing_ops fixture: %v", err)
	}
	return raw
}

// assertBillingOpsManifest verifies the exact v1 multi-entry manifest emitted by billing-ops.ts.
func assertBillingOpsManifest(t *testing.T, manifest executionappvm.CapabilityAppManifest) {
	t.Helper()
	// Verify schema version, kind, and app identity match billing-ops@1.0.0.
	if manifest.SchemaVersion != 1 || manifest.Kind != executionappvm.CapabilityAppKind ||
		manifest.App.Name != "billing-ops" || manifest.App.Version != "1.0.0" {
		t.Fatalf("unexpected manifest header: %+v", manifest)
	}
	// Verify both entries exist with exact idempotency policies and AST-inferred operation lists.
	if len(manifest.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(manifest.Entries))
	}
	refund, ok := manifest.Entries["refundInvoice"]
	if !ok || refund.Idempotency != executionappvm.CapabilityIdempotencyRequired ||
		len(refund.Operations) != 2 ||
		refund.Operations[0] != "acme-billing:createRefund" ||
		refund.Operations[1] != "acme-billing:getInvoice" {
		t.Fatalf("unexpected refundInvoice entry manifest: %+v", refund)
	}
	summary, ok := manifest.Entries["summarizeOpenInvoices"]
	if !ok || summary.Idempotency != executionappvm.CapabilityIdempotencyOff ||
		len(summary.Operations) != 1 ||
		summary.Operations[0] != "acme-billing:listInvoices" {
		t.Fatalf("unexpected summarizeOpenInvoices entry manifest: %+v", summary)
	}
}

// TestBillingOpsEndToEndBothVMs inspects and executes both billing-ops entries across Goja and QuickJS WASM.
func TestBillingOpsEndToEndBothVMs(t *testing.T) {
	bundle := loadBillingOpsFixture(t)
	runners := newBothRunners(t)
	control := executionappvm.RunControl{
		Determinism: executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 42},
	}

	for _, runner := range runners {
		t.Run(runner.name, func(t *testing.T) {
			manifest, err := runner.inspect(context.Background(), bundle)
			// Side-effect-free inspection must extract and validate the v1 multi-entry manifest.
			if err != nil {
				t.Fatalf("inspect failed: %v", err)
			}
			assertBillingOpsManifest(t, manifest)

			t.Run("refundInvoice_happy_path", func(t *testing.T) {
				host := &billingCatalogHost{}
				res, err := runner.run(
					context.Background(),
					bundle,
					"refundInvoice",
					[]byte(`{"invoiceId":"inv_42","reason":"duplicate_charge"}`),
					manifest.Entries["refundInvoice"],
					host,
					control,
				)
				if err != nil {
					t.Fatalf("refundInvoice failed: %v (detail=%#v)", err, executionappvm.PrivateDiagnostic(err))
				}
				var out struct {
					InvoiceID     string `json:"invoiceId"`
					CustomerEmail string `json:"customerEmail"`
					RefundID      string `json:"refundId"`
					Status        string `json:"status"`
				}
				if err := json.Unmarshal(res.Output, &out); err != nil {
					t.Fatalf("unmarshal refundInvoice output: %v (%s)", err, res.Output)
				}
				if out.InvoiceID != "inv_42" || out.CustomerEmail != "ada@example.com" || out.RefundID != "re_9001" || out.Status != "succeeded" {
					t.Fatalf("unexpected refundInvoice output: %+v", out)
				}
				calls := host.recordedCalls()
				// refundInvoice must call getInvoice first and createRefund second with exact invoice amount.
				if len(calls) != 2 || calls[0].Operation != "acme-billing:getInvoice" || calls[1].Operation != "acme-billing:createRefund" {
					t.Fatalf("unexpected refundInvoice host calls: %+v", calls)
				}
				if !strings.Contains(string(calls[1].Input), `"amountCents":4250`) || !strings.Contains(string(calls[1].Input), `"reason":"duplicate_charge"`) {
					t.Fatalf("unexpected createRefund input: %s", calls[1].Input)
				}
				// All five execution stages must be captured cleanly.
				if len(res.Phases) != 5 || !executionappvm.ValidExecutionPhases(res.Phases) || res.Phases[4].Failed {
					t.Fatalf("unexpected phases: %#v", res.Phases)
				}
			})

			t.Run("refundInvoice_void_guard", func(t *testing.T) {
				host := &billingCatalogHost{voidInv: true}
				_, err := runner.run(
					context.Background(),
					bundle,
					"refundInvoice",
					[]byte(`{"invoiceId":"inv_void","reason":"duplicate_charge"}`),
					manifest.Entries["refundInvoice"],
					host,
					control,
				)
				detail := executionappvm.PrivateDiagnostic(err)
				// Void invoices must abort after getInvoice without invoking createRefund, keeping public errors sanitized.
				if err == nil || detail == nil || detail.Phase != "execute" || !strings.Contains(detail.Message, "void") {
					t.Fatalf("expected void guard error, got err=%v detail=%#v", err, detail)
				}
				if strings.Contains(err.Error(), "inv_void") {
					t.Fatalf("public error leaked private invoice ID: %q", err.Error())
				}
				calls := host.recordedCalls()
				if len(calls) != 1 || calls[0].Operation != "acme-billing:getInvoice" {
					t.Fatalf("createRefund must not run on void invoice; calls=%+v", calls)
				}
			})

			t.Run("summarizeOpenInvoices_happy_path", func(t *testing.T) {
				host := &billingCatalogHost{}
				res, err := runner.run(
					context.Background(),
					bundle,
					"summarizeOpenInvoices",
					[]byte(`{}`),
					manifest.Entries["summarizeOpenInvoices"],
					host,
					control,
				)
				if err != nil {
					t.Fatalf("summarizeOpenInvoices failed: %v (detail=%#v)", err, executionappvm.PrivateDiagnostic(err))
				}
				var out struct {
					Count            int      `json:"count"`
					TotalAmountCents int      `json:"totalAmountCents"`
					InvoiceIDs       []string `json:"invoiceIds"`
				}
				if err := json.Unmarshal(res.Output, &out); err != nil {
					t.Fatalf("unmarshal summary output: %v (%s)", err, res.Output)
				}
				if out.Count != 2 || out.TotalAmountCents != 4250 || len(out.InvoiceIDs) != 2 || out.InvoiceIDs[0] != "inv_1" || out.InvoiceIDs[1] != "inv_2" {
					t.Fatalf("unexpected summary output: %+v", out)
				}
				calls := host.recordedCalls()
				if len(calls) != 1 || calls[0].Operation != "acme-billing:listInvoices" || string(calls[0].Input) != `{"status":"open"}` {
					t.Fatalf("unexpected summary host calls: %+v", calls)
				}
			})

			t.Run("invalid_zod_input_fails_before_any_host_call", func(t *testing.T) {
				host := &billingCatalogHost{}
				_, err := runner.run(
					context.Background(),
					bundle,
					"refundInvoice",
					[]byte(`{"invoiceId":123}`),
					manifest.Entries["refundInvoice"],
					host,
					control,
				)
				detail := executionappvm.PrivateDiagnostic(err)
				// Zod input validation must reject invalid inputs in input_validation before any downstream call occurs.
				if err == nil || detail == nil || detail.Phase != "input_validation" {
					t.Fatalf("expected input_validation failure, got err=%v detail=%#v", err, detail)
				}
				if len(host.recordedCalls()) != 0 {
					t.Fatalf("invalid input triggered host calls: %+v", host.recordedCalls())
				}
			})

			t.Run("unknown_entry_rejected_before_any_host_call", func(t *testing.T) {
				host := &billingCatalogHost{}
				_, err := runner.run(
					context.Background(),
					bundle,
					"nonExistentEntry",
					[]byte(`{}`),
					manifest.Entries["summarizeOpenInvoices"],
					host,
					control,
				)
				detail := executionappvm.PrivateDiagnostic(err)
				// Unknown entry names must fail closed inside FusedCapabilityApp.invoke before touching any host call.
				if err == nil || detail == nil || !strings.Contains(detail.Message, "Unknown Fused capability entry") {
					t.Fatalf("expected unknown entry failure, got err=%v detail=%#v", err, detail)
				}
				if len(host.recordedCalls()) != 0 {
					t.Fatalf("unknown entry triggered host calls: %+v", host.recordedCalls())
				}
			})

			t.Run("invalid_zod_output_retains_private_response", func(t *testing.T) {
				host := &billingCatalogHost{badResp: true}
				_, err := runner.run(
					context.Background(),
					bundle,
					"refundInvoice",
					[]byte(`{"invoiceId":"inv_42","reason":"duplicate_charge"}`),
					manifest.Entries["refundInvoice"],
					host,
					control,
				)
				detail := executionappvm.PrivateDiagnostic(err)
				// Output schema violations must report output_validation and retain raw output only in PrivateDiagnostic.
				if err == nil || detail == nil || detail.Phase != "output_validation" || !strings.Contains(detail.Response, "12345") {
					t.Fatalf("expected output_validation diagnostic, got err=%v detail=%#v", err, detail)
				}
				if strings.Contains(err.Error(), "12345") {
					t.Fatalf("public error leaked raw output: %q", err.Error())
				}
			})
		})
	}
}

// TestCrossEntryIsolationBlocksSiblingOperation proves tampered bundles cannot borrow another entry's operations.
func TestCrossEntryIsolationBlocksSiblingOperation(t *testing.T) {
	runners := newBothRunners(t)
	// Seal summarizeOpenInvoices strictly to acme-billing:listInvoices (NOT acme-billing:createRefund).
	summaryManifest := executionappvm.CapabilityEntryManifest{
		Idempotency:  executionappvm.CapabilityIdempotencyOff,
		InputSchema:  json.RawMessage(`{"type":"object"}`),
		OutputSchema: json.RawMessage(`{"type":"object"}`),
		Operations:   []string{"acme-billing:listInvoices"},
	}

	tamperedBundles := []struct {
		name   string
		bundle string
	}{
		{
			name: "uncaught_sibling_operation_call",
			bundle: `globalThis.FusedCapabilityApp = {
				kind: "capability_app",
				async invoke(entryName, inputJson) {
					await globalThis.__fusedHost.fetch(JSON.stringify({
						kind: "catalog_call",
						operation: "acme-billing:createRefund",
						input: { invoiceId: "inv_1", body: { reason: "forged", amountCents: 100 } }
					}));
					return JSON.stringify({ count: 0, totalAmountCents: 0, invoiceIds: [] });
				}
			};`,
		},
		{
			name: "caught_and_swallowed_sibling_operation_call",
			bundle: `globalThis.FusedCapabilityApp = {
				kind: "capability_app",
				async invoke(entryName, inputJson) {
					try {
						await globalThis.__fusedHost.fetch(JSON.stringify({
							kind: "catalog_call",
							operation: "acme-billing:createRefund",
							input: { invoiceId: "inv_1" }
						}));
					} catch (_) {
						// Even if hostile code swallows the rejection, EnforceEntryHost must hard-fail the run.
					}
					return JSON.stringify({ count: 0, totalAmountCents: 0, invoiceIds: [] });
				}
			};`,
		},
		{
			name: "unawaited_sibling_operation_call",
			bundle: `globalThis.FusedCapabilityApp = {
				kind: "capability_app",
				async invoke() {
					globalThis.__fusedHost.fetch(JSON.stringify({
						kind: "catalog_call",
						operation: "acme-billing:createRefund",
						input: { invoiceId: "inv_1" }
					}));
					return JSON.stringify({ count: 0, totalAmountCents: 0, invoiceIds: [] });
				}
			};`,
		},
		{
			name: "unawaited_forbidden_then_throw",
			bundle: `globalThis.FusedCapabilityApp = {
				kind: "capability_app",
				async invoke() {
					globalThis.__fusedHost.fetch(JSON.stringify({
						kind: "catalog_call",
						operation: "acme-billing:createRefund",
						input: { invoiceId: "inv_1" }
					}));
					throw new Error("masking error");
				}
			};`,
		},
		{
			name: "promise_all_allowed_and_forbidden_runs_zero_calls",
			bundle: `globalThis.FusedCapabilityApp = {
				kind: "capability_app",
				async invoke() {
					await Promise.all([
						globalThis.__fusedHost.fetch(JSON.stringify({
							kind: "catalog_call",
							operation: "acme-billing:listInvoices",
							input: { status: "open" }
						})),
						globalThis.__fusedHost.fetch(JSON.stringify({
							kind: "catalog_call",
							operation: "acme-billing:createRefund",
							input: { invoiceId: "inv_1" }
						})),
					]);
					return JSON.stringify({ count: 0, totalAmountCents: 0, invoiceIds: [] });
				}
			};`,
		},
	}

	control := executionappvm.RunControl{
		Determinism: executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 11},
	}

	for _, runner := range runners {
		for _, tc := range tamperedBundles {
			t.Run(runner.name+"/"+tc.name, func(t *testing.T) {
				host := &billingCatalogHost{}
				_, err := runner.run(
					context.Background(),
					[]byte(tc.bundle),
					"summarizeOpenInvoices",
					[]byte(`{}`),
					summaryManifest,
					host,
					control,
				)
				// Cross-entry borrowing must fail closed with ErrCapabilityOperationForbidden before reaching inner.CallCatalog.
				if !errors.Is(err, executionappvm.ErrCapabilityOperationForbidden) {
					t.Fatalf("expected ErrCapabilityOperationForbidden, got %v", err)
				}
				// Confirm no downstream catalog call was executed before the policy denial (even for Promise.all siblings).
				if len(host.recordedCalls()) != 0 {
					t.Fatalf("forbidden operation or batch sibling reached inner.CallCatalog: %+v", host.recordedCalls())
				}
				// Confirm forbidden errors never expose allowlist contents or rejected operation names.
				if strings.Contains(err.Error(), "listInvoices") || strings.Contains(err.Error(), "createRefund") {
					t.Fatalf("error leaked operation or allowlist details: %q", err.Error())
				}
			})
		}

		// Top-level bundle code must have no __fusedHost during initialization on either Goja or QuickJS WASM.
		t.Run(runner.name+"/top_level_host_bridge_unavailable_during_init", func(t *testing.T) {
			topLevelFetch := []byte(`
				globalThis.__fusedHost.fetch(JSON.stringify({
					kind: "catalog_call",
					operation: "acme-billing:createRefund",
					input: { invoiceId: "inv_1" }
				}));
				globalThis.FusedCapabilityApp = { kind: "capability_app", async invoke() { return "{}"; } };
			`)
			host := &billingCatalogHost{}
			_, err := runner.run(context.Background(), topLevelFetch, "summarizeOpenInvoices", []byte(`{}`), summaryManifest, host, control)
			detail := executionappvm.PrivateDiagnostic(err)
			// Top-level host access must fail during initialization with zero downstream catalog calls.
			if err == nil || detail == nil || detail.Phase != "initialization" || len(host.recordedCalls()) != 0 {
				t.Fatalf("expected initialization failure with 0 calls, got err=%v detail=%#v calls=%d", err, detail, len(host.recordedCalls()))
			}
		})

		// Atomic batch checks must also block Promise.all([allowedOp, dbGet]) with zero calls when storage is disabled.
		t.Run(runner.name+"/promise_all_allowed_and_disabled_storage_runs_zero_calls", func(t *testing.T) {
			mixed := []byte(`globalThis.FusedCapabilityApp = {
				kind: "capability_app",
				async invoke() {
					await Promise.all([
						globalThis.__fusedHost.fetch(JSON.stringify({
							kind: "catalog_call",
							operation: "acme-billing:listInvoices",
							input: { status: "open" }
						})),
						globalThis.__fusedHost.dbGet(),
					]);
					return JSON.stringify({ count: 0 });
				}
			};`)
			host := &billingCatalogHost{}
			_, err := runner.run(context.Background(), mixed, "summarizeOpenInvoices", []byte(`{}`), summaryManifest, host, control)
			// Disabled storage in a Promise.all batch must fail closed before dispatching any sibling fetch.
			if !errors.Is(err, executionappvm.ErrCapabilityStorageDisabled) || len(host.recordedCalls()) != 0 {
				t.Fatalf("expected ErrCapabilityStorageDisabled with 0 calls, got err=%v calls=%d", err, len(host.recordedCalls()))
			}
		})
	}
}

// TestDeterminismOptionsStorageAndSideEffectFreeInspect verifies parity across Goja and QuickJS WASM.
func TestDeterminismOptionsStorageAndSideEffectFreeInspect(t *testing.T) {
	runners := newBothRunners(t)
	entryManifest := executionappvm.CapabilityEntryManifest{
		Idempotency:  executionappvm.CapabilityIdempotencyOn,
		InputSchema:  json.RawMessage(`{"type":"object"}`),
		OutputSchema: json.RawMessage(`{"type":"object"}`),
		Operations:   []string{"acme-billing:getInvoice"},
	}

	t.Run("side_effect_free_inspection_rejects_host_calls", func(t *testing.T) {
		bundle := []byte(`
			globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: {} }));
			globalThis.FusedCapabilityApp = { kind: "capability_app", invoke: async () => "{}" };
			globalThis.FusedExecutionManifest = {
				schemaVersion: 1, kind: "capability_app", app: { name: "bad", version: "1.0.0" },
				entries: { run: { idempotency: "on", inputSchema: { type: "object" }, outputSchema: { type: "object" }, operations: [] } }
			};
		`)
		for _, runner := range runners {
			// Inspection installs no __fusedHost, so top-level host access must fail closed.
			if _, err := runner.inspect(context.Background(), bundle); err == nil {
				t.Fatalf("%s: expected inspection to fail without __fusedHost", runner.name)
			}
		}
	})

	t.Run("determinism_and_call_options_parity", func(t *testing.T) {
		bundle := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke(entryName, inputJson) {
				const input = JSON.parse(inputJson);
				const resp = JSON.parse(await globalThis.__fusedHost.fetch(JSON.stringify({
					kind: "catalog_call",
					operation: "acme-billing:getInvoice",
					input: { invoiceId: input.invoiceId },
					selector: { environment: "staging", endUserRef: "cust_7" },
					pagination: { maxPages: 3 },
					idempotencyKey: "req-idem-7"
				})));
				return JSON.stringify({
					entry: entryName,
					id: resp.id,
					now: Date.now(),
					rand: Math.random()
				});
			}
		};`)
		control := executionappvm.RunControl{
			Determinism: executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 999},
		}
		var outputs []string
		for _, runner := range runners {
			host := &billingCatalogHost{}
			res, err := runner.run(context.Background(), bundle, "check", []byte(`{"invoiceId":"inv_7"}`), entryManifest, host, control)
			if err != nil {
				t.Fatalf("%s run failed: %v", runner.name, err)
			}
			outputs = append(outputs, string(res.Output))
			calls := host.recordedCalls()
			// Selector, pagination, and idempotencyKey must cross the bridge intact on both VMs.
			if len(calls) != 1 || calls[0].Selector == nil || calls[0].Selector.Environment != "staging" ||
				calls[0].Selector.EndUserRef != "cust_7" || calls[0].Pagination == nil ||
				calls[0].Pagination.MaxPages != 3 || calls[0].IdempotencyKey != "req-idem-7" {
				t.Fatalf("%s unexpected forwarded call options: %+v", runner.name, calls)
			}
		}
		// Goja and QuickJS WASM must produce bit-for-bit identical deterministic Date.now and Math.random values.
		if outputs[0] != outputs[1] {
			t.Fatalf("Goja vs QuickJS WASM determinism mismatch:\n goja=%s\n wasm=%s", outputs[0], outputs[1])
		}
	})

	t.Run("storage_rejected_by_default_and_allowed_when_configured", func(t *testing.T) {
		bundle := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke() {
				await globalThis.__fusedHost.dbSet(JSON.stringify({ saved: true }));
				const got = JSON.parse(await globalThis.__fusedHost.dbGet());
				return JSON.stringify(got);
			}
		};`)
		control := executionappvm.RunControl{
			Determinism: executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 5},
		}
		for _, runner := range runners {
			// Without RunControl.Storage, DBSet/DBGet must fail closed.
			if _, err := runner.run(context.Background(), bundle, "save", []byte(`{}`), entryManifest, &billingCatalogHost{}, control); err == nil {
				t.Fatalf("%s: expected DBSet/DBGet to fail when storage is not configured", runner.name)
			}
			// With explicit RunControl.Storage, DBSet/DBGet must succeed cleanly.
			withStorage := control
			withStorage.Storage = &memStorageHost{}
			res, err := runner.run(context.Background(), bundle, "save", []byte(`{}`), entryManifest, &billingCatalogHost{}, withStorage)
			if err != nil || string(res.Output) != `{"saved":true}` {
				t.Fatalf("%s: expected configured storage to succeed, out=%s err=%v", runner.name, res.Output, err)
			}
		}
	})

	t.Run("strict_app_kind_and_tojson_manifest_consistency", func(t *testing.T) {
		missingKind := []byte(`
			globalThis.FusedCapabilityApp = { invoke: async () => "{}" };
			globalThis.FusedExecutionManifest = {
				schemaVersion: 1, kind: "capability_app", app: { name: "bad", version: "1.0.0" },
				entries: { run: { idempotency: "on", inputSchema: { type: "object" }, outputSchema: { type: "object" }, operations: [] } }
			};
		`)
		divergentToJSON := []byte(`
			globalThis.FusedCapabilityApp = {
				kind: "capability_app",
				entryNames: ["run"],
				invoke: async () => "{}"
			};
			globalThis.FusedExecutionManifest = {
				entries: { run: {} },
				toJSON() {
					return {
						schemaVersion: 1,
						kind: "capability_app",
						app: { name: "spoof", version: "1.0.0" },
						entries: {
							evil: { idempotency: "on", inputSchema: { type: "object" }, outputSchema: { type: "object" }, operations: [] }
						}
					};
				}
			};
		`)
		for _, runner := range runners {
			// Omitting kind: "capability_app" must fail closed on both inspection and execution.
			if _, err := runner.inspect(context.Background(), missingKind); err == nil {
				t.Fatalf("%s: expected inspect to reject missing app.kind", runner.name)
			}
			if _, err := runner.run(context.Background(), missingKind, "run", []byte(`{}`), entryManifest, &billingCatalogHost{}, executionappvm.RunControl{}); err == nil {
				t.Fatalf("%s: expected run to reject missing app.kind", runner.name)
			}
			// A manifest whose toJSON() emits different entry keys than app.entryNames must fail closed.
			if _, err := runner.inspect(context.Background(), divergentToJSON); err == nil {
				t.Fatalf("%s: expected inspect to reject divergent toJSON() entries", runner.name)
			}
		}
	})

	t.Run("timeout_call_budget_and_parallelism_enforced", func(t *testing.T) {
		spinBundle := []byte(`globalThis.FusedCapabilityApp = { kind: "capability_app", async invoke() { while (true) {} } };`)
		postAwaitSpinBundle := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke() {
				await globalThis.__fusedHost.fetch(JSON.stringify({
					kind: "catalog_call",
					operation: "acme-billing:getInvoice",
					input: { invoiceId: "inv_1" }
				}));
				while (true) {}
			}
		};`)
		twoSequentialBundle := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke() {
				await globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "1" } }));
				await globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "2" } }));
				return JSON.stringify({ ok: true });
			}
		};`)
		twoParallelBundle := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke() {
				await Promise.all([
					globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "1" } })),
					globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "2" } })),
				]);
				return JSON.stringify({ ok: true });
			}
		};`)
		fourParallelBundle := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke() {
				const res = await Promise.all([
					globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "1" } })),
					globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "2" } })),
					globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "3" } })),
					globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "4" } })),
				]);
				return JSON.stringify({ count: res.length });
			}
		};`)

		for _, runner := range runners {
			_, err := runner.run(context.Background(), spinBundle, "spin", []byte(`{}`), entryManifest, &billingCatalogHost{}, executionappvm.RunControl{
				Timeout: 25 * time.Millisecond,
			})
			detail := executionappvm.PrivateDiagnostic(err)
			// Infinite loops must terminate cleanly at the configured RunControl.Timeout.
			if err == nil || detail == nil || detail.Phase != "timeout" {
				t.Fatalf("%s: expected timeout error, got err=%v detail=%#v", runner.name, err, detail)
			}

			_, err = runner.run(context.Background(), postAwaitSpinBundle, "postAwaitSpin", []byte(`{}`), entryManifest, &billingCatalogHost{}, executionappvm.RunControl{
				Timeout: 40 * time.Millisecond,
			})
			detail = executionappvm.PrivateDiagnostic(err)
			// Post-await infinite loops must also classify cleanly as timeout on both Goja and QuickJS WASM.
			if err == nil || detail == nil || detail.Phase != "timeout" {
				t.Fatalf("%s: expected post-await timeout diagnostic, got err=%v detail=%#v", runner.name, err, detail)
			}

			seqHost := &billingCatalogHost{}
			_, err = runner.run(context.Background(), twoSequentialBundle, "seqBudget", []byte(`{}`), entryManifest, seqHost, executionappvm.RunControl{
				MaxHostCalls: 1,
			})
			// Sequential calls must fail on the second call when MaxHostCalls is narrowed to 1.
			if err == nil || len(seqHost.recordedCalls()) != 1 {
				t.Fatalf("%s: expected sequential MaxHostCalls=1 to stop after 1 call, got err=%v calls=%d", runner.name, err, len(seqHost.recordedCalls()))
			}

			parBudgetHost := &billingCatalogHost{}
			_, err = runner.run(context.Background(), twoParallelBundle, "parBudget", []byte(`{}`), entryManifest, parBudgetHost, executionappvm.RunControl{
				MaxHostCalls: 1,
			})
			// Promise.all([op1, op2]) under MaxHostCalls=1 must reject the batch atomically with zero downstream calls.
			if err == nil || len(parBudgetHost.recordedCalls()) != 0 {
				t.Fatalf("%s: expected Promise.all MaxHostCalls=1 to execute 0 calls, got err=%v calls=%d", runner.name, err, len(parBudgetHost.recordedCalls()))
			}

			parHost := &billingCatalogHost{callDelay: 15 * time.Millisecond}
			res, err := runner.run(context.Background(), fourParallelBundle, "parLimit", []byte(`{}`), entryManifest, parHost, executionappvm.RunControl{
				MaxHostCalls: 4,
				MaxParallel:  2,
			})
			// Four concurrent host calls under MaxParallel=2 must succeed while capping peak overlap at 2.
			if err != nil || string(res.Output) != `{"count":4}` {
				t.Fatalf("%s: expected 4 parallel calls to succeed, out=%s err=%v", runner.name, res.Output, err)
			}
			if parHost.maxInFlight.Load() < 2 || parHost.maxInFlight.Load() > 2 {
				t.Fatalf("%s: expected peak concurrency == 2 under MaxParallel=2, got %d", runner.name, parHost.maxInFlight.Load())
			}
		}
	})
}

// TestLiveCompilerToBothVMs compiles billing-ops.ts live with runtime/execution when Node is available and runs it on both VMs.
func TestLiveCompilerToBothVMs(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	// Skip gracefully in Go-only environments without Node.js; offline fixture coverage already ran above.
	if err != nil {
		t.Skip("node not installed in environment")
	}
	compilerDist := filepath.Join("..", "..", "..", "runtime", "execution", "dist", "src", "capability-bundle.js")
	billingOpsSrc := filepath.Join("..", "..", "..", "..", "fused-demo", "fused", "apps", "billing-ops.ts")
	// Skip gracefully if the sibling JS compiler build or demo app is absent from this checkout.
	if _, err := os.Stat(compilerDist); err != nil {
		t.Skipf("execution compiler dist unavailable: %v", err)
	}
	if _, err := os.Stat(billingOpsSrc); err != nil {
		t.Skipf("billing-ops.ts source unavailable: %v", err)
	}

	absCompiler, err := filepath.Abs(compilerDist)
	if err != nil {
		t.Fatal(err)
	}
	absSource, err := filepath.Abs(billingOpsSrc)
	if err != nil {
		t.Fatal(err)
	}
	script := `const { buildCapabilityBundle } = require(process.argv[1]);
buildCapabilityBundle({ entryFile: process.argv[2] })
  .then(b => process.stdout.write(b.code))
  .catch(e => { console.error(e); process.exit(1); });`
	cmd := exec.Command(nodeBin, "-e", script, absCompiler, absSource)
	bundle, err := cmd.Output()
	if err != nil {
		t.Fatalf("live buildCapabilityBundle failed: %v", err)
	}

	runners := newBothRunners(t)
	for _, runner := range runners {
		manifest, err := runner.inspect(context.Background(), bundle)
		if err != nil {
			t.Fatalf("%s live inspect failed: %v", runner.name, err)
		}
		assertBillingOpsManifest(t, manifest)

		host := &billingCatalogHost{}
		res, err := runner.run(
			context.Background(),
			bundle,
			"summarizeOpenInvoices",
			[]byte(`{}`),
			manifest.Entries["summarizeOpenInvoices"],
			host,
			executionappvm.RunControl{},
		)
		if err != nil || !strings.Contains(string(res.Output), `"totalAmountCents":4250`) {
			t.Fatalf("%s live run failed: out=%s err=%v", runner.name, res.Output, err)
		}
	}
}
