package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// TestUnifiedAppInputSchemaUsesExactBundle checks hosted MCP reads only its exact Unified App version.
func TestUnifiedAppInputSchemaUsesExactBundle(t *testing.T) {
	appID := uuid.New()
	manifest := makeTestManifestV2(t, testManifestV2Options{
		Name:       "mcp-app",
		Version:    "1.0.0",
		ExportPath: "issues.create",
		EntryID:    "entry_create",
		Input:      map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}},
		Operations: []ManifestV2OperationPin{{
			ID:               "op_create_issue",
			ServiceLocalID:   "svc_issues",
			Service:          "issues",
			Operation:        "createIssue",
			ServiceID:        "11111111-1111-4111-8111-111111111111",
			ServiceVersionID: "22222222-2222-4222-8222-222222222222",
			EndpointID:       "33333333-3333-4333-8333-333333333333",
		}},
	})
	fixture := &capabilityRouteStore{activeAppID: appID, bundle: store.UnifiedAppBundle{AppID: appID, SourceHash: "sha256:fixture", Manifest: manifest}}
	server := &EngineGRPCServer{store: fixture}
	identity := auth.RuntimeIdentity{AppID: appID, Kind: store.AppKindUnifiedApp, HostedMCP: true, Status: store.AppStatusActive}
	schema, found, err := server.UnifiedAppInputSchema(context.Background(), identity)
	if err != nil || !found || len(schema) == 0 {
		t.Fatalf("schema=%s found=%v err=%v", schema, found, err)
	}
	// A different version without its own app record cannot borrow this bundle's authored schema.
	identity.AppID = uuid.New()
	schema, found, err = server.UnifiedAppInputSchema(context.Background(), identity)
	if err == nil || found || len(schema) != 0 {
		t.Fatalf("sibling schema=%s found=%v err=%v", schema, found, err)
	}
}

// TestExecuteUnifiedAppRejectsOrdinarySDK keeps non-HostedMCP tokens out of authored execution.
func TestExecuteUnifiedAppRejectsOrdinarySDK(t *testing.T) {
	server := &EngineGRPCServer{}
	_, err := server.ExecuteUnifiedApp(context.Background(), auth.RuntimeIdentity{Kind: store.AppKindSDK}, json.RawMessage(`{}`))
	// The adapter rejects the caller before a bundle or durable result can be loaded.
	if err != sandbox.ErrMCPCapabilityUnavailable {
		t.Fatalf("unopted execution error = %v", err)
	}
}

// TestSelectMCPPublicExportHandlesSingleAndMultiExportEnvelopes prevents misclassifying
// single-export inputs that legitimately contain operation/input keys or null input fields.
func TestSelectMCPPublicExportHandlesSingleAndMultiExportEnvelopes(t *testing.T) {
	single := &UnifiedAppManifestV2{Exports: map[string]string{"orders.get": "entry_get"}}
	// Single-export input containing {operation, input} must pass through verbatim.
	rawWithKeys := json.RawMessage(`{"operation":"other.op","input":{"id":1}}`)
	exp, payload, err := selectMCPPublicExport(single, rawWithKeys)
	if err != nil || exp != "orders.get" || string(payload) != string(rawWithKeys) {
		t.Fatalf("single export with keys: exp=%q payload=%s err=%v", exp, payload, err)
	}
	// Single-export input with {"input": null} must also pass through verbatim.
	rawNullInput := json.RawMessage(`{"operation":"orders.get","input":null}`)
	exp, payload, err = selectMCPPublicExport(single, rawNullInput)
	if err != nil || exp != "orders.get" || string(payload) != string(rawNullInput) {
		t.Fatalf("single export with null input: exp=%q payload=%s err=%v", exp, payload, err)
	}

	multi := &UnifiedAppManifestV2{Exports: map[string]string{"orders.get": "entry_get", "orders.list": "entry_list"}}
	// Valid strict wrapper on multi-export app unwraps cleanly.
	exp, payload, err = selectMCPPublicExport(multi, json.RawMessage(`{"operation":"orders.get","input":{"id":42}}`))
	if err != nil || exp != "orders.get" || string(payload) != `{"id":42}` {
		t.Fatalf("multi export valid: exp=%q payload=%s err=%v", exp, payload, err)
	}
	// Multi-export rejects unknown export, null input, missing input, and unexpected fields.
	for _, bad := range []string{
		`{"operation":"orders.delete","input":{"id":1}}`,
		`{"operation":"orders.get","input":null}`,
		`{"operation":"orders.get"}`,
		`{"operation":"orders.get","input":{"id":1},"extra":true}`,
	} {
		if _, _, err := selectMCPPublicExport(multi, json.RawMessage(bad)); err == nil {
			t.Fatalf("multi export unexpectedly accepted %s", bad)
		}
	}
}
