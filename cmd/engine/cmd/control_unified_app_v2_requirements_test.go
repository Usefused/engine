package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/api"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
)

// makeTestManifestV2JSON builds a strictly valid Manifest v2 JSON document covering service-backed,
// useApp-only, and pure-function Unified App test fixtures.
func makeTestManifestV2JSON(t *testing.T, serviceID uuid.UUID, depFamilyID uuid.UUID) json.RawMessage {
	t.Helper()

	services := []api.ManifestV2ServiceBinding{}
	operations := []api.ManifestV2OperationPin{}
	apps := []api.ManifestV2AppDependency{}
	directOps := []string{}
	calledApps := []string{}

	// Populate a service binding and pinned operation when testing service-backed Manifest v2 plans.
	if serviceID != uuid.Nil {
		services = append(services, api.ManifestV2ServiceBinding{
			LocalID:          "stripe",
			ServiceKey:       "stripe",
			ServiceID:        serviceID.String(),
			ServiceVersionID: uuid.NewString(),
			ContractDigest:   "sha256:svc-digest",
		})
		operations = append(operations, api.ManifestV2OperationPin{
			ID:               "op_1",
			ServiceLocalID:   "stripe",
			Service:          "stripe",
			Operation:        "listInvoices",
			StableKey:        "GET /v1/invoices",
			ServiceID:        serviceID.String(),
			ServiceVersionID: services[0].ServiceVersionID,
			EndpointID:       uuid.NewString(),
			Protocol:         "rest",
			ContractDigest:   "sha256:op-digest",
		})
		directOps = append(directOps, "op_1")
	}

	// Populate a cross-app dependency when testing useApp(...) Manifest v2 plans.
	if depFamilyID != uuid.Nil {
		apps = append(apps, api.ManifestV2AppDependency{
			LocalID:           "checkout",
			Name:              "checkout",
			TargetFamilyID:    depFamilyID.String(),
			VersionConstraint: "1.0.0",
			ContractDigest:    "sha256:app-digest",
			CalledExports:     []string{"createOrder"},
		})
		calledApps = append(calledApps, "checkout.createOrder")
	}

	manifest := api.UnifiedAppManifestV2{
		SchemaVersion: api.UnifiedAppManifestV2SchemaVersion,
		App: api.ManifestV2AppMetadata{
			Name:             "billing-ops",
			Version:          "1.0.0",
			SourceSetDigest:  "sha256:source-digest",
			CompilerRevision: "fused-compiler-v2",
		},
		Services:   services,
		Operations: operations,
		Apps:       apps,
		Entries: []api.ManifestV2EntryDefinition{{
			ID:                     "entry_main",
			Kind:                   "function",
			HandlerID:              "handler_main",
			InputSchema:            map[string]any{"type": "object"},
			OutputSchema:           map[string]any{"type": "object"},
			Idempotency:            "off",
			DirectOperationIds:     directOps,
			TransitiveOperationIds: []string{},
			CalledAppExports:       calledApps,
			ApprovedEntryCalls:     []string{},
			SourceSpan:             api.ManifestV2SourceSpan{File: "fused/apps/billing-ops.ts", Line: 1, Column: 1},
		}},
		Exports:   map[string]string{"run": "entry_main"},
		Triggers:  []api.ManifestV2TriggerBinding{},
		Lifecycle: []api.ManifestV2LifecycleBinding{},
		Delivery: api.ManifestV2DeliveryConfig{
			Rest:                 true,
			PublicContractDigest: "sha256:public-digest",
		},
	}

	raw, err := json.Marshal(manifest)
	// Fixture serialization must succeed before asserting authorization behavior.
	if err != nil {
		t.Fatalf("marshal manifest v2 fixture: %v", err)
	}
	// Prove the fixture itself satisfies the production Manifest v2 contract parser.
	if _, err := api.ParseUnifiedAppManifestV2(raw); err != nil {
		t.Fatalf("manifest v2 fixture failed ParseUnifiedAppManifestV2: %v", err)
	}
	return raw
}

