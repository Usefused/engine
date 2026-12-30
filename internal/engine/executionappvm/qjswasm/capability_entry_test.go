package qjswasm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

// catalogStubHost handles Acme Billing operations for concurrent QuickJS WASM multi-entry tests.
type catalogStubHost struct {
	mu    sync.Mutex
	calls []executionappvm.CatalogCallRequest
}

// CallCatalog returns deterministic billing JSON responses keyed by flat-catalog operation name.
func (h *catalogStubHost) CallCatalog(_ context.Context, req executionappvm.CatalogCallRequest) (json.RawMessage, error) {
	h.mu.Lock()
	h.calls = append(h.calls, req)
	h.mu.Unlock()

	// Dispatch each approved Acme Billing operation to its mock response fixture.
	switch req.Operation {
	case "acme-billing:getInvoice":
		var in struct {
			InvoiceID string `json:"invoiceId"`
		}
		_ = json.Unmarshal(req.Input, &in)
		return json.RawMessage(fmt.Sprintf(`{"id":%q,"customerEmail":"user@example.com","amountCents":5000,"status":"paid"}`, in.InvoiceID)), nil
	case "acme-billing:createRefund":
		return json.RawMessage(`{"refundId":"re_concurrent","status":"succeeded"}`), nil
	case "acme-billing:listInvoices":
		return json.RawMessage(`{"items":[{"id":"inv_a","amountCents":1200,"status":"open"},{"id":"inv_b","amountCents":800,"status":"open"}]}`), nil
	default:
		return nil, fmt.Errorf("unexpected operation %s", req.Operation)
	}
}

// loadBillingOpsBundle reads the shared real-compiler billing-ops fixture from the parent testdata folder.
func loadBillingOpsBundle(t testing.TB) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "billing_ops.bundle.js"))
	// The billing-ops fixture verifies real Zod v4 + multi-entry bytecode execution inside QuickJS WASM.
	if err != nil {
		t.Fatalf("read billing_ops fixture: %v", err)
	}
	return raw
}

// TestCachedProgramMultiEntryConcurrentIsolation compiles one Capability App Program and invokes both entries concurrently.
func TestCachedProgramMultiEntryConcurrentIsolation(t *testing.T) {
	eng := newTestEngine(t)
	bundle := loadBillingOpsBundle(t)

	program, err := eng.Compile(context.Background(), bundle)
	// A single immutable bytecode Program must serve all entries of the Capability App.
	if err != nil {
		t.Fatalf("Compile billing-ops failed: %v", err)
	}
	manifest, err := eng.InspectCapabilityApp(context.Background(), program)
	if err != nil {
		t.Fatalf("InspectCapabilityApp failed: %v", err)
	}
	if manifest.App.Name != "billing-ops" || len(manifest.Entries) != 2 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}

	control := executionappvm.RunControl{
		Determinism: executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 77},
	}

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			host := &catalogStubHost{}
			// Alternate refundInvoice and summarizeOpenInvoices across concurrent goroutines sharing one Program.
			if idx%2 == 0 {
				input := []byte(fmt.Sprintf(`{"invoiceId":"inv_%d","reason":"dup"}`, idx))
				res, runErr := eng.RunCapabilityEntry(context.Background(), program, "refundInvoice", input, manifest.Entries["refundInvoice"], host, control)
				if runErr != nil {
					t.Errorf("refundInvoice[%d] failed: %v (%#v)", idx, runErr, executionappvm.PrivateDiagnostic(runErr))
					return
				}
				if !strings.Contains(string(res.Output), fmt.Sprintf(`"invoiceId":"inv_%d"`, idx)) {
					t.Errorf("refundInvoice[%d] unexpected output: %s", idx, res.Output)
					return
				}
				// Cached Program execution must keep compilation duration at zero across all 5 phases.
				if len(res.Phases) != 5 || !executionappvm.ValidExecutionPhases(res.Phases) || res.Phases[0].Duration != 0 {
					t.Errorf("refundInvoice[%d] unexpected cached phases: %#v", idx, res.Phases)
				}
				return
			}
			res, runErr := eng.RunCapabilityEntry(context.Background(), program, "summarizeOpenInvoices", []byte(`{}`), manifest.Entries["summarizeOpenInvoices"], host, control)
			if runErr != nil {
				t.Errorf("summarizeOpenInvoices[%d] failed: %v (%#v)", idx, runErr, executionappvm.PrivateDiagnostic(runErr))
				return
			}
			if !strings.Contains(string(res.Output), `"totalAmountCents":2000`) {
				t.Errorf("summarizeOpenInvoices[%d] unexpected output: %s", idx, res.Output)
				return
			}
			if len(res.Phases) != 5 || !executionappvm.ValidExecutionPhases(res.Phases) || res.Phases[0].Duration != 0 {
				t.Errorf("summarizeOpenInvoices[%d] unexpected cached phases: %#v", idx, res.Phases)
			}
		}(i)
	}
	wg.Wait()
}

