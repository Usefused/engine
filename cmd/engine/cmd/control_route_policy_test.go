package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
)

func TestControlRESTPolicyManifestIsValid(t *testing.T) {
	if err := validateControlRESTPolicies(); err != nil {
		t.Fatal(err)
	}
}

// TestDiscoveryV1ControlRoutesReplaceLegacyMutationSurface keeps Engine's
// fail-closed proxy policy synchronized with Registry's breaking protocol.
func TestDiscoveryV1ControlRoutesReplaceLegacyMutationSurface(t *testing.T) {
	current := map[string]accesscontrol.Permission{
		http.MethodPost + " /integrations/session/{session_id}/actions":       accesscontrol.PermissionCatalogueImport,
		http.MethodGet + " /integrations/session/{session_id}/review-summary": accesscontrol.PermissionCatalogueRead,
	}
	manifest := make(map[string]controlRoutePolicy, len(controlRESTPolicies))
	for _, policy := range controlRESTPolicies {
		manifest[policy.method+" "+policy.pattern] = policy
	}
	for route, permission := range current {
		policy, found := manifest[route]
		if !found || len(policy.requirements) != 1 || policy.requirements[0].permission != permission {
			t.Fatalf("discovery policy %s = %#v, want workspace %s", route, policy.requirements, permission)
		}
	}
	for _, retired := range []string{
		http.MethodPost + " /integrations/respond",
		http.MethodPost + " /integrations/session/{session_id}/recover",
		http.MethodPost + " /integrations/session/{session_id}/cancel",
		http.MethodDelete + " /integrations/session/{session_id}",
	} {
		if _, found := manifest[retired]; found {
			t.Fatalf("retired discovery policy remains authorized: %s", retired)
		}
	}
}

func TestAuthenticatedIdentityRoutesDoNotRequireWorkspaceGrants(t *testing.T) {
	workspaceID := uuid.New()
	actor := actorWithGrants(t, workspaceID)
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/auth/whoami"},
		{http.MethodPost, "/auth/cli/logout"},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			called := false
			handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, requestWithActor(t, route.method, route.path, actor))
			if response.Code != http.StatusNoContent || !called {
				t.Fatalf("authenticated-only response = %d, called=%v", response.Code, called)
			}
		})
	}
}

// TestControlRoutePolicyIncludesAppTokenRotate verifies manifest validation passes and the rotate
// endpoint resolves through the shared family-scoped dynamic app-token requirement.
func TestControlRoutePolicyIncludesAppTokenRotate(t *testing.T) {
	// Full manifest validation ensures dynamicControlRequirements has a matching route policy.
	if err := validateControlRESTPolicies(); err != nil {
		t.Fatalf("validateControlRESTPolicies() error = %v", err)
	}
	accountID, familyID := uuid.New(), uuid.New()
	actor := actorWithGrants(t, accountID)
	request := requestWithActor(t, http.MethodPost, workspaceAppTokensPath+"/rotate?app_family_id="+familyID.String(), actor)
	resolver := fixedControlRequirementResolver{requirement: accesscontrol.Requirement{
		Permission: accesscontrol.PermissionAppSDKTokensManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
	}}
	// Dynamic resolution must admit the rotate route so rotation requests are never default-denied.
	if reqs, policy, ok := resolveControlRESTPolicy(request, resolver); !ok || policy == "" || len(reqs) != 1 {
		t.Fatalf("resolveControlRESTPolicy(rotate) = (reqs=%#v, policy=%q, ok=%v), want admitted policy", reqs, policy, ok)
	}
}

