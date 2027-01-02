package accesscontrol

import (
	"errors"
	"testing"
)

// TestPermissionCatalogueContainsUniqueValidNames keeps the public scope catalogue explicit and free of retired broad aliases.
func TestPermissionCatalogueContainsUniqueValidNames(t *testing.T) {
	permissions := AllPermissions()
	seen := make(map[Permission]struct{}, len(permissions))
	for _, permission := range permissions {
		// Persisted grants must always belong to the explicit permission catalogue.
		if err := ValidatePermission(permission); err != nil {
			t.Fatalf("ValidatePermission(%q): %v", permission, err)
		}
		// A repeated grant would corrupt Owner's all-permissions projection.
		if _, duplicate := seen[permission]; duplicate {
			t.Fatalf("permission catalogue repeats %q", permission)
		}
		seen[permission] = struct{}{}
	}
	// Clean-slate v1 permission catalogue contains 38 explicit permissions across workspace, service, bucket, token, bridge, audit payload, and Capability App scopes.
	if len(permissions) != 38 {
		t.Fatalf("permission catalogue contains %d entries, want 38", len(permissions))
	}
}

// TestExecutionPayloadReadGrantIsExplicitAndWorkspaceScoped prevents ordinary built-in roles from inheriting full execution payload reveal.
func TestExecutionPayloadReadGrantIsExplicitAndWorkspaceScoped(t *testing.T) {
	for _, role := range BuiltInRoles() {
		// Owner retains its all-permissions contract; Admin, Builder, and Viewer require an explicit payload reveal grant.
		if role.Slug != RoleOwner && roleHasPermission(role, PermissionExecutionPayloadRead) {
			t.Fatalf("%s implicitly reveals execution request/response payloads", role.Slug)
		}
	}
	// Execution payload reveal is strictly workspace-scoped and must not bind to service, bucket, or app scopes.
	if !permissionSupportsRoleScope(PermissionExecutionPayloadRead, ResourceWorkspace) ||
		permissionSupportsRoleScope(PermissionExecutionPayloadRead, ResourceService) ||
		permissionSupportsRoleScope(PermissionExecutionPayloadRead, ResourceBucket) ||
		permissionSupportsRoleScope(PermissionExecutionPayloadRead, ResourceApp) {
		t.Fatal("execution.payload.read must bind strictly to workspace scope")
	}
}

// TestWebhookDiagnosticsGrantIsExplicitAndServiceScoped prevents ordinary built-in roles inheriting body access.
func TestWebhookDiagnosticsGrantIsExplicitAndServiceScoped(t *testing.T) {
	for _, role := range BuiltInRoles() {
		// Owner retains its existing contract; all other roles require a separately authored diagnostic grant.
		if role.Slug != RoleOwner && roleHasPermission(role, PermissionWebhookDiagnosticsRead) {
			t.Fatalf("%s implicitly reveals webhook bodies", role.Slug)
		}
	}
	if !permissionSupportsRoleScope(PermissionWebhookDiagnosticsRead, ResourceService) || permissionSupportsRoleScope(PermissionWebhookDiagnosticsRead, ResourceApp) {
		// Webhook registrations are service resources, not Unified App families.
		t.Fatal("webhook diagnostics must bind to service scope")
	}
}

func TestValidatePermissionRejectsEmptyAndUnknownNames(t *testing.T) {
	for _, permission := range []Permission{"", "workspace.delete", " Workspace.read"} {
		if err := ValidatePermission(permission); !errors.Is(err, ErrInvalidPermission) {
			t.Fatalf("ValidatePermission(%q) error = %v, want ErrInvalidPermission", permission, err)
		}
	}
}

func TestAllPermissionsReturnsCopy(t *testing.T) {
	first := AllPermissions()
	first[0] = "changed"
	if second := AllPermissions(); second[0] != PermissionWorkspaceRead {
		t.Fatalf("AllPermissions exposed mutable catalogue: first entry = %q", second[0])
	}
}

func TestValidateResourceType(t *testing.T) {
	for _, resourceType := range []ResourceType{ResourceWorkspace, ResourceService, ResourceBucket, ResourceApp} {
		if err := ValidateResourceType(resourceType); err != nil {
			t.Fatalf("ValidateResourceType(%q): %v", resourceType, err)
		}
	}
	for _, resourceType := range []ResourceType{"", "team"} {
		if err := ValidateResourceType(resourceType); err == nil {
			t.Fatalf("ValidateResourceType(%q) unexpectedly succeeded", resourceType)
		}
	}
}

// TestRetiredLegacyPermissionsAreRejected verifies legacy draft SDK/MCP/API/webhook/app-token permissions fail closed.
func TestRetiredLegacyPermissionsAreRejected(t *testing.T) {
	for _, retired := range []Permission{
		"app.tokens.manage",
		"app.sdk.create",
		"app.mcp.create",
		"app.api.create",
		"app.webhook.create",
		"app.unified_app.tokens.manage",
		"app.unified_app.diagnostics.read",
		"agent.read",
		"agent.manage",
	} {
		// Legacy draft permission strings must never validate on the clean v1 catalogue.
		if ValidatePermission(retired) == nil {
			t.Fatalf("retired legacy permission %q was unexpectedly accepted", retired)
		}
	}
}

// TestExecutionTokenAndWebhookSubscribePermissionsEnforceScopes locks the new
// workspace token and bucket webhook subscription permissions to their intended scopes and built-in roles.
func TestExecutionTokenAndWebhookSubscribePermissionsEnforceScopes(t *testing.T) {
	// Token read/manage are workspace-level grants and must not bind to narrow resource scopes.
	for _, permission := range []Permission{PermissionTokenRead, PermissionTokenManage} {
		if !permissionSupportsRoleScope(permission, ResourceWorkspace) || permissionSupportsRoleScope(permission, ResourceBucket) {
			t.Fatalf("%s scope support invalid; expected workspace-only", permission)
		}
	}
	// Bucket webhook subscription must support both workspace and individual bucket bindings without leaking into app scope.
	if !permissionSupportsRoleScope(PermissionBucketWebhooksSubscribe, ResourceWorkspace) ||
		!permissionSupportsRoleScope(PermissionBucketWebhooksSubscribe, ResourceBucket) ||
		permissionSupportsRoleScope(PermissionBucketWebhooksSubscribe, ResourceApp) {
		t.Fatal("bucket.webhooks.subscribe must bind to workspace and bucket scopes only")
	}
	for _, slug := range []string{RoleOwner, RoleAdmin} {
		role := roleBySlug(t, slug)
		// Owner and Admin receive full token management and bucket webhook subscription grants.
		for _, permission := range []Permission{PermissionTokenRead, PermissionTokenManage, PermissionBucketWebhooksSubscribe} {
			if !roleHasPermission(role, permission) {
				t.Fatalf("role %q is missing %q", slug, permission)
			}
		}
	}
	for _, slug := range []string{RoleBuilder, RoleViewer} {
		role := roleBySlug(t, slug)
		// Builders and Viewers must not implicitly mint execution tokens or subscribe to buckets.
		for _, permission := range []Permission{PermissionTokenRead, PermissionTokenManage, PermissionBucketWebhooksSubscribe} {
			if roleHasPermission(role, permission) {
				t.Fatalf("role %q unexpectedly grants %q", slug, permission)
			}
		}
	}
}
