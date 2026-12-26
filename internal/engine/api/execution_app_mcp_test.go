package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// TestListUnifiedAppMCPOperationsUsesExactBundleAndTokenPolicy verifies hosted MCP
// exposes only token-allowed public exports from the exact active Unified App version.
func TestListUnifiedAppMCPOperationsUsesExactBundleAndTokenPolicy(t *testing.T) {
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
	identity := auth.RuntimeIdentity{
		AppID: appID, Kind: store.AppKindUnifiedApp, HostedMCP: true, Status: store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}
	ops, err := server.ListUnifiedAppMCPOperations(context.Background(), identity)
	if err != nil || len(ops) != 1 || ops[0].OperationID != "issues.create" || ops[0].Kind != "function" {
		t.Fatalf("ops=%#v err=%v", ops, err)
	}
	// Restricted token policies hide disallowed exports before discovery.
	restricted := identity
	restricted.TokenPolicy = store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"other.op"}}
	ops, err = server.ListUnifiedAppMCPOperations(context.Background(), restricted)
	if err != nil || len(ops) != 0 {
		t.Fatalf("restricted ops=%#v err=%v", ops, err)
	}
	// A different version without its own app record cannot borrow this bundle's exports.
	sibling := identity
	sibling.AppID = uuid.New()
	if _, err := server.ListUnifiedAppMCPOperations(context.Background(), sibling); !errors.Is(err, sandbox.ErrMCPCapabilityUnavailable) {
		t.Fatalf("sibling err=%v, want ErrMCPCapabilityUnavailable", err)
	}
}

// TestExecuteUnifiedAppMCPOperationRejectsOrdinarySDK keeps non-HostedMCP tokens out of Unified App MCP execution.
func TestExecuteUnifiedAppMCPOperationRejectsOrdinarySDK(t *testing.T) {
	server := &EngineGRPCServer{}
	_, err := server.ExecuteUnifiedAppMCPOperation(context.Background(), auth.RuntimeIdentity{Kind: store.AppKindSDK}, "issues.create", json.RawMessage(`{}`), nil)
	// The adapter rejects the caller before a bundle or durable result can be loaded.
	if !errors.Is(err, sandbox.ErrMCPCapabilityUnavailable) {
		t.Fatalf("unopted execution error = %v", err)
	}
}
