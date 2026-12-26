package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/google/uuid"
)

// TestUnifiedAppFetchRejectsInvalidPagination keeps malformed page bounds out of provider dispatch.
func TestUnifiedAppFetchRejectsInvalidPagination(t *testing.T) {
	host := &executionCapabilityHost{bindings: map[string]sandbox.ExactOperationBinding{}}
	for _, maxPages := range []int{0, -1} {
		request := fmt.Sprintf(`{"service":"crm","operation":"list","input":{},"pagination":{"maxPages":%d}}`, maxPages)
		_, err := host.Fetch(context.Background(), json.RawMessage(request))
		// Invalid bounds must fail before binding lookup or a provider-capable runtime is needed.
		if !errors.Is(err, engine.ErrPaginationIntentInvalid) {
			t.Fatalf("maxPages=%d error = %v, want pagination intent error", maxPages, err)
		}
	}
}

// TestUnifiedAppSelectedOperationBound permits event-only manifests while retaining the finite provider limit.
func TestUnifiedAppSelectedOperationBound(t *testing.T) {
	for _, test := range []struct {
		count   int
		allowed bool
	}{{0, true}, {maxUnifiedAppSelectedOperations, true}, {maxUnifiedAppSelectedOperations + 1, false}} {
		manifest := unifiedAppManifest{
			SchemaVersion: 1, InputSchema: json.RawMessage(`{"type":"object"}`),
			OutputSchema: json.RawMessage(`{"type":"object"}`),
		}
		for index := 0; index < test.count; index++ {
			manifest.SelectedOperations = append(manifest.SelectedOperations, unifiedAppManifestOperation{
				Service: "selected", Operation: fmt.Sprintf("op_%d", index),
				ServiceID: uuid.New(), ServiceVersionID: uuid.New(), EndpointID: uuid.New(),
			})
		}
		raw, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		_, err = parseUnifiedAppManifest(raw)
		// Empty physical scope is valid for an event-only app; excessive scope still fails admission.
		if (err == nil) != test.allowed {
			t.Fatalf("selected operations=%d admitted=%v error=%v", test.count, err == nil, err)
		}
	}
}

// TestUnifiedAppEventOnlyConfigScope requires an explicit trigger when physical operation scope is empty.
func TestUnifiedAppEventOnlyConfigScope(t *testing.T) {
	// An event-only app has an inbound capability despite having no provider method binding.
	if err := validateExecutionOperationScope(map[string]sdkConfigServiceDoc{"issues": {Webhooks: []string{"issue.created"}}}, 0); err != nil {
		t.Fatalf("event-only scope rejected: %v", err)
	}
	// An empty service pin cannot create a callable or triggered hosted app.
	if err := validateExecutionOperationScope(map[string]sdkConfigServiceDoc{"issues": {}}, 0); err == nil {
		t.Fatal("empty scope accepted")
	}
}

// TestUnifiedAppBundleInspectionDistinguishesWorkerFailure preserves a retryable deployment error.
func TestUnifiedAppBundleInspectionDistinguishesWorkerFailure(t *testing.T) {
	worker := unifiedAppBundleInspectionError(sandbox.ErrCapabilityWorkerUnavailable).(workspaceConfigHTTPError)
	overloaded := unifiedAppBundleInspectionError(sandbox.ErrCapabilityWorkerOverloaded).(workspaceConfigHTTPError)
	invalid := unifiedAppBundleInspectionError(errors.New("invalid declaration")).(workspaceConfigHTTPError)
	// Isolation failure and overload are service errors while an invalid bundle remains a caller error.
	if worker.status != http.StatusServiceUnavailable || overloaded.status != http.StatusServiceUnavailable || invalid.status != http.StatusBadRequest {
		t.Fatalf("worker=%d overloaded=%d invalid=%d", worker.status, overloaded.status, invalid.status)
	}
}

// TestUnifiedAppManifestValidatesSearchablePaths proves compiled manifests enforce the searchable path bounds.
func TestUnifiedAppManifestValidatesSearchablePaths(t *testing.T) {
	tooMany := make([]string, 33)
	for index := range tooMany {
		tooMany[index] = fmt.Sprintf("field_%d", index)
	}
	for _, testCase := range []struct {
		name       string
		searchable []string
		wantErr    bool
	}{
		{name: "valid scalar paths", searchable: []string{"customer.id", "status"}},
		{name: "too many paths", searchable: tooMany, wantErr: true},
		{name: "duplicate path", searchable: []string{"name", "name"}, wantErr: true},
		{name: "invalid path syntax", searchable: []string{"bad..path"}, wantErr: true},
	} {
		// Each case asserts one invariant previously enforced only by the removed manual bundle-attach endpoint.
		t.Run(testCase.name, func(t *testing.T) {
			manifest := unifiedAppManifest{
				SchemaVersion: 1,
				InputSchema:   json.RawMessage(`{"type":"object"}`),
				OutputSchema:  json.RawMessage(`{"type":"object"}`),
				Searchable:    testCase.searchable,
			}
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			_, err = parseUnifiedAppManifest(raw)
			// Each case must match its expected acceptance or rejection outcome against the manifest bounds.
			if (err != nil) != testCase.wantErr {
				t.Fatalf("parseUnifiedAppManifest() error = %v, wantErr = %t", err, testCase.wantErr)
			}
		})
	}
}
