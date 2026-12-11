package accesscontrol

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

type Permission string

const (
	// Agent management is separate from runtime communication grants and app permissions.
	PermissionAgentRead   Permission = "agent.read"
	PermissionAgentManage Permission = "agent.manage"
	// Bridge grants scope local-provider registration separately from app execution.
	PermissionBridgeRead      Permission = "bridge.read"
	PermissionBridgeManage    Permission = "bridge.manage"
	PermissionWorkspaceRead   Permission = "workspace.read"
	PermissionWorkspaceUpdate Permission = "workspace.update"
	PermissionServiceRead     Permission = "service.read"
	PermissionServiceConsume  Permission = "service.consume"
	PermissionServiceManage   Permission = "service.manage"
	// Raw webhook messages require an explicit service-scoped grant, independently of receipt access.
	PermissionWebhookDiagnosticsRead  Permission = "service.webhook.diagnostics.read"
	PermissionBucketRead              Permission = "bucket.read"
	PermissionBucketValuesRead        Permission = "bucket.values.read"
	PermissionBucketUse               Permission = "bucket.use"
	PermissionBucketManage            Permission = "bucket.manage"
	PermissionCredentialsMetadataRead Permission = "credentials.metadata.read"
	PermissionCredentialsManage       Permission = "credentials.manage"
	PermissionCredentialsReveal       Permission = "credentials.reveal"
	PermissionConnectionRead          Permission = "connection.read"
	PermissionConnectionManage        Permission = "connection.manage"
	// Generic app actions are internal dispatch templates, never grantable OAuth scopes.
	PermissionAppRead         Permission = "app.read"
	PermissionAppUse          Permission = "app.use"
	PermissionAppCreate       Permission = "app.create"
	PermissionAppManage       Permission = "app.manage"
	PermissionAppTokensManage Permission = "app.tokens.manage"

	PermissionAppSDKRead                Permission = "app.sdk.read"
	PermissionAppSDKUse                 Permission = "app.sdk.use"
	PermissionAppSDKCreate              Permission = "app.sdk.create"
	PermissionAppSDKManage              Permission = "app.sdk.manage"
	PermissionAppSDKTokensManage        Permission = "app.sdk.tokens.manage"
	PermissionAppUnifiedAppRead         Permission = "app.unified_app.read"
	PermissionAppUnifiedAppUse          Permission = "app.unified_app.use"
	PermissionAppUnifiedAppCreate       Permission = "app.unified_app.create"
	PermissionAppUnifiedAppManage       Permission = "app.unified_app.manage"
	PermissionAppUnifiedAppTokensManage Permission = "app.unified_app.tokens.manage"
	PermissionAppMCPRead                Permission = "app.mcp.read"
	PermissionAppMCPUse                 Permission = "app.mcp.use"
	PermissionAppMCPCreate              Permission = "app.mcp.create"
	PermissionAppMCPManage              Permission = "app.mcp.manage"
	PermissionAppMCPTokensManage        Permission = "app.mcp.tokens.manage"
	PermissionAppAPIRead                Permission = "app.api.read"
	PermissionAppAPIUse                 Permission = "app.api.use"
	PermissionAppAPICreate              Permission = "app.api.create"
	PermissionAppAPIManage              Permission = "app.api.manage"
	PermissionAppAPITokensManage        Permission = "app.api.tokens.manage"
	PermissionAppWebhookRead            Permission = "app.webhook.read"
	PermissionAppWebhookCreate          Permission = "app.webhook.create"
	PermissionAppWebhookManage          Permission = "app.webhook.manage"
	PermissionCatalogueRead             Permission = "catalogue.read"
	PermissionCatalogueImport           Permission = "catalogue.import"
	PermissionCatalogueManage           Permission = "catalogue.manage"
	// Cloud Registry permissions gate fallback reads and --cloud spec publication when a Local Registry is configured.
	PermissionCatalogueCloudRead        Permission = "catalogue.cloud.read"
	PermissionCatalogueCloudPublish     Permission = "catalogue.cloud.publish"
	PermissionAccountRead               Permission = "account.read"
	PermissionAccountManage             Permission = "account.manage"
	PermissionBillingRead               Permission = "billing.read"
	PermissionBillingManage             Permission = "billing.manage"
	PermissionNotificationUpdate        Permission = "notification.update"
	PermissionUnifiedAppDiagnosticsRead Permission = "app.unified_app.diagnostics.read"
	PermissionAuditRead                 Permission = "audit.read"
	PermissionAccessRead                Permission = "access.read"
	PermissionAccessManage              Permission = "access.manage"
)