// serveControlMiddlewareRequest runs one HTTP request through controlAuthorizationMiddleware
// and captures status code, downstream execution count, restored request body, and bound plan revision.
func serveControlMiddlewareRequest(
	t *testing.T,
	resolver controlRequirementResolver,
	actor accesscontrol.Actor,
	method string,
	path string,
	body string,
) (int, int, string, int, bool) {
	t.Helper()

	calls := 0
	var restoredBody string
	var boundRevision int
	var hasRevision bool

	// Downstream probe verifies middleware restored the exact request body and bound any authorized plan revision.
	handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{}, resolver)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		restoredBody = string(raw)
		boundRevision, hasRevision = api.AuthorizedPlanRevisionFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))

	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response.Code, calls, restoredBody, boundRevision, hasRevision
}

// TestUnifiedAppProjectPlanMiddlewareAuthorization verifies Fused-as-Code v2 { project } plan envelopes
// pass middleware for authorized callers (with or without config_key) and fail closed on unauthorized or malformed inputs.
func TestUnifiedAppProjectPlanMiddlewareAuthorization(t *testing.T) {
	workspaceID := uuid.New()
	accountID := uuid.New()
	existingAppID := uuid.New()
	existingFamilyID := uuid.New()

	owner := workspaceRoleActor(t, workspaceID, accesscontrol.RoleOwner)
	owner.AccountID = accountID
	viewer := workspaceRoleActor(t, workspaceID, accesscontrol.RoleViewer)
	viewer.AccountID = accountID
	creator := actorWithGrants(t, workspaceID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppCreate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	})
	creator.AccountID = accountID
	sdkOnlyCreator := actorWithGrants(t, workspaceID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppSDKCreate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	})
	sdkOnlyCreator.AccountID = accountID
	familyManager := actorWithGrants(t, workspaceID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: existingFamilyID},
	})
	familyManager.AccountID = accountID

	withKeyBody := `{"config_key":"unified_app:billing-ops:1.0.0","project":{"version":2,"entry_path":"fused/apps/billing-ops.ts","files":[{"path":"fused/apps/billing-ops.ts","content":"export default {};"}]}}`
	withoutKeyBody := `{"project":{"version":2,"entry_path":"fused/apps/billing-ops.ts","files":[{"path":"fused/apps/billing-ops.ts","content":"export default {};"}]}}`
	withNullConfigBody := `{"config_key":"unified_app:billing-ops:1.0.0","config":null,"project":{"version":2,"entry_path":"fused/apps/billing-ops.ts","files":[{"path":"fused/apps/billing-ops.ts","content":"export default {};"}]}}`

	stores := &controlRequirementStoreStub{
		apps: map[uuid.UUID]store.App{
			existingAppID: {AppID: existingAppID, AppFamilyID: existingFamilyID, AccountID: accountID},
		},
		families: map[uuid.UUID]store.AppFamily{
			existingFamilyID: {AppFamilyID: existingFamilyID, AccountID: accountID, Kind: store.AppKindUnifiedApp},
		},
	}

	t.Run("new app with and without config_key allows owner and unified_app creator", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			actor accesscontrol.Actor
			body  string
		}{
			{name: "owner with config_key", actor: owner, body: withKeyBody},
			{name: "creator with config_key", actor: creator, body: withKeyBody},
			{name: "owner without config_key", actor: owner, body: withoutKeyBody},
			{name: "creator without config_key", actor: creator, body: withoutKeyBody},
			{name: "creator with explicit null config", actor: creator, body: withNullConfigBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				configStore := &controlConfigRepositoryStub{}
				resolver := newControlRequirementResolver(stores, configStore)
				status, calls, restored, _, _ := serveControlMiddlewareRequest(t, resolver, tc.actor, http.MethodPost, "/unified-app-config/plan", tc.body)
				// Authorized v2 project plans must reach UnifiedAppConfigPlanHandler with the original body intact.
				if status != http.StatusNoContent || calls != 1 || restored != tc.body {
					t.Fatalf("status/calls/restored = %d/%d/%q, want 204/1/%q", status, calls, restored, tc.body)
				}
			})
		}
	})

	t.Run("existing config_key requires family manage authority", func(t *testing.T) {
		configStore := &controlConfigRepositoryStub{
			state: &store.ConfigState{LatestResourceID: &existingAppID},
		}
		resolver := newControlRequirementResolver(stores, configStore)

		// Family manager and Owner must pass middleware when replanning an existing Unified App config_key.
		for _, allowed := range []accesscontrol.Actor{owner, familyManager} {
			status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, allowed, http.MethodPost, "/unified-app-config/plan", withKeyBody)
			if status != http.StatusNoContent || calls != 1 {
				t.Fatalf("existing-family allowed status/calls = %d/%d, want 204/1", status, calls)
			}
		}
		// Create-only caller without manage on the existing family must be denied before reaching the compiler.
		status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, creator, http.MethodPost, "/unified-app-config/plan", withKeyBody)
		if status != http.StatusForbidden || calls != 0 {
			t.Fatalf("create-only on existing family status/calls = %d/%d, want 403/0", status, calls)
		}
	})

	t.Run("unauthorized actors fail closed with 403", func(t *testing.T) {
		resolver := newControlRequirementResolver(stores, &controlConfigRepositoryStub{})
		nilWorkspaceActor := owner
		nilWorkspaceActor.WorkspaceID = uuid.Nil
		for _, tc := range []struct {
			name  string
			actor accesscontrol.Actor
			body  string
		}{
			{name: "viewer with config_key", actor: viewer, body: withKeyBody},
			{name: "viewer without config_key", actor: viewer, body: withoutKeyBody},
			{name: "sdk-only creator with config_key", actor: sdkOnlyCreator, body: withKeyBody},
			{name: "sdk-only creator without config_key", actor: sdkOnlyCreator, body: withoutKeyBody},
			{name: "nil workspace with config_key", actor: nilWorkspaceActor, body: withKeyBody},
			{name: "nil workspace without config_key", actor: nilWorkspaceActor, body: withoutKeyBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, tc.actor, http.MethodPost, "/unified-app-config/plan", tc.body)
				// Missing app.unified_app.create or workspace scope must stop before the handler runs.
				if status != http.StatusForbidden || calls != 0 {
					t.Fatalf("unauthorized status/calls = %d/%d, want 403/0", status, calls)
				}
			})
		}
	})

	t.Run("malformed project, mixed config+project, and non-unified-app routes fail closed", func(t *testing.T) {
		resolver := newControlRequirementResolver(stores, &controlConfigRepositoryStub{})
		for _, tc := range []struct {
			name string
			path string
			body string
		}{
			{name: "both config and project", path: "/unified-app-config/plan", body: `{"config_key":"unified_app:billing-ops:1.0.0","config":{"kind":"unified_app","bucket":"default","services":{"stripe":{"version":"1"}}},"project":{"version":2,"entry_path":"fused/apps/billing-ops.ts"}}`},
			{name: "project is empty object", path: "/unified-app-config/plan", body: `{"config_key":"unified_app:billing-ops:1.0.0","project":{}}`},
			{name: "project is string", path: "/unified-app-config/plan", body: `{"config_key":"unified_app:billing-ops:1.0.0","project":"invalid"}`},
			{name: "project is array", path: "/unified-app-config/plan", body: `{"config_key":"unified_app:billing-ops:1.0.0","project":[]}`},
			{name: "project is number", path: "/unified-app-config/plan", body: `{"config_key":"unified_app:billing-ops:1.0.0","project":2}`},
			{name: "project is null without config", path: "/unified-app-config/plan", body: `{"config_key":"unified_app:billing-ops:1.0.0","project":null}`},
			{name: "invalid JSON body", path: "/unified-app-config/plan", body: `{"project":{`},
			{name: "project rejected on sdk-config/plan", path: "/sdk-config/plan", body: withKeyBody},
			{name: "project rejected on mcp-config/plan", path: "/mcp-config/plan", body: withKeyBody},
			{name: "project rejected on webhook-config/plan", path: "/webhook-config/plan", body: withKeyBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, owner, http.MethodPost, tc.path, tc.body)
				// Ambiguous, malformed, or misrouted v2 project payloads must fail closed even for Workspace Owners.
				if status != http.StatusForbidden || calls != 0 {
					t.Fatalf("invalid payload status/calls = %d/%d, want 403/0", status, calls)
				}
			})
		}
	})
}

