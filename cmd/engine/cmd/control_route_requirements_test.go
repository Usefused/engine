package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/api"
	"github.com/Usefused/engine/internal/engine/store"
)

type controlRequirementStoreStub struct {
	store.Store
	bucket            *store.Bucket
	defaultID         uuid.UUID
	services          []store.WorkspaceService
	buckets           []store.Bucket
	bucketLoads       int
	defaultLoads      int
	serviceLoads      int
	batchBuckets      int
	displayNames      map[accesscontrol.ResourceRef]string
	displayLoads      int
	localServiceIDs   map[string]uuid.UUID
	serviceResolveErr error
	slugLoads         int
	apps              map[uuid.UUID]store.App
	appLoads          int
	families          map[uuid.UUID]store.AppFamily
}

// TestAppAccessRequirementsUseFamilyBoundary ensures Capability App version routes resolve to their owning family boundary.
func TestAppAccessRequirementsUseFamilyBoundary(t *testing.T) {
	accountID, appID, familyID := uuid.New(), uuid.New(), uuid.New()
	stores := &controlRequirementStoreStub{apps: map[uuid.UUID]store.App{
		appID: {AppID: appID, AppFamilyID: familyID, AccountID: accountID},
	}}
	resolver := newControlRequirementResolver(stores, nil)
	actor := accesscontrol.Actor{AccountID: accountID}

	tests := []struct {
		method     string
		path       string
		permission accesscontrol.Permission
	}{
		{method: http.MethodPost, path: "/apps/" + appID.String() + "/deprecate", permission: accesscontrol.PermissionAppUnifiedAppManage},
		// Promotion, undeprecation, and version deletion inherit the persisted family kind.
		{method: http.MethodPost, path: "/apps/" + appID.String() + "/promote", permission: accesscontrol.PermissionAppUnifiedAppManage},
		{method: http.MethodPost, path: "/apps/" + appID.String() + "/undeprecate", permission: accesscontrol.PermissionAppUnifiedAppManage},
		{method: http.MethodDelete, path: "/apps/" + appID.String() + "/", permission: accesscontrol.PermissionAppUnifiedAppManage},
		{method: http.MethodGet, path: "/apps/" + appID.String() + "/traffic", permission: accesscontrol.PermissionAppUnifiedAppRead},
	}
	for _, test := range tests {
		request := httptest.NewRequest(test.method, test.path, nil)
		request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
		requirements, _, ok := resolveControlRESTPolicy(request, resolver)
		// Every version route must resolve to exactly one family-scoped requirement.
		if !ok || len(requirements) != 1 {
			t.Fatalf("%s %s requirements = %#v, ok=%v", test.method, test.path, requirements, ok)
		}
		want := accesscontrol.Requirement{Permission: test.permission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID}}
		// Resolved grant must target the owning family UUID rather than the version UUID.
		if requirements[0] != want {
			t.Fatalf("%s %s requirement = %#v, want %#v", test.method, test.path, requirements[0], want)
		}
	}
	// Removed external bundle upload route must not resolve in the control REST policy table.
	removedBundleReq := httptest.NewRequest(http.MethodPost, "/apps/"+appID.String()+"/bundle", nil)
	removedBundleReq = removedBundleReq.WithContext(accesscontrol.ContextWithActor(removedBundleReq.Context(), actor))
	if _, _, ok := resolveControlRESTPolicy(removedBundleReq, resolver); ok {
		t.Fatal("removed POST /apps/{app_id}/bundle route still matches control REST policy")
	}
}

// GetAppFamily provides durable Capability App family identity for fixtures that only declared versions.
func (s *controlRequirementStoreStub) GetAppFamily(_ context.Context, familyID uuid.UUID) (*store.AppFamily, error) {
	if family, ok := s.families[familyID]; ok {
		copy := family
		// Fixtures that omit Kind default to v1 Capability Apps.
		if copy.Kind == "" {
			copy.Kind = store.AppKindUnifiedApp
		}
		return &copy, nil
	}
	for _, app := range s.apps {
		// Materialize only the family explicitly referenced by a fixture version.
		if app.AppFamilyID == familyID {
			return &store.AppFamily{AppFamilyID: familyID, AccountID: app.AccountID, Kind: store.AppKindUnifiedApp}, nil
		}
	}
	return nil, store.ErrAppFamilyNotFound
}

// GetAppFamilyByIdentity looks up a seeded Capability App family by account, kind, and canonical name.
func (s *controlRequirementStoreStub) GetAppFamilyByIdentity(_ context.Context, accountID uuid.UUID, kind, name string) (*store.AppFamily, error) {
	for _, family := range s.families {
		familyKind := family.Kind
		// Normalize blank fixture kinds to unified_app to mirror GetAppFamily.
		if familyKind == "" {
			familyKind = store.AppKindUnifiedApp
		}
		// Match only families within the caller's account and requested canonical identity.
		if family.AccountID == accountID && familyKind.String() == kind && family.CanonicalName == name {
			copy := family
			copy.Kind = familyKind
			return &copy, nil
		}
	}
	return nil, store.ErrAppFamilyNotFound
}

func (s *controlRequirementStoreStub) GetApp(_ context.Context, appID uuid.UUID) (*store.App, error) {
	s.appLoads++
	if app, ok := s.apps[appID]; ok {
		copy := app
		return &copy, nil
	}
	return nil, store.ErrAppNotFound
}

// ResolveWorkspaceServiceIDsByKeys stands in for the Engine's local
// fused_workspace_services mirror using explicit resolutions or named fixture
// services; absent keys behave like missing or ambiguous workspace references.
func (s *controlRequirementStoreStub) ResolveWorkspaceServiceIDsByKeys(_ context.Context, keys []string) (map[string]uuid.UUID, error) {
	s.slugLoads++
	// Dependency failures must be distinguishable from successful empty lookups.
	if s.serviceResolveErr != nil {
		return nil, s.serviceResolveErr
	}
	local := s.localServiceIDs
	// Older fixtures describe their workspace by rows rather than a key map.
	if local == nil {
		local = fixtureServiceIDs(s.services)
	}
	resolved := make(map[string]uuid.UUID, len(keys))
	// Return only requested keys, matching the store's batched resolution contract.
	for _, key := range keys {
		// Unknown keys cannot acquire a fabricated resource identity.
		if id, ok := local[key]; ok {
			resolved[key] = id
		}
	}
	return resolved, nil
}

// fixtureServiceIDs lets named service fixtures participate in canonical lookup tests.
func fixtureServiceIDs(services []store.WorkspaceService) map[string]uuid.UUID {
	resolved := make(map[string]uuid.UUID)
	// Fixture names and slugs identify the same local service without extra store calls.
	for _, service := range services {
		resolved[service.ServiceName] = service.ServiceID
		resolved[service.ServiceSlug] = service.ServiceID
	}
	return resolved
}

