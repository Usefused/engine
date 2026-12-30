package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
)

// stubFlatCatalogFixture is an in-memory fixture implementing the narrow interfaces consumed by FlatCatalogResolver.
type stubFlatCatalogFixture struct {
	services         []store.WorkspaceService
	versions         map[uuid.UUID][]store.WorkspaceServiceVersion
	metadata         map[uuid.UUID]*fusedobject.ServiceMetadata
	endpoints        map[uuid.UUID][]fusedobject.Endpoint
	contractWebhooks map[uuid.UUID][]fusedobject.Webhook
	bucketWebhooks   map[uuid.UUID][]store.BucketWebhook
	bucketHookErr    error
	apps             []CapabilityAppSnapshot
}

// ListWorkspaceServices returns all configured test workspace services.
func (f *stubFlatCatalogFixture) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	return append([]store.WorkspaceService(nil), f.services...), nil
}

// ListWorkspaceServiceVersionsForServices returns configured version rows grouped by service ID.
func (f *stubFlatCatalogFixture) ListWorkspaceServiceVersionsForServices(_ context.Context, ids []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error) {
	out := make(map[uuid.UUID][]store.WorkspaceServiceVersion, len(ids))
	for _, id := range ids {
		out[id] = append([]store.WorkspaceServiceVersion(nil), f.versions[id]...)
	}
	return out, nil
}

// UpsertServiceContractSnapshot is unused by read-only flat-catalog resolution tests.
func (f *stubFlatCatalogFixture) UpsertServiceContractSnapshot(_ context.Context, s store.ServiceContractSnapshot) (*store.ServiceContractSnapshot, error) {
	return &s, nil
}

// GetServiceContractMetadata returns service metadata keyed by serviceVersionID.
func (f *stubFlatCatalogFixture) GetServiceContractMetadata(_ context.Context, _, versionID uuid.UUID) (*fusedobject.ServiceMetadata, error) {
	meta, ok := f.metadata[versionID]
	// Missing snapshot mirrors PostgresStore's sentinel error.
	if !ok {
		return nil, store.ErrServiceContractSnapshotNotFound
	}
	return meta, nil
}

// GetServiceContractEndpointByName returns one exact endpoint by name for serviceVersionID.
func (f *stubFlatCatalogFixture) GetServiceContractEndpointByName(_ context.Context, _, versionID uuid.UUID, name string) (*fusedobject.Endpoint, error) {
	for i := range f.endpoints[versionID] {
		// Return a defensive copy when the exact operation name matches.
		if f.endpoints[versionID][i].Name == name {
			ep := f.endpoints[versionID][i]
			return &ep, nil
		}
	}
	return nil, store.ErrServiceContractEndpointNotFound
}

// ListServiceContractEndpointsByNames returns endpoints matching any requested name.
func (f *stubFlatCatalogFixture) ListServiceContractEndpointsByNames(_ context.Context, _, versionID uuid.UUID, names []string) ([]fusedobject.Endpoint, error) {
	want := make(map[string]struct{}, len(names))
	for _, n := range names {
		want[n] = struct{}{}
	}
	var out []fusedobject.Endpoint
	for _, ep := range f.endpoints[versionID] {
		// Retain only endpoints explicitly requested by name.
		if _, ok := want[ep.Name]; ok {
			out = append(out, ep)
		}
	}
	return out, nil
}

// ListServiceContractEndpointsForSelections is unused by FlatCatalogResolver tests.
func (f *stubFlatCatalogFixture) ListServiceContractEndpointsForSelections(_ context.Context, _ []store.ServiceContractEndpointSelection, _ []string) ([]store.ServiceContractEndpointMatch, error) {
	return nil, nil
}

// ListServiceContractEndpointsByIDs is unused by FlatCatalogResolver tests.
func (f *stubFlatCatalogFixture) ListServiceContractEndpointsByIDs(_ context.Context, _, _ uuid.UUID, _ []uuid.UUID) ([]fusedobject.Endpoint, error) {
	return nil, nil
}

// ListServiceContractOperations returns all operations registered on serviceVersionID.
func (f *stubFlatCatalogFixture) ListServiceContractOperations(_ context.Context, _, versionID uuid.UUID) ([]fusedobject.Endpoint, error) {
	eps, ok := f.endpoints[versionID]
	// Missing snapshot mirrors PostgresStore's sentinel error.
	if !ok {
		return nil, store.ErrServiceContractSnapshotNotFound
	}
	return append([]fusedobject.Endpoint(nil), eps...), nil
}

// ListServiceContractWebhooksForSelections returns contract webhooks for each requested selection.
func (f *stubFlatCatalogFixture) ListServiceContractWebhooksForSelections(_ context.Context, selections []store.ServiceContractWebhookSelection) ([]store.ServiceContractWebhookMatch, error) {
	var out []store.ServiceContractWebhookMatch
	for _, sel := range selections {
		for _, wh := range f.contractWebhooks[sel.ServiceVersionID] {
			out = append(out, store.ServiceContractWebhookMatch{
				SelectionIndex: sel.SelectionIndex,
				Webhook:        wh,
			})
		}
	}
	return out, nil
}

// UpsertBucketWebhook satisfies store.BucketWebhookRepository for read-only flat-catalog tests.
func (f *stubFlatCatalogFixture) UpsertBucketWebhook(_ context.Context, webhook store.BucketWebhook) (*store.BucketWebhook, error) {
	return &webhook, nil
}

// GetBucketWebhook satisfies store.BucketWebhookRepository for read-only flat-catalog tests.
func (f *stubFlatCatalogFixture) GetBucketWebhook(_ context.Context, _, _ uuid.UUID) (*store.BucketWebhook, error) {
	return nil, store.ErrBucketWebhookNotFound
}