// TestUnifiedAppManifestV2ApplyAndPlanActionsAuthorization proves Manifest v2 Unified App plans
// pass apply and plan-action middleware for both Owners and narrow-operation-grant principals
// (without coarse service.consume), permit pure-function and useApp-only apps, and still enforce
// bucket.use, app.unified_app.use, create/manage authority, and v1 strictness.
func TestUnifiedAppManifestV2ApplyAndPlanActionsAuthorization(t *testing.T) {
	workspaceID := uuid.New()
	serviceID := uuid.New()
	bucketID := uuid.New()
	depFamilyID := uuid.New()
	depAppID := uuid.New()

	owner := workspaceRoleActor(t, workspaceID, accesscontrol.RoleOwner)
	narrowOpGrantPrincipal := actorWithGrants(t, workspaceID,
		accesscontrol.Grant{Permission: accesscontrol.PermissionAppUnifiedAppCreate, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
	)
	noBucketPrincipal := actorWithGrants(t, workspaceID,
		accesscontrol.Grant{Permission: accesscontrol.PermissionAppUnifiedAppCreate, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
	)
	noCreatePrincipal := actorWithGrants(t, workspaceID,
		accesscontrol.Grant{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
	)

	// buildV2Plan builds a persisted Manifest v2 Unified App plan matching persistProjectPlan's JSON layout.
	buildV2Plan := func(planBucketID uuid.UUID, selections []map[string]any, unifiedApps []models.UnifiedAppBinding, manifestRaw json.RawMessage) *store.ConfigPlan {
		resolved, err := json.Marshal(map[string]any{
			"bucket_id":         planBucketID,
			"selections":        selections,
			"unified_apps":      unifiedApps,
			"approval_revision": 7,
			"execution_bundle": map[string]any{
				"digest":    "sha256:bundle-digest",
				"bundle_js": "export default {};",
				"manifest":  manifestRaw,
			},
		})
		// Fail setup immediately if fixture marshaling errors.
		if err != nil {
			t.Fatalf("marshal v2 resolved payload: %v", err)
		}
		return &store.ConfigPlan{
			ID:              uuid.New(),
			ConfigKey:       "unified_app:billing-ops:1.0.0",
			ConfigType:      store.ConfigTypeUnifiedApp,
			Revision:        5,
			DesiredState:    []byte(`{"apiVersion":"fused/v2","kind":"unified_app","name":"billing-ops","version":"1.0.0"}`),
			ResolvedPayload: resolved,
		}
	}

	t.Run("service-backed Manifest v2 plan admits owner and narrow operation-grant principal without service.consume", func(t *testing.T) {
		plan := buildV2Plan(bucketID, []map[string]any{{"service_id": serviceID}}, nil, makeTestManifestV2JSON(t, serviceID, uuid.Nil))
		resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{plan: plan})
		applyBody := `{"plan_id":"` + plan.ID.String() + `"}`

		for _, tc := range []struct {
			name        string
			actor       accesscontrol.Actor
			wantAllowed bool
		}{
			{name: "owner", actor: owner, wantAllowed: true},
			{name: "narrow operation-grant principal without service.consume", actor: narrowOpGrantPrincipal, wantAllowed: true},
			{name: "missing bucket.use denied", actor: noBucketPrincipal, wantAllowed: false},
			{name: "missing app.unified_app.create denied", actor: noCreatePrincipal, wantAllowed: false},
		} {
			t.Run("apply/"+tc.name, func(t *testing.T) {
				status, calls, _, rev, hasRev := serveControlMiddlewareRequest(t, resolver, tc.actor, http.MethodPost, "/unified-app-config/apply", applyBody)
				// Allowed apply calls must bind the exact inspected plan revision before reaching the handler.
				if tc.wantAllowed {
					if status != http.StatusNoContent || calls != 1 || !hasRev || rev != 5 {
						t.Fatalf("allowed apply status/calls/rev/hasRev = %d/%d/%d/%v, want 204/1/5/true", status, calls, rev, hasRev)
					}
					return
				}
				// Missing bucket.use or app create authority must block apply at middleware before touching the handler.
				if status != http.StatusForbidden || calls != 0 {
					t.Fatalf("denied apply status/calls = %d/%d, want 403/0", status, calls)
				}
			})
			t.Run("plan-actions/"+tc.name, func(t *testing.T) {
				status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, tc.actor, http.MethodPatch, "/config/plans/"+plan.ID.String()+"/actions", `{"actions":[]}`)
				// Plan action edits share storedDesiredConfigSelectionRequirements and must follow the exact same decision.
				if tc.wantAllowed {
					if status != http.StatusNoContent || calls != 1 {
						t.Fatalf("allowed plan-actions status/calls = %d/%d, want 204/1", status, calls)
					}
					return
				}
				// Missing bucket.use or app create authority must block plan-action edits before reaching the handler.
				if status != http.StatusForbidden || calls != 0 {
					t.Fatalf("denied plan-actions status/calls = %d/%d, want 403/0", status, calls)
				}
			})
		}
	})

	t.Run("existing-family Manifest v2 update apply requires family manage + bucket.use without service.consume", func(t *testing.T) {
		accountID := uuid.New()
		existingAppID := uuid.New()
		existingFamilyID := uuid.New()
		plan := buildV2Plan(bucketID, []map[string]any{{"service_id": serviceID}}, nil, makeTestManifestV2JSON(t, serviceID, uuid.Nil))
		plan.BaseGeneration = 2
		stores := &controlRequirementStoreStub{
			apps: map[uuid.UUID]store.App{
				existingAppID: {AppID: existingAppID, AppFamilyID: existingFamilyID, AccountID: accountID},
			},
			families: map[uuid.UUID]store.AppFamily{
				existingFamilyID: {AppFamilyID: existingFamilyID, AccountID: accountID, Kind: store.AppKindUnifiedApp},
			},
		}
		configStore := &controlConfigRepositoryStub{
			plan:  plan,
			state: &store.ConfigState{LatestResourceID: &existingAppID},
		}
		resolver := newControlRequirementResolver(stores, configStore)
		applyBody := `{"plan_id":"` + plan.ID.String() + `"}`

		familyManager := actorWithGrants(t, workspaceID,
			accesscontrol.Grant{Permission: accesscontrol.PermissionAppUnifiedAppManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: existingFamilyID}},
			accesscontrol.Grant{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
		)
		// Family manager with narrow operation grants (no coarse service.consume) must pass apply middleware.
		status, calls, _, rev, hasRev := serveControlMiddlewareRequest(t, resolver, familyManager, http.MethodPost, "/unified-app-config/apply", applyBody)
		if status != http.StatusNoContent || calls != 1 || !hasRev || rev != 5 {
			t.Fatalf("family manager apply status/calls/rev/hasRev = %d/%d/%d/%v, want 204/1/5/true", status, calls, rev, hasRev)
		}
		// Create-only caller without manage on the existing family must be denied.
		status, calls, _, _, _ = serveControlMiddlewareRequest(t, resolver, narrowOpGrantPrincipal, http.MethodPost, "/unified-app-config/apply", applyBody)
		if status != http.StatusForbidden || calls != 0 {
			t.Fatalf("create-only on existing family apply status/calls = %d/%d, want 403/0", status, calls)
		}
	})

	t.Run("useApp-only Manifest v2 plan without services or bucket enforces app.unified_app.use", func(t *testing.T) {
		depBinding := []models.UnifiedAppBinding{{
			Alias: "checkout", Name: "checkout", Version: "1.0.0", AppID: depAppID, AppFamilyID: depFamilyID,
		}}
		useAppActor := actorWithGrants(t, workspaceID,
			accesscontrol.Grant{Permission: accesscontrol.PermissionAppUnifiedAppCreate, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
			accesscontrol.Grant{Permission: accesscontrol.PermissionAppUnifiedAppUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: depFamilyID}},
		)
		for _, tc := range []struct {
			name     string
			bindings []models.UnifiedAppBinding
		}{
			{name: "with unified_apps bindings and manifest.Apps", bindings: depBinding},
			{name: "with manifest.Apps only", bindings: nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				plan := buildV2Plan(uuid.Nil, []map[string]any{}, tc.bindings, makeTestManifestV2JSON(t, uuid.Nil, depFamilyID))
				resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{plan: plan})
				applyBody := `{"plan_id":"` + plan.ID.String() + `"}`

				// Actor with create + app.unified_app.use must succeed even with zero services and no bucket.
				status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, useAppActor, http.MethodPost, "/unified-app-config/apply", applyBody)
				if status != http.StatusNoContent || calls != 1 {
					t.Fatalf("useApp allowed status/calls = %d/%d, want 204/1", status, calls)
				}
				// Withholding app.unified_app.use must fail closed at middleware.
				status, calls, _, _, _ = serveControlMiddlewareRequest(t, resolver, noBucketPrincipal, http.MethodPost, "/unified-app-config/apply", applyBody)
				if status != http.StatusForbidden || calls != 0 {
					t.Fatalf("missing app.unified_app.use status/calls = %d/%d, want 403/0", status, calls)
				}
			})
		}
	})

	t.Run("pure-function Manifest v2 plan passes without services or bucket", func(t *testing.T) {
		plan := buildV2Plan(uuid.Nil, []map[string]any{}, nil, makeTestManifestV2JSON(t, uuid.Nil, uuid.Nil))
		resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{plan: plan})
		applyBody := `{"plan_id":"` + plan.ID.String() + `"}`

		// Pure-function Manifest v2 app requires only create authority when bucketless.
		status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, noBucketPrincipal, http.MethodPost, "/unified-app-config/apply", applyBody)
		if status != http.StatusNoContent || calls != 1 {
			t.Fatalf("pure-function allowed status/calls = %d/%d, want 204/1", status, calls)
		}
		// Unauthorized caller without app.unified_app.create is still denied.
		status, calls, _, _, _ = serveControlMiddlewareRequest(t, resolver, noCreatePrincipal, http.MethodPost, "/unified-app-config/apply", applyBody)
		if status != http.StatusForbidden || calls != 0 {
			t.Fatalf("pure-function unauthorized status/calls = %d/%d, want 403/0", status, calls)
		}
	})

	t.Run("malformed Manifest v2 or missing bucket on service-backed Manifest v2 fails closed", func(t *testing.T) {
		serviceDeclaredOnlyManifest, err := json.Marshal(api.UnifiedAppManifestV2{
			SchemaVersion: api.UnifiedAppManifestV2SchemaVersion,
			App: api.ManifestV2AppMetadata{
				Name: "billing-ops", Version: "1.0.0", SourceSetDigest: "sha256:source-digest", CompilerRevision: "fused-compiler-v2",
			},
			Services: []api.ManifestV2ServiceBinding{{
				LocalID: "stripe", ServiceKey: "stripe", ServiceID: serviceID.String(), ServiceVersionID: uuid.NewString(), ContractDigest: "sha256:svc-digest",
			}},
			Operations: []api.ManifestV2OperationPin{},
			Apps:       []api.ManifestV2AppDependency{},
			Entries: []api.ManifestV2EntryDefinition{{
				ID: "entry_main", Kind: "function", HandlerID: "handler_main",
				InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
				Idempotency: "off", DirectOperationIds: []string{}, TransitiveOperationIds: []string{},
				CalledAppExports: []string{}, ApprovedEntryCalls: []string{},
				SourceSpan: api.ManifestV2SourceSpan{File: "fused/apps/billing-ops.ts", Line: 1, Column: 1},
			}},
			Exports:   map[string]string{"run": "entry_main"},
			Triggers:  []api.ManifestV2TriggerBinding{},
			Lifecycle: []api.ManifestV2LifecycleBinding{},
			Delivery:  api.ManifestV2DeliveryConfig{Rest: true, PublicContractDigest: "sha256:public-digest"},
		})
		// Fail setup immediately if the service-declared manifest fixture cannot serialize.
		if err != nil {
			t.Fatalf("marshal service-declared manifest v2 fixture: %v", err)
		}
		for _, tc := range []struct {
			name string
			plan *store.ConfigPlan
		}{
			{
				name: "service-backed v2 plan without bucket_id",
				plan: buildV2Plan(uuid.Nil, []map[string]any{{"service_id": serviceID}}, nil, makeTestManifestV2JSON(t, serviceID, uuid.Nil)),
			},
			{
				name: "manifest.Services declared without bucket_id",
				plan: buildV2Plan(uuid.Nil, []map[string]any{}, nil, serviceDeclaredOnlyManifest),
			},
			{
				name: "service-backed v2 plan with nil service_id",
				plan: buildV2Plan(bucketID, []map[string]any{{"service_id": uuid.Nil}}, nil, makeTestManifestV2JSON(t, serviceID, uuid.Nil)),
			},
			{
				name: "malformed schemaVersion 2 manifest",
				plan: buildV2Plan(bucketID, []map[string]any{{"service_id": serviceID}}, nil, json.RawMessage(`{"schemaVersion":2,"app":{}}`)),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{plan: tc.plan})
				status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, owner, http.MethodPost, "/unified-app-config/apply", `{"plan_id":"`+tc.plan.ID.String()+`"}`)
				// Corrupt or incomplete Manifest v2 plans must fail closed even for Workspace Owners.
				if status != http.StatusForbidden || calls != 0 {
					t.Fatalf("corrupt v2 plan status/calls = %d/%d, want 403/0", status, calls)
				}
			})
		}
	})

	t.Run("legacy v1 SDK, MCP, webhook, and v1 Unified App plans retain coarse service.consume strictness", func(t *testing.T) {
		requiredWebhookPerms, err := accesscontrol.MarshalRequiredPermissions([]accesscontrol.Requirement{
			{Permission: accesscontrol.PermissionServiceConsume, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: serviceID}},
			{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
		})
		// Fail test setup if canonical permission marshaling fails.
		if err != nil {
			t.Fatalf("marshal webhook permissions: %v", err)
		}
		for _, tc := range []struct {
			name       string
			path       string
			configType store.ConfigType
			createPerm accesscontrol.Permission
			payload    []byte
			desired    []byte
		}{
			{
				name:       "sdk",
				path:       "/sdk-config/apply",
				configType: store.ConfigTypeSDK,
				createPerm: accesscontrol.PermissionAppSDKCreate,
				payload:    []byte(`{"bucket_id":"` + bucketID.String() + `","selections":[{"service_id":"` + serviceID.String() + `"}]}`),
				desired:    []byte(`{"kind":"sdk"}`),
			},
			{
				name:       "mcp",
				path:       "/mcp-config/apply",
				configType: store.ConfigTypeMCP,
				createPerm: accesscontrol.PermissionAppMCPCreate,
				payload:    []byte(`{"bucket_id":"` + bucketID.String() + `","selections":[{"service_id":"` + serviceID.String() + `"}]}`),
				desired:    []byte(`{"kind":"mcp"}`),
			},
			{
				name:       "webhook",
				path:       "/webhook-config/apply",
				configType: store.ConfigTypeWebhook,
				createPerm: accesscontrol.PermissionAppWebhookCreate,
				payload:    []byte(`{}`),
				desired:    []byte(`{"kind":"webhook"}`),
			},
			{
				name:       "v1 unified_app without manifest v2",
				path:       "/unified-app-config/apply",
				configType: store.ConfigTypeUnifiedApp,
				createPerm: accesscontrol.PermissionAppUnifiedAppCreate,
				payload:    []byte(`{"bucket_id":"` + bucketID.String() + `","selections":[{"service_id":"` + serviceID.String() + `"}],"execution_bundle":{"digest":"sha256:v1","bundle_js":"export default {};","manifest":{"schemaVersion":1}}}`),
				desired:    []byte(`{"kind":"unified_app"}`),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				plan := &store.ConfigPlan{
					ID:                  uuid.New(),
					ConfigKey:           string(tc.configType) + ":legacy:1.0.0",
					ConfigType:          tc.configType,
					Revision:            2,
					DesiredState:        tc.desired,
					ResolvedPayload:     tc.payload,
					RequiredPermissions: requiredWebhookPerms,
				}
				resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{plan: plan})
				withoutServiceConsume := actorWithGrants(t, workspaceID,
					accesscontrol.Grant{Permission: tc.createPerm, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
					accesscontrol.Grant{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
				)
				status, calls, _, _, _ := serveControlMiddlewareRequest(t, resolver, withoutServiceConsume, http.MethodPost, tc.path, `{"plan_id":"`+plan.ID.String()+`"}`)
				// Non-v2 plans must keep requiring coarse service.consume at middleware.
				if status != http.StatusForbidden || calls != 0 {
					t.Fatalf("legacy %s without service.consume status/calls = %d/%d, want 403/0", tc.name, status, calls)
				}
			})
		}
	})
}

