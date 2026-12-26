package sandbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
)

// TestFetchServiceMetadataBatchSelectsAndDecodesLifecycle verifies that Engine's
// Registry metadata GraphQL query requests incoming_webhook_config.lifecycle and
// decodes the returned lifecycle contract into ServiceMetadata.
func TestFetchServiceMetadataBatchSelectsAndDecodesLifecycle(t *testing.T) {
	serviceID := uuid.New()
	versionID := uuid.New()
	var capturedQuery string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphqlQuery
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode graphql request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		capturedQuery = req.Query
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"serviceWebhookMetadata": []map[string]any{
					{
						"service_id":            serviceID,
						"version":               "3.0.0",
						"service_version_id":    versionID,
						"name":                  "Google Drive",
						"event_extraction_path": "header.X-Goog-Resource-State",
						"incoming_webhook_config": map[string]any{
							"auth_type": "none",
							"lifecycle": map[string]any{
								"version": 1,
								"scope":   "connection",
								"verify": map[string]any{
									"mode":          "channel_token",
									"channel_id":    map[string]any{"location": "header", "name": "X-Goog-Channel-ID"},
									"channel_token": map[string]any{"location": "header", "name": "X-Goog-Channel-Token"},
								},
								"register": map[string]any{
									"operation_id": "drive.changes.watch",
								},
							},
						},
					},
				},
			},
		})
	}))
	defer server.Close()

	client := &HTTPRegistryClient{
		endpoint:   server.URL,
		licenseKey: "test-license-key",
		httpClient: server.Client(),
	}
	refs := []ServiceMetadataRef{{ServiceID: serviceID, Version: "3.0.0"}}
	metadata, err := client.FetchServiceMetadataBatch(context.Background(), refs)
	if err != nil {
		t.Fatalf("FetchServiceMetadataBatch: %v", err)
	}
	// Ensure the GraphQL query explicitly selects lifecycle inside incoming_webhook_config.
	if !strings.Contains(capturedQuery, "lifecycle") {
		t.Fatalf("expected GraphQL query to select lifecycle, got: %s", capturedQuery)
	}
	got := metadata[ServiceMetadataRefKey(refs[0])]
	// Ensure the lifecycle contract survives JSON decoding into ServiceMetadata.
	if got == nil || got.IncomingWebhookConfig == nil || got.IncomingWebhookConfig.Lifecycle == nil {
		t.Fatalf("expected decoded IncomingWebhookConfig.Lifecycle, got: %#v", got)
	}
	if got.IncomingWebhookConfig.Lifecycle.Scope != webhooklifecycle.ScopeConnection {
		t.Fatalf("lifecycle.Scope = %q, want %q", got.IncomingWebhookConfig.Lifecycle.Scope, webhooklifecycle.ScopeConnection)
	}
	// Ensure the runtime contract and service metadata queries also select lifecycle.
	if !strings.Contains(runtimeContractServiceFields, "lifecycle") {
		t.Fatalf("expected runtimeContractServiceFields to select lifecycle")
	}
}