func (s *controlRequirementStoreStub) GetBucketByName(context.Context, string) (*store.Bucket, error) {
	s.bucketLoads++
	return s.bucket, nil
}

func (s *controlRequirementStoreStub) LoadDefaultBucketID(context.Context) (uuid.UUID, error) {
	s.defaultLoads++
	return s.defaultID, nil
}

func (s *controlRequirementStoreStub) ListWorkspaceServices(context.Context, []string) ([]store.WorkspaceService, error) {
	s.serviceLoads++
	return s.services, nil
}

func (s *controlRequirementStoreStub) GetBucketsByNames(context.Context, []string) ([]store.Bucket, error) {
	s.batchBuckets++
	return s.buckets, nil
}

func (s *controlRequirementStoreStub) ResolveAuthorizationResourceDisplayNames(_ context.Context, resources []accesscontrol.ResourceRef) (map[accesscontrol.ResourceRef]string, error) {
	s.displayLoads++
	resolved := make(map[accesscontrol.ResourceRef]string, len(resources))
	for _, resource := range resources {
		if name := s.displayNames[resource]; name != "" {
			resolved[resource] = name
		}
	}
	return resolved, nil
}

func TestEnrichControlPermissionDenialResolvesOnlyReadableResources(t *testing.T) {
	workspaceID, readableBucket, hiddenBucket := uuid.New(), uuid.New(), uuid.New()
	readableRef := accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: readableBucket}
	hiddenRef := accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: hiddenBucket}
	actor := actorWithGrants(t, workspaceID, accesscontrol.Grant{Permission: accesscontrol.PermissionBucketRead, Resource: readableRef})
	authorizer := accesscontrol.SnapshotAuthorizer{}
	denied := &accesscontrol.PermissionDeniedError{Missing: []accesscontrol.Requirement{
		{Permission: accesscontrol.PermissionBucketUse, Resource: readableRef},
		{Permission: accesscontrol.PermissionBucketUse, Resource: hiddenRef},
	}}
	stores := &controlRequirementStoreStub{displayNames: map[accesscontrol.ResourceRef]string{
		readableRef: "payments-production", hiddenRef: "must-not-leak",
	}}
	resolver := newControlRequirementResolver(stores, nil)
	got := enrichControlPermissionDenial(context.Background(), actor, authorizer, resolver, denied)
	var enriched *accesscontrol.PermissionDeniedError
	if !errors.As(got, &enriched) {
		t.Fatalf("error = %v", got)
	}
	if enriched.DisplayNames[readableRef] != "payments-production" || enriched.DisplayNames[hiddenRef] != "" || stores.displayLoads != 1 {
		t.Fatalf("display names/loads = %#v/%d", enriched.DisplayNames, stores.displayLoads)
	}
}

type controlConfigRepositoryStub struct {
	store.ConfigRepository
	plan       *store.ConfigPlan
	state      *store.ConfigState
	planLoads  int
	stateLoads int
	stateKey   string
}

func (s *controlConfigRepositoryStub) GetConfigPlan(context.Context, uuid.UUID) (*store.ConfigPlan, error) {
	s.planLoads++
	return s.plan, nil
}

func (s *controlConfigRepositoryStub) GetConfigState(_ context.Context, key string) (*store.ConfigState, error) {
	s.stateLoads++
	s.stateKey = key
	return s.state, nil
}

func TestDynamicServiceCreateRequirementRestoresBody(t *testing.T) {
	serviceID := uuid.New()
	body := `{"service_id":"` + serviceID.String() + `","service_name":"Example"}`
	request := httptest.NewRequest(http.MethodPost, "/workspace/services", strings.NewReader(body))
	resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{})

	requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{}, dynamicServiceCreate, nil, request)
	if err != nil || len(requirements) != 1 || requirements[0].Resource.ID != serviceID {
		t.Fatalf("requirements/error = %#v/%v", requirements, err)
	}
	restored, _ := io.ReadAll(request.Body)
	if string(restored) != body {
		t.Fatalf("restored body = %q, want %q", restored, body)
	}
}

func TestDynamicSecretRequirementUsesPointDefaultBucketLookup(t *testing.T) {
	bucketID := uuid.New()
	stores := &controlRequirementStoreStub{defaultID: bucketID}
	resolver := newControlRequirementResolver(stores, &controlConfigRepositoryStub{})
	request := httptest.NewRequest(http.MethodPut, "/workspace/secrets", strings.NewReader(`{"service_id":"`+uuid.NewString()+`"}`))

	requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{}, dynamicSecretWrite, nil, request)
	if err != nil || len(requirements) != 1 || requirements[0].Resource.ID != bucketID {
		t.Fatalf("requirements/error = %#v/%v", requirements, err)
	}
	if stores.defaultLoads != 1 || stores.bucketLoads != 0 {
		t.Fatalf("default/bucket loads = %d/%d, want 1/0", stores.defaultLoads, stores.bucketLoads)
	}
}

func TestDynamicWorkspaceApplyBatchesPlanActionResolution(t *testing.T) {
	workspaceID := uuid.New()
	firstServiceID := uuid.New()
	secondServiceID := uuid.New()
	planID := uuid.New()
	configStore := &controlConfigRepositoryStub{plan: &store.ConfigPlan{
		ID: planID, ConfigType: store.ConfigTypeWorkspace, Revision: 7,
		Actions: []byte(`[{"type":"add_service","service_id":"` + firstServiceID.String() + `"},{"type":"remove_service","service_id":"` + secondServiceID.String() + `"},{"type":"create_bucket_binding"}]`),
	}}
	resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, configStore)
	request := httptest.NewRequest(http.MethodPost, "/workspace/config/apply", strings.NewReader(`{"plan_id":"`+planID.String()+`"}`))

	requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{WorkspaceID: workspaceID}, dynamicWorkspaceApply, nil, request)
	if err != nil || len(requirements) != 4 {
		t.Fatalf("requirements/error = %#v/%v", requirements, err)
	}
	if configStore.planLoads != 1 || configStore.stateLoads != 0 {
		t.Fatalf("plan/state loads = %d/%d, want 1/0", configStore.planLoads, configStore.stateLoads)
	}
	if revision, ok := api.AuthorizedPlanRevisionFromContext(request.Context()); !ok || revision != 7 {
		t.Fatalf("authorized plan revision = %d, %v; want 7, true", revision, ok)
	}
}

