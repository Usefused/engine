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

// TestUnifiedAppSelectedOperationBound permits event-only Manifest v2 documents while retaining the finite provider limit.
func TestUnifiedAppSelectedOperationBound(t *testing.T) {
	for _, test := range []struct {
		count   int
		allowed bool
	}{{0, true}, {maxUnifiedAppSelectedOperations, true}, {maxUnifiedAppSelectedOperations + 1, false}} {
		ops := make([]ManifestV2OperationPin, 0, test.count)
		services := []ManifestV2ServiceBinding{}
		opIDs := make([]string, 0, test.count)
		if test.count > 0 {
			services = append(services, ManifestV2ServiceBinding{
				LocalID:          "svc_selected",
				ServiceKey:       "selected",
				ServiceID:        uuid.New().String(),
				ServiceVersionID: uuid.New().String(),
				ContractDigest:   "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
			})
		}
		for index := 0; index < test.count; index++ {
			id := fmt.Sprintf("op_%d", index)
			opIDs = append(opIDs, id)
			ops = append(ops, ManifestV2OperationPin{
				ID:               id,
				ServiceLocalID:   "svc_selected",
				Service:          "selected",
				Operation:        id,
				StableKey:        fmt.Sprintf("rest:GET:/%d", index),
				ServiceID:        services[0].ServiceID,
				ServiceVersionID: services[0].ServiceVersionID,
				EndpointID:       uuid.New().String(),
				Protocol:         "rest",
				ContractDigest:   "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			})
		}
		manifest := UnifiedAppManifestV2{
			SchemaVersion: UnifiedAppManifestV2SchemaVersion,
			App:           ManifestV2AppMetadata{Name: "bound-test", Version: "1.0.0", SourceSetDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CompilerRevision: "v2"},
			Services:      services,
			Operations:    ops,
			Apps:          []ManifestV2AppDependency{},
			Entries: []ManifestV2EntryDefinition{{
				ID: "entry_main", Kind: "function", HandlerID: "entry_main",
				InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
				Idempotency: "on", DirectOperationIds: opIDs, TransitiveOperationIds: []string{},
				CalledAppExports: []string{}, ApprovedEntryCalls: []string{},
				SourceSpan: ManifestV2SourceSpan{File: "app.ts", Line: 1, Column: 1},
			}},
			Exports:   map[string]string{"main.run": "entry_main"},
			Triggers:  []ManifestV2TriggerBinding{},
			Lifecycle: []ManifestV2LifecycleBinding{},
			Delivery:  ManifestV2DeliveryConfig{Rest: true, PublicContractDigest: "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"},
		}
		raw, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ParseUnifiedAppManifestV2(raw)
		// Empty physical scope is valid for an event-only app; excessive scope still fails admission.
		if (err == nil) != test.allowed {
			t.Fatalf("selected operations=%d admitted=%v error=%v", test.count, err == nil, err)
		}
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
			manifest := UnifiedAppManifestV2{
				SchemaVersion: UnifiedAppManifestV2SchemaVersion,
				App:           ManifestV2AppMetadata{Name: "search-test", Version: "1.0.0", SourceSetDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CompilerRevision: "v2"},
				Services:      []ManifestV2ServiceBinding{},
				Operations:    []ManifestV2OperationPin{},
				Apps:          []ManifestV2AppDependency{},
				Entries: []ManifestV2EntryDefinition{{
					ID: "entry_main", Kind: "function", HandlerID: "entry_main",
					InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
					Searchable: testCase.searchable, Idempotency: "on",
					DirectOperationIds: []string{}, TransitiveOperationIds: []string{},
					CalledAppExports: []string{}, ApprovedEntryCalls: []string{},
					SourceSpan: ManifestV2SourceSpan{File: "app.ts", Line: 1, Column: 1},
				}},
				Exports:   map[string]string{"main.run": "entry_main"},
				Triggers:  []ManifestV2TriggerBinding{},
				Lifecycle: []ManifestV2LifecycleBinding{},
				Delivery:  ManifestV2DeliveryConfig{Rest: true, PublicContractDigest: "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"},
			}
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ParseUnifiedAppManifestV2(raw)
			// Each case must match its expected acceptance or rejection outcome against the manifest bounds.
			if (err != nil) != testCase.wantErr {
				t.Fatalf("ParseUnifiedAppManifestV2() error = %v, wantErr = %t", err, testCase.wantErr)
			}
		})
	}
}