func TestControlRESTPolicyManifestCoversNativeRoutes(t *testing.T) {
	workspaceID := uuid.New()
	actor := actorWithGrants(t, workspaceID)
	router := chi.NewRouter()
	registerNativeRESTControlRoutes(router, engineRouterDeps{})
	resolver := fixedControlRequirementResolver{requirement: workspaceAccessRequirement(workspaceID, accesscontrol.PermissionWorkspaceRead)}

	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		path := sampleControlRoutePath(route)
		request := requestWithActor(t, method, path, actor)
		// App token routes require an app_family_id query parameter for dynamic policy resolution.
		if route == workspaceAppTokensPath || route == workspaceAppTokensPath+"/rotate" {
			query := request.URL.Query()
			query.Set("app_family_id", uuid.NewString())
			request.URL.RawQuery = query.Encode()
		}
		if classifyEngineRequest(request) == requestClassRuntimeExcluded {
			return nil
		}
		if _, _, ok := resolveControlRESTPolicy(request, resolver); !ok {
			t.Errorf("registered route has no authorization policy: %s %s", method, route)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk native routes: %v", err)
	}
}

var routeParameterPattern = regexp.MustCompile(`\{[^}]+\}`)

func sampleControlRoutePath(pattern string) string {
	return routeParameterPattern.ReplaceAllString(pattern, uuid.NewString())
}

type fixedControlRequirementResolver struct {
	requirement accesscontrol.Requirement
}

// Unit tests outside the audit-specific suite use a validating recorder so
// they exercise authorization without weakening production's nil-recorder
// fail-closed rule for mutations.
func controlAuthorizationMiddleware(authorizer accesscontrol.Authorizer, resolvers ...controlRequirementResolver) func(http.Handler) http.Handler {
	return controlAuthorizationMiddlewareWithAudit(authorizer, firstControlRequirementResolver(resolvers), &controlAuditRecorderStub{})
}

func (r fixedControlRequirementResolver) ResolveControlRequirements(context.Context, accesscontrol.Actor, dynamicRequirementKind, map[string]string, *http.Request) ([]accesscontrol.Requirement, error) {
	return []accesscontrol.Requirement{r.requirement}, nil
}

func TestControlAuthorizationDefaultDeniesUnknownControlRoutes(t *testing.T) {
	workspaceID := uuid.New()
	actor := ownerActor(t, workspaceID)
	for _, request := range []struct{ method, path string }{
		{http.MethodGet, "/workspace/unclassified"},
		{http.MethodGet, "/integrations/future-route"},
		// Registry deletion must go through Engine's /sdk-config lifecycle so
		// local config/runtime state cannot be left pointing at a retired SDK.
		{http.MethodDelete, "/sdks/" + uuid.NewString()},
	} {
		t.Run(request.method+" "+request.path, func(t *testing.T) {
			handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("unknown control route must not execute")
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, requestWithActor(t, request.method, request.path, actor))
			assertControlDenial(t, response, http.StatusForbidden, "permission_denied", 0)
		})
	}
}

func TestAuditExportRouteDeniesWithoutAuditReadBeforeHandler(t *testing.T) {
	workspaceID := uuid.New()
	actor := actorWithGrants(t, workspaceID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAccessRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	})
	handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("audit export must not execute without audit.read")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, requestWithActor(t, http.MethodGet, "/audit/export", actor))
	assertControlDenial(t, response, http.StatusForbidden, "permission_denied", 1)
}

func TestControlAuthorizationReturns401WithoutCachedActor(t *testing.T) {
	handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unauthenticated control route must not execute")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/integrations", nil))
	assertControlDenial(t, response, http.StatusUnauthorized, "authentication_required", 0)
}

// TestControlAuthorizationDatabaseFailureProvesMutationUncommitted preserves recovery metadata before an unsafe handler runs.
func TestControlAuthorizationDatabaseFailureProvesMutationUncommitted(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/workspace/services", nil)
	writeControlAuthorizationError(response, request, &pgconn.PgError{Code: "25006", Message: "sensitive database detail"})

	var body struct {
		Error struct {
			Code        string `json:"code"`
			Phase       string `json:"phase"`
			CommitState string `json:"commit_state"`
			Retryable   bool   `json:"retryable"`
		} `json:"error"`
	}
	// Authorization rejects the request before dispatch, so a database outage remains safe to retry after recovery.
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Code != http.StatusServiceUnavailable || body.Error.Code != "authorization_database_unavailable" || body.Error.Phase != "authorization" || body.Error.CommitState != "not_committed" || !body.Error.Retryable {
		t.Fatalf("response = %d %#v", response.Code, body.Error)
	}
	if strings.Contains(response.Body.String(), "sensitive database detail") {
		t.Fatalf("response leaked raw PostgreSQL detail: %s", response.Body.String())
	}
}