// TestDynamicDesiredConfigApplyBindsAuthorizedPlanRevision ensures Capability App apply pins the authorized plan revision on context.
func TestDynamicDesiredConfigApplyBindsAuthorizedPlanRevision(t *testing.T) {
	workspaceID, planID := uuid.New(), uuid.New()
	configStore := &controlConfigRepositoryStub{plan: &store.ConfigPlan{
		ID: planID, ConfigType: store.ConfigTypeUnifiedApp, Revision: 9,
		DesiredState: []byte(`{"kind":"unified_app","name":"billing-ops","version":"1.0.0"}`),
	}}
	resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, configStore)
	request := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", strings.NewReader(`{"plan_id":"`+planID.String()+`"}`))

	_, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{WorkspaceID: workspaceID}, dynamicDesiredConfigApply, nil, request)
	// Valid pending Capability App plans must resolve authorization cleanly.
	if err != nil {
		t.Fatalf("ResolveControlRequirements: %v", err)
	}
	// Downstream apply handler relies on this exact revision to avoid TOCTOU races.
	if revision, ok := api.AuthorizedPlanRevisionFromContext(request.Context()); !ok || revision != 9 {
		t.Fatalf("authorized plan revision = %d, %v; want 9, true", revision, ok)
	}
}

func TestDynamicWorkspaceApplyScopesCredentialMaterialsToBucket(t *testing.T) {
	workspaceID := uuid.New()
	bucketID := uuid.New()
	planID := uuid.New()
	stores := &controlRequirementStoreStub{buckets: []store.Bucket{{ID: bucketID, Name: "production"}}}
	configStore := &controlConfigRepositoryStub{plan: &store.ConfigPlan{ID: planID, ConfigType: store.ConfigTypeWorkspace, Actions: []byte("[]")}}
	resolver := newControlRequirementResolver(stores, configStore)
	body := `{"plan_id":"` + planID.String() + `","auth_materials":{"production\u0000payments":{}}}`
	request := httptest.NewRequest(http.MethodPost, "/workspace/config/apply", strings.NewReader(body))

	requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{WorkspaceID: workspaceID}, dynamicWorkspaceApply, nil, request)
	if err != nil || len(requirements) != 2 {
		t.Fatalf("requirements/error = %#v/%v", requirements, err)
	}
	if requirements[1].Permission != accesscontrol.PermissionCredentialsManage || requirements[1].Resource.ID != bucketID {
		t.Fatalf("credential requirement = %#v", requirements[1])
	}
	if stores.batchBuckets != 1 {
		t.Fatalf("bucket batch loads = %d, want 1", stores.batchBuckets)
	}
}

// TestDynamicDesiredConfigApplyChoosesCreateOrManage checks that stored plan state selects workspace create or family manage permission.
func TestDynamicDesiredConfigApplyChoosesCreateOrManage(t *testing.T) {
	accountID, workspaceID := uuid.New(), uuid.New()
	appID, familyID := uuid.New(), uuid.New()
	planID := uuid.New()
	tests := []struct {
		name           string
		generation     int
		version        string
		state          *store.ConfigState
		existingFamily bool
		permission     accesscontrol.Permission
		resource       accesscontrol.ResourceType
		resourceID     uuid.UUID
		stateLoads     int
	}{
		{name: "create", version: "1.0.0", permission: accesscontrol.PermissionAppUnifiedAppCreate, resource: accesscontrol.ResourceWorkspace, resourceID: workspaceID},
		{name: "manage_v2_existing_family", generation: 0, version: "1.0.1", existingFamily: true, permission: accesscontrol.PermissionAppUnifiedAppManage, resource: accesscontrol.ResourceApp, resourceID: familyID, stateLoads: 0},
		{name: "manage_existing_state", generation: 2, version: "1.0.0", state: &store.ConfigState{LatestResourceID: &appID}, permission: accesscontrol.PermissionAppUnifiedAppManage, resource: accesscontrol.ResourceApp, resourceID: familyID, stateLoads: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configStore := &controlConfigRepositoryStub{
				plan: &store.ConfigPlan{
					ID: planID, ConfigKey: "unified_app:billing-ops:" + test.version, ConfigType: store.ConfigTypeUnifiedApp, BaseGeneration: test.generation,
					DesiredState: []byte(`{"kind":"unified_app","name":"billing-ops","version":"` + test.version + `"}`),
				},
				state: test.state,
			}
			stores := &controlRequirementStoreStub{}
			// Seed an existing family when verifying v2+ generation-0 family management applies.
			if test.existingFamily {
				stores.families = map[uuid.UUID]store.AppFamily{
					familyID: {AppFamilyID: familyID, AccountID: accountID, Kind: store.AppKindUnifiedApp, CanonicalName: "billing-ops"},
				}
			}
			// Seed the existing version and family when verifying manage upgrades on existing state.
			if test.state != nil {
				stores.apps = map[uuid.UUID]store.App{
					appID: {AppID: appID, AppFamilyID: familyID},
				}
			}
			resolver := newControlRequirementResolver(stores, configStore)
			request := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", strings.NewReader(`{"plan_id":"`+planID.String()+`"}`))
			requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{AccountID: accountID, WorkspaceID: workspaceID}, dynamicDesiredConfigApply, nil, request)
			// Capability App apply requires only its exact create or family manage grant.
			if err != nil || len(requirements) != 1 {
				t.Fatalf("requirements/error = %#v/%v", requirements, err)
			}
			// Grant permission and target resource must match the generation and family existence branch.
			if requirements[0].Permission != test.permission || requirements[0].Resource.Type != test.resource || requirements[0].Resource.ID != test.resourceID {
				t.Fatalf("requirement = %#v, want %s on %s:%s", requirements[0], test.permission, test.resource, test.resourceID)
			}
			// Generation 0 skips state reads while updates load the existing state exactly once.
			if configStore.planLoads != 1 || configStore.stateLoads != test.stateLoads {
				t.Fatalf("plan/state loads = %d/%d, want 1/%d", configStore.planLoads, configStore.stateLoads, test.stateLoads)
			}
		})
	}
}

