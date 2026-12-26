package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type trafficControlFixture struct {
	*unifiedAppBundleControlStore
	target   uuid.UUID
	expected uuid.UUID
	promoted uuid.UUID
	failure  error
}

// UnifiedAppTrafficTarget projects the stored pointer without deriving it from the selected version.
func (f *trafficControlFixture) UnifiedAppTrafficTarget(context.Context, uuid.UUID) (uuid.UUID, error) {
	return f.target, nil
}

// PromoteUnifiedAppVersion records admitted arguments and simulates a transactional conflict.
func (f *trafficControlFixture) PromoteUnifiedAppVersion(_ context.Context, family, app, expected uuid.UUID) error {
	f.expected, f.promoted = expected, app
	return f.failure
}

// TestUnifiedAppTrafficControl verifies the public mutation boundary and explicit expected-target contract.
func TestUnifiedAppTrafficControl(t *testing.T) {
	cases := []struct {
		name, body string
		failure    error
		want       int
		writes     bool
	}{
		{"promote", `{"expected_active_app_id":"11111111-1111-4111-8111-111111111111"}`, nil, 200, true},
		{"empty target", `{"expected_active_app_id":""}`, nil, 200, true},
		{"missing target", `{}`, nil, 400, false},
		{"invalid target", `{"expected_active_app_id":"latest"}`, nil, 400, false},
		{"unknown field", `{"expected_active_app_id":"","force":true}`, nil, 400, false},
		{"trailing document", `{"expected_active_app_id":""}{}`, nil, 400, false},
		{"stale target", `{"expected_active_app_id":""}`, store.ErrUnifiedAppTrafficChanged, 409, true},
		{"unready", `{"expected_active_app_id":""}`, store.ErrUnifiedAppBundleNotFound, 409, true},
	}
	for _, tc := range cases {
		// Each request gets fresh authorization and mutation state.
		t.Run(tc.name, func(t *testing.T) {
			base, router := newUnifiedAppBundleControlFixture(t)
			f := &trafficControlFixture{unifiedAppBundleControlStore: base, failure: tc.failure}
			router.Post("/apps/{app_id}/promote", UnifiedAppTrafficHandler(f))
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/apps/"+base.app.AppID.String()+"/promote", strings.NewReader(tc.body)))
			// Validation failures must not reach persistence; successful receipts name the selected exact version.
			if response.Code != tc.want || (f.promoted != uuid.Nil) != tc.writes {
				t.Fatalf("status=%d promoted=%s body=%s", response.Code, f.promoted, response.Body.String())
			}
			if tc.want == 200 && !strings.Contains(response.Body.String(), base.app.AppID.String()) {
				t.Fatal("missing promoted target")
			}
		})
	}
}

// TestUnifiedAppTrafficAuthorization rejects unprivileged and foreign actors before mutation.
func TestUnifiedAppTrafficAuthorization(t *testing.T) {
	base, _ := newUnifiedAppBundleControlFixture(t)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		// Both discovery and mutation require family access in the current workspace.
		t.Run(method, func(t *testing.T) {
			f := &trafficControlFixture{unifiedAppBundleControlStore: base}
			router := chi.NewRouter()
			router.Method(method, "/apps/{app_id}/traffic", UnifiedAppTrafficHandler(f))
			actor := accesscontrol.Actor{AccountID: base.app.AccountID, SubjectID: uuid.New(), WorkspaceID: uuid.New()}
			request := httptest.NewRequest(method, "/apps/"+base.app.AppID.String()+"/traffic", strings.NewReader(`{"expected_active_app_id":""}`))
			request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			// Authentication without grants may not read or change the deployment pointer.
			if response.Code != http.StatusForbidden || f.promoted != uuid.Nil {
				t.Fatalf("status=%d target=%s", response.Code, f.promoted)
			}
		})
	}
}

// TestUnifiedAppTrafficTypedGrants proves a family manager can promote while readers and other adapter grants cannot.
func TestUnifiedAppTrafficTypedGrants(t *testing.T) {
	cases := []struct {
		name, method string
		permission   accesscontrol.Permission
		want         int
	}{
		{"manager", http.MethodPost, accesscontrol.PermissionAppUnifiedAppManage, 200},
		{"reader discovery", http.MethodGet, accesscontrol.PermissionAppUnifiedAppRead, 200},
		{"reader mutation", http.MethodPost, accesscontrol.PermissionAppUnifiedAppRead, 403},
		{"SDK manager", http.MethodPost, accesscontrol.PermissionAppSDKManage, 403},
	}
	for _, tc := range cases {
		// Each test grants only the declared permission on this exact family.
		t.Run(tc.name, func(t *testing.T) {
			base, _ := newUnifiedAppBundleControlFixture(t)
			f := &trafficControlFixture{unifiedAppBundleControlStore: base}
			snapshot, err := accesscontrol.NewAuthorizationSnapshot(1, accesscontrol.Grant{Permission: tc.permission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: base.app.AppFamilyID}})
			// A malformed fixture must not be mistaken for a permission denial.
			if err != nil {
				t.Fatal(err)
			}
			actor := accesscontrol.Actor{AccountID: base.app.AccountID, SubjectID: uuid.New(), WorkspaceID: uuid.New(), Authorization: snapshot}
			request := httptest.NewRequest(tc.method, "/apps/"+base.app.AppID.String()+"/traffic", strings.NewReader(`{"expected_active_app_id":""}`))
			request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
			router := chi.NewRouter()
			router.Method(tc.method, "/apps/{app_id}/traffic", UnifiedAppTrafficHandler(f))
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			// Typed grants must match the exact Unified App action even without an owner bypass.
			if response.Code != tc.want {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			// Discovery and denial must both remain free of writes.
			if (tc.method == http.MethodGet || tc.want == 403) && f.promoted != uuid.Nil {
				t.Fatal("unexpected traffic mutation")
			}
		})
	}
}

