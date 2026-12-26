package sandbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

// TestFetchServiceMCPCatalogReturnsNormalizedSnapshot verifies exact-version matching and deterministic IDs.
func TestFetchServiceMCPCatalogReturnsNormalizedSnapshot(t *testing.T) {
	serviceID := uuid.New()
	versionID := uuid.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-API-Key"); got != "fsk_registry" {
			t.Errorf("expected license X-API-Key fsk_registry, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"service":{"service_versions":[{"id":"` + versionID.String() + `","mcp_catalog":{"url":"https://mcp.example.com/mcp","protocol_version":"2025-11-25","server":{"name":"demo","version":"1.0.0"},"supported":{"tools":true,"prompts":false,"resources":false,"resource_templates":false},"tools":[{"name":"b","description":"B"},{"name":"a","description":"A"}],"prompts":[],"resources":[],"resource_templates":[]}}]}}}`))
	}))
	defer server.Close()

	client := &HTTPRegistryClient{endpoint: server.URL + "/graphql", licenseKey: "fsk_registry", httpClient: server.Client()}
	first, err := client.FetchServiceMCPCatalog(context.Background(), serviceID, versionID, "caller-key")
	if err != nil {
		t.Fatalf("FetchServiceMCPCatalog failed: %v", err)
	}
	second, err := client.FetchServiceMCPCatalog(context.Background(), serviceID, versionID, "caller-key")
	if err != nil {
		t.Fatalf("second FetchServiceMCPCatalog failed: %v", err)
	}
	if first == nil || first.ID == uuid.Nil || first.ID != second.ID {
		t.Fatalf("expected deterministic non-nil revision ID, got %#v / %#v", first, second)
	}
	if first.URL != "https://mcp.example.com/mcp" || len(first.Catalog.Tools) != 2 {
		t.Fatalf("unexpected catalog snapshot: %#v", first)
	}
	// Requesting a different version UUID must return nil rather than leaking another version's catalog.
	missing, err := client.FetchServiceMCPCatalog(context.Background(), serviceID, uuid.New(), "caller-key")
	if err != nil || missing != nil {
		t.Fatalf("expected nil for unmatched version, got %#v, %v", missing, err)
	}
}