// GetBucketWebhookBySlug satisfies store.BucketWebhookRepository for read-only flat-catalog tests.
func (f *stubFlatCatalogFixture) GetBucketWebhookBySlug(_ context.Context, _ string) (*store.BucketWebhook, error) {
	return nil, store.ErrBucketWebhookNotFound
}

// GetBucketWebhookByKey satisfies store.BucketWebhookRepository for read-only flat-catalog tests.
func (f *stubFlatCatalogFixture) GetBucketWebhookByKey(_ context.Context, _, _ uuid.UUID, _ string) (*store.BucketWebhook, error) {
	return nil, store.ErrBucketWebhookNotFound
}

// ListBucketWebhooks returns registered bucket webhooks for one bucket ID or an injected test error.
func (f *stubFlatCatalogFixture) ListBucketWebhooks(_ context.Context, bucketID uuid.UUID) ([]store.BucketWebhook, error) {
	// Return injected webhook repository errors to test fail-closed event catalog projection.
	if f.bucketHookErr != nil {
		return nil, f.bucketHookErr
	}
	return append([]store.BucketWebhook(nil), f.bucketWebhooks[bucketID]...), nil
}

// DeleteBucketWebhook satisfies store.BucketWebhookRepository for read-only flat-catalog tests.
func (f *stubFlatCatalogFixture) DeleteBucketWebhook(_ context.Context, _, _ uuid.UUID, _ string) error {
	return store.ErrBucketWebhookNotFound
}

// ListCapabilityApps returns deployed capability App snapshots for tests.
func (f *stubFlatCatalogFixture) ListCapabilityApps(_ context.Context) ([]CapabilityAppSnapshot, error) {
	return append([]CapabilityAppSnapshot(nil), f.apps...), nil
}

// buildTestIdentity constructs a validated auth.ExecutionTokenIdentity with active lookup maps for unit tests.
func buildTestIdentity(t *testing.T, tok store.ExecutionToken, bindings ...store.ExecutionTokenBinding) auth.ExecutionTokenIdentity {
	t.Helper()
	// Populate deterministic non-nil IDs when fixtures omit explicit token UUIDs.
	if tok.ID == uuid.Nil {
		tok.ID = uuid.New()
	}
	// Populate a unique durable principal ID when fixtures do not test shared ownership.
	if tok.PrincipalID == uuid.Nil {
		tok.PrincipalID = uuid.New()
	}
	// Default test tokens to dynamic binding mode unless fixed mode is under test.
	if tok.BindingMode == "" {
		tok.BindingMode = store.ExecutionTokenBindingDynamic
	}
	// Default test tokens to both runtime and MCP transports unless transport restrictions are under test.
	if len(tok.AllowedTransports) == 0 {
		tok.AllowedTransports = []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP}
	}
	authorizer := &staticExecutionTokenAuthorizer{
		authz: &store.AuthorizedExecutionToken{
			Token:    tok,
			Bindings: bindings,
		},
	}
	validator := auth.NewExecutionTokenValidator(authorizer)
	identity, err := validator.ValidateExecutionToken(context.Background(), "fused-tok-test-"+tok.ID.String())
	// Abort test immediately if synthetic identity creation fails.
	if err != nil {
		t.Fatalf("buildTestIdentity failed: %v", err)
	}
	return identity
}

// staticExecutionTokenAuthorizer returns a fixed AuthorizedExecutionToken for deterministic identity construction.
type staticExecutionTokenAuthorizer struct {
	authz *store.AuthorizedExecutionToken
}

// AuthorizeToken returns the preconfigured authorized token projection.
func (a *staticExecutionTokenAuthorizer) AuthorizeToken(_ context.Context, _ string) (*store.AuthorizedExecutionToken, error) {
	return a.authz, nil
}

