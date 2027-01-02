package cmd

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

// TestRetiredControlReadAndLegacySplitRoutes verifies that control-plane read routes moved to
// Engine GraphQL (/engine/graphql) and retired legacy split routes remain absent from controlRESTPolicies,
// and that the removed /v1/services REST prefix is unclassified.
func TestRetiredControlReadAndLegacySplitRoutes(t *testing.T) {
	serviceID := uuid.NewString()
	// Retired /v1/services REST paths must remain unclassified since ownership reads live on /engine/graphql.
	for _, path := range []string{"/v1/services/" + serviceID + "/owner", "/v1/services/acme-billing/owner"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if got := classifyEngineRequest(req); got != requestClassUnclassified {
			t.Fatalf("classifyEngineRequest(GET %s) = %q, want %q", path, got, requestClassUnclassified)
		}
	}

	// Retired split endpoints and GraphQL-migrated REST GET endpoints must never remain in controlRESTPolicies.
	manifest := make(map[string]struct{}, len(controlRESTPolicies))
	for _, policy := range controlRESTPolicies {
		manifest[policy.method+" "+policy.pattern] = struct{}{}
	}
	retiredPolicies := []string{
		http.MethodGet + " /v1/services/{service_id}/owner",
		http.MethodPut + " /v1/services/{service_id}/owner",
		http.MethodDelete + " /v1/services/{service_id}/owner",
		http.MethodGet + " /v1/grants",
		http.MethodGet + " /v1/grants/{grant_id}",
		http.MethodGet + " /v1/grants/{grant_id}/tokens",
		http.MethodGet + " /v1/grants/{grant_id}/approvals",
		http.MethodGet + " /v1/oidc-providers",
		http.MethodGet + " /v1/oidc-providers/{provider_id}",
		http.MethodGet + " /v1/signing-keys",
		http.MethodGet + " /v1/tokens",
		http.MethodGet + " /v1/tokens/{token_id}",
		http.MethodPost + " /v1/tokens",
		http.MethodPost + " /v1/token-policies",
		http.MethodGet + " /v1/token-policies",
		http.MethodGet + " /v1/token-requests",
		http.MethodPost + " /v1/token-requests/{request_id}/approve",
	}
	for _, key := range retiredPolicies {
		// Fail if any retired REST read or legacy split route leaks back into controlRESTPolicies.
		if _, found := manifest[key]; found {
			t.Fatalf("retired route must not be authorized in controlRESTPolicies: %s", key)
		}
	}
}