type bundleAwareTrafficFixture struct {
	*trafficControlFixture
	bundle    *store.UnifiedAppBundle
	bundleErr error
}

// CreateUnifiedAppBundle satisfies store.UnifiedAppBundleStore for promotion seal tests.
func (*bundleAwareTrafficFixture) CreateUnifiedAppBundle(context.Context, store.UnifiedAppBundle) error {
	return nil
}

// GetUnifiedAppBundle returns the seeded bundle or injected store read error for promotion verification.
func (f *bundleAwareTrafficFixture) GetUnifiedAppBundle(context.Context, uuid.UUID) (*store.UnifiedAppBundle, error) {
	// Surface injected store digest/read errors directly to UnifiedAppTrafficHandler.
	if f.bundleErr != nil {
		return nil, f.bundleErr
	}
	return f.bundle, nil
}

// TestUnifiedAppPromotionRejectsUnsealedOrTamperedV2Approval verifies that promoting a Manifest v2
// version fails closed with HTTP 409 and zero traffic pointer writes whenever its ApprovalRecord
// is missing, tampered, or mismatched against either ManifestDigest or BundleDigest.
func TestUnifiedAppPromotionRejectsUnsealedOrTamperedV2Approval(t *testing.T) {
	manifest := makeTestManifestV2(t, testManifestV2Options{
		Name:       "promote-seal-test",
		Version:    "1.0.0",
		ExportPath: "main.run",
		EntryID:    "entry_run",
	})
	tamperedManifest := makeTestManifestV2(t, testManifestV2Options{
		Name:       "promote-seal-test",
		Version:    "2.0.0",
		ExportPath: "main.run",
		EntryID:    "entry_run",
	})
	bundleJS := makeTestBundleV2(manifest, "promote-seal-test", "1.0.0", "main.run", "entry_run", "return {};")

	cases := []struct {
		name       string
		mutate     func(*store.App, *store.UnifiedAppBundle)
		wantStatus int
		wantWrite  bool
	}{
		{
			name:       "valid_sealed_v2_bundle",
			mutate:     func(*store.App, *store.UnifiedAppBundle) {},
			wantStatus: http.StatusOK,
			wantWrite:  true,
		},
		{
			name: "missing_approval_record",
			mutate: func(_ *store.App, b *store.UnifiedAppBundle) {
				b.ApprovalRecord = nil
				b.ApprovalDigest = ""
			},
			wantStatus: http.StatusConflict,
			wantWrite:  false,
		},
		{
			name: "tampered_approval_record",
			mutate: func(_ *store.App, b *store.UnifiedAppBundle) {
				b.ApprovalRecord = json.RawMessage(strings.Replace(string(b.ApprovalRecord), `"ownerId":"test-owner"`, `"ownerId":"attacker"`, 1))
			},
			wantStatus: http.StatusConflict,
			wantWrite:  false,
		},
		{
			name: "tampered_manifest_digest",
			mutate: func(_ *store.App, b *store.UnifiedAppBundle) {
				b.Manifest = tamperedManifest
			},
			wantStatus: http.StatusConflict,
			wantWrite:  false,
		},
		{
			name: "tampered_bundle_digest",
			mutate: func(a *store.App, b *store.UnifiedAppBundle) {
				b.BundleJS += "\n// unapproved edit"
				a.BundleDigest = store.UnifiedAppBundleDigest([]byte(b.BundleJS))
			},
			wantStatus: http.StatusConflict,
			wantWrite:  false,
		},
	}

	for _, tc := range cases {
		// Run each promotion seal check against an isolated fixture and router.
		t.Run(tc.name, func(t *testing.T) {
			base, router := newUnifiedAppBundleControlFixture(t)
			sealed := sealTestManifestV2Bundle(t, &base.app, "sha256:"+strings.Repeat("f", 64), manifest, bundleJS)
			tc.mutate(&base.app, sealed)
			fixture := &bundleAwareTrafficFixture{
				trafficControlFixture: &trafficControlFixture{unifiedAppBundleControlStore: base},
				bundle:                sealed,
			}
			router.Post("/apps/{app_id}/promote", UnifiedAppTrafficHandler(fixture))
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/apps/"+base.app.AppID.String()+"/promote", strings.NewReader(`{"expected_active_app_id":""}`))
			router.ServeHTTP(rec, req)
			// Expect tampered or unsealed v2 bundles to fail closed with 409 before PromoteUnifiedAppVersion runs.
			if rec.Code != tc.wantStatus || (fixture.promoted != uuid.Nil) != tc.wantWrite {
				t.Fatalf("%s: status=%d promoted=%s body=%s", tc.name, rec.Code, fixture.promoted, rec.Body.String())
			}
		})
	}
}
