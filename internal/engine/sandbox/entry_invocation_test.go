package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
)

// TestInternalEntryInvocationIsolatesBindingsAndClones verifies Go-only entry
// invocations copy allowlists defensively and enforce exact pin equality.
func TestInternalEntryInvocationIsolatesBindingsAndClones(t *testing.T) {
	serviceID, versionID, endpointID := uuid.New(), uuid.New(), uuid.New()
	otherEndpointID := uuid.New()
	pins := map[string]ExactOperationBinding{
		"orders\x00getOrder": {
			ServiceID:        serviceID,
			ServiceVersionID: versionID,
			EndpointID:       endpointID,
			EndpointName:     "getOrder",
			StableKey:        "orders:getOrder",
		},
	}
	ctx := WithInternalEntryInvocation(context.Background(), InternalEntryInvocation{
		EntryID:              "entry_get",
		PublicPath:           "orders.get",
		CallerAttribution:    "token:1",
		AllowedOperationPins: pins,
	})
	// Mutate caller map after attaching to prove defensive copying prevents widening.
	pins["orders\x00deleteOrder"] = ExactOperationBinding{
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		EndpointID:       otherEndpointID,
		EndpointName:     "deleteOrder",
	}
	inv, ok := InternalEntryInvocationFromContext(ctx)
	if !ok || inv.EntryID != "entry_get" || inv.PublicPath != "orders.get" {
		t.Fatalf("unexpected invocation from context: ok=%v inv=%+v", ok, inv)
	}
	// Allowed pin succeeds even when candidate leaves optional StableKey unset.
	if !inv.AllowsBinding(ExactOperationBinding{ServiceID: serviceID, ServiceVersionID: versionID, EndpointID: endpointID, EndpointName: "getOrder"}) {
		t.Fatal("expected exact allowed binding to succeed")
	}
	// Post-attach mutation must not grant access to deleteOrder.
	if inv.AllowsBinding(ExactOperationBinding{ServiceID: serviceID, ServiceVersionID: versionID, EndpointID: otherEndpointID, EndpointName: "deleteOrder"}) {
		t.Fatal("mutated caller map unexpectedly widened invocation pins")
	}
	// Mismatched stable key must be rejected when both pin and candidate carry one.
	if inv.AllowsBinding(ExactOperationBinding{ServiceID: serviceID, ServiceVersionID: versionID, EndpointID: endpointID, EndpointName: "getOrder", StableKey: "orders:other"}) {
		t.Fatal("mismatched stable key must be rejected")
	}
}

// TestAuthorizePhysicalOperationEnforcesUnifiedAppEntryIsolation verifies Unified Apps
// require an Engine-issued entry invocation and exact pin match while SDKs remain untouched.
func TestAuthorizePhysicalOperationEnforcesUnifiedAppEntryIsolation(t *testing.T) {
	serviceID, versionID, allowedEp, privateEp := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	span := trace.SpanFromContext(context.Background())
	allowedMatch := &scopedEndpoint{
		service:  &fusedobject.ServiceMetadata{ID: serviceID, ServiceVersionID: versionID},
		endpoint: fusedobject.Endpoint{ID: allowedEp, Name: "getOrder"},
	}
	privateMatch := &scopedEndpoint{
		service:  &fusedobject.ServiceMetadata{ID: serviceID, ServiceVersionID: versionID},
		endpoint: fusedobject.Endpoint{ID: privateEp, Name: "deleteOrder"},
	}
	unifiedIdentity := auth.RuntimeIdentity{
		Kind:        store.AppKindUnifiedApp,
		TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"orders.get"}},
	}
	// Missing Go-only context must fail closed for Unified Apps.
	if err := authorizePhysicalOperation(context.Background(), unifiedIdentity, allowedMatch, span); !errors.Is(err, ErrPhysicalOperationNotAllowed) {
		t.Fatalf("missing invocation error = %v, want ErrPhysicalOperationNotAllowed", err)
	}
	ctx := WithInternalEntryInvocation(context.Background(), InternalEntryInvocation{
		EntryID:    "entry_get",
		PublicPath: "orders.get",
		AllowedOperationPins: map[string]ExactOperationBinding{
			"orders\x00getOrder": {ServiceID: serviceID, ServiceVersionID: versionID, EndpointID: allowedEp, EndpointName: "getOrder"},
		},
	})
	// Exact allowed pin under an authorized public export succeeds.
	if err := authorizePhysicalOperation(ctx, unifiedIdentity, allowedMatch, span); err != nil {
		t.Fatalf("allowed unified app pin rejected: %v", err)
	}
	// Private endpoint outside the entry's pins must be denied even with valid context.
	if err := authorizePhysicalOperation(ctx, unifiedIdentity, privateMatch, span); !errors.Is(err, ErrPhysicalOperationNotAllowed) {
		t.Fatalf("private unified app pin error = %v, want ErrPhysicalOperationNotAllowed", err)
	}
	// Token restricted to a different export must deny even a pinned operation.
	otherToken := auth.RuntimeIdentity{
		Kind:        store.AppKindUnifiedApp,
		TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"orders.other"}},
	}
	if err := authorizePhysicalOperation(ctx, otherToken, allowedMatch, span); !errors.Is(err, ErrPhysicalOperationNotAllowed) {
		t.Fatalf("restricted token error = %v, want ErrPhysicalOperationNotAllowed", err)
	}
	// Ordinary SDK execution remains untouched without an entry invocation context.
	sdkIdentity := auth.RuntimeIdentity{Kind: store.AppKindSDK, TokenPolicy: store.AppTokenPolicy{AllowAll: true}}
	if err := authorizePhysicalOperation(context.Background(), sdkIdentity, privateMatch, span); err != nil {
		t.Fatalf("SDK raw execution unexpectedly denied: %v", err)
	}
}

