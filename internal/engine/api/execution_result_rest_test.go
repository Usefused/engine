package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/store"
)

// TestPublicExecutionResultKeepsSearchDataPrivate preserves stored search data without returning it in reads or search results.
func TestPublicExecutionResultKeepsSearchDataPrivate(t *testing.T) {
	record := &store.ExecutionResult{Output: json.RawMessage(`{"customerId":"cus_123"}`), Data: json.RawMessage(`{"customerId":"cus_123"}`)}
	encoded, err := json.Marshal(publicExecutionResult(record))
	if err != nil {
		t.Fatal(err)
	}
	// Both GET and search use this projection, so the stored document must not appear in either result shape.
	if !strings.Contains(string(encoded), `"output":{"customerId":"cus_123"}`) || strings.Contains(string(encoded), `"data":`) || string(record.Data) != `{"customerId":"cus_123"}` {
		t.Fatalf("public result leaked stored data or lost output: %s", encoded)
	}
}

// TestExecutionReadHandleDigest requires one fixed-size caller-held credential.
func TestExecutionReadHandleDigest(t *testing.T) {
	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set("X-Execution-Read-Handle", strings.Repeat("a", 64))
	first, ok := executionReadHandleDigest(request)
	if !ok || len(first) != 64 || first == strings.Repeat("a", 64) {
		t.Fatalf("expected hashed read handle, got %q valid=%v", first, ok)
	}
	request.Header.Add("X-Execution-Read-Handle", strings.Repeat("b", 64))
	if _, ok := executionReadHandleDigest(request); ok {
		t.Fatal("duplicate read handles must be rejected")
	}
}

// TestSearchablePathsUseImmutableAppDescriptor rejects a search policy outside the exact app bundle.
func TestSearchablePathsUseImmutableAppDescriptor(t *testing.T) {
	manifest := makeTestManifestV2(t, testManifestV2Options{
		Searchable: []string{"customer.id"},
		Operations: []ManifestV2OperationPin{{
			Service:          "crm",
			Operation:        "readCustomer",
			ServiceID:        "11111111-1111-4111-8111-111111111111",
			ServiceVersionID: "22222222-2222-4222-8222-222222222222",
			EndpointID:       "33333333-3333-4333-8333-333333333333",
		}},
	})
	paths, err := searchablePathsForUnifiedApp(manifest)
	// Valid Manifest v2 entries must expose their pinned searchable allowlist verbatim.
	if err != nil || len(paths) != 1 || paths[0] != "customer.id" {
		t.Fatalf("expected persisted allowlist, got %v, %v", paths, err)
	}
	// A legacy named surface must not supply the app-level search allowlist.
	legacy := json.RawMessage(`{"schemaVersion":1,"capabilities":[{"name":"onboard","searchable":["customer.id"]}]}`)
	if _, err := searchablePathsForUnifiedApp(legacy); err == nil {
		t.Fatal("legacy capability manifest must fail closed")
	}
}

// TestExecutionSearchRequestRejectsCapabilityQuery keeps searches scoped to the app version.
func TestExecutionSearchRequestRejectsCapabilityQuery(t *testing.T) {
	request := httptest.NewRequest("GET", "/v1/apps/app/executions?capability=onboard", nil)
	if _, _, err := executionSearchRequest(request); err == nil {
		t.Fatal("secondary capability selector must be rejected")
	}
	request = httptest.NewRequest("GET", "/v1/apps/app/executions", nil)
	if _, limit, err := executionSearchRequest(request); err != nil || limit != 20 {
		t.Fatalf("expected default app search, got limit=%d error=%v", limit, err)
	}
}

// TestExecutionSearchWhereRejectsDuplicateKeys keeps filter admission unambiguous.
func TestExecutionSearchWhereRejectsDuplicateKeys(t *testing.T) {
	if _, err := executionSearchWhere([]string{`{"status":"running","status":"succeeded"}`}); err == nil {
		t.Fatal("duplicate search keys must be rejected")
	}
	where, err := executionSearchWhere([]string{`{"status":"succeeded"}`})
	if err != nil || string(where["status"]) != `"succeeded"` {
		t.Fatalf("expected canonical valid search, got %v, %v", where, err)
	}
}
