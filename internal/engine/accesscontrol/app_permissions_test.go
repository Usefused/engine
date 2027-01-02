package accesscontrol

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// TestAppCreationPermissionsAreIsolated verifies Capability App creation stays distinct and generic templates are never grantable.
func TestAppCreationPermissionsAreIsolated(t *testing.T) {
	workspace := ResourceRef{Type: ResourceWorkspace, ID: uuid.New()}
	snapshot, err := NewAuthorizationSnapshot(1, Grant{Permission: PermissionAppUnifiedAppCreate, Resource: workspace})
	// Fixture construction must use the same strict grant catalogue as production.
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{Authorization: snapshot}
	// Granted Capability App create permission must pass workspace creation checks.
	if err := (SnapshotAuthorizer{}).CheckAll(t.Context(), actor, Requirement{Permission: PermissionAppUnifiedAppCreate, Resource: workspace}); err != nil {
		t.Fatalf("unified_app create check failed: %v", err)
	}
	// Legacy draft app kinds must never map to valid permissions.
	for _, retiredKind := range []string{"sdk", "mcp", "api", "webhook"} {
		if ValidatePermission(AppPermission(retiredKind, PermissionAppCreate)) == nil {
			t.Errorf("retired kind %q produced a valid permission", retiredKind)
		}
	}
	for _, template := range []Permission{PermissionAppRead, PermissionAppUse, PermissionAppCreate, PermissionAppManage} {
		// Generic app templates cannot silently become directly grantable scopes.
		if ValidatePermission(template) == nil {
			t.Errorf("generic app template accepted: %s", template)
		}
	}
}

// TestAppConfigPermissionType verifies only Capability App ("unified_app") configurations are admitted.
func TestAppConfigPermissionType(t *testing.T) {
	for _, test := range []struct{ route, document, want string }{
		{"unified_app", `{"kind":"unified_app"}`, "unified_app"},
		{"unified_app", `{}`, "unified_app"},
		{"unified_app", `{"kind":"sdk"}`, ""},
		{"sdk", `{"kind":"sdk"}`, ""},
		{"mcp", `{"kind":"mcp"}`, ""},
		{"webhook", `{"kind":"webhook"}`, ""},
		{"unknown", `{}`, ""},
	} {
		got, err := AppTypeFromConfig(test.route, []byte(test.document))
		// Invalid or retired draft documents must fail before any side effects or resource lookup.
		if got != test.want || (err != nil) != (test.want == "") {
			t.Errorf("%s %s = %q, %v", test.route, test.document, got, err)
		}
	}
}

// TestCredentialSnapshotsDoNotShareOAuthScopes reproduces the same-subject cache-widening defect.
func TestCredentialSnapshotsDoNotShareOAuthScopes(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		workspace := ResourceRef{Type: ResourceWorkspace, ID: uuid.New()}
		permissions := []Permission{PermissionTokenManage, PermissionAppUnifiedAppCreate}
		// Both orders matter because the previous cache used whichever credential loaded last.
		if reverse {
			permissions[0], permissions[1] = permissions[1], permissions[0]
		}
		loader := &principalLoaderStub{principal: ControlPrincipal{
			WorkspaceID: workspace.ID, SubjectID: uuid.New(), CredentialID: uuid.New(), Revision: 1,
			CredentialSource: "oauth_client", EffectiveGrants: []Grant{{Permission: permissions[0], Resource: workspace}},
		}}
		authenticator := mustAuthenticator(t, loader, 1, AuthenticatorOptions{})
		_, err := authenticator.AuthenticateControlCredential(context.Background(), "narrow-first")
		// Initial authentication must establish the first independent cache entry.
		if err != nil {
			t.Fatal(err)
		}
		loader.principal.CredentialID = uuid.New()
		loader.principal.EffectiveGrants = []Grant{{Permission: permissions[1], Resource: workspace}}
		_, err = authenticator.AuthenticateControlCredential(context.Background(), "narrow-second")
		// The second credential shares a subject and revision but not its scope.
		if err != nil {
			t.Fatal(err)
		}
		for index, credential := range []string{"narrow-first", "narrow-second"} {
			actor, err := authenticator.AuthenticateControlCredential(context.Background(), credential)
			// Cache hits must preserve the credential-specific permission intersection.
			if err != nil {
				t.Fatal(err)
			}
			for target, permission := range permissions {
				err := (SnapshotAuthorizer{}).CheckAll(t.Context(), actor, Requirement{Permission: permission, Resource: workspace})
				// A credential must retain its own grant and deny the other credential's grant.
				if target == index && err != nil {
					t.Fatal(err)
				}
				// A cache hit must not inherit the sibling credential’s consent.
				if target != index && !errors.Is(err, ErrPermissionDenied) {
					t.Fatalf("credential scope leaked: %s grants %s: %v", credential, permission, err)
				}
			}
		}
	}
}