// TestLocalObjectCacheDisabledServiceEnforcedInMemory verifies MarkServiceDisabled evicts
// cached entries and blocks access in memory without requiring a database lifecycle lookup.
func TestLocalObjectCacheDisabledServiceEnforcedInMemory(t *testing.T) {
	serviceID, versionID, appID := uuid.New(), uuid.New(), uuid.New()
	cache := NewLocalObjectCache(&mockCacheDB{})
	key := serviceID.String() + ":" + versionID.String()
	cache.serviceMetadataCache[key] = &fusedobject.ServiceMetadata{ID: serviceID}
	cache.endpointMetadataCache[key+":getOrder"] = &fusedobject.Endpoint{Name: "getOrder"}
	cache.MarkServiceDisabled(serviceID)
	// Metadata and endpoints for the removed service must be evicted immediately.
	if len(cache.serviceMetadataCache) != 0 || len(cache.endpointMetadataCache) != 0 {
		t.Fatalf("expected evicted cache, got services=%d endpoints=%d", len(cache.serviceMetadataCache), len(cache.endpointMetadataCache))
	}
	if !cache.IsServiceDisabled(serviceID) {
		t.Fatal("expected service to be marked disabled")
	}
	if err := cache.checkServiceLifecycle(context.Background(), serviceID.String()); !errors.Is(err, store.ErrServiceDeleted) {
		t.Fatalf("checkServiceLifecycle error = %v, want ErrServiceDeleted", err)
	}
	// Cold cache planning must reject disabled services before querying snapshots.
	if _, err := cache.planSDKSelectionCache([]models.SDKSelection{{ServiceID: serviceID, ServiceVersionID: versionID}}); !errors.Is(err, store.ErrServiceDeleted) {
		t.Fatalf("planSDKSelectionCache error = %v, want ErrServiceDeleted", err)
	}
	// Re-enabling clears the disabled flag so future lookups can proceed.
	cache.ClearServiceDisabled(serviceID)
	if cache.IsServiceDisabled(serviceID) {
		t.Fatal("expected disabled flag cleared")
	}
	// Uncached appID lookup must return an error without panicking.
	if _, _, err := cache.GetAppRuntime(context.Background(), appID.String()); err == nil {
		t.Fatal("expected uncached appID lookup to return error")
	}
}

// TestLocalObjectCacheForcedEvictionReleasesAllConcurrentRefs verifies forced
// eviction due to a disabled service decrements sibling service refcounts by the
// full active scope refcount instead of leaking references.
func TestLocalObjectCacheForcedEvictionReleasesAllConcurrentRefs(t *testing.T) {
	ctx := context.Background()
	appID := uuid.New()
	disabledSvcID, disabledVerID := uuid.New(), uuid.New()
	siblingSvcID, siblingVerID := uuid.New(), uuid.New()
	disabledKey := disabledSvcID.String() + ":" + disabledVerID.String()
	siblingKey := siblingSvcID.String() + ":" + siblingVerID.String()

	scopeJSON, err := json.Marshal([]models.SDKSelection{
		{ServiceID: disabledSvcID, ServiceVersionID: disabledVerID, SchemaVersion: models.AppSelectionSchemaVersion, SelectAll: true},
		{ServiceID: siblingSvcID, ServiceVersionID: siblingVerID, SchemaVersion: models.AppSelectionSchemaVersion, SelectAll: true},
	})
	if err != nil {
		t.Fatalf("marshal scope selections: %v", err)
	}

	cache := NewLocalObjectCache(&mockCacheDB{
		scopeData:        scopeJSON,
		contractMetadata: &fusedobject.ServiceMetadata{},
	})

	// Acquire two concurrent ConnectSDK references for the same app scope.
	if err := cache.ConnectSDK(ctx, appID.String()); err != nil {
		t.Fatalf("first ConnectSDK failed: %v", err)
	}
	if err := cache.ConnectSDK(ctx, appID.String()); err != nil {
		t.Fatalf("second ConnectSDK failed: %v", err)
	}
	if got := cache.scopeRefCounts[appID.String()]; got != 2 {
		t.Fatalf("scopeRefCounts = %d, want 2", got)
	}
	if got := cache.objectRefCounts[siblingKey]; got != 2 {
		t.Fatalf("sibling objectRefCounts before eviction = %d, want 2", got)
	}

	// Disabling one pinned service leaves the app scope warm until next reuse triggers forced eviction.
	cache.MarkServiceDisabled(disabledSvcID)
	if err := cache.ConnectSDK(ctx, appID.String()); !errors.Is(err, store.ErrServiceDeleted) {
		t.Fatalf("third ConnectSDK error = %v, want ErrServiceDeleted", err)
	}

	// Both concurrent references must be released so neither refcounts nor sibling metadata leak.
	if _, exists := cache.scopes[appID.String()]; exists {
		t.Fatal("expected evicted app scope to be removed")
	}
	if got := cache.scopeRefCounts[appID.String()]; got != 0 {
		t.Fatalf("scopeRefCounts after eviction = %d, want 0", got)
	}
	if got := cache.objectRefCounts[disabledKey]; got != 0 {
		t.Fatalf("disabled objectRefCounts after eviction = %d, want 0", got)
	}
	if got := cache.objectRefCounts[siblingKey]; got != 0 {
		t.Fatalf("sibling objectRefCounts after eviction = %d, want 0", got)
	}
	if _, exists := cache.serviceMetadataCache[siblingKey]; exists {
		t.Fatal("expected sibling service metadata to be evicted once refcount reached 0")
	}
}