// TestDynamicDesiredConfigPlanChoosesCreateOrManage verifies Capability App plans require
// workspace create for new families, family manage for existing families, enforce envelope/config_key parity,
// and reject invalid kinds or unknown fields.
func TestDynamicDesiredConfigPlanChoosesCreateOrManage(t *testing.T) {
	accountID, workspaceID, existingFamilyID := uuid.New(), uuid.New(), uuid.New()
	stores := &controlRequirementStoreStub{
		families: map[uuid.UUID]store.AppFamily{
			existingFamilyID: {AppFamilyID: existingFamilyID, AccountID: accountID, Kind: store.AppKindUnifiedApp, CanonicalName: "billing-ops"},
		},
	}
	resolver := newControlRequirementResolver(stores, &controlConfigRepositoryStub{})
	actor := accesscontrol.Actor{AccountID: accountID, WorkspaceID: workspaceID}

	// New Capability App family requires workspace-scoped app.unified_app.create.
	newReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", strings.NewReader(`{"config":{"kind":"unified_app","name":"new-ops","version":"1.0.0"}}`))
	newReqs, err := resolver.ResolveControlRequirements(context.Background(), actor, dynamicDesiredConfigPlan, nil, newReq)
	if err != nil || len(newReqs) != 1 || newReqs[0] != workspaceAccessRequirement(workspaceID, accesscontrol.PermissionAppUnifiedAppCreate) {
		t.Fatalf("new family requirements/err = %#v/%v", newReqs, err)
	}

	// Existing Capability App family with matching optional config_key requires family-scoped app.unified_app.manage.
	existingReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", strings.NewReader(`{"config_key":"unified_app:billing-ops:1.0.1","config":{"kind":"unified_app","name":"billing-ops","version":"1.0.1"}}`))
	existingReqs, err := resolver.ResolveControlRequirements(context.Background(), actor, dynamicDesiredConfigPlan, nil, existingReq)
	wantExisting := accesscontrol.Requirement{Permission: accesscontrol.PermissionAppUnifiedAppManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: existingFamilyID}}
	if err != nil || len(existingReqs) != 1 || existingReqs[0] != wantExisting {
		t.Fatalf("existing family requirements/err = %#v/%v, want %#v", existingReqs, err, wantExisting)
	}

	// Retired kinds, empty names/versions, mismatched config_key, unknown fields, and unwrapped docs must fail closed.
	for _, badBody := range []string{
		`{"config":{"kind":"sdk","name":"legacy-sdk","version":"1.0.0"}}`,
		`{"config":{"kind":"unified_app","name":"","version":"1.0.0"}}`,
		`{"config":{"kind":"unified_app","name":"billing-ops","version":""}}`,
		`{"config_key":"unified_app:other-ops:1.0.1","config":{"kind":"unified_app","name":"billing-ops","version":"1.0.1"}}`,
		`{"config":{"kind":"unified_app","name":"billing-ops","version":"1.0.1"},"unknown_envelope":true}`,
		`{"config":{"kind":"unified_app","name":"billing-ops","version":"1.0.1","bucket":"default"}}`,
		`{"config":{"kind":"unified_app","name":"billing-ops","version":"1.0.1","bundle_digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`,
		`{"kind":"unified_app","name":"billing-ops","version":"1.0.1"}`,
	} {
		badReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", strings.NewReader(badBody))
		// Malformed or mismatched plan envelopes must fail closed before handler dispatch.
		if _, err := resolver.ResolveControlRequirements(context.Background(), actor, dynamicDesiredConfigPlan, nil, badReq); !errors.Is(err, accesscontrol.ErrPolicyDenied) {
			t.Fatalf("body %s must fail closed with ErrPolicyDenied, got %v", badBody, err)
		}
	}
}

// TestFamilyManagerMiddlewareAdmitsV2PlanAndApplyWithoutWorkspaceCreate proves a family manager
// holding only app.unified_app.manage on an existing family (and no app.unified_app.create)
// passes authorization middleware for both planning and applying version 1.0.1.
func TestFamilyManagerMiddlewareAdmitsV2PlanAndApplyWithoutWorkspaceCreate(t *testing.T) {
	accountID, workspaceID, existingFamilyID, planID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	stores := &controlRequirementStoreStub{
		families: map[uuid.UUID]store.AppFamily{
			existingFamilyID: {
				AppFamilyID:   existingFamilyID,
				AccountID:     accountID,
				Kind:          store.AppKindUnifiedApp,
				CanonicalName: "billing-ops",
				OwnerTeamID:   uuid.New(),
			},
		},
	}
	configStore := &controlConfigRepositoryStub{
		plan: &store.ConfigPlan{
			ID:             planID,
			Revision:       3,
			ConfigKey:      "unified_app:billing-ops:1.0.1",
			ConfigType:     store.ConfigTypeUnifiedApp,
			BaseGeneration: 0,
			DesiredState:   []byte(`{"apiVersion":"fused/v1","kind":"unified_app","name":"billing-ops","version":"1.0.1"}`),
		},
	}
	resolver := newControlRequirementResolver(stores, configStore)
	managerActor := actorWithGrants(t, workspaceID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: existingFamilyID},
	})
	managerActor.AccountID = accountID

	// 1. Middleware must admit POST /unified-app-config/plan for v1.0.1 without workspace create.
	var capturedPlanBody string
	planMiddleware := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{}, resolver)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capturedPlanBody = string(raw)
		w.WriteHeader(http.StatusOK)
	}))
	planBody := `{"config":{"apiVersion":"fused/v1","kind":"unified_app","name":"billing-ops","version":"1.0.1"}}`
	planReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", strings.NewReader(planBody))
	planReq = planReq.WithContext(accesscontrol.ContextWithActor(planReq.Context(), managerActor))
	planRec := httptest.NewRecorder()
	planMiddleware.ServeHTTP(planRec, planReq)
	if planRec.Code != http.StatusOK || capturedPlanBody != planBody {
		t.Fatalf("v1.0.1 family manager plan middleware: status=%d restored=%q, want 200", planRec.Code, capturedPlanBody)
	}

	// 2. Middleware must admit POST /unified-app-config/apply for the BaseGeneration=0 v1.0.1 plan and pin revision 3.
	var capturedRev int
	var capturedRevOK bool
	applyMiddleware := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{}, resolver)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedRev, capturedRevOK = api.AuthorizedPlanRevisionFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	applyReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", strings.NewReader(`{"plan_id":"`+planID.String()+`"}`))
	applyReq = applyReq.WithContext(accesscontrol.ContextWithActor(applyReq.Context(), managerActor))
	applyRec := httptest.NewRecorder()
	applyMiddleware.ServeHTTP(applyRec, applyReq)
	if applyRec.Code != http.StatusOK || !capturedRevOK || capturedRev != 3 {
		t.Fatalf("v1.0.1 family manager apply middleware: status=%d rev=%d/%v, want 200/3/true", applyRec.Code, capturedRev, capturedRevOK)
	}
}

func TestWorkspacePlanIgnoresUnchangedResources(t *testing.T) {
	workspaceID := uuid.New()
	unchangedID := uuid.New()
	changedID := uuid.New()
	current := []byte(`{"services":{"stable":{"service_id":"` + unchangedID.String() + `","version":"1"},"changed":{"service_id":"` + changedID.String() + `","version":"1"}},"buckets":{}}`)
	desired := `{"services":{"stable":{"service_id":"` + unchangedID.String() + `","version":"1"},"changed":{"service_id":"` + changedID.String() + `","version":"2"}},"buckets":{}}`
	configStore := &controlConfigRepositoryStub{state: &store.ConfigState{DesiredState: current}}
	resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, configStore)
	request := httptest.NewRequest(http.MethodPost, "/workspace/config/plan", strings.NewReader(`{"config_key":"workspace","config":`+desired+`}`))

	requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{WorkspaceID: workspaceID}, dynamicWorkspacePlan, nil, request)
	if err != nil || len(requirements) != 2 {
		t.Fatalf("requirements/error = %#v/%v", requirements, err)
	}
	if requirements[1].Resource.ID != changedID {
		t.Fatalf("changed service requirement = %#v, want %s", requirements[1], changedID)
	}
}