var (
	ErrInvalidPermission = errors.New("invalid permission")

	allPermissions = []Permission{
		PermissionWorkspaceRead,
		PermissionWorkspaceUpdate,
		PermissionServiceRead,
		PermissionServiceConsume,
		PermissionServiceManage,
		PermissionWebhookDiagnosticsRead,
		PermissionBucketRead,
		PermissionBucketValuesRead,
		PermissionBucketUse,
		PermissionBucketManage,
		PermissionCredentialsMetadataRead,
		PermissionCredentialsManage,
		PermissionCredentialsReveal,
		PermissionConnectionRead,
		PermissionConnectionManage,
		PermissionAppSDKRead,
		PermissionAppSDKUse,
		PermissionAppSDKCreate,
		PermissionAppSDKManage,
		PermissionAppSDKTokensManage,
		PermissionAppUnifiedAppRead,
		PermissionAppUnifiedAppUse,
		PermissionAppUnifiedAppCreate,
		PermissionAppUnifiedAppManage,
		PermissionAppUnifiedAppTokensManage,
		PermissionAppMCPRead,
		PermissionAppMCPUse,
		PermissionAppMCPCreate,
		PermissionAppMCPManage,
		PermissionAppMCPTokensManage,
		PermissionAppAPIRead,
		PermissionAppAPIUse,
		PermissionAppAPICreate,
		PermissionAppAPIManage,
		PermissionAppAPITokensManage,
		PermissionAppWebhookRead,
		PermissionAppWebhookCreate,
		PermissionAppWebhookManage,
		PermissionCatalogueRead,
		PermissionCatalogueImport,
		PermissionCatalogueManage,
		PermissionCatalogueCloudRead,
		PermissionCatalogueCloudPublish,
		PermissionAccountRead,
		PermissionAccountManage,
		PermissionBillingRead,
		PermissionBillingManage,
		PermissionNotificationUpdate,
		PermissionAuditRead,
		PermissionUnifiedAppDiagnosticsRead,
		PermissionAccessRead,
		PermissionAccessManage,
		PermissionBridgeRead,
		PermissionBridgeManage,
		PermissionAgentRead,
		PermissionAgentManage,
	}
	permissionSet = newPermissionSet(allPermissions)
)

type ResourceType string

const (
	ResourceWorkspace ResourceType = "workspace"
	ResourceService   ResourceType = "service"
	ResourceBucket    ResourceType = "bucket"
	ResourceApp       ResourceType = "app"
)

var validResourceTypes = map[ResourceType]struct{}{
	ResourceWorkspace: {},
	ResourceService:   {},
	ResourceBucket:    {},
	ResourceApp:       {},
}

type ResourceRef struct {
	Type ResourceType
	ID   uuid.UUID
}

type Requirement struct {
	Permission Permission
	Resource   ResourceRef
}

// AllPermissions returns a copy so callers cannot mutate the process-wide
// catalogue used to reject unknown database role permissions.
func AllPermissions() []Permission {
	return append([]Permission(nil), allPermissions...)
}

func ValidatePermission(permission Permission) error {
	if _, ok := permissionSet[permission]; ok {
		return nil
	}
	return fmt.Errorf("%w: %q", ErrInvalidPermission, permission)
}

func ValidateResourceType(resourceType ResourceType) error {
	if _, ok := validResourceTypes[resourceType]; ok {
		return nil
	}
	return fmt.Errorf("invalid resource type: %q", resourceType)
}

// GrantableResourceTypes returns every resource type a role can bind this
// permission at, mirroring permissionSupportsRoleScope in roles.go: every
// permission can be granted workspace-wide, and some can additionally be
// granted narrowly at their own resource type. Callers that need to check
// "does this actor hold this permission anywhere" (rather than at one known
// resource) use this to enumerate which Scope() calls are meaningful.
func GrantableResourceTypes(permission Permission) []ResourceType {
	prefix, _, _ := strings.Cut(string(permission), ".")
	switch prefix {
	case "service":
		return []ResourceType{ResourceWorkspace, ResourceService}
	case "bucket", "credentials", "connection":
		return []ResourceType{ResourceWorkspace, ResourceBucket}
	case "app":
		return []ResourceType{ResourceWorkspace, ResourceApp}
	default:
		return []ResourceType{ResourceWorkspace}
	}
}

func newPermissionSet(permissions []Permission) map[Permission]struct{} {
	set := make(map[Permission]struct{}, len(permissions))
	for _, permission := range permissions {
		set[permission] = struct{}{}
	}
	return set
}