func TestControlAuthorizationPreservesRuntimePublicAndGraphQLBoundaries(t *testing.T) {
	called := 0
	handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusNoContent)
	}))
	paths := []string{
		"/health",
		"/mcp/server",
		"/mcp/server/sse",
		"/webhook/example",
		"/workspace/connect/callback",
		"/workspace/connect/input",
		"/graphql",
		"/engine/graphql",
	}
	for _, path := range paths {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, nil))
		if response.Code != http.StatusNoContent {
			t.Fatalf("path %s status = %d", path, response.Code)
		}
	}
	if called != len(paths) {
		t.Fatalf("handler calls = %d, want %d", called, len(paths))
	}
}

// TestConnectBrandingRoutesRequireWorkspacePermissions locks the settings read
// and mutation to their distinct least-privilege workspace capabilities.
func TestConnectBrandingRoutesRequireWorkspacePermissions(t *testing.T) {
	wants := map[string]accesscontrol.Permission{
		http.MethodGet + " /workspace/connect-branding": accesscontrol.PermissionWorkspaceRead,
		http.MethodPut + " /workspace/connect-branding": accesscontrol.PermissionWorkspaceUpdate,
	}
	for key, want := range wants {
		found := false
		for _, policy := range controlRESTPolicies {
			if policy.method+" "+policy.pattern != key {
				continue
			}
			found = true
			if len(policy.requirements) != 1 || policy.requirements[0].permission != want || policy.requirements[0].resourceType != accesscontrol.ResourceWorkspace {
				t.Fatalf("branding policy %s = %#v, want workspace %s", key, policy.requirements, want)
			}
		}
		if !found {
			t.Fatalf("branding policy %s is missing", key)
		}
	}
}

// TestBucketSecretRouteRequiresCredentialManagement locks generic secret
// mutation to the explicitly selected bucket resource.
func TestBucketSecretRouteRequiresCredentialManagement(t *testing.T) {
	const route = "PUT /workspace/buckets/{bucket_id}/secrets"
	for _, policy := range controlRESTPolicies {
		// Only the exact bucket-secret route is relevant to this least-privilege assertion.
		if policy.method+" "+policy.pattern != route {
			continue
		}
		// The route needs exactly one bucket-scoped grant and no workspace-wide substitute.
		if len(policy.requirements) != 1 {
			t.Fatalf("bucket secret requirements = %#v", policy.requirements)
		}
		requirement := policy.requirements[0]
		// Credential mutation authority must be resolved from the route's exact bucket ID.
		if requirement.permission != accesscontrol.PermissionCredentialsManage || requirement.resourceType != accesscontrol.ResourceBucket || requirement.source != resourceFromPath || requirement.pathParam != "bucket_id" {
			t.Fatalf("bucket secret requirement = %#v", requirement)
		}
		return
	}
	t.Fatalf("authorization policy %s is missing", route)
}

func TestControlAuthorizationRejectsMalformedScopedResource(t *testing.T) {
	workspaceID := uuid.New()
	response := httptest.NewRecorder()
	handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("malformed scoped route must not execute")
	}))
	handler.ServeHTTP(response, requestWithActor(t, http.MethodPut, "/workspace/buckets/not-a-uuid/values", ownerActor(t, workspaceID)))
	assertControlDenial(t, response, http.StatusForbidden, "permission_denied", 0)
}

