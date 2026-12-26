package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// stubRegistryMCPCatalogClient implements sandbox.RegistryClient and registryMCPCatalogFetcher for fallback tests.
type stubRegistryMCPCatalogClient struct {
	sandbox.RegistryClient
	snapshot *store.MCPCatalogSnapshot
	calls    int
}

// FetchServiceMCPCatalog returns the configured snapshot and tracks fallback invocations.
func (c *stubRegistryMCPCatalogClient) FetchServiceMCPCatalog(context.Context, uuid.UUID, uuid.UUID, string) (*store.MCPCatalogSnapshot, error) {
	c.calls++
	return c.snapshot, nil
}

// stubEmptyMCPCatalogStore simulates a deployment with no local override for the selected service version.
type stubEmptyMCPCatalogStore struct {
	store.Store
}

// GetMCPCatalog reports absence so fallback to Registry-backed snapshots is exercised.
func (s stubEmptyMCPCatalogStore) GetMCPCatalog(context.Context, store.MCPCatalogScope) (*store.MCPCatalogSnapshot, error) {
	return nil, nil
}

// TestResolveImportedMCPBindingFallsBackToRegistry ensures Registry-persisted MCP catalogs work in app plans.
func TestResolveImportedMCPBindingFallsBackToRegistry(t *testing.T) {
	t.Setenv("FUSED_ENABLE_IMPORTED_MCP", "true")
	revID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	fetcher := &stubRegistryMCPCatalogClient{
		snapshot: &store.MCPCatalogSnapshot{
			ID:  revID,
			URL: "https://mcp.example.com/mcp",
			Catalog: mcpcatalog.Catalog{
				ProtocolVersion:   "2025-11-25",
				Server:            mcpcatalog.ServerInfo{Name: "demo", Version: "1.0.0"},
				Supported:         map[string]bool{"tools": true, "prompts": false, "resources": false, "resource_templates": false},
				Tools:             []json.RawMessage{json.RawMessage(`{"name":"echo","inputSchema":{"type":"object"}}`)},
				Prompts:           []json.RawMessage{},
				Resources:         []json.RawMessage{},
				ResourceTemplates: []json.RawMessage{},
			},
		},
	}
	selection := models.SDKSelection{ServiceID: serviceID, ServiceVersionID: versionID}
	request := &models.ImportedMCPSelection{RevisionID: revID, Tools: []string{"echo"}}
	binding, err := resolveImportedMCPBinding(context.Background(), stubEmptyMCPCatalogStore{}, uuid.New(), selection, request, store.Bucket{}, fetcher, "api-key")
	if err != nil {
		t.Fatalf("resolveImportedMCPBinding fallback failed: %v", err)
	}
	if fetcher.calls != 1 || binding == nil || binding.URL != "https://mcp.example.com/mcp" || len(binding.Tools) != 1 {
		t.Fatalf("unexpected fallback binding (calls=%d): %#v", fetcher.calls, binding)
	}
}