// TestWorkspacePlanResolvesServiceSlugLocally covers the ordinary case: a
// workspace.yaml declares a service by bare slug (no service_id), and that
// slug is already known locally because it was added to this workspace by an
// earlier apply. Before the fix, addChangedServiceIDs would deny this
// request outright because the raw entry had no service_id yet -- the
// resolver never got a chance to run resolveWorkspaceServiceSlugs, because
// that only happens later, inside the handler this middleware guards.
func TestWorkspacePlanResolvesServiceSlugLocally(t *testing.T) {
	workspaceID := uuid.New()
	serviceID := uuid.New()
	configStore := &controlConfigRepositoryStub{}
	stores := &controlRequirementStoreStub{localServiceIDs: map[string]uuid.UUID{"stripe": serviceID}}
	resolver := newControlRequirementResolver(stores, configStore)
	desired := `{"services":{"stripe":{"version":"1"}},"buckets":{}}`
	request := httptest.NewRequest(http.MethodPost, "/workspace/config/plan", strings.NewReader(`{"config_key":"workspace","config":`+desired+`}`))

	requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{WorkspaceID: workspaceID}, dynamicWorkspacePlan, nil, request)
	if err != nil {
		t.Fatalf("ResolveControlRequirements: %v", err)
	}
	found := false
	for _, requirement := range requirements {
		if requirement.Permission == accesscontrol.PermissionServiceManage && requirement.Resource.ID == serviceID {
			found = true
		}
	}
	if !found || stores.slugLoads != 1 {
		t.Fatalf("requirements/slugLoads = %#v/%d", requirements, stores.slugLoads)
	}
	// This resolver only mutates its own decoded copy of the document -- the
	// original request body (which the handler re-reads to do its own,
	// independent resolution) must come back byte-for-byte unchanged.
	restored, _ := io.ReadAll(request.Body)
	if strings.Contains(string(restored), "service_id") {
		t.Fatalf("original request body was mutated: %s", restored)
	}
}

// TestWorkspacePlanRequiresWorkspaceAuthorityForNewService covers adding a
// service to the workspace for the first time: the slug has no local
// fused_workspace_services row (no Registry lookup happens -- this
// middleware never leaves the Engine's own store), so it can't be turned
// into a resource-scoped requirement. Instead the plan must require
// workspace-level service.manage, the same fallback bucketNameRequirements
// already uses for a bucket name it can't find. This is what actually
// unblocks "add a new service by slug" for an owner/admin -- not by
// resolving the slug's real ID up front, but by authorizing on workspace
// authority since no per-resource grant could exist yet anyway.
func TestWorkspacePlanRequiresWorkspaceAuthorityForNewService(t *testing.T) {
	workspaceID := uuid.New()
	configStore := &controlConfigRepositoryStub{}
	stores := &controlRequirementStoreStub{} // no local match: brand-new service
	resolver := newControlRequirementResolver(stores, configStore)
	desired := `{"services":{"new-service":{"version":"1"}},"buckets":{}}`
	request := httptest.NewRequest(http.MethodPost, "/workspace/config/plan", strings.NewReader(`{"config_key":"workspace","config":`+desired+`}`))

	requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{WorkspaceID: workspaceID}, dynamicWorkspacePlan, nil, request)
	if err != nil {
		t.Fatalf("ResolveControlRequirements: %v", err)
	}
	found := false
	for _, requirement := range requirements {
		if requirement.Permission == accesscontrol.PermissionServiceManage &&
			requirement.Resource.Type == accesscontrol.ResourceWorkspace &&
			requirement.Resource.ID == workspaceID {
			found = true
		}
	}
	if !found || stores.slugLoads != 1 {
		t.Fatalf("requirements/slugLoads = %#v/%d, want a workspace-scoped service.manage requirement", requirements, stores.slugLoads)
	}
}

// TestWorkspacePlanNewServiceRequiresWorkspaceAdmin proves the fallback end
// to end through the real authorization middleware: an actor holding only a
// narrow, resource-scoped service.manage grant (for a different, existing
// service) cannot add a brand-new service by slug, while an actor holding a
// workspace-scoped grant can.
func TestWorkspacePlanNewServiceRequiresWorkspaceAdmin(t *testing.T) {
	workspaceID := uuid.New()
	unrelatedServiceID := uuid.New()
	configStore := &controlConfigRepositoryStub{}
	stores := &controlRequirementStoreStub{}
	resolver := newControlRequirementResolver(stores, configStore)
	body := `{"config_key":"workspace","config":{"services":{"new-service":{"version":"1"}},"buckets":{}}}`

	run := func(actor accesscontrol.Actor) int {
		handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{}, resolver)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		request := httptest.NewRequest(http.MethodPost, "/workspace/config/plan", strings.NewReader(body))
		request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}

	narrowActor := actorWithGrants(t, workspaceID,
		accesscontrol.Grant{Permission: accesscontrol.PermissionWorkspaceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: unrelatedServiceID}},
	)
	if code := run(narrowActor); code != http.StatusForbidden {
		t.Fatalf("narrowly-scoped actor status = %d, want 403", code)
	}

	adminActor := actorWithGrants(t, workspaceID,
		accesscontrol.Grant{Permission: accesscontrol.PermissionWorkspaceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
	)
	if code := run(adminActor); code != http.StatusOK {
		t.Fatalf("workspace-scoped actor status = %d, want 200", code)
	}
}

func TestWorkspacePlanRequiresServiceManageForDeprecation(t *testing.T) {
	workspaceID := uuid.New()
	serviceID := uuid.New()
	configStore := &controlConfigRepositoryStub{}
	resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, configStore)
	desired := `{"services":{},"buckets":{},"deprecations":[{"service_id":"` + serviceID.String() + `","version":"1"}]}`
	request := httptest.NewRequest(http.MethodPost, "/workspace/config/plan", strings.NewReader(`{"config_key":"workspace","config":`+desired+`}`))

	requirements, err := resolver.ResolveControlRequirements(context.Background(), accesscontrol.Actor{WorkspaceID: workspaceID}, dynamicWorkspacePlan, nil, request)
	if err != nil || len(requirements) != 2 {
		t.Fatalf("requirements/error = %#v/%v", requirements, err)
	}
	if requirements[1].Permission != accesscontrol.PermissionServiceManage || requirements[1].Resource.ID != serviceID {
		t.Fatalf("deprecation requirement = %#v", requirements[1])
	}
}

func TestDynamicWorkspaceActionUnknownTypeFailsClosed(t *testing.T) {
	_, err := workspaceActionRequirements(uuid.New(), []byte(`[{"type":"future_unclassified_action"}]`))
	if err == nil {
		t.Fatal("unknown workspace action must fail closed")
	}
}