// TestFlatCatalogResolverServiceVersionPins verifies unpinned latest, major pins, exact pins, deprecated exclusion, and fail-closed misses.
func TestFlatCatalogResolverServiceVersionPins(t *testing.T) {
	svcID := uuid.New()
	v100 := uuid.New()
	v123 := uuid.New()
	v190Dep := uuid.New()
	v200 := uuid.New()

	fixture := &stubFlatCatalogFixture{
		services: []store.WorkspaceService{{
			ServiceID:   svcID,
			ServiceSlug: "@acme/acme-billing",
			ServiceName: "Acme Billing",
		}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {
				{ID: uuid.New(), ServiceID: svcID, Version: "1.0.0", ServiceVersionID: v100, Status: "active", EnabledAt: time.Now().Add(-4 * time.Hour)},
				{ID: uuid.New(), ServiceID: svcID, Version: "1.2.3", ServiceVersionID: v123, Status: "active", EnabledAt: time.Now().Add(-3 * time.Hour)},
				{ID: uuid.New(), ServiceID: svcID, Version: "1.9.0", ServiceVersionID: v190Dep, Status: "deprecated", EnabledAt: time.Now().Add(-2 * time.Hour)},
				{ID: uuid.New(), ServiceID: svcID, Version: "2.0.0", ServiceVersionID: v200, Status: "active", EnabledAt: time.Now().Add(-1 * time.Hour)},
			},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			v100: {ID: svcID, ServiceVersionID: v100, Name: "Acme Billing", BaseURL: "https://api.acme.test/v100"},
			v123: {ID: svcID, ServiceVersionID: v123, Name: "Acme Billing", BaseURL: "https://api.acme.test/v123"},
			v200: {ID: svcID, ServiceVersionID: v200, Name: "Acme Billing", BaseURL: "https://api.acme.test/v200"},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			v100: {{ID: uuid.New(), Name: "getInvoice", Method: "GET", Path: "/v1/invoices/{invoiceId}", SecurityRequirements: authrouting.Requirements{{}}}},
			v123: {{ID: uuid.New(), Name: "getInvoice", Method: "GET", Path: "/v1.2/invoices/{invoiceId}", SecurityRequirements: authrouting.Requirements{{}}}},
			v200: {{ID: uuid.New(), Name: "getInvoice", Method: "GET", Path: "/v2/invoices/{invoiceId}", SecurityRequirements: authrouting.Requirements{{}}}},
		},
	}

	resolver := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	ctx := context.Background()

	// 1. Unpinned selects highest enabled semver (2.0.0) and preserves raw normalized "@acme/acme-billing" ServiceSlug.
	unpinnedID := buildTestIdentity(t, store.ExecutionToken{AllowedOperations: []string{"acme-billing:getInvoice"}})
	resolved, err := resolver.ResolveOperation(ctx, unpinnedID, "acme-billing:getInvoice")
	// Verify highest semver selection and raw provider-qualified ServiceSlug preservation (Finding #5).
	if err != nil || resolved.Version != "2.0.0" || resolved.ServiceVersionID != v200 || resolved.Target != "acme-billing" || resolved.ServiceSlug != "@acme/acme-billing" {
		t.Fatalf("unpinned resolve = (%+v, %v), want v2.0.0 target=acme-billing serviceSlug=@acme/acme-billing", resolved, err)
	}

	// 2. Major pin "1" selects highest enabled 1.x.y (1.2.3), ignoring deprecated 1.9.0 and 2.0.0.
	majorPinID := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"acme-billing:getInvoice"},
		VersionPins:       map[string]string{"acme-billing": "1"},
	})
	resolved, err = resolver.ResolveOperation(ctx, majorPinID, "acme-billing:getInvoice")
	if err != nil || resolved.Version != "1.2.3" || resolved.ServiceVersionID != v123 {
		t.Fatalf("major pin resolve = (%+v, %v), want 1.2.3", resolved, err)
	}

	// 3. Exact pin "1.0.0" selects exact 1.0.0.
	exactPinID := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"acme-billing:getInvoice"},
		VersionPins:       map[string]string{"acme-billing": "1.0.0"},
	})
	resolved, err = resolver.ResolveOperation(ctx, exactPinID, "acme-billing:getInvoice")
	if err != nil || resolved.Version != "1.0.0" || resolved.ServiceVersionID != v100 {
		t.Fatalf("exact pin resolve = (%+v, %v), want 1.0.0", resolved, err)
	}

	// 4. Missing pin "3" fails closed with ErrFlatCatalogVersionNotFound.
	missingPinID := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"acme-billing:getInvoice"},
		VersionPins:       map[string]string{"acme-billing": "3"},
	})
	if _, err := resolver.ResolveOperation(ctx, missingPinID, "acme-billing:getInvoice"); !errors.Is(err, ErrFlatCatalogVersionNotFound) {
		t.Fatalf("missing pin err = %v, want ErrFlatCatalogVersionNotFound", err)
	}

	// 5. Wildcard operations are rejected as concrete invocation identifiers.
	if _, err := resolver.ResolveOperation(ctx, unpinnedID, "acme-billing:*"); !errors.Is(err, ErrFlatCatalogOperationInvalid) {
		t.Fatalf("wildcard resolve err = %v, want ErrFlatCatalogOperationInvalid", err)
	}
}