// TestCapabilityEntryMemoryBoundCallBudgetAndSourceMaps enforces narrowed memory/call ceilings and source map remapping.
func TestCapabilityEntryMemoryBoundCallBudgetAndSourceMaps(t *testing.T) {
	eng := newTestEngine(t)
	entryManifest := executionappvm.CapabilityEntryManifest{
		Idempotency:  executionappvm.CapabilityIdempotencyOn,
		InputSchema:  json.RawMessage(`{"type":"object"}`),
		OutputSchema: json.RawMessage(`{"type":"object"}`),
		Operations:   []string{"acme-billing:getInvoice"},
	}

	t.Run("narrowed_memory_limit_blocks_allocation_and_recovers_pool", func(t *testing.T) {
		bundle := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke() {
				const buf = new Uint8Array(8 * 1024 * 1024);
				buf[0] = 1;
				return JSON.stringify({ n: buf.length });
			}
		};`)
		// Narrow MaxMemoryBytes to 4 MiB so an 8 MiB allocation fails cleanly inside QuickJS.
		_, err := eng.RunCapabilityEntrySource(context.Background(), bundle, "alloc", []byte(`{}`), entryManifest, &catalogStubHost{}, executionappvm.RunControl{
			MaxMemoryBytes: 4 << 20,
		})
		if err == nil {
			t.Fatal("expected narrowed MaxMemoryBytes to reject 8 MiB allocation")
		}
		// Subsequent valid executions on the same Engine pool must remain completely healthy.
		okBundle := []byte(`globalThis.FusedCapabilityApp = { kind: "capability_app", async invoke() { return JSON.stringify({ ok: true }); } };`)
		res, err := eng.RunCapabilityEntrySource(context.Background(), okBundle, "healthy", []byte(`{}`), entryManifest, &catalogStubHost{}, executionappvm.RunControl{})
		if err != nil || string(res.Output) != `{"ok":true}` {
			t.Fatalf("engine unhealthy after narrowed memory OOM: out=%s err=%v", res.Output, err)
		}
	})

	t.Run("narrowed_max_host_calls_enforced", func(t *testing.T) {
		bundle := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke() {
				await globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "1" } }));
				await globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:getInvoice", input: { invoiceId: "2" } }));
				return JSON.stringify({ ok: true });
			}
		};`)
		host := &catalogStubHost{}
		_, err := eng.RunCapabilityEntrySource(context.Background(), bundle, "twoCalls", []byte(`{}`), entryManifest, host, executionappvm.RunControl{
			MaxHostCalls: 1,
		})
		// Second host call must be rejected when RunControl narrows MaxHostCalls to 1.
		if err == nil || len(host.calls) != 1 {
			t.Fatalf("expected MaxHostCalls=1 failure after 1 call, got err=%v calls=%d", err, len(host.calls))
		}
	})

	t.Run("inline_source_map_remapped_for_capability_entry", func(t *testing.T) {
		sourceMap := base64.StdEncoding.EncodeToString([]byte(`{"version":3,"sources":["billing-ops.ts"],"names":[],"mappings":"AAiBA;AAAA"}`))
		bundle := []byte(`globalThis.FusedCapabilityApp={kind:"capability_app",invoke:async()=>{throw new Error("private mapped failure")}};` + "\n//# sourceMappingURL=data:application/json;base64," + sourceMap)
		program, err := eng.Compile(context.Background(), bundle)
		if err != nil {
			t.Fatalf("compile mapped bundle: %v", err)
		}
		_, err = eng.RunCapabilityEntry(context.Background(), program, "refundInvoice", []byte(`{}`), entryManifest, &catalogStubHost{}, executionappvm.RunControl{})
		detail := executionappvm.PrivateDiagnostic(err)
		// Private diagnostics must remap frames to billing-ops.ts:18 without leaking error text publicly.
		if detail == nil || !strings.Contains(detail.Stack, "billing-ops.ts:18") || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected mapped diagnostic: %#v, err=%v", detail, err)
		}
	})

	t.Run("tight_memory_limit_with_large_input_fails_cleanly_and_recovers_pool", func(t *testing.T) {
		okBundle := []byte(`globalThis.FusedCapabilityApp = { kind: "capability_app", async invoke(_entry, inputJson) { return inputJson; } };`)
		// Build a 256 KiB JSON payload that exceeds QuickJS startup + string allocation under a 256 KiB memory cap.
		largeInput := []byte(`{"pad":"` + strings.Repeat("x", 256<<10) + `"}`)
		for _, limit := range []int64{256 << 10, 320 << 10} {
			_, err := eng.RunCapabilityEntrySource(context.Background(), okBundle, "tight", largeInput, entryManifest, &catalogStubHost{}, executionappvm.RunControl{
				MaxMemoryBytes: limit,
			})
			// Tight memory limits during global/input setup must fail cleanly without crashing WASM.
			if err == nil {
				t.Fatalf("expected tight MaxMemoryBytes=%d with large input to fail", limit)
			}
		}
		// Verify pooled instances recover cleanly for normal invocations after tight-memory initialization OOMs.
		res, err := eng.RunCapabilityEntrySource(context.Background(), okBundle, "healthy", []byte(`{"ok":true}`), entryManifest, &catalogStubHost{}, executionappvm.RunControl{})
		if err != nil || string(res.Output) != `{"ok":true}` {
			t.Fatalf("engine unhealthy after tight-memory OOM: out=%s err=%v", res.Output, err)
		}
	})

	t.Run("inspect_pins_fixed_epoch_across_pooled_instance_reuse", func(t *testing.T) {
		// Use a single-slot pool so the exact same WASM instance serves Run then InspectCapabilityApp.
		singlePoolEng, err := NewEngine(context.Background(), 1)
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer func() { _ = singlePoolEng.Close(context.Background()) }()

		runBundle := []byte(`globalThis.FusedCapabilityApp = { kind: "capability_app", async invoke() { return JSON.stringify({ now: Date.now() }); } };`)
		res, err := singlePoolEng.RunCapabilityEntrySource(context.Background(), runBundle, "clock", []byte(`{}`), entryManifest, &catalogStubHost{}, executionappvm.RunControl{
			Determinism: executionappvm.Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 1},
		})
		// Confirm the prior run pinned walltime to 1700000000123 on the pooled instance.
		if err != nil || string(res.Output) != `{"now":1700000000123}` {
			t.Fatalf("unexpected run clock output: out=%s err=%v", res.Output, err)
		}

		inspectBundle := []byte(`
			globalThis.FusedCapabilityApp = { kind: "capability_app", entryNames: ["clock"], async invoke() { return "{}"; } };
			globalThis.FusedExecutionManifest = {
				schemaVersion: 1,
				kind: "capability_app",
				app: { name: "clock-app", version: "1.0.0" },
				entries: {
					clock: {
						description: "epoch=" + String(Date.now()),
						idempotency: "on",
						inputSchema: { type: "object" },
						outputSchema: { type: "object" },
						operations: []
					}
				}
			};
		`)
		manifest, err := singlePoolEng.InspectCapabilityAppSource(context.Background(), inspectBundle)
		// Release and InspectCapabilityApp must reset WASI walltime back to epoch 0 instead of leaking prior run time.
		if err != nil || manifest.Entries["clock"].Description != "epoch=0" {
			t.Fatalf("expected deterministic epoch=0 during inspection, got manifest=%+v err=%v", manifest, err)
		}
	})

	t.Run("cross_entry_violation_discards_instance_and_keeps_engine_healthy", func(t *testing.T) {
		tampered := []byte(`globalThis.FusedCapabilityApp = {
			kind: "capability_app",
			async invoke() {
				await globalThis.__fusedHost.fetch(JSON.stringify({ kind: "catalog_call", operation: "acme-billing:createRefund", input: {} }));
				return JSON.stringify({ ok: true });
			}
		};`)
		host := &catalogStubHost{}
		_, err := eng.RunCapabilityEntrySource(context.Background(), tampered, "summarizeOpenInvoices", []byte(`{}`), entryManifest, host, executionappvm.RunControl{})
		// Tampered cross-entry access must fail closed with ErrCapabilityOperationForbidden and zero downstream calls.
		if !errors.Is(err, executionappvm.ErrCapabilityOperationForbidden) || len(host.calls) != 0 {
			t.Fatalf("expected ErrCapabilityOperationForbidden with 0 calls, got err=%v calls=%d", err, len(host.calls))
		}
	})
}