// TestPublishedServiceExtensionRoutesMiddlewareAuthorization confirms /services/plan, /services/publish,
// and /services/published enforce catalogue.manage / catalogue.read cleanly at the control middleware boundary.
func TestPublishedServiceExtensionRoutesMiddlewareAuthorization(t *testing.T) {
	workspaceID := uuid.New()
	resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{})
	owner := workspaceRoleActor(t, workspaceID, accesscontrol.RoleOwner)
	viewer := workspaceRoleActor(t, workspaceID, accesscontrol.RoleViewer)
	noGrants := actorWithGrants(t, workspaceID)

	for _, tc := range []struct {
		name        string
		method      string
		path        string
		body        string
		actor       accesscontrol.Actor
		wantAllowed bool
	}{
		{name: "owner plan", method: http.MethodPost, path: "/services/plan", body: `{"project":{"version":2}}`, actor: owner, wantAllowed: true},
		{name: "viewer plan denied", method: http.MethodPost, path: "/services/plan", body: `{"project":{"version":2}}`, actor: viewer, wantAllowed: false},
		{name: "owner publish", method: http.MethodPost, path: "/services/publish", body: `{"project":{"version":2}}`, actor: owner, wantAllowed: true},
		{name: "viewer publish denied", method: http.MethodPost, path: "/services/publish", body: `{"project":{"version":2}}`, actor: viewer, wantAllowed: false},
		{name: "viewer list published", method: http.MethodGet, path: "/services/published", actor: viewer, wantAllowed: true},
		{name: "no-grants list published denied", method: http.MethodGet, path: "/services/published", actor: noGrants, wantAllowed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, calls, restored, _, _ := serveControlMiddlewareRequest(t, resolver, tc.actor, tc.method, tc.path, tc.body)
			// Allowed published-service routes must forward untouched request bodies to their handlers.
			if tc.wantAllowed {
				if status != http.StatusNoContent || calls != 1 || restored != tc.body {
					t.Fatalf("allowed status/calls/body = %d/%d/%q, want 204/1/%q", status, calls, restored, tc.body)
				}
				return
			}
			// Missing catalogue permissions must fail closed before reaching published-service handlers.
			if status != http.StatusForbidden || calls != 0 {
				t.Fatalf("denied status/calls = %d/%d, want 403/0", status, calls)
			}
		})
	}
}