// TestControlEndpointRoleMatrix pins representative role boundaries for control-plane routes.
func TestControlEndpointRoleMatrix(t *testing.T) {
	workspaceID := uuid.New()
	tests := []struct {
		method  string
		path    string
		allowed map[string]bool
	}{
		// Billing uses the established read/manage role boundary, including recovery while suspended.
		{http.MethodGet, "/account/billing", map[string]bool{accesscontrol.RoleOwner: true, accesscontrol.RoleAdmin: true, accesscontrol.RoleBuilder: true, accesscontrol.RoleViewer: true}},
		{http.MethodGet, "/account/billing/access", map[string]bool{accesscontrol.RoleOwner: true, accesscontrol.RoleAdmin: true, accesscontrol.RoleBuilder: true, accesscontrol.RoleViewer: true}},
		{http.MethodPost, "/account/billing/link", map[string]bool{accesscontrol.RoleOwner: true}},
		{http.MethodPost, "/account/billing/sync", map[string]bool{accesscontrol.RoleOwner: true}},
		{http.MethodPost, "/account/billing/engine", map[string]bool{}},
		{http.MethodGet, "/account", map[string]bool{accesscontrol.RoleOwner: true, accesscontrol.RoleAdmin: true, accesscontrol.RoleBuilder: true, accesscontrol.RoleViewer: true}},
		{http.MethodGet, "/audit/export", map[string]bool{accesscontrol.RoleOwner: true, accesscontrol.RoleAdmin: true}},
		{http.MethodPut, "/account", map[string]bool{accesscontrol.RoleOwner: true}},
		{http.MethodPost, "/workspace/buckets", map[string]bool{accesscontrol.RoleOwner: true, accesscontrol.RoleAdmin: true}},
		{http.MethodPost, "/integrations/preview_openapi", map[string]bool{accesscontrol.RoleOwner: true, accesscontrol.RoleAdmin: true}},
		// Recovery must require the same mutation grant so every importer can inspect
		// its outcome without widening plan metadata to read-only catalogue roles.
		{http.MethodGet, "/integrations/import/operations/" + uuid.NewString(), map[string]bool{accesscontrol.RoleOwner: true, accesscontrol.RoleAdmin: true}},
		{http.MethodGet, "/credits/pricing", map[string]bool{accesscontrol.RoleOwner: true, accesscontrol.RoleAdmin: true, accesscontrol.RoleBuilder: true, accesscontrol.RoleViewer: true}},
	}
	roles := []string{accesscontrol.RoleOwner, accesscontrol.RoleAdmin, accesscontrol.RoleBuilder, accesscontrol.RoleViewer}
	for _, test := range tests {
		for _, role := range roles {
			t.Run(role+" "+test.method+" "+test.path, func(t *testing.T) {
				called := false
				handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					called = true
					w.WriteHeader(http.StatusNoContent)
				}))
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, requestWithActor(t, test.method, test.path, workspaceRoleActor(t, workspaceID, role)))
				if called != test.allowed[role] {
					t.Fatalf("called/status = %v/%d, allowed=%v", called, response.Code, test.allowed[role])
				}
			})
		}
	}
}

// TestImportStatusRecoveryUsesImportGrantAndSlimDenialContract proves the
// original mutation grant can recover status while read-only actors get safe fields.
func TestImportStatusRecoveryUsesImportGrantAndSlimDenialContract(t *testing.T) {
	workspaceID, operationID := uuid.New(), uuid.New()
	path := "/integrations/import/operations/" + operationID.String()
	handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	importer := actorWithGrants(t, workspaceID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionCatalogueImport,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	})
	allowed := httptest.NewRecorder()
	handler.ServeHTTP(allowed, requestWithActor(t, http.MethodGet, path, importer))
	// Import-only custom grants must retain the exact recovery path.
	if allowed.Code != http.StatusNoContent {
		t.Fatalf("import status grant = %d: %s", allowed.Code, allowed.Body.String())
	}
	viewer := workspaceRoleActor(t, workspaceID, accesscontrol.RoleViewer)
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, requestWithActor(t, http.MethodGet, path, viewer))
	var envelope struct {
		Error importControlError `json:"error"`
	}
	// Denials before Registry must still carry the slim import recovery contract.
	if err := json.Unmarshal(denied.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode import denial: %v", err)
	}
	if denied.Code != http.StatusForbidden || envelope.Error.Code != "IMPORT_AUTHORIZATION_DENIED" || envelope.Error.OperationID != operationID.String() || envelope.Error.CommitState != "unknown" || envelope.Error.Recovery != "fused-cli team access workspace set --help" {
		t.Fatalf("import denial = status %d, envelope %#v", denied.Code, envelope.Error)
	}
}

