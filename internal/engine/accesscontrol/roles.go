package accesscontrol

import (
	"errors"
	"fmt"
)

const (
	RoleOwner          = "owner"
	RoleAdmin          = "admin"
	RoleBuilder        = "builder"
	RoleViewer         = "viewer"
	RoleServiceUser    = "service-user"
	RoleServiceManager = "service-manager"
	RoleBucketUser     = "bucket-user"
	RoleBucketManager  = "bucket-manager"
	RoleAppReader      = "app-reader"
	RoleAppUser        = "app-user"
	RoleAppManager     = "app-manager"
)

var ErrInvalidRoleDefinition = errors.New("invalid role definition")

type RoleDefinition struct {
	Slug        string
	DisplayName string
	ScopeType   ResourceType
	Permissions []Permission
}

var builtInRoles = []RoleDefinition{
	{
		Slug:        RoleOwner,
		DisplayName: "Owner",
		ScopeType:   ResourceWorkspace,
		Permissions: allPermissions,
	},
	{
		Slug:        RoleAdmin,
		DisplayName: "Admin",
		ScopeType:   ResourceWorkspace,
		Permissions: []Permission{
			PermissionWorkspaceRead,
			PermissionWorkspaceUpdate,
			PermissionBridgeRead,
			PermissionBridgeManage,
			PermissionServiceRead,
			PermissionServiceConsume,
			PermissionServiceManage,
			PermissionBucketRead,
			PermissionBucketValuesRead,
			PermissionBucketUse,
			PermissionBucketManage,
			PermissionBucketWebhooksSubscribe,
			PermissionTokenRead,
			PermissionTokenManage,
			PermissionCredentialsMetadataRead,
			PermissionCredentialsManage,
			PermissionConnectionRead,
			PermissionConnectionManage,
			PermissionAppRead,
			PermissionAppUse,
			PermissionAppCreate,
			PermissionAppManage,
			PermissionCatalogueRead,
			PermissionCatalogueImport,
			PermissionCatalogueManage,
			PermissionCatalogueCloudRead,
			PermissionCatalogueCloudPublish,
			PermissionAccountRead,
			PermissionBillingRead,
			PermissionNotificationUpdate,
			PermissionAuditRead,
			PermissionAccessRead,
			PermissionAccessManage,
		},
	},
	{
		Slug:        RoleBuilder,
		DisplayName: "Builder",
		ScopeType:   ResourceWorkspace,
		Permissions: []Permission{
			PermissionWorkspaceRead,
			PermissionAppCreate,
			PermissionCatalogueRead,
			PermissionAccountRead,
			PermissionBillingRead,
			PermissionNotificationUpdate,
		},
	},
	{
		Slug:        RoleViewer,
		DisplayName: "Viewer",
		ScopeType:   ResourceWorkspace,
		Permissions: []Permission{
			PermissionWorkspaceRead,
			PermissionCatalogueRead,
			PermissionAccountRead,
			PermissionBillingRead,
		},
	},
	{
		Slug:        RoleServiceUser,
		DisplayName: "Service user",
		ScopeType:   ResourceService,
		Permissions: []Permission{
			PermissionServiceRead,
			PermissionServiceConsume,
		},
	},
	{
		Slug:        RoleServiceManager,
		DisplayName: "Service manager",
		ScopeType:   ResourceService,
		Permissions: []Permission{
			PermissionServiceRead,
			PermissionServiceConsume,
			PermissionServiceManage,
		},
	},
	{
		Slug:        RoleBucketUser,
		DisplayName: "Bucket user",
		ScopeType:   ResourceBucket,
		Permissions: []Permission{
			PermissionBucketRead,
			PermissionBucketUse,
			PermissionBucketWebhooksSubscribe,
		},
	},
	{
		Slug:        RoleBucketManager,
		DisplayName: "Bucket manager",
		ScopeType:   ResourceBucket,
		Permissions: []Permission{
			PermissionBucketRead,
			PermissionBucketValuesRead,
			PermissionBucketUse,
			PermissionBucketManage,
			PermissionBucketWebhooksSubscribe,
			PermissionCredentialsMetadataRead,
			PermissionCredentialsManage,
			PermissionConnectionRead,
			PermissionConnectionManage,
		},
	},
	{
		Slug:        RoleAppReader,
		DisplayName: "App reader",
		ScopeType:   ResourceApp,
		Permissions: []Permission{PermissionAppRead},
	},
	{
		Slug:        RoleAppUser,
		DisplayName: "App user",
		ScopeType:   ResourceApp,
		Permissions: []Permission{
			PermissionAppRead,
			PermissionAppUse,
		},
	},
	{
		Slug:        RoleAppManager,
		DisplayName: "App manager",
		ScopeType:   ResourceApp,
		Permissions: []Permission{
			PermissionAppRead,
			PermissionAppUse,
			PermissionAppManage,
		},
	},
}

// BuiltInRoles returns deep copies because these definitions are later used as
// database seeds and must remain stable if a caller sorts or edits a slice.
func BuiltInRoles() []RoleDefinition {
	roles := make([]RoleDefinition, len(builtInRoles))
	for i, role := range builtInRoles {
		roles[i] = role
		roles[i].Permissions = nil
		for _, permission := range role.Permissions {
			// Role conveniences enumerate concrete app types; the generic template is never persisted.
			if IsAppAction(permission) {
				roles[i].Permissions = append(roles[i].Permissions, AppPermissions(permission)...)
			} else {
				roles[i].Permissions = append(roles[i].Permissions, permission)
			}
		}
	}
	return roles
}

func ValidateRoleDefinition(role RoleDefinition) error {
	if role.Slug == "" || role.DisplayName == "" {
		return fmt.Errorf("%w: slug and display name are required", ErrInvalidRoleDefinition)
	}
	if err := ValidateResourceType(role.ScopeType); err != nil {
		return fmt.Errorf("%w: role %q: %v", ErrInvalidRoleDefinition, role.Slug, err)
	}
	if len(role.Permissions) == 0 {
		return fmt.Errorf("%w: role %q has no permissions", ErrInvalidRoleDefinition, role.Slug)
	}
	return validateRolePermissions(role)
}

func validateRolePermissions(role RoleDefinition) error {
	seen := make(map[Permission]struct{}, len(role.Permissions))
	for _, permission := range role.Permissions {
		if err := ValidatePermission(permission); err != nil {
			return fmt.Errorf("%w: role %q: %v", ErrInvalidRoleDefinition, role.Slug, err)
		}
		if _, duplicate := seen[permission]; duplicate {
			return fmt.Errorf("%w: role %q repeats %q", ErrInvalidRoleDefinition, role.Slug, permission)
		}
		if !permissionSupportsRoleScope(permission, role.ScopeType) {
			return fmt.Errorf("%w: permission %q cannot be granted by %s role %q", ErrInvalidRoleDefinition, permission, role.ScopeType, role.Slug)
		}
		seen[permission] = struct{}{}
	}
	return nil
}

func permissionSupportsRoleScope(permission Permission, scope ResourceType) bool {
	for _, grantable := range GrantableResourceTypes(permission) {
		if grantable == scope {
			return true
		}
	}
	return false
}