// policyLookupStoreStub implements store.ExecutionTokenStore, store.ExecutionGrantStore,
// and store.BucketWebhookStore for testing dynamic Grant, config, and trigger bucket authorization.
type policyLookupStoreStub struct {
	*controlRequirementStoreStub
	store.ExecutionGrantStore
	grants   map[string]store.ExecutionGrant
	policies map[uuid.UUID]store.TokenPolicy
	tokens   map[uuid.UUID]store.ExecutionToken
	webhooks map[uuid.UUID]store.BucketWebhook
}

// GetExecutionGrant resolves a seeded Execution Grant by UUID or name for dynamic RBAC tests.
func (s *policyLookupStoreStub) GetExecutionGrant(_ context.Context, ref string) (*store.ExecutionGrant, error) {
	grant, ok := s.grants[ref]
	// Return standard not-found sentinel when the Grant ref is absent.
	if !ok {
		return nil, store.ErrExecutionGrantNotFound
	}
	copied := grant
	return &copied, nil
}

// ExecutionTokens returns the stub policy and token repository.
func (s *policyLookupStoreStub) ExecutionTokens() store.ExecutionTokenRepository {
	return &policyLookupRepoStub{policies: s.policies, tokens: s.tokens}
}

// BucketWebhooks returns the stub bucket-webhook repository supporting GetBucketWebhookByID.
func (s *policyLookupStoreStub) BucketWebhooks() store.BucketWebhookRepository {
	return &bucketWebhookLookupRepoStub{webhooks: s.webhooks}
}

type policyLookupRepoStub struct {
	store.ExecutionTokenRepository
	policies map[uuid.UUID]store.TokenPolicy
	tokens   map[uuid.UUID]store.ExecutionToken
}

type bucketWebhookLookupRepoStub struct {
	store.BucketWebhookRepository
	webhooks map[uuid.UUID]store.BucketWebhook
}

// GetBucketWebhookByID returns the seeded BucketWebhook or ErrBucketWebhookNotFound.
func (r *bucketWebhookLookupRepoStub) GetBucketWebhookByID(_ context.Context, id uuid.UUID) (*store.BucketWebhook, error) {
	hook, ok := r.webhooks[id]
	// Return standard not-found sentinel when the webhook ID is absent.
	if !ok {
		return nil, store.ErrBucketWebhookNotFound
	}
	return &hook, nil
}

// GetPolicy returns the seeded TokenPolicy or ErrTokenPolicyNotFound.
func (r *policyLookupRepoStub) GetPolicy(_ context.Context, id uuid.UUID) (*store.TokenPolicy, error) {
	p, ok := r.policies[id]
	// Return standard not-found sentinel when policy ID is absent.
	if !ok {
		return nil, store.ErrTokenPolicyNotFound
	}
	return &p, nil
}

// GetToken returns the seeded ExecutionToken or ErrExecutionTokenNotFound.
func (r *policyLookupRepoStub) GetToken(_ context.Context, id uuid.UUID) (*store.ExecutionToken, error) {
	tok, ok := r.tokens[id]
	// Return standard not-found sentinel when execution token ID is absent.
	if !ok {
		return nil, store.ErrExecutionTokenNotFound
	}
	return &tok, nil
}

// TestGrantConfigAndStaticTokenRequirementsSeparateOutboundAndWebhookOnlyBuckets proves
// POST /v1/grants/{grant_id}/tokens, POST /grant-config/plan, and POST /grant-config/apply
// require token.manage, bucket.use on outbound buckets, and bucket.webhooks.subscribe only on
// webhook-only buckets, while merging existing Grant buckets, restoring bodies, and pinning plan revision.
func TestGrantConfigAndStaticTokenRequirementsSeparateOutboundAndWebhookOnlyBuckets(t *testing.T) {
	workspaceID := uuid.New()
	defaultBucketID, slackBucketID, orgGithubBucketID, liveGrantBucketID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	grantID, planID := uuid.New(), uuid.New()

	baseStore := &controlRequirementStoreStub{
		buckets: []store.Bucket{
			{ID: defaultBucketID, Name: "project-a"},
			{ID: slackBucketID, Name: "support-slack"},
			{ID: orgGithubBucketID, Name: "org-github"},
			{ID: liveGrantBucketID, Name: "live-grant-bucket"},
		},
	}
	grantStore := &policyLookupStoreStub{
		controlRequirementStoreStub: baseStore,
		grants: map[string]store.ExecutionGrant{
			grantID.String(): {
				ID:              grantID,
				Name:            "billing-workload",
				DefaultBucketID: &liveGrantBucketID,
				WebhookBuckets:  map[string]uuid.UUID{"github": orgGithubBucketID},
			},
			"billing-workload": {
				ID:              grantID,
				Name:            "billing-workload",
				DefaultBucketID: &liveGrantBucketID,
				WebhookBuckets:  map[string]uuid.UUID{"github": orgGithubBucketID},
			},
		},
	}
	planConfig := `{"apiVersion":"fused/v1","kind":"grant","name":"billing-workload","default_bucket_id":"` + defaultBucketID.String() + `","service_buckets":{"slack":"` + slackBucketID.String() + `"},"webhook_buckets":{"default_svc":"` + defaultBucketID.String() + `","github":"` + orgGithubBucketID.String() + `"}}`
	resolvedPayload := `{"existing_grant_id":"` + grantID.String() + `","spec":{"default_bucket_id":"` + defaultBucketID.String() + `","service_buckets":{"slack":"` + slackBucketID.String() + `"},"webhook_buckets":{"default_svc":"` + defaultBucketID.String() + `","github":"` + orgGithubBucketID.String() + `"}}}`
	plans := &controlConfigRepositoryStub{
		plan: &store.ConfigPlan{
			ID:              planID,
			ConfigType:      store.ConfigTypeGrant,
			Revision:        7,
			ResolvedPayload: []byte(resolvedPayload),
		},
	}
	resolver := newControlRequirementResolver(grantStore, plans)
	actor := accesscontrol.Actor{WorkspaceID: workspaceID}

	// 1. POST /grant-config/plan merges config buckets AND existing Grant buckets while restoring the request body.
	rawPlanBody := `{"config":` + planConfig + `}`
	planReq := httptest.NewRequest(http.MethodPost, "/grant-config/plan", strings.NewReader(rawPlanBody))
	planReq = planReq.WithContext(accesscontrol.ContextWithActor(planReq.Context(), actor))

	planReqs, _, ok := resolveControlRESTPolicy(planReq, resolver)
	if !ok {
		t.Fatal("POST /grant-config/plan failed policy resolution")
	}
	// Body must remain readable after middleware authorization inspection.
	restoredBody, err := io.ReadAll(planReq.Body)
	if err != nil || string(restoredBody) != rawPlanBody {
		t.Fatalf("restored plan body mismatch: %q vs %q (err=%v)", string(restoredBody), rawPlanBody, err)
	}
	wantPlanSet := map[accesscontrol.Requirement]bool{
		{Permission: accesscontrol.PermissionTokenManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}}:                true,
		{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: defaultBucketID}}:                 true,
		{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: slackBucketID}}:                   true,
		{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: liveGrantBucketID}}:               true,
		{Permission: accesscontrol.PermissionBucketWebhooksSubscribe, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: orgGithubBucketID}}: true,
	}
	if len(planReqs) != len(wantPlanSet) {
		t.Fatalf("plan requirements count = %d, want %d: %#v", len(planReqs), len(wantPlanSet), planReqs)
	}
	for _, r := range planReqs {
		if !wantPlanSet[r] {
			t.Fatalf("unexpected plan requirement: %#v", r)
		}
	}

	// 2. POST /grant-config/apply authorizes persisted plan + live Grant buckets and pins AuthorizedPlanRevisionFromContext.
	rawApplyBody := `{"plan_id":"` + planID.String() + `","plan_revision":7,"source_hash":"deadbeef"}`
	applyReq := httptest.NewRequest(http.MethodPost, "/grant-config/apply", strings.NewReader(rawApplyBody))
	applyReq = applyReq.WithContext(accesscontrol.ContextWithActor(applyReq.Context(), actor))
	applyReqs, _, ok := resolveControlRESTPolicy(applyReq, resolver)
	if !ok || len(applyReqs) != len(wantPlanSet) {
		t.Fatalf("apply requirements = %#v (ok=%v), want %d", applyReqs, ok, len(wantPlanSet))
	}
	pinnedRev, pinned := api.AuthorizedPlanRevisionFromContext(applyReq.Context())
	// Middleware must pin the exact authorized plan revision onto the context to stop TOCTOU races.
	if !pinned || pinnedRev != 7 {
		t.Fatalf("AuthorizedPlanRevisionFromContext = (%d, %v), want (7, true)", pinnedRev, pinned)
	}

	// 3. POST /grant-config/apply must fail closed when the referenced plan is not a Grant plan.
	wrongTypeResolver := newControlRequirementResolver(grantStore, &controlConfigRepositoryStub{
		plan: &store.ConfigPlan{ID: planID, ConfigType: store.ConfigTypeWorkspace, Revision: 1},
	})
	wrongTypeReq := httptest.NewRequest(http.MethodPost, "/grant-config/apply", strings.NewReader(rawApplyBody))
	wrongTypeReq = wrongTypeReq.WithContext(accesscontrol.ContextWithActor(wrongTypeReq.Context(), actor))
	if _, _, ok := resolveControlRESTPolicy(wrongTypeReq, wrongTypeResolver); ok {
		t.Fatal("POST /grant-config/apply with non-grant ConfigPlan must fail closed")
	}

	// 4. POST /v1/grants/{grant_id}/tokens authorizes the target Grant's outbound and webhook-only buckets.
	tokReq := httptest.NewRequest(http.MethodPost, "/v1/grants/"+grantID.String()+"/tokens", strings.NewReader(`{"name":"tok-from-grant"}`))
	tokReq = tokReq.WithContext(accesscontrol.ContextWithActor(tokReq.Context(), actor))
	tokReqs, _, ok := resolveControlRESTPolicy(tokReq, resolver)
	if !ok || len(tokReqs) != 3 {
		t.Fatalf("POST /v1/grants/{id}/tokens requirements = %#v (ok=%v), want 3", tokReqs, ok)
	}
}