// TestImportControlRouteMatchingIsExact prevents wrong methods and descendant
// paths from inheriting the reviewed apply/status recovery contract.
func TestImportControlRouteMatchingIsExact(t *testing.T) {
	operationID := uuid.NewString()
	tests := []struct {
		name, method, path string
		want               bool
	}{
		{name: "apply", method: http.MethodPost, path: importApplyControlPath, want: true},
		{name: "status", method: http.MethodGet, path: importStatusControlPrefix + operationID, want: true},
		{name: "wrong apply method", method: http.MethodGet, path: importApplyControlPath},
		{name: "wrong status method", method: http.MethodPost, path: importStatusControlPrefix + operationID},
		{name: "status descendant", method: http.MethodGet, path: importStatusControlPrefix + operationID + "/detail"},
		{name: "empty status", method: http.MethodGet, path: importStatusControlPrefix},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, nil)
			// Only the two declared route shapes may opt into the specialized envelope.
			if got := isImportControlRoute(request); got != test.want {
				t.Fatalf("isImportControlRoute(%s %s) = %v, want %v", test.method, test.path, got, test.want)
			}
		})
	}
}

// TestImportApplyAuthenticationRecoveryUsesLogin pins an executable recovery
// command for callers that have no current Engine identity.
func TestImportApplyAuthenticationRecoveryUsesLogin(t *testing.T) {
	handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unauthenticated import apply must not execute")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, importApplyControlPath, nil))
	var envelope struct {
		Error importControlError `json:"error"`
	}
	// Authentication recovery should advance the caller instead of only inspecting identity.
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode import authentication error: %v", err)
	}
	if response.Code != http.StatusUnauthorized || envelope.Error.Code != "IMPORT_AUTHENTICATION_REQUIRED" || envelope.Error.Recovery != "fused-cli login" {
		t.Fatalf("import authentication response = status %d, envelope %#v", response.Code, envelope.Error)
	}
}

func TestEveryMultiPermissionRESTPolicyDeniesEachMissingPermissionWithoutSideEffects(t *testing.T) {
	workspaceID := uuid.New()
	dynamicRequirement := accesscontrol.Requirement{
		Permission: accesscontrol.PermissionWorkspaceUpdate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	}
	resolver := fixedControlRequirementResolver{requirement: dynamicRequirement}
	for _, policy := range controlRESTPolicies {
		path, params := concretePolicyPath(policy.pattern)
		query := policyQuery(policy)
		requirements, valid := materializeRouteRequirements(policy.requirements, params, query, workspaceID)
		if !valid {
			t.Fatalf("materialize %s %s", policy.method, policy.pattern)
		}
		if dynamicControlRequirements[policy.method+" "+policy.pattern] != "" {
			requirements = append(requirements, dynamicRequirement)
		}
		requirements = uniqueTestRequirements(requirements)
		if len(requirements) < 2 {
			continue
		}
		for removed := range requirements {
			name := policy.method + " " + policy.pattern + " without " + string(requirements[removed].Permission)
			t.Run(name, func(t *testing.T) {
				grants := make([]accesscontrol.Grant, 0, len(requirements)-1)
				for i, requirement := range requirements {
					if i != removed {
						grants = append(grants, accesscontrol.Grant{Permission: requirement.Permission, Resource: requirement.Resource})
					}
				}
				called := false
				handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{}, resolver)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					called = true
				}))
				request := requestWithActor(t, policy.method, path, actorWithGrants(t, workspaceID, grants...))
				request.URL.RawQuery = query.Encode()
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if response.Code != http.StatusForbidden || called {
					t.Fatalf("status/called = %d/%v", response.Code, called)
				}
			})
		}
	}
}

type dynamicAuthorizationFixture struct {
	method   string
	path     string
	body     string
	resolver controlRequirementResolver
}

