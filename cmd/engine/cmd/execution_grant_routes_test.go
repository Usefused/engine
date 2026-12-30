package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// TestExecutionGrantAndOIDCRoutesClassificationAndAccess verifies public JWKS discovery,
// runtime exclusion for /v1/tokens/exchange and /v1/tokens/revoke, control-plane classification
// for /v1/grants, /v1/oidc-providers, and /v1/signing-keys, and non-admin team approver admission.
func TestExecutionGrantAndOIDCRoutesClassificationAndAccess(t *testing.T) {
	// 1. Public discovery route must never require control-plane authentication.
	jwksReq := httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil)
	if got := classifyEngineRequest(jwksReq); got != requestClassPublic {
		t.Fatalf("classifyEngineRequest(GET /.well-known/jwks.json) = %q, want %q", got, requestClassPublic)
	}

	// 2. Runtime OIDC token exchange, depth-1 substitute, and minted JWT self-revoke must bypass control-plane API key auth.
	for _, path := range []string{"/v1/tokens/exchange", "/v1/tokens/revoke", "/v1/tokens/substitute"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		if got := classifyEngineRequest(req); got != requestClassRuntimeExcluded {
			t.Fatalf("classifyEngineRequest(POST %s) = %q, want %q", path, got, requestClassRuntimeExcluded)
		}
	}

	workspaceID := uuid.New()
	viewer := workspaceRoleActor(t, workspaceID, accesscontrol.RoleViewer)
	grantID := uuid.NewString()
	serviceID := uuid.NewString()
	mw := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})

	// 3. Non-admin team approver / developer mint / runtime-matching catalog routes must classify as control-plane and admit authenticated Viewers into handlers.
	viewerAdmittedRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/grants/" + grantID + "/approvals/approve"},
		{http.MethodPost, "/v1/grants/" + grantID + "/approvals/reject"},
		{http.MethodPost, "/v1/grants/" + grantID + "/approvals/revoke"},
		{http.MethodPost, "/v1/grants/" + grantID + "/approvals/" + serviceID + "/approve"},
		{http.MethodPost, "/v1/grants/" + grantID + "/approvals/" + serviceID + "/reject"},
		{http.MethodPost, "/v1/grants/" + grantID + "/approvals/" + serviceID + "/revoke"},
		{http.MethodPost, "/v1/grants/" + grantID + "/mint"},
		{http.MethodGet, "/v1/grants/" + grantID + "/catalog"},
	}
	for _, tc := range viewerAdmittedRoutes {
		t.Run("admit "+tc.method+" "+tc.path, func(t *testing.T) {
			rawReq := httptest.NewRequest(tc.method, tc.path, nil)
			if got := classifyEngineRequest(rawReq); got != requestClassControl {
				t.Fatalf("classifyEngineRequest(%s %s) = %q, want %q", tc.method, tc.path, got, requestClassControl)
			}
			// Unauthenticated calls must fail closed with 401 before reaching handlers.
			unauthRec := httptest.NewRecorder()
			mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("unauthenticated request must not execute handler")
			})).ServeHTTP(unauthRec, rawReq)
			if unauthRec.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated status = %d, want 401", unauthRec.Code)
			}

			// Authenticated Viewer must pass middleware so handlers enforce visibility, active team membership, or developer mint eligibility.
			called := false
			rec := httptest.NewRecorder()
			mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(rec, requestWithActor(t, tc.method, tc.path, viewer))
			if rec.Code != http.StatusNoContent || !called {
				t.Fatalf("authenticated viewer status/called = %d/%v, want 204/true", rec.Code, called)
			}
		})
	}

	// 4. Admin-gated mutations on OIDC providers, signing keys, and Grants must deny Viewers with 403 at middleware.
	viewerDeniedRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/oidc-providers"},
		{http.MethodPost, "/v1/signing-keys/rotate"},
		{http.MethodDelete, "/v1/signing-keys/fk_12345678"},
		{http.MethodPost, "/v1/grants/" + grantID + "/revoke"},
		{http.MethodPost, "/v1/grants/" + grantID + "/tokens"},
		{http.MethodPost, "/v1/grants/" + grantID + "/oidc-bindings"},
		{http.MethodDelete, "/v1/grants/" + grantID},
		{http.MethodPost, "/grant-config/plan"},
		{http.MethodPost, "/grant-config/apply"},
	}
	for _, tc := range viewerDeniedRoutes {
		t.Run("deny "+tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatalf("viewer must not reach %s %s", tc.method, tc.path)
			})).ServeHTTP(rec, requestWithActor(t, tc.method, tc.path, viewer))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("viewer status for %s %s = %d, want 403", tc.method, tc.path, rec.Code)
			}
		})
	}
}