// TestFlatCatalogResolverAppCapabilitiesAndPrivateIsolation ensures ONLY public manifest entries are exposed
// and internal/private operations can never be discovered or resolved directly.
func TestFlatCatalogResolverAppCapabilitiesAndPrivateIsolation(t *testing.T) {
	svcID := uuid.New()
	svcVerID := uuid.New()
	appFamID := uuid.New()
	appV1 := uuid.New()
	appV11 := uuid.New()

	manifestV11 := json.RawMessage(`{
		"schemaVersion": 1,
		"entries": [
			{
				"name": "refundInvoice",
				"description": "Verify an invoice exists and issue a refund.",
				"idempotency": "required",
				"inputSchema": {
					"type": "object",
					"properties": { "invoiceId": { "type": "string" }, "reason": { "type": "string" } },
					"required": ["invoiceId", "reason"]
				},
				"outputSchema": {
					"type": "object",
					"properties": { "refundId": { "type": "string" }, "status": { "type": "string" } }
				},
				"operations": ["acme-billing:getInvoice", "acme-billing:createRefund"]
			},
			{
				"name": "internalAudit",
				"description": "Private helper must never appear publicly",
				"private": true,
				"inputSchema": { "type": "object" }
			},
			{
				"name": "hiddenCompensate",
				"visibility": "internal",
				"inputSchema": { "type": "object" }
			}
		],
		"selectedOperations": [
			{ "service": "acme-billing", "operation": "createRefund" }
		]
	}`)

	fixture := &stubFlatCatalogFixture{
		services: []store.WorkspaceService{{
			ServiceID:   svcID,
			ServiceSlug: "acme-billing",
		}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {{ID: uuid.New(), ServiceID: svcID, Version: "1.0.0", ServiceVersionID: svcVerID, Status: "active"}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			svcVerID: {ID: svcID, ServiceVersionID: svcVerID, Name: "Acme Billing", BaseURL: "https://api.acme.test"},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			svcVerID: {
				{
					ID:          uuid.New(),
					Name:        "getInvoice",
					Description: "Fetch invoice details.",
					Method:      "GET",
					Path:        "/invoices/{invoiceId}",
					Parameters: fusedobject.Parameters{{
						Name: "invoiceId", In: "path", Required: true, Type: "string", Description: "Invoice ID",
					}},
					Responses: fusedobject.Responses{
						"200": {
							Representations: []fusedobject.ResponseRepresentation{{
								MediaType: "application/json",
								Schema: &fusedobject.SchemaContract{
									Raw: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`),
								},
							}},
						},
					},
					SecurityRequirements: authrouting.Requirements{{}},
				},
				{
					ID:                   uuid.New(),
					Name:                 "createRefund",
					Description:          "Private write operation not granted to token.",
					Method:               "POST",
					Path:                 "/refunds",
					SecurityRequirements: authrouting.Requirements{{}},
				},
			},
		},
		contractWebhooks: map[uuid.UUID][]fusedobject.Webhook{
			svcVerID: {
				{ID: uuid.New(), Name: "invoice.paid", Description: "Invoice settled"},
				{ID: uuid.New(), Name: "refund.created", Description: "Refund issued"},
			},
		},
		apps: []CapabilityAppSnapshot{{
			AppFamilyID: appFamID,
			Slug:        "billing-ops",
			Versions: []CapabilityAppVersionSnapshot{
				{AppID: appV1, Version: "1.0.0", Status: store.AppStatusActive, Bundle: &store.UnifiedAppBundle{AppID: appV1, Manifest: manifestV11}},
				{AppID: appV11, Version: "1.1.0", Status: store.AppStatusActive, Bundle: &store.UnifiedAppBundle{AppID: appV11, Manifest: manifestV11}},
			},
		}},
	}
	bucketA := uuid.New()
	bucketB := uuid.New()
	// Seed isolated named webhooks across two buckets to prove catalog projection respects WebhookBuckets -> DefaultBucketID.
	fixture.bucketWebhooks = map[uuid.UUID][]store.BucketWebhook{
		bucketA: {
			{ID: uuid.New(), BucketID: bucketA, ServiceID: svcID, ServiceVersionID: svcVerID, Name: "default"},
			{ID: uuid.New(), BucketID: bucketA, ServiceID: svcID, ServiceVersionID: svcVerID, Name: "eu-prod"},
		},
		bucketB: {
			{ID: uuid.New(), BucketID: bucketB, ServiceID: svcID, ServiceVersionID: svcVerID, Name: "us-only"},
		},
	}

	resolver := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	identity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketA,
		AllowedOperations: []string{"billing-ops:refundInvoice", "acme-billing:getInvoice"},
		VersionPins:       map[string]string{"billing-ops": "1"},
		AllowedEvents:     []string{"acme-billing:invoice.paid", "acme-billing/eu-prod:invoice.paid", "acme-billing/us-only:invoice.paid"},
		AllowedTransports: []string{"runtime", "mcp"},
	})

	// 1. ProjectCatalog returns deterministically sorted operations and events strictly filtered to token grants.
	catalog, err := resolver.ProjectCatalog(context.Background(), identity)
	if err != nil {
		t.Fatalf("ProjectCatalog() error = %v", err)
	}
	if len(catalog.Operations) != 2 {
		t.Fatalf("catalog operations count = %d, want 2 (%+v)", len(catalog.Operations), catalog.Operations)
	}
	if catalog.Operations[0].Operation != "acme-billing:getInvoice" || catalog.Operations[0].Kind != "service" {
		t.Fatalf("operations[0] = %+v, want acme-billing:getInvoice service", catalog.Operations[0])
	}
	if catalog.Operations[1].Operation != "billing-ops:refundInvoice" || catalog.Operations[1].Kind != "app" || catalog.Operations[1].Version != "1.1.0" || catalog.Operations[1].Idempotency != "required" {
		t.Fatalf("operations[1] = %+v, want billing-ops:refundInvoice app v1.1.0 required", catalog.Operations[1])
	}
	// Verify wire JSON does not contain private internal operations or private manifest entries anywhere.
	wireBytes, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	for _, forbidden := range []string{"createRefund", "internalAudit", "hiddenCompensate", "refund.created"} {
		if containsSubstr(string(wireBytes), forbidden) {
			t.Fatalf("catalog wire JSON leaked private/ungranted symbol %q: %s", forbidden, string(wireBytes))
		}
	}

	// Verify events are sorted, strictly match token grants, and never leak sibling bucketB's "us-only" webhook.
	if len(catalog.Events) != 2 || catalog.Events[0].Event != "acme-billing/eu-prod:invoice.paid" || catalog.Events[1].Event != "acme-billing:invoice.paid" {
		t.Fatalf("catalog events = %+v", catalog.Events)
	}

	// Verify explicit WebhookBuckets override redirects event discovery to bucketB ("us-only") and excludes bucketA ("eu-prod").
	overrideIdentity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID: &bucketA,
		WebhookBuckets:  map[string]uuid.UUID{"acme-billing": bucketB},
		AllowedEvents:   []string{"acme-billing/eu-prod:invoice.paid", "acme-billing/us-only:invoice.paid"},
	})
	overrideCatalog, err := resolver.ProjectCatalog(context.Background(), overrideIdentity)
	if err != nil {
		t.Fatalf("ProjectCatalog(override) error = %v", err)
	}
	if len(overrideCatalog.Events) != 1 || overrideCatalog.Events[0].Event != "acme-billing/us-only:invoice.paid" {
		t.Fatalf("override catalog events = %+v, want only us-only from bucketB", overrideCatalog.Events)
	}

	// 2. Direct resolution of private app entries fails closed even if a wildcard token tried to access them.
	wildcardAppID := buildTestIdentity(t, store.ExecutionToken{AllowedOperations: []string{"billing-ops:*"}})
	if _, err := resolver.ResolveOperation(context.Background(), wildcardAppID, "billing-ops:internalAudit"); !errors.Is(err, ErrFlatCatalogOperationNotFound) {
		t.Fatalf("private entry resolve err = %v, want ErrFlatCatalogOperationNotFound", err)
	}
	if _, err := resolver.ResolveOperation(context.Background(), wildcardAppID, "billing-ops:hiddenCompensate"); !errors.Is(err, ErrFlatCatalogOperationNotFound) {
		t.Fatalf("internal visibility entry resolve err = %v, want ErrFlatCatalogOperationNotFound", err)
	}
}

// TestFlatCatalogResolverRejectsServiceAppTargetCollision ensures overlapping service and app slugs fail closed.
func TestFlatCatalogResolverRejectsServiceAppTargetCollision(t *testing.T) {
	svcID := uuid.New()
	svcVerID := uuid.New()
	appID := uuid.New()
	fixture := &stubFlatCatalogFixture{
		services: []store.WorkspaceService{{ServiceID: svcID, ServiceSlug: "shared-slug"}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {{ID: uuid.New(), ServiceID: svcID, Version: "1.0.0", ServiceVersionID: svcVerID, Status: "active"}},
		},
		apps: []CapabilityAppSnapshot{{
			AppFamilyID: uuid.New(),
			Slug:        "shared-slug",
			Versions:    []CapabilityAppVersionSnapshot{{AppID: appID, Version: "1.0.0", Status: store.AppStatusActive}},
		}},
	}
	resolver := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	identity := buildTestIdentity(t, store.ExecutionToken{AllowedOperations: []string{"shared-slug:run"}})
	// Confirm overlapping service and app target slugs fail closed.
	if _, err := resolver.ResolveOperation(context.Background(), identity, "shared-slug:run"); !errors.Is(err, ErrFlatCatalogTargetAmbiguous) {
		t.Fatalf("collision err = %v, want ErrFlatCatalogTargetAmbiguous", err)
	}
}

// stubTargetFilterFamilyStore tracks which capability app families had ListApps/GetUnifiedAppBundle queried.
type stubTargetFilterFamilyStore struct {
	store.Store
	store.UnifiedAppBundleStore
	families       []store.AppFamily
	appsByFamily   map[uuid.UUID][]store.App
	bundlesByApp   map[uuid.UUID]*store.UnifiedAppBundle
	listAppsCalled map[uuid.UUID]int
	bundleCalled   map[uuid.UUID]int
}

// ListWorkspaceServices returns zero services so target lookup focuses exclusively on capability app families.
func (s *stubTargetFilterFamilyStore) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	return nil, nil
}

// ListAppFamilies returns all configured test app families.
func (s *stubTargetFilterFamilyStore) ListAppFamilies(_ context.Context, _ uuid.UUID, _ string, _, _ int) ([]store.AppFamily, int, error) {
	return append([]store.AppFamily(nil), s.families...), len(s.families), nil
}

// ListApps records family lookups to prove unrelated families are skipped before querying versions.
func (s *stubTargetFilterFamilyStore) ListApps(_ context.Context, familyID uuid.UUID) ([]store.App, error) {
	s.listAppsCalled[familyID]++
	return append([]store.App(nil), s.appsByFamily[familyID]...), nil
}

// GetUnifiedAppBundle records bundle lookups to prove unrelated families never trigger bundle loads.
func (s *stubTargetFilterFamilyStore) GetUnifiedAppBundle(_ context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	s.bundleCalled[appID]++
	bundle, ok := s.bundlesByApp[appID]
	// Return standard not-found sentinel when a test app has no attached bundle.
	if !ok {
		return nil, store.ErrUnifiedAppBundleNotFound
	}
	return bundle, nil
}

// TestFlatCatalogResolverZeroFallbackDefenseInDepthAndFiltering covers Findings #9 and #12:
//   - Legacy single-entry manifests omitting `entries` fail closed (zero "execute" fallback).
//   - ResolveOperation enforces identity.AllowsOperation directly as defense-in-depth.
//   - Webhook registration lookup errors propagate fail-closed instead of defaulting to ["default"].
//   - Capability app resolution skips unrelated families before calling ListApps/GetUnifiedAppBundle.
func TestFlatCatalogResolverZeroFallbackDefenseInDepthAndFiltering(t *testing.T) {
	svcID := uuid.New()
	svcVerID := uuid.New()
	legacyAppID := uuid.New()

	// 1. Legacy single-entry manifest without `entries` MUST fail closed (no synthesized "execute" entry).
	legacyManifest := json.RawMessage(`{
		"schemaVersion": 1,
		"description": "Legacy single-entry app must not be accepted in clean-slate v1",
		"inputSchema": { "type": "object", "properties": { "id": { "type": "string" } } },
		"outputSchema": { "type": "object" }
	}`)
	fixture := &stubFlatCatalogFixture{
		services: []store.WorkspaceService{{ServiceID: svcID, ServiceSlug: "acme-billing"}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {{ID: uuid.New(), ServiceID: svcID, Version: "1.0.0", ServiceVersionID: svcVerID, Status: "active"}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			svcVerID: {ID: svcID, ServiceVersionID: svcVerID, Name: "Acme Billing", BaseURL: "https://api.acme.test"},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			svcVerID: {{ID: uuid.New(), Name: "getInvoice", Method: "GET", Path: "/invoices/1", SecurityRequirements: authrouting.Requirements{{}}}},
		},
		contractWebhooks: map[uuid.UUID][]fusedobject.Webhook{
			svcVerID: {{ID: uuid.New(), Name: "invoice.paid"}},
		},
		apps: []CapabilityAppSnapshot{{
			AppFamilyID: uuid.New(),
			Slug:        "legacy-ops",
			Versions: []CapabilityAppVersionSnapshot{{
				AppID:   legacyAppID,
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle:  &store.UnifiedAppBundle{AppID: legacyAppID, Manifest: legacyManifest},
			}},
		}},
	}

	resolver := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	legacyIdentity := buildTestIdentity(t, store.ExecutionToken{AllowedOperations: []string{"legacy-ops:*"}})
	// Direct resolution of synthesized "execute" entry must fail closed.
	if _, err := resolver.ResolveOperation(context.Background(), legacyIdentity, "legacy-ops:execute"); !errors.Is(err, ErrFlatCatalogOperationNotFound) {
		t.Fatalf("legacy single-entry resolve err = %v, want ErrFlatCatalogOperationNotFound", err)
	}
	legacyCatalog, err := resolver.ProjectCatalog(context.Background(), legacyIdentity)
	// Legacy manifests without entries must project zero operations.
	if err != nil || len(legacyCatalog.Operations) != 0 {
		t.Fatalf("legacy catalog = (%+v, %v), want 0 operations", legacyCatalog.Operations, err)
	}

	// 2. Direct ResolveOperation enforces identity.AllowsOperation even without TokenRuntimeExecutor wrapper.
	restrictedIdentity := buildTestIdentity(t, store.ExecutionToken{AllowedOperations: []string{"other-service:ping"}})
	// Confirm ungranted service operations fail closed inside FlatCatalogResolver itself.
	if _, err := resolver.ResolveOperation(context.Background(), restrictedIdentity, "acme-billing:getInvoice"); !errors.Is(err, ErrTokenOperationForbidden) {
		t.Fatalf("direct ungranted ResolveOperation err = %v, want ErrTokenOperationForbidden", err)
	}

	// 3. ListBucketWebhooks storage errors propagate fail-closed from ProjectCatalog instead of defaulting to ["default"].
	bucketID := uuid.New()
	fixture.bucketHookErr = errors.New("db connection refused")
	eventIdentity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID: &bucketID,
		AllowedEvents:   []string{"acme-billing:invoice.paid"},
	})
	// Confirm webhook repository outages fail catalog projection cleanly.
	if _, err := resolver.ProjectCatalog(context.Background(), eventIdentity); err == nil {
		t.Fatal("ProjectCatalog swallowed ListBucketWebhooks error, want fail-closed error")
	}

	// 4. Capability family lookup filters by target slug before calling ListApps or GetUnifiedAppBundle.
	accountID := uuid.New()
	wantedFamID := uuid.New()
	unrelatedFamID := uuid.New()
	wantedAppID := uuid.New()
	unrelatedAppID := uuid.New()
	validManifest := json.RawMessage(`{
		"schemaVersion": 1,
		"entries": {
			"refundInvoice": {
				"description": "Issue refund",
				"idempotency": "on",
				"inputSchema": { "type": "object" },
				"outputSchema": { "type": "object" },
				"operations": []
			}
		}
	}`)
	famStore := &stubTargetFilterFamilyStore{
		families: []store.AppFamily{
			{AppFamilyID: wantedFamID, CanonicalName: "billing-ops"},
			{AppFamilyID: unrelatedFamID, CanonicalName: "unrelated-ops"},
		},
		appsByFamily: map[uuid.UUID][]store.App{
			wantedFamID:    {{AppID: wantedAppID, Version: "1.0.0", Status: store.AppStatusActive}},
			unrelatedFamID: {{AppID: unrelatedAppID, Version: "1.0.0", Status: store.AppStatusActive}},
		},
		bundlesByApp: map[uuid.UUID]*store.UnifiedAppBundle{
			wantedAppID:    {AppID: wantedAppID, Manifest: validManifest},
			unrelatedAppID: {AppID: unrelatedAppID, Manifest: validManifest},
		},
		listAppsCalled: map[uuid.UUID]int{},
		bundleCalled:   map[uuid.UUID]int{},
	}
	dbResolver := NewFlatCatalogResolver(famStore, accountID)
	appIdentity := buildTestIdentity(t, store.ExecutionToken{AllowedOperations: []string{"billing-ops:refundInvoice"}})
	resolved, err := dbResolver.ResolveOperation(context.Background(), appIdentity, "billing-ops:refundInvoice")
	// Verify matching capability app resolved cleanly.
	if err != nil || resolved.Operation != "billing-ops:refundInvoice" {
		t.Fatalf("filtered family resolve = (%+v, %v), want billing-ops:refundInvoice", resolved, err)
	}
	// Verify unrelated capability family was skipped before ListApps and GetUnifiedAppBundle.
	if famStore.listAppsCalled[unrelatedFamID] != 0 || famStore.bundleCalled[unrelatedAppID] != 0 {
		t.Fatalf("unrelated family queried: listApps=%d bundle=%d, want 0/0", famStore.listAppsCalled[unrelatedFamID], famStore.bundleCalled[unrelatedAppID])
	}
}

// containsSubstr checks substring presence for concise security leak assertions.
func containsSubstr(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && (haystack == needle || indexSubstr(haystack, needle) >= 0)
}

// indexSubstr performs a simple byte search without extra imports.
func indexSubstr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// TestFlatCatalogResolverScopedProviderTargets verifies `@<provider>/<slug>` targets across ParseFlatOperation,
// ResolveOperation (scoped and unambiguous bare), ambiguous bare rejection, ProjectCatalog (operations + named webhook events),
// and parseCapabilityCatalogOperation inline version pin splitting.
func TestFlatCatalogResolverScopedProviderTargets(t *testing.T) {
	// 1. ParseFlatOperation parses scoped `@local/stripe:GetWebhookEndpoints` cleanly and fails closed on invalid targets.
	target, activity, canonical, err := ParseFlatOperation("@Local/Stripe:GetWebhookEndpoints")
	// Scoped targets must normalize lowercase while preserving exact operation name casing.
	if err != nil || target != "@local/stripe" || activity != "GetWebhookEndpoints" || canonical != "@local/stripe:GetWebhookEndpoints" {
		t.Fatalf("ParseFlatOperation(scoped) = (%q, %q, %q, %v)", target, activity, canonical, err)
	}
	for _, validSlashOp := range []string{"@fused-2/github:repos/get", "@fused-2/github:2fa/verify"} {
		// Valid slash-separated and digit-leading operationIds must parse cleanly.
		if _, _, _, err := ParseFlatOperation(validSlashOp); err != nil {
			t.Fatalf("ParseFlatOperation(%q) failed: %v", validSlashOp, err)
		}
	}
	for _, badOp := range []string{
		"@local/stripe@1.0.0:GetWebhookEndpoints",
		"@local/stripe@:GetWebhookEndpoints",
		"@local/stripe:*",
		"@local/a..b:GetWebhookEndpoints",
		"@local/stripe--2:GetWebhookEndpoints",
		"@local:GetWebhookEndpoints",
		"@a/b/c:GetWebhookEndpoints",
		"@@local/stripe:GetWebhookEndpoints",
		"@fused-2/github:../escape",
		"@fused-2/github:repos/../escape",
		"@fused-2/github:repos/..",
		"@fused-2/github:repos/./get",
		"@fused-2/github:repos/.",
		"@fused-2/github:repos//get",
		"@fused-2/github:/leading",
		"@fused-2/github:trailing/",
		"@fused-2/github:_leading",
	} {
		// Inline version pins, traversal, double hyphens, wildcards, and extra slashes must fail closed.
		if _, _, _, err := ParseFlatOperation(badOp); !errors.Is(err, ErrFlatCatalogOperationInvalid) {
			t.Fatalf("ParseFlatOperation(%q) err = %v, want ErrFlatCatalogOperationInvalid", badOp, err)
		}
	}

	// 2. Seed one unambiguous scoped service (`@local/stripe`) plus two ambiguous scoped services (`@acme/billing`, `@partner/billing`).
	stripeID, stripeV1, stripeV2 := uuid.New(), uuid.New(), uuid.New()
	acmeID, acmeV1 := uuid.New(), uuid.New()
	partnerID, partnerV1 := uuid.New(), uuid.New()
	bucketA, bucketB := uuid.New(), uuid.New()

	fixture := &stubFlatCatalogFixture{
		services: []store.WorkspaceService{
			{ServiceID: stripeID, ServiceSlug: "@local/stripe", ServiceName: "Stripe"},
			{ServiceID: acmeID, ServiceSlug: "@acme/billing", ServiceName: "Acme Billing"},
			{ServiceID: partnerID, ServiceSlug: "@partner/billing", ServiceName: "Partner Billing"},
		},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			stripeID: {
				{ID: uuid.New(), ServiceID: stripeID, Version: "1.0.0", ServiceVersionID: stripeV1, Status: "active"},
				{ID: uuid.New(), ServiceID: stripeID, Version: "2.0.0", ServiceVersionID: stripeV2, Status: "active"},
			},
			acmeID:    {{ID: uuid.New(), ServiceID: acmeID, Version: "1.0.0", ServiceVersionID: acmeV1, Status: "active"}},
			partnerID: {{ID: uuid.New(), ServiceID: partnerID, Version: "1.0.0", ServiceVersionID: partnerV1, Status: "active"}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			stripeV1:  {ID: stripeID, ServiceVersionID: stripeV1, Name: "Stripe", BaseURL: "https://api.stripe.test/v1"},
			stripeV2:  {ID: stripeID, ServiceVersionID: stripeV2, Name: "Stripe", BaseURL: "https://api.stripe.test/v2"},
			acmeV1:    {ID: acmeID, ServiceVersionID: acmeV1, Name: "Acme Billing", BaseURL: "https://api.acme.test"},
			partnerV1: {ID: partnerID, ServiceVersionID: partnerV1, Name: "Partner Billing", BaseURL: "https://api.partner.test"},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			stripeV1:  {{ID: uuid.New(), Name: "GetWebhookEndpoints", Method: "GET", Path: "/v1/webhook_endpoints", SecurityRequirements: authrouting.Requirements{{}}}},
			stripeV2:  {{ID: uuid.New(), Name: "GetWebhookEndpoints", Method: "GET", Path: "/v2/webhook_endpoints", SecurityRequirements: authrouting.Requirements{{}}}},
			acmeV1:    {{ID: uuid.New(), Name: "getInvoice", Method: "GET", Path: "/acme/invoices", SecurityRequirements: authrouting.Requirements{{}}}},
			partnerV1: {{ID: uuid.New(), Name: "getInvoice", Method: "GET", Path: "/partner/invoices", SecurityRequirements: authrouting.Requirements{{}}}},
		},
		contractWebhooks: map[uuid.UUID][]fusedobject.Webhook{
			stripeV1: {{ID: uuid.New(), Name: "invoice.paid", Description: "Invoice paid"}},
			stripeV2: {{ID: uuid.New(), Name: "invoice.paid", Description: "Invoice paid"}},
		},
		bucketWebhooks: map[uuid.UUID][]store.BucketWebhook{
			bucketA: {
				{ID: uuid.New(), BucketID: bucketA, ServiceID: stripeID, ServiceVersionID: stripeV1, Name: "default"},
				{ID: uuid.New(), BucketID: bucketA, ServiceID: stripeID, ServiceVersionID: stripeV1, Name: "eu-prod"},
			},
			bucketB: {
				{ID: uuid.New(), BucketID: bucketB, ServiceID: stripeID, ServiceVersionID: stripeV1, Name: "us-prod"},
			},
		},
	}

	resolver := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture)
	ctx := context.Background()

	// 3. ResolveOperation succeeds for BOTH scoped `@local/stripe` and unambiguous bare `stripe` targets.
	scopedID := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketA,
		AllowedOperations: []string{"@local/stripe:GetWebhookEndpoints", "stripe:GetWebhookEndpoints", "@acme/billing:getInvoice", "@partner/billing:getInvoice", "billing:getInvoice"},
		VersionPins:       map[string]string{"@local/stripe": "1.0.0"},
		AllowedEvents:     []string{"@local/stripe:invoice.paid", "@local/stripe/eu-prod:invoice.paid"},
	})
	resScoped, err := resolver.ResolveOperation(ctx, scopedID, "@local/stripe:GetWebhookEndpoints")
	if err != nil || resScoped.ServiceID != stripeID || resScoped.Version != "1.0.0" || resScoped.Operation != "@local/stripe:GetWebhookEndpoints" {
		t.Fatalf("ResolveOperation(@local/stripe) = (%+v, %v)", resScoped, err)
	}
	resBare, err := resolver.ResolveOperation(ctx, scopedID, "stripe:GetWebhookEndpoints")
	if err != nil || resBare.ServiceID != stripeID || resBare.Version != "2.0.0" || resBare.Operation != "stripe:GetWebhookEndpoints" {
		t.Fatalf("ResolveOperation(bare stripe) = (%+v, %v)", resBare, err)
	}
	// Ambiguous bare `billing:getInvoice` fails closed while scoped `@acme/billing` and `@partner/billing` resolve cleanly.
	if _, err := resolver.ResolveOperation(ctx, scopedID, "billing:getInvoice"); !errors.Is(err, ErrFlatCatalogTargetAmbiguous) {
		t.Fatalf("ResolveOperation(ambiguous billing) err = %v, want ErrFlatCatalogTargetAmbiguous", err)
	}
	resAcme, err := resolver.ResolveOperation(ctx, scopedID, "@acme/billing:getInvoice")
	if err != nil || resAcme.ServiceID != acmeID {
		t.Fatalf("ResolveOperation(@acme/billing) = (%+v, %v)", resAcme, err)
	}
	resPartner, err := resolver.ResolveOperation(ctx, scopedID, "@partner/billing:getInvoice")
	if err != nil || resPartner.ServiceID != partnerID {
		t.Fatalf("ResolveOperation(@partner/billing) = (%+v, %v)", resPartner, err)
	}

	// 4. ProjectCatalog projects scoped operations and scoped default/named webhook events cleanly.
	catID := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketA,
		AllowedOperations: []string{"@local/stripe:GetWebhookEndpoints", "@acme/billing:getInvoice"},
		VersionPins:       map[string]string{"@local/stripe": "1.0.0"},
		AllowedEvents:     []string{"@local/stripe:invoice.paid", "@local/stripe/eu-prod:invoice.paid"},
	})
	catalog, err := resolver.ProjectCatalog(ctx, catID)
	if err != nil {
		t.Fatalf("ProjectCatalog(scoped) failed: %v", err)
	}
	if len(catalog.Operations) != 2 || catalog.Operations[0].Operation != "@acme/billing:getInvoice" || catalog.Operations[1].Operation != "@local/stripe:GetWebhookEndpoints" || catalog.Operations[1].Version != "1.0.0" {
		t.Fatalf("unexpected scoped catalog operations: %+v", catalog.Operations)
	}
	if len(catalog.Events) != 2 || catalog.Events[0].Event != "@local/stripe/eu-prod:invoice.paid" || catalog.Events[1].Event != "@local/stripe:invoice.paid" {
		t.Fatalf("unexpected scoped catalog events: %+v", catalog.Events)
	}

	// Verify bare `stripe` webhook bucket override also resolves cleanly for scoped `@local/stripe` event projection.
	overrideHookID := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID: &bucketA,
		WebhookBuckets:  map[string]uuid.UUID{"stripe": bucketB},
		AllowedEvents:   []string{"@local/stripe/us-prod:invoice.paid", "@local/stripe/eu-prod:invoice.paid"},
	})
	overrideCat, err := resolver.ProjectCatalog(ctx, overrideHookID)
	if err != nil || len(overrideCat.Events) != 1 || overrideCat.Events[0].Event != "@local/stripe/us-prod:invoice.paid" {
		t.Fatalf("ProjectCatalog(scoped webhook override) = (%+v, %v)", overrideCat.Events, err)
	}

	// 5. parseCapabilityCatalogOperation handles scoped targets with and without `@version` pins.
	cTarget, cAct, cCanon, cPin, err := parseCapabilityCatalogOperation("@Local/Stripe:GetWebhookEndpoints", map[string]string{"@local/stripe": "1"})
	if err != nil || cTarget != "@local/stripe" || cAct != "GetWebhookEndpoints" || cCanon != "@local/stripe:GetWebhookEndpoints" || cPin != "1" {
		t.Fatalf("parseCapabilityCatalogOperation(scoped unpinned) = (%q, %q, %q, %q, %v)", cTarget, cAct, cCanon, cPin, err)
	}
	cTarget, cAct, cCanon, cPin, err = parseCapabilityCatalogOperation("@Acme/Billing@1.0.0-RC1:getInvoice", nil)
	if err != nil || cTarget != "@acme/billing" || cAct != "getInvoice" || cCanon != "@acme/billing:getInvoice" || cPin != "1.0.0-RC1" {
		t.Fatalf("parseCapabilityCatalogOperation(scoped pinned) = (%q, %q, %q, %q, %v)", cTarget, cAct, cCanon, cPin, err)
	}
	for _, badCapOp := range []string{"@local/stripe@:op", "@local/stripe@1@2:op", "@@local/stripe:op", "@local:op"} {
		// Malformed scoped capability operations must fail closed.
		if _, _, _, _, err := parseCapabilityCatalogOperation(badCapOp, nil); !errors.Is(err, ErrFlatCatalogOperationInvalid) {
			t.Fatalf("parseCapabilityCatalogOperation(%q) err = %v, want ErrFlatCatalogOperationInvalid", badCapOp, err)
		}
	}
}