func TestDynamicMultiPermissionPoliciesDenyEachMissingPermissionWithoutSideEffects(t *testing.T) {
	workspaceID := uuid.New()
	fixtures := []struct {
		name  string
		build func(uuid.UUID) dynamicAuthorizationFixture
	}{
		{"workspace apply", workspaceApplyAuthorizationFixture},
		{"desired config apply", desiredConfigApplyAuthorizationFixture},
		{"SDK generate", sdkGenerateAuthorizationFixture},
		{"workspace plan", workspacePlanAuthorizationFixture},
		{"desired config plan", desiredConfigPlanAuthorizationFixture},
		{"plan action", configPlanActionAuthorizationFixture},
	}
	for _, test := range fixtures {
		t.Run(test.name, func(t *testing.T) {
			fixture := test.build(workspaceID)
			requirements := resolveFixtureRequirements(t, workspaceID, fixture)
			if len(requirements) < 2 {
				t.Fatalf("resolved only %d requirement(s): %#v", len(requirements), requirements)
			}
			assertEachMissingRequirementDenies(t, workspaceID, fixture, requirements)
		})
	}
}

func resolveFixtureRequirements(t *testing.T, workspaceID uuid.UUID, fixture dynamicAuthorizationFixture) []accesscontrol.Requirement {
	t.Helper()
	request := dynamicFixtureRequest(t, fixture, actorWithGrants(t, workspaceID))
	requirements, _, ok := resolveControlRESTPolicy(request, fixture.resolver)
	if !ok {
		t.Fatalf("failed to resolve policy for %s %s", fixture.method, fixture.path)
	}
	return uniqueTestRequirements(requirements)
}

func assertEachMissingRequirementDenies(t *testing.T, workspaceID uuid.UUID, fixture dynamicAuthorizationFixture, requirements []accesscontrol.Requirement) {
	t.Helper()
	for removed, missing := range requirements {
		t.Run(string(missing.Permission)+" "+missing.Resource.ID.String(), func(t *testing.T) {
			grants := grantsWithoutRequirement(requirements, removed)
			mutations := 0
			handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{}, fixture.resolver)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				mutations++
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, dynamicFixtureRequest(t, fixture, actorWithGrants(t, workspaceID, grants...)))
			if response.Code != http.StatusForbidden || mutations != 0 {
				t.Fatalf("status/downstream mutations = %d/%d, want 403/0", response.Code, mutations)
			}
		})
	}
}

func grantsWithoutRequirement(requirements []accesscontrol.Requirement, removed int) []accesscontrol.Grant {
	grants := make([]accesscontrol.Grant, 0, len(requirements)-1)
	for index, requirement := range requirements {
		if index == removed {
			continue
		}
		grants = append(grants, accesscontrol.Grant{Permission: requirement.Permission, Resource: requirement.Resource})
	}
	return grants
}

func dynamicFixtureRequest(t *testing.T, fixture dynamicAuthorizationFixture, actor accesscontrol.Actor) *http.Request {
	t.Helper()
	request := httptest.NewRequest(fixture.method, fixture.path, strings.NewReader(fixture.body))
	return request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
}

func workspaceApplyAuthorizationFixture(workspaceID uuid.UUID) dynamicAuthorizationFixture {
	firstServiceID, secondServiceID, bucketID, planID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	stores := &controlRequirementStoreStub{buckets: []store.Bucket{{ID: bucketID, Name: "production"}}}
	plans := &controlConfigRepositoryStub{plan: &store.ConfigPlan{
		ID: planID, ConfigType: store.ConfigTypeWorkspace,
		Actions: []byte(`[{"type":"add_service","service_id":"` + firstServiceID.String() + `"},{"type":"remove_service","service_id":"` + secondServiceID.String() + `"}]`),
	}}
	return dynamicAuthorizationFixture{
		method: http.MethodPost, path: "/workspace/config/apply",
		body:     `{"plan_id":"` + planID.String() + `","auth_materials":{"production\u0000payments":{}}}`,
		resolver: newControlRequirementResolver(stores, plans),
	}
}

