package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/sandbox"
)

// requireCompileIsolation verifies the embedded QuickJS WASM sandbox initializes before running compiler integration checks.
func requireCompileIsolation(t *testing.T) {
	t.Helper()
	// Fail immediately if the embedded QuickJS WASM runtime cannot initialize.
	if _, err := sandbox.SharedCapabilityWasmEngine(); err != nil {
		t.Fatalf("embedded QuickJS WASM runtime is unavailable: %v", err)
	}
}

// TestExecutionCompileAdmission applies backpressure before concurrent plans can allocate more child processes.
func TestExecutionCompileAdmission(t *testing.T) {
	first, err := admitExecutionCompile(context.Background())
	// Capacity must be available before this nonparallel test reserves it.
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	second, err := admitExecutionCompile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = admitExecutionCompile(context.Background())
	var busy workspaceConfigHTTPError
	// Exhaustion must be retryable and must not enqueue another memory-heavy compiler.
	if !errors.As(err, &busy) || busy.status != 503 {
		t.Fatalf("expected backpressure, got %v", err)
	}
	second()
	reused, err := admitExecutionCompile(context.Background())
	// Completion must return capacity to subsequent plans.
	if err != nil {
		t.Fatal(err)
	}
	reused()
}

// TestExecutionCompilerOutputAndFileBounds prevents child output from allocating unbounded Engine memory.
func TestExecutionCompilerOutputAndFileBounds(t *testing.T) {
	output := &executionCompilerOutput{}
	raw := []byte(strings.Repeat("x", 128<<10))
	n, err := output.Write(raw)
	// Discarded diagnostics still count as consumed so the child cannot block on its pipe.
	if err != nil || n != len(raw) || len(output.bytes) != 64<<10 {
		t.Fatal("diagnostic cap failed")
	}
	_, _ = output.Write(raw)
	if len(output.bytes) != 64<<10 {
		t.Fatal("repeated writes bypassed the cap")
	}
	file := filepath.Join(t.TempDir(), "artifact")
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedCompilerFile(file, 1024); err == nil {
		t.Fatal("oversized artifact admitted")
	}
}

// TestExecutionCompilerTopLevelIsolation exercises both AST static confinement and QuickJS WASM sandbox isolation.
func TestExecutionCompilerTopLevelIsolation(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	base := `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
export default app("confined-ops", { version: "1.0.0" }, () => {
  const ping = useFunction({
    description: "Confinement probe",
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    idempotency: "off",
    async execute() { return { ok: true }; },
  });
  return { ping };
});`
	// 1. AST compiler must reject direct globalThis / process / require access at compile time.
	if artifact, err := runExecutionCompiler(context.Background(), `const g = globalThis;`+base); err == nil || artifact != nil {
		t.Fatalf("expected AST rejection of globalThis, got artifact=%#v err=%v", artifact, err)
	}
	// 2. Top-level authored exceptions must fail compilation without leaking private error text.
	if artifact, err := runExecutionCompiler(context.Background(), `throw new Error("private authored failure");`+base); err == nil || artifact != nil || strings.Contains(err.Error(), "private authored failure") {
		t.Fatalf("invalid declaration result: artifact=%#v err=%v", artifact, err)
	}
	// 3. QuickJS WASM inspection must have zero Node/Engine ambient authority when inspecting compiled JS bundles.
	probedBundle := `
if (typeof process !== "undefined" || typeof require !== "undefined" || typeof __fusedHost !== "undefined") {
  throw new Error("ambient authority leaked");
}
if ((function(){ return this; })() && typeof (function(){ return this; })().process !== "undefined") {
  throw new Error("ambient process leaked");
}
globalThis.FusedExecutionManifest = {"schemaVersion":1,"kind":"capability_app","app":{"name":"confined-ops","version":"1.0.0"},"entries":{"ping":{"description":"Confinement probe","idempotency":"off","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}};
globalThis.FusedCapabilityApp = { kind: "capability_app", entryNames: ["ping"], invoke: async () => "{}" };
`
	if inspected, err := sandbox.InspectCapabilityBundle(context.Background(), []byte(probedBundle)); err != nil || len(inspected) == 0 {
		t.Fatalf("confined QuickJS WASM bundle inspection failed: inspected=%q err=%v", string(inspected), err)
	}
}
