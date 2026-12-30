package cmd

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/go-chi/chi/v5"
)

// TestPublishedServiceRoutesEnforceControlAuthAndGraphQLOnlyReads verifies that
// POST /services/plan and POST /services/publish require control-plane auth + catalogue.manage
// while GET /services/published is deliberately absent (reads live on /engine/graphql).
func TestPublishedServiceRoutesEnforceControlAuthAndGraphQLOnlyReads(t *testing.T) {
	// Control-plane classification must cover both mutation paths fail-closed.
	for _, path := range []string{"/services/plan", "/services/publish"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		if got := classifyEngineRequest(req); got != requestClassControl {
			t.Fatalf("classifyEngineRequest(POST %s) = %q, want %q", path, got, requestClassControl)
		}
	}

	manifest := make(map[string]controlRoutePolicy, len(controlRESTPolicies))
	for _, policy := range controlRESTPolicies {
		manifest[policy.method+" "+policy.pattern] = policy
	}
	for _, route := range []string{
		http.MethodPost + " /services/plan",
		http.MethodPost + " /services/publish",
	} {
		policy, found := manifest[route]
		// Every published service mutation route must declare explicit workspace catalogue.manage authority.
		if !found || len(policy.requirements) != 1 || policy.requirements[0].permission != accesscontrol.PermissionCatalogueManage {
			t.Fatalf("policy for %s = %#v, want workspace %s", route, policy.requirements, accesscontrol.PermissionCatalogueManage)
		}
	}
	// REST GET /services/published must remain absent because published service reads live on /engine/graphql.
	if _, leaked := manifest[http.MethodGet+" /services/published"]; leaked {
		t.Fatal("GET /services/published must not exist in controlRESTPolicies; reads live on /engine/graphql")
	}

	// Verify the mounted native REST control router exposes mutations without registering GET /services/published.
	router := chi.NewRouter()
	registerNativeRESTControlRoutes(router, engineRouterDeps{})
	routes := make(map[string]bool)
	_ = chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+route] = true
		return nil
	})
	if !routes[http.MethodPost+" /services/plan"] || !routes[http.MethodPost+" /services/publish"] {
		t.Fatalf("expected POST /services/plan and POST /services/publish on control router, got %#v", routes)
	}
	if routes[http.MethodGet+" /services/published"] {
		t.Fatal("GET /services/published must not be mounted on the native REST control router")
	}
}