func desiredConfigApplyAuthorizationFixture(workspaceID uuid.UUID) dynamicAuthorizationFixture {
	appID, firstServiceID, secondServiceID := uuid.New(), uuid.New(), uuid.New()
	bucketID, planID := uuid.New(), uuid.New()
	stores := &controlRequirementStoreStub{
		buckets: []store.Bucket{{ID: bucketID, Name: "production"}},
		apps: map[uuid.UUID]store.App{
			appID: {AppID: appID, AppFamilyID: appID},
		},
	}
	plans := &controlConfigRepositoryStub{
		plan: &store.ConfigPlan{
			ID: planID, ConfigKey: "sdk:test", ConfigType: store.ConfigTypeSDK, BaseGeneration: 2,
			ResolvedPayload: []byte(`{"bucket_id":"` + bucketID.String() + `","selections":[{"service_id":"` + firstServiceID.String() + `"},{"service_id":"` + secondServiceID.String() + `"}]}`),
			DesiredState:    []byte(`{"bucket":"production"}`),
		},
		state: &store.ConfigState{LatestResourceID: &appID},
	}
	return dynamicAuthorizationFixture{
		method: http.MethodPost, path: "/sdk-config/apply", body: `{"plan_id":"` + planID.String() + `"}`,
		resolver: newControlRequirementResolver(stores, plans),
	}
}

func sdkGenerateAuthorizationFixture(uuid.UUID) dynamicAuthorizationFixture {
	firstServiceID, secondServiceID, bucketID := uuid.New(), uuid.New(), uuid.New()
	body := `{"selections":[{"service_id":"` + firstServiceID.String() + `"},{"service_id":"` + secondServiceID.String() + `"}],"bucket_id":"` + bucketID.String() + `"}`
	return dynamicAuthorizationFixture{
		method: http.MethodPost, path: "/sdks/generate", body: body,
		resolver: newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{}),
	}
}

func workspacePlanAuthorizationFixture(uuid.UUID) dynamicAuthorizationFixture {
	serviceID, bucketID := uuid.New(), uuid.New()
	stores := &controlRequirementStoreStub{buckets: []store.Bucket{{ID: bucketID, Name: "production"}}}
	body := `{"config":{"services":{"payments":{"service_id":"` + serviceID.String() + `"}},"buckets":{"production":{}}}}`
	return dynamicAuthorizationFixture{
		method: http.MethodPost, path: "/workspace/config/plan", body: body,
		resolver: newControlRequirementResolver(stores, &controlConfigRepositoryStub{}),
	}
}

// desiredConfigPlanAuthorizationFixture supplies named rows for canonical key resolution.
func desiredConfigPlanAuthorizationFixture(uuid.UUID) dynamicAuthorizationFixture {
	firstServiceID, secondServiceID, bucketID := uuid.New(), uuid.New(), uuid.New()
	stores := &controlRequirementStoreStub{
		services: []store.WorkspaceService{{ServiceID: firstServiceID, ServiceName: "payments"}, {ServiceID: secondServiceID, ServiceName: "identity"}},
		buckets:  []store.Bucket{{ID: bucketID, Name: "production"}},
	}
	body := `{"config_key":"sdk:payments:1.0.0","config":{"bucket":"production","services":{"payments":{"version":"1"},"identity":{"version":"1"}}}}`
	return dynamicAuthorizationFixture{
		method: http.MethodPost, path: "/sdk-config/plan", body: body,
		resolver: newControlRequirementResolver(stores, &controlConfigRepositoryStub{}),
	}
}

func configPlanActionAuthorizationFixture(uuid.UUID) dynamicAuthorizationFixture {
	firstServiceID, secondServiceID, planID := uuid.New(), uuid.New(), uuid.New()
	plans := &controlConfigRepositoryStub{plan: &store.ConfigPlan{ID: planID, ConfigType: store.ConfigTypeWorkspace}}
	body := `{"actions":[{"type":"add_service","service_id":"` + firstServiceID.String() + `"},{"type":"remove_service","service_id":"` + secondServiceID.String() + `"}]}`
	return dynamicAuthorizationFixture{
		method: http.MethodPatch, path: "/config/plans/" + planID.String() + "/actions", body: body,
		resolver: newControlRequirementResolver(&controlRequirementStoreStub{}, plans),
	}
}