// grantAuthzTestStore embeds store.Store and store.ExecutionGrantStore to test dynamic bucket requirement resolution on Grants.
type grantAuthzTestStore struct {
	store.Store
	store.ExecutionGrantStore
	grants map[string]*store.ExecutionGrant
}

// GetExecutionGrant resolves a seeded test Grant by ID or name for dynamic RBAC tests.
func (s *grantAuthzTestStore) GetExecutionGrant(_ context.Context, ref string) (*store.ExecutionGrant, error) {
	if g, ok := s.grants[ref]; ok {
		copied := *g
		return &copied, nil
	}
	return nil, store.ErrExecutionGrantNotFound
}

// TestExecutionGrantBucketRBACDynamicResolver verifies B3 middleware resolution: PUT /v1/grants/{grant_id} merges
// existing Grant buckets with body buckets, and POST /v1/grants/{grant_id}/oidc-bindings requires bucket.use /
// bucket.webhooks.subscribe on all buckets already bound on the target Grant.
func TestExecutionGrantBucketRBACDynamicResolver(t *testing.T) {
	existingOutbound := uuid.New()
	existingWebhook := uuid.New()
	newBodyOutbound := uuid.New()
	grantID := uuid.New()

	st := &grantAuthzTestStore{
		grants: map[string]*store.ExecutionGrant{
			grantID.String(): {
				ID:              grantID,
				Name:            "prod-grant",
				DefaultBucketID: &existingOutbound,
				WebhookBuckets:  map[string]uuid.UUID{"github": existingWebhook},
			},
		},
	}
	resolver := &storeBackedControlRequirementResolver{store: st}
	actor := accesscontrol.Actor{WorkspaceID: uuid.New()}

	// 1. PUT /v1/grants/{grant_id} omitting default_bucket_id MUST still require existingOutbound, existingWebhook, AND newBodyOutbound.
	putReq := httptest.NewRequest(http.MethodPut, "/v1/grants/"+grantID.String(), strings.NewReader(`{"service_buckets":{"stripe":"`+newBodyOutbound.String()+`"}}`))
	putReqs, err := resolver.ResolveControlRequirements(context.Background(), actor, dynamicExecutionGrantWrite, map[string]string{"grant_id": grantID.String()}, putReq)
	if err != nil {
		t.Fatalf("PUT dynamicExecutionGrantWrite failed: %v", err)
	}
	want := map[accesscontrol.Requirement]bool{
		{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: existingOutbound}}:              false,
		{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: newBodyOutbound}}:               false,
		{Permission: accesscontrol.PermissionBucketWebhooksSubscribe, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: existingWebhook}}: false,
	}
	for _, r := range putReqs {
		if _, ok := want[r]; ok {
			want[r] = true
		}
	}
	for r, seen := range want {
		if !seen {
			t.Fatalf("PUT /v1/grants missing required bucket permission %+v (got %+v)", r, putReqs)
		}
	}

	// 2. POST /v1/grants/{grant_id}/oidc-bindings and POST /v1/grants/{grant_id}/tokens MUST require existingOutbound (bucket.use) and existingWebhook (bucket.webhooks.subscribe).
	bindReq := httptest.NewRequest(http.MethodPost, "/v1/grants/"+grantID.String()+"/oidc-bindings", strings.NewReader(`{}`))
	bindReqs, err := resolver.ResolveControlRequirements(context.Background(), actor, dynamicGrantOIDCBindingWrite, map[string]string{"grant_id": grantID.String()}, bindReq)
	if err != nil {
		t.Fatalf("POST dynamicGrantOIDCBindingWrite failed: %v", err)
	}
	if len(bindReqs) != 2 {
		t.Fatalf("POST oidc-bindings requirements count = %d (%+v), want 2", len(bindReqs), bindReqs)
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/v1/grants/"+grantID.String()+"/tokens", strings.NewReader(`{"name":"static-1"}`))
	tokReq = tokReq.WithContext(accesscontrol.ContextWithActor(tokReq.Context(), actor))
	tokReqs, _, ok := resolveControlRESTPolicy(tokReq, resolver)
	// Grant static token creation must resolve token.manage + existingOutbound bucket.use + existingWebhook bucket.webhooks.subscribe.
	if !ok || len(tokReqs) != 3 {
		t.Fatalf("POST /v1/grants/{id}/tokens requirements = %+v (ok=%v), want 3", tokReqs, ok)
	}
}