// TestTriggerWriteAndBucketWebhookRequirements verifies POST /v1/triggers authorizes the target
// execution token's outbound and webhook-only buckets while bucket webhook routes scope exact bucket IDs.
func TestTriggerWriteAndBucketWebhookRequirements(t *testing.T) {
	workspaceID := uuid.New()
	outboundBucketID, webhookOnlyBucketID := uuid.New(), uuid.New()
	activeTokenID, revokedTokenID := uuid.New(), uuid.New()
	revokedAt := time.Now().UTC()

	tokenStore := &policyLookupStoreStub{
		controlRequirementStoreStub: &controlRequirementStoreStub{},
		tokens: map[uuid.UUID]store.ExecutionToken{
			activeTokenID: {
				ID:              activeTokenID,
				Name:            "trigger-tok",
				DefaultBucketID: &outboundBucketID,
				WebhookBuckets:  map[string]uuid.UUID{"acme-billing": webhookOnlyBucketID},
			},
			revokedTokenID: {
				ID:              revokedTokenID,
				Name:            "revoked-tok",
				DefaultBucketID: &outboundBucketID,
				RevokedAt:       &revokedAt,
			},
		},
	}
	resolver := newControlRequirementResolver(tokenStore, nil)
	actor := accesscontrol.Actor{WorkspaceID: workspaceID}

	// 1. POST /v1/triggers requires token.manage + bucket.use + bucket.webhooks.subscribe and restores the body.
	rawBody := `{"name":"refund-on-paid","kind":"schedule","cron_expr":"*/5 * * * *","app_slug":"billing-ops","entry_name":"summarizeOpenInvoices","execution_token_id":"` + activeTokenID.String() + `"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(rawBody))
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))

	requirements, _, ok := resolveControlRESTPolicy(req, resolver)
	if !ok {
		t.Fatal("POST /v1/triggers failed policy resolution")
	}
	restoredBody, err := io.ReadAll(req.Body)
	if err != nil || string(restoredBody) != rawBody {
		t.Fatalf("restored body mismatch: %q vs %q (err=%v)", string(restoredBody), rawBody, err)
	}
	wantSet := map[accesscontrol.Requirement]bool{
		{Permission: accesscontrol.PermissionTokenManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}}:                  true,
		{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: outboundBucketID}}:                  true,
		{Permission: accesscontrol.PermissionBucketWebhooksSubscribe, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: webhookOnlyBucketID}}: true,
	}
	if len(requirements) != len(wantSet) {
		t.Fatalf("requirements count = %d, want %d: %#v", len(requirements), len(wantSet), requirements)
	}
	for _, r := range requirements {
		if !wantSet[r] {
			t.Fatalf("unexpected trigger requirement: %#v", r)
		}
	}

	// 2. Revoked, unknown, or invalid kind/execution_token_id fails closed at middleware authorization.
	for _, badBody := range []string{
		`{"name":"bad","kind":"schedule","cron_expr":"* * * * *","app_slug":"a","entry_name":"b","execution_token_id":"` + revokedTokenID.String() + `"}`,
		`{"name":"bad","kind":"schedule","cron_expr":"* * * * *","app_slug":"a","entry_name":"b","execution_token_id":"` + uuid.NewString() + `"}`,
		`{"name":"bad","kind":"schedule","cron_expr":"* * * * *","app_slug":"a","entry_name":"b","execution_token_id":"not-a-uuid"}`,
		`{"name":"bad","kind":"schedule","cron_expr":"* * * * *","app_slug":"a","entry_name":"b","execution_token_id":""}`,
		`{"name":"bad","kind":"unknown","app_slug":"a","entry_name":"b","execution_token_id":"` + activeTokenID.String() + `"}`,
		`{"name":"bad","app_slug":"a","entry_name":"b","execution_token_id":"` + activeTokenID.String() + `"}`,
	} {
		badReq := httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(badBody))
		badReq = badReq.WithContext(accesscontrol.ContextWithActor(badReq.Context(), actor))
		// Malformed or unauthorized trigger write payloads must always fail closed.
		if _, _, ok := resolveControlRESTPolicy(badReq, resolver); ok {
			t.Fatalf("POST /v1/triggers with body=%s must fail closed", badBody)
		}
	}

	// 3. Cross-bucket webhook trigger (Bucket A webhook + Bucket B token) enforces bucket.webhooks.subscribe on Bucket A
	// in addition to bucket.use on Bucket B, preventing cross-bucket webhook subscription bypasses.
	bucketA, bucketB := uuid.New(), uuid.New()
	crossBucketWebhookID, sameBucketWebhookID := uuid.New(), uuid.New()
	bucketBTokenID := uuid.New()
	crossStore := &policyLookupStoreStub{
		controlRequirementStoreStub: &controlRequirementStoreStub{},
		tokens: map[uuid.UUID]store.ExecutionToken{
			bucketBTokenID: {
				ID:              bucketBTokenID,
				Name:            "bucket-b-token",
				DefaultBucketID: &bucketB,
			},
		},
		webhooks: map[uuid.UUID]store.BucketWebhook{
			crossBucketWebhookID: {ID: crossBucketWebhookID, BucketID: bucketA},
			sameBucketWebhookID:  {ID: sameBucketWebhookID, BucketID: bucketB},
		},
	}
	crossResolver := newControlRequirementResolver(crossStore, nil)

	crossBody := `{"name":"cross-hook","kind":"webhook","bucket_webhook_id":"` + crossBucketWebhookID.String() + `","event_name":"invoice.paid","app_slug":"billing-ops","entry_name":"refundInvoice","execution_token_id":"` + bucketBTokenID.String() + `"}`
	crossReq := httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(crossBody))
	crossReq = crossReq.WithContext(accesscontrol.ContextWithActor(crossReq.Context(), actor))
	crossReqs, _, ok := resolveControlRESTPolicy(crossReq, crossResolver)
	// Policy resolution must succeed and include Bucket A webhook subscription + Bucket B outbound use + workspace token.manage.
	if !ok {
		t.Fatal("cross-bucket webhook trigger failed policy resolution")
	}
	wantCross := map[accesscontrol.Requirement]bool{
		{Permission: accesscontrol.PermissionTokenManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}}:      true,
		{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketB}}:               true,
		{Permission: accesscontrol.PermissionBucketWebhooksSubscribe, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketA}}: true,
	}
	// Exact set match ensures Bucket A webhook subscription is strictly required alongside Bucket B outbound use.
	if len(crossReqs) != len(wantCross) {
		t.Fatalf("cross-bucket requirements count = %d, want %d: %#v", len(crossReqs), len(wantCross), crossReqs)
	}
	for _, r := range crossReqs {
		// Every resolved requirement must match the expected cross-bucket policy set.
		if !wantCross[r] {
			t.Fatalf("unexpected cross-bucket requirement: %#v", r)
		}
	}

	// Same-bucket webhook trigger (Bucket B webhook + Bucket B token) does not duplicate bucket.webhooks.subscribe over bucket.use.
	sameBody := `{"name":"same-hook","kind":"webhook","bucket_webhook_id":"` + sameBucketWebhookID.String() + `","event_name":"invoice.paid","app_slug":"billing-ops","entry_name":"refundInvoice","execution_token_id":"` + bucketBTokenID.String() + `"}`
	sameReq := httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(sameBody))
	sameReq = sameReq.WithContext(accesscontrol.ContextWithActor(sameReq.Context(), actor))
	sameReqs, _, ok := resolveControlRESTPolicy(sameReq, crossResolver)
	// Same-bucket webhook triggers only require token.manage and bucket.use on Bucket B.
	if !ok || len(sameReqs) != 2 {
		t.Fatalf("same-bucket webhook trigger requirements = %#v (ok=%v), want 2", sameReqs, ok)
	}

	// Missing, malformed, or unknown bucket_webhook_id on kind="webhook" must fail closed.
	for _, badWH := range []string{
		`{"name":"missing-hook","kind":"webhook","event_name":"invoice.paid","app_slug":"billing-ops","entry_name":"refundInvoice","execution_token_id":"` + bucketBTokenID.String() + `"}`,
		`{"name":"nil-hook","kind":"webhook","bucket_webhook_id":"00000000-0000-0000-0000-000000000000","event_name":"invoice.paid","app_slug":"billing-ops","entry_name":"refundInvoice","execution_token_id":"` + bucketBTokenID.String() + `"}`,
		`{"name":"unknown-hook","kind":"webhook","bucket_webhook_id":"` + uuid.NewString() + `","event_name":"invoice.paid","app_slug":"billing-ops","entry_name":"refundInvoice","execution_token_id":"` + bucketBTokenID.String() + `"}`,
	} {
		badWHReq := httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(badWH))
		badWHReq = badWHReq.WithContext(accesscontrol.ContextWithActor(badWHReq.Context(), actor))
		// Every webhook trigger lacking a valid persisted bucket_webhook_id must fail closed.
		if _, _, ok := resolveControlRESTPolicy(badWHReq, crossResolver); ok {
			t.Fatalf("POST /v1/triggers webhook with body=%s must fail closed", badWH)
		}
	}

	// 4. Bucket-owned webhook routes resolve exact bucket-scoped bucket.read and bucket.manage requirements.
	bucketID := uuid.New()
	webhookID := uuid.New()
	for _, tc := range []struct {
		method string
		path   string
		perm   accesscontrol.Permission
	}{
		{http.MethodGet, "/v1/buckets/" + bucketID.String() + "/webhooks", accesscontrol.PermissionBucketRead},
		{http.MethodPost, "/v1/buckets/" + bucketID.String() + "/webhooks", accesscontrol.PermissionBucketManage},
		{http.MethodDelete, "/v1/buckets/" + bucketID.String() + "/webhooks/" + webhookID.String(), accesscontrol.PermissionBucketManage},
	} {
		whReq := httptest.NewRequest(tc.method, tc.path, nil)
		whReq = whReq.WithContext(accesscontrol.ContextWithActor(whReq.Context(), actor))
		whReqs, _, ok := resolveControlRESTPolicy(whReq, resolver)
		if !ok || len(whReqs) != 1 || whReqs[0].Permission != tc.perm || whReqs[0].Resource.Type != accesscontrol.ResourceBucket || whReqs[0].Resource.ID != bucketID {
			t.Fatalf("%s %s requirements = %#v (ok=%v), want %s on bucket %s", tc.method, tc.path, whReqs, ok, tc.perm, bucketID)
		}
	}
}