func uniqueTestRequirements(requirements []accesscontrol.Requirement) []accesscontrol.Requirement {
	seen := make(map[accesscontrol.Requirement]struct{}, len(requirements))
	unique := make([]accesscontrol.Requirement, 0, len(requirements))
	for _, requirement := range requirements {
		if _, duplicate := seen[requirement]; duplicate {
			continue
		}
		seen[requirement] = struct{}{}
		unique = append(unique, requirement)
	}
	return unique
}

func workspaceRoleActor(t *testing.T, workspaceID uuid.UUID, slug string) accesscontrol.Actor {
	t.Helper()
	for _, role := range accesscontrol.BuiltInRoles() {
		if role.Slug != slug {
			continue
		}
		grants := make([]accesscontrol.Grant, 0, len(role.Permissions))
		for _, permission := range role.Permissions {
			grants = append(grants, accesscontrol.Grant{Permission: permission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}})
		}
		return actorWithGrants(t, workspaceID, grants...)
	}
	t.Fatalf("role %q not found", slug)
	return accesscontrol.Actor{}
}

func concretePolicyPath(pattern string) (string, map[string]string) {
	params := make(map[string]string)
	path := regexp.MustCompile(`\{([^}]+)\}`).ReplaceAllStringFunc(pattern, func(token string) string {
		name := strings.Trim(token, "{}")
		value := uuid.NewString()
		params[name] = value
		return value
	})
	return path, params
}

func policyQuery(policy controlRoutePolicy) url.Values {
	query := make(url.Values)
	for _, requirement := range policy.requirements {
		if requirement.source == resourceFromQuery {
			query[requirement.pathParam] = []string{uuid.NewString()}
		}
	}
	return query
}

// actorWithGrants expands trusted fixture shorthand without accepting generic grants in production.
func actorWithGrants(t *testing.T, workspaceID uuid.UUID, grants ...accesscontrol.Grant) accesscontrol.Actor {
	t.Helper()
	snapshot, err := appPermissionTestSnapshot(1, grants...)
	if err != nil {
		t.Fatalf("NewAuthorizationSnapshot: %v", err)
	}
	return accesscontrol.Actor{WorkspaceID: workspaceID, SubjectID: uuid.New(), Authorization: snapshot}
}

func ownerActor(t *testing.T, workspaceID uuid.UUID) accesscontrol.Actor {
	t.Helper()
	grants := make([]accesscontrol.Grant, 0, len(accesscontrol.AllPermissions()))
	for _, permission := range accesscontrol.AllPermissions() {
		grants = append(grants, accesscontrol.Grant{
			Permission: permission,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
		})
	}
	return actorWithGrants(t, workspaceID, grants...)
}

func requestWithActor(t *testing.T, method, path string, actor accesscontrol.Actor) *http.Request {
	t.Helper()
	request := httptest.NewRequest(method, path, nil)
	return request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
}

// assertControlDenial verifies the shared structured authorization envelope used by control routes.
func assertControlDenial(t *testing.T, response *httptest.ResponseRecorder, status int, code string, missing int) {
	t.Helper()
	// Status is checked before decoding so transport failures retain their raw response body.
	if response.Code != status {
		t.Fatalf("status = %d, want %d; body=%s", response.Code, status, response.Body.String())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Details *struct {
				Missing []json.RawMessage `json:"missing"`
			} `json:"details"`
		} `json:"error"`
	}
	// A decode failure means the route no longer follows the shared client contract.
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	missingCount := 0
	// Omitted details represent a denial with no safely reportable missing requirements.
	if body.Error.Details != nil {
		missingCount = len(body.Error.Details.Missing)
	}
	// Both the stable selector and bounded remediation detail are part of the response contract.
	if body.Error.Code != code || missingCount != missing {
		t.Fatalf("response error/missing = %q/%d, want %q/%d", body.Error.Code, missingCount, code, missing)
	}
}
