package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
)

type routeResourceSource string

const (
	resourceFromWorkspace routeResourceSource = "workspace"
	resourceFromPath      routeResourceSource = "path"
	resourceFromQuery     routeResourceSource = "query"
)

type dynamicRequirementKind string

const (
	dynamicServiceCreate      dynamicRequirementKind = "service_create"
	dynamicBucketByName       dynamicRequirementKind = "bucket_by_name"
	dynamicSecretWrite        dynamicRequirementKind = "secret_write"
	dynamicWorkspaceApply     dynamicRequirementKind = "workspace_apply"
	dynamicConfigPlanAction   dynamicRequirementKind = "config_plan_action"
	dynamicWorkspacePlan      dynamicRequirementKind = "workspace_plan"
	dynamicDesiredConfigPlan  dynamicRequirementKind = "desired_config_plan"
	dynamicDesiredConfigApply dynamicRequirementKind = "desired_config_apply"
	dynamicSDKGenerate        dynamicRequirementKind = "sdk_generate"
	dynamicAppAccess          dynamicRequirementKind = "app_access"
	dynamicAppTokenAccess     dynamicRequirementKind = "app_token_access"
	workspaceAppTokensPath                           = "/workspace/app-tokens"
	importApplyControlPath                           = "/integrations/import/apply"
	importStatusControlPrefix                        = "/integrations/import/operations/"
)

type controlRequirementResolver interface {
	ResolveControlRequirements(context.Context, accesscontrol.Actor, dynamicRequirementKind, map[string]string, *http.Request) ([]accesscontrol.Requirement, error)
}

type routeRequirement struct {
	permission   accesscontrol.Permission
	resourceType accesscontrol.ResourceType
	source       routeResourceSource
	pathParam    string
}

type controlRoutePolicy struct {
	method       string
	pattern      string
	subtree      bool
	requirements []routeRequirement
}

var dynamicControlRequirements = map[string]dynamicRequirementKind{
	http.MethodPost + " /workspace/services":                dynamicServiceCreate,
	http.MethodDelete + " /workspace/buckets/{bucket_name}": dynamicBucketByName,
	http.MethodPut + " /workspace/secrets":                  dynamicSecretWrite,
	http.MethodPut + " /workspace/secrets/bulk":             dynamicSecretWrite,
	http.MethodDelete + " /workspace/secrets":               dynamicSecretWrite,
	http.MethodPost + " /workspace/config/apply":            dynamicWorkspaceApply,
	http.MethodPost + " /workspace/config/plan":             dynamicWorkspacePlan,
	http.MethodPatch + " /config/plans/{plan_id}/actions":   dynamicConfigPlanAction,
	http.MethodPost + " /sdk-config/plan":                   dynamicDesiredConfigPlan,
	http.MethodPost + " /sdk-config/apply":                  dynamicDesiredConfigApply,
	// Unified Apps share app lifecycle while retaining their own creation authority.
	http.MethodPost + " /unified-app-config/plan":            dynamicDesiredConfigPlan,
	http.MethodPost + " /unified-app-config/apply":           dynamicDesiredConfigApply,
	http.MethodGet + " /sdk-config/generation/{app_id}":      dynamicAppAccess,
	http.MethodPost + " /mcp-config/plan":                    dynamicDesiredConfigPlan,
	http.MethodPost + " /mcp-config/apply":                   dynamicDesiredConfigApply,
	http.MethodPost + " /webhook-config/plan":                dynamicDesiredConfigPlan,
	http.MethodPost + " /webhook-config/apply":               dynamicDesiredConfigApply,
	http.MethodPost + " /sdks/generate":                      dynamicSDKGenerate,
	http.MethodPost + " /integrations/{service_id}/generate": dynamicSDKGenerate,
	http.MethodPost + " /apps/{app_id}/deprecate":            dynamicAppAccess,
	// Diagnostics resolve the immutable version to its family and require a separate private-data grant.
	http.MethodGet + " /apps/{app_id}/executions/{execution_id}/diagnostics": dynamicAppAccess,
	// Recovery reads and triggers resolve ordinary read/manage grants on the exact family.
	http.MethodGet + " /apps/{app_id}/executions/{execution_id}/attempts": dynamicAppAccess,
	http.MethodPost + " /apps/{app_id}/executions/{execution_id}/rerun":   dynamicAppAccess,
	// Failure messages use receipt-reader grants resolved against the persisted app family.
	http.MethodGet + " /apps/{app_id}/executions/{execution_id}/failure": dynamicAppAccess,
	// Traffic discovery and promotion use the same family boundary and durable control audit.
	// Schedule management resolves the persisted app family before granting access.
	http.MethodGet + " /apps/{app_id}/schedules":                  dynamicAppAccess,
	http.MethodPut + " /apps/{app_id}/schedules":                  dynamicAppAccess,
	http.MethodDelete + " /apps/{app_id}/schedules/{schedule_id}": dynamicAppAccess,
	http.MethodGet + " /apps/{app_id}/traffic":                    dynamicAppAccess,
	http.MethodPost + " /apps/{app_id}/promote":                   dynamicAppAccess,
	http.MethodPost + " /apps/{app_id}/undeprecate":               dynamicAppAccess,
	http.MethodDelete + " /apps/{app_id}/":                        dynamicAppAccess,
	http.MethodGet + " /apps/{app_id}/openapi":                    dynamicAppAccess,
	// Readiness shares app read scope; the handler separately checks each bucket metadata permission.
	http.MethodGet + " /apps/{app_id}/try-readiness": dynamicAppAccess,
	// Source export additionally enforces app.manage in its handler.
	http.MethodGet + " /apps/{app_id}/config":         dynamicAppAccess,
	http.MethodGet + " /sdks/{app_id}/download":       dynamicAppAccess,
	http.MethodPost + " /workspace/app-tokens":        dynamicAppTokenAccess,
	http.MethodPost + " /workspace/app-tokens/rotate": dynamicAppTokenAccess,
	http.MethodDelete + " /workspace/app-tokens":      dynamicAppTokenAccess,
}

// These endpoints need a valid current identity but deliberately have no RBAC
// requirement: users must be able to inspect and revoke their own credential
// even after their workspace grants have been removed.
var authenticatedOnlyControlRoutes = map[string]struct{}{
	// Agent session ownership is enforced by the runtime; actual tools retain resource-specific API authorization.
	http.MethodGet + " /agent/status":                 {},
	http.MethodGet + " /agent/sessions":               {},
	http.MethodPost + " /agent/sessions":              {},
	http.MethodGet + " /agent/sessions/{id}":          {},
	http.MethodDelete + " /agent/sessions/{id}":       {},
	http.MethodGet + " /agent/sessions/{id}/messages": {},
	http.MethodPost + " /agent/responses":             {},
	http.MethodPost + " /agent/client-tools/{id}":     {},
	// Runtime ownership checks protect each single-use approval decision.
	http.MethodPost + " /agent/approvals/{id}": {},

	http.MethodGet + " /auth/whoami":      {},
	http.MethodPost + " /auth/cli/logout": {},
	// A user manages only their own OAuth consents; no workspace RBAC grant
	// governs this, matching /auth/whoami's authenticated-only shape.
	http.MethodGet + " /oauth/connected-apps":                {},
	http.MethodDelete + " /oauth/connected-apps/{client_id}": {},
}

func workspaceRequirement(permission accesscontrol.Permission) routeRequirement {
	return routeRequirement{permission: permission, resourceType: accesscontrol.ResourceWorkspace, source: resourceFromWorkspace}
}

func pathRequirement(permission accesscontrol.Permission, resourceType accesscontrol.ResourceType, param string) routeRequirement {
	return routeRequirement{permission: permission, resourceType: resourceType, source: resourceFromPath, pathParam: param}
}

// controlRESTPolicies is the server-owned, machine-validated authorization
// contract for control-plane HTTP routes. Registry proxy routes are exact,
// even though their transport is mounted by prefix, so newly added Registry
// endpoints remain denied until this local policy is deliberately extended.
var controlRESTPolicies = []controlRoutePolicy{
	// Registered agent management never accepts runtime deployment or app credentials.
	{http.MethodGet, "/agents", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentRead)}},
	{http.MethodPost, "/agents", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentManage)}},
	{http.MethodGet, "/agents/{agent_id}", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentRead)}},
	{http.MethodPut, "/agents/{agent_id}", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentManage)}},
	{http.MethodGet, "/agents/{agent_id}/history", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentRead)}},
	{http.MethodGet, "/agents/{agent_id}/grants", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentRead)}},
	{http.MethodPut, "/agents/{agent_id}/grants", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAccessManage)}},
	{http.MethodPost, "/agents/{agent_id}/tokens", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentManage)}},
	{http.MethodGet, "/agents/{agent_id}/tokens", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentRead)}},
	{http.MethodDelete, "/agents/{agent_id}/tokens/{token_id}", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAgentManage)}},
	{http.MethodPost, "/bridges/pairings", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBridgeManage)}},
	{http.MethodGet, "/bridges", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBridgeRead)}},
	{http.MethodDelete, "/bridges/{pairing_id}", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBridgeManage)}},
	{http.MethodPut, "/bridges/{pairing_id}/profiles", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBridgeManage)}},
	{http.MethodGet, "/bridges/{pairing_id}/manifests", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBridgeRead)}},
	{http.MethodGet, "/agent/status", false, nil},
	{http.MethodGet, "/agent/sessions", false, nil},
	{http.MethodPost, "/agent/sessions", false, nil},
	{http.MethodGet, "/agent/sessions/{id}", false, nil},
	{http.MethodDelete, "/agent/sessions/{id}", false, nil},
	{http.MethodGet, "/agent/sessions/{id}/messages", false, nil},
	{http.MethodPost, "/agent/responses", false, nil},
	{http.MethodPost, "/agent/client-tools/{id}", false, nil},
	// Approval grants are conversation-scoped; they do not bypass tool permissions.
	{http.MethodPost, "/agent/approvals/{id}", false, nil},

	{http.MethodGet, "/auth/whoami", false, nil},
	{http.MethodPost, "/auth/cli/logout", false, nil},
	{http.MethodGet, "/oauth/connected-apps", false, nil},
	{http.MethodDelete, "/oauth/connected-apps/{client_id}", false, nil},
	{http.MethodGet, "/audit/export", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionAuditRead),
	}},
	// Private webhook messages require independent diagnostics and receipt grants before any handler or decryption.
	{http.MethodGet, "/workspace/services/{service_id}/webhooks/{registration_id}/receipts/{event_id}/diagnostics", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceRead, accesscontrol.ResourceService, "service_id"),
		pathRequirement(accesscontrol.PermissionWebhookDiagnosticsRead, accesscontrol.ResourceService, "service_id"),
		workspaceRequirement(accesscontrol.PermissionAuditRead),
	}},
	// Imported catalog reads and writes share service RBAC; handlers additionally enforce actor and bucket scope.
	{http.MethodGet, "/workspace/services/{service_id}/versions/{version_id}/mcp-catalog", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceRead, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPost, "/workspace/services/{service_id}/versions/{version_id}/mcp-catalog/discover", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
		workspaceRequirement(accesscontrol.PermissionCatalogueImport),
	}},
	{http.MethodPost, "/workspace/services/{service_id}/versions/{version_id}/mcp-catalog/apply", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
		workspaceRequirement(accesscontrol.PermissionCatalogueImport),
	}},
	{http.MethodPost, "/workspace/services/{service_id}/versions/{version_id}/refresh", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodDelete, "/workspace/services/{service_id}", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	// Cross-repo published service extensions expose immutable versioned defaults;
	// planning and publishing require catalogue.manage and listing requires catalogue.read.
	{http.MethodPost, "/services/plan", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueManage),
	}},
	{http.MethodPost, "/services/publish", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueManage),
	}},
	{http.MethodGet, "/services/published", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueRead),
	}},
	{http.MethodPost, "/workspace/services", false, nil},
	{http.MethodGet, "/workspace/connect-branding", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionWorkspaceRead),
	}},
	{http.MethodPut, "/workspace/connect-branding", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionWorkspaceUpdate),
	}},
	{http.MethodGet, "/workspace/managed-auth", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionWorkspaceRead),
	}},
	{http.MethodPut, "/workspace/managed-auth", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionWorkspaceUpdate),
	}},
	// Disabling delegation changes workspace authorization and needs the same permission as enabling it.
	{http.MethodDelete, "/workspace/managed-auth", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionWorkspaceUpdate),
	}},
	{http.MethodPut, "/workspace/buckets/{bucket_id}/values", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionBucketManage, accesscontrol.ResourceBucket, "bucket_id"),
	}},
	{http.MethodDelete, "/workspace/buckets/{bucket_id}/values", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionBucketManage, accesscontrol.ResourceBucket, "bucket_id"),
	}},
	// Generic secret mutation is independently authorized against the explicit bucket resource.
	{http.MethodPost, "/workspace/buckets/{bucket_id}/secrets/{secret_id}/reveal", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionCredentialsReveal, accesscontrol.ResourceBucket, "bucket_id"),
	}},
	{http.MethodPut, "/workspace/buckets/{bucket_id}/secrets/{secret_id}/exportable", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionCredentialsManage, accesscontrol.ResourceBucket, "bucket_id"),
	}},
	{http.MethodPut, "/workspace/buckets/{bucket_id}/secrets", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionCredentialsManage, accesscontrol.ResourceBucket, "bucket_id"),
	}},
	{http.MethodPost, "/workspace/buckets/{bucket_id}/services/{service_id}/connect/sessions", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionConnectionManage, accesscontrol.ResourceBucket, "bucket_id"),
		pathRequirement(accesscontrol.PermissionServiceConsume, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodDelete, "/workspace/buckets/{bucket_id}/auth/connections/{connection_id}", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionConnectionManage, accesscontrol.ResourceBucket, "bucket_id"),
	}},
	{http.MethodPost, "/workspace/buckets", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionBucketManage),
	}},
	{http.MethodDelete, "/workspace/buckets/{bucket_name}", false, nil},
	{http.MethodPut, "/workspace/secrets", false, nil},
	{http.MethodPut, "/workspace/secrets/bulk", false, nil},
	{http.MethodDelete, "/workspace/secrets", false, nil},
	{http.MethodPost, workspaceAppTokensPath, false, nil},
	// Token rotation shares the family-scoped dynamic policy declared in dynamicControlRequirements.
	{http.MethodPost, workspaceAppTokensPath + "/rotate", false, nil},
	{http.MethodDelete, workspaceAppTokensPath, false, nil},

	{http.MethodPost, "/workspace/config/plan", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionWorkspaceRead),
	}},
	{http.MethodPost, "/workspace/config/apply", false, nil},
	{http.MethodPatch, "/config/plans/{plan_id}/actions", false, nil},
	{http.MethodPost, "/sdk-config/plan", false, nil},
	{http.MethodPost, "/sdk-config/apply", false, nil},
	{http.MethodPost, "/unified-app-config/plan", false, nil},
	{http.MethodPost, "/unified-app-config/apply", false, nil},
	{http.MethodGet, "/sdk-config/generation/{app_id}", false, nil},
	{http.MethodPost, "/apps/{app_id}/deprecate", false, nil},
	// The dynamic resolver and handler both protect private execution diagnostics.
	{http.MethodGet, "/apps/{app_id}/executions/{execution_id}/diagnostics", false, nil},
	// Manual recovery mutations use the normal control-plane audit boundary.
	{http.MethodGet, "/apps/{app_id}/executions/{execution_id}/attempts", false, nil},
	{http.MethodPost, "/apps/{app_id}/executions/{execution_id}/rerun", false, nil},
	// Audited operator reconciliation requires explicit Unified App management on the family.
	{http.MethodPost, "/apps/{family_id}/requests/{request_id}/reconcile", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionAppUnifiedAppManage, accesscontrol.ResourceApp, "family_id"),
	}},
	// Message-only reads remain subject to app visibility and execution-history authorization.
	{http.MethodGet, "/apps/{app_id}/executions/{execution_id}/failure", false, nil},
	// Explicitly admit these routes to authorization and mutation auditing.
	// Saved input shares private config management authority on every verb.
	{http.MethodGet, "/apps/{app_id}/schedules", false, nil},
	{http.MethodPut, "/apps/{app_id}/schedules", false, nil},
	{http.MethodDelete, "/apps/{app_id}/schedules/{schedule_id}", false, nil},
	{http.MethodGet, "/apps/{app_id}/traffic", false, nil},
	{http.MethodPost, "/apps/{app_id}/promote", false, nil},
	{http.MethodPost, "/apps/{app_id}/undeprecate", false, nil},
	{http.MethodDelete, "/apps/{app_id}/", false, nil},
	// Family deletion uses the stable family ID directly, so policy resolution needs no version lookup.
	{http.MethodDelete, "/app-families/{app_family_id}", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionAppManage, accesscontrol.ResourceApp, "app_family_id"),
	}},
	{http.MethodGet, "/apps/{app_id}/openapi", false, nil},
	{http.MethodGet, "/apps/{app_id}/try-readiness", false, nil},
	{http.MethodGet, "/apps/{app_id}/config", false, nil},
	{http.MethodPost, "/mcp-config/plan", false, nil},
	{http.MethodPost, "/mcp-config/apply", false, nil},
	// Secret replacement is workspace-managed; service, ownership, and bucket checks are also enforced by planning.
	{http.MethodPost, "/webhook-config/signing-secret/plan", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAppWebhookManage)}},
	{http.MethodPost, "/webhook-config/plan", false, nil},
	{http.MethodPost, "/webhook-config/apply", false, nil},

	{http.MethodPost, "/integrations/preview_openapi", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueImport),
	}},
	{http.MethodPost, "/integrations/import/plan", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueImport),
	}},
	{http.MethodPost, importApplyControlPath, false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueImport),
	}},
	// Status uses the same import grant so every actor allowed to mutate can
	// recover its outcome without exposing plan metadata to read-only roles.
	{http.MethodGet, importStatusControlPrefix + "{operation_id}", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueImport),
	}},
	{http.MethodPost, "/integrations/start", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueImport),
	}},
	{http.MethodPost, "/integrations/session/{session_id}/actions", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueImport),
	}},
	{http.MethodGet, "/integrations/sessions/active", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueRead),
	}},
	{http.MethodGet, "/integrations/session/{session_id}", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueRead),
	}},
	{http.MethodGet, "/integrations/session/{session_id}/review-summary", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueRead),
	}},
	{http.MethodGet, "/integrations/session/{session_id}/stream", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueRead),
	}},
	{http.MethodGet, "/integrations/{service_id}/versions/{version}/revision", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceRead, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPost, "/integrations/versions/revisions", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueRead),
	}},
	{http.MethodPost, "/integrations/versions/resolve", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionCatalogueRead),
	}},
	// Registry lifecycle reads are visible to service readers; mutations still require workspace management and Registry ownership.
	{http.MethodGet, "/integrations/{service_id}/lifecycle", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceRead, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPut, "/integrations/{service_id}/lifecycle", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodDelete, "/integrations/{service_id}/lifecycle", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodDelete, "/integrations/{service_id}", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPut, "/integrations/{service_id}/versions/{version}/deprecate", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPut, "/integrations/{service_id}/versions/{version}/public", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPut, "/integrations/{service_id}/versions/{version}/execution-policy", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	// Display metadata still requires service management; Registry additionally enforces ownership.
	{http.MethodPatch, "/integrations/{service_id}/details", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPut, "/integrations/{service_id}/public", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPut, "/integrations/{service_id}/execution-policy", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPut, "/integrations/{service_id}/drift-watch", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPost, "/integrations/{service_id}/drift/{drift_id}/dismiss", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, "service_id"),
	}},
	{http.MethodPost, "/integrations/{service_id}/generate", false, []routeRequirement{
		pathRequirement(accesscontrol.PermissionServiceConsume, accesscontrol.ResourceService, "service_id"),
		workspaceRequirement(accesscontrol.PermissionAppSDKCreate),
	}},
	{http.MethodGet, "/account", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionAccountRead),
	}},
	// Hosted updates use the account-management boundary, including server-side authorization on every mutation.
	{http.MethodGet, "/account/engine", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAccountRead)}},
	{http.MethodGet, "/account/engine/access", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAccountRead)}},
	{http.MethodPost, "/account/engine/upgrade", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionAccountManage)}},
	// Billing recovery retains the same read/manage split as other account operations.
	{http.MethodGet, "/account/billing", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBillingRead)}},
	{http.MethodGet, "/account/billing/access", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBillingRead)}},
	{http.MethodPost, "/account/billing/link", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBillingManage)}},
	{http.MethodPost, "/account/billing/sync", false, []routeRequirement{workspaceRequirement(accesscontrol.PermissionBillingManage)}},
	{http.MethodGet, "/account/balance/stream", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionBillingRead),
	}},
	{http.MethodPut, "/account", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionAccountManage),
	}},
	{http.MethodPost, "/account/regenerate-key", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionAccountManage),
	}},
	{http.MethodPut, "/account/auto-topup", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionBillingManage),
	}},
	{http.MethodGet, "/credits/pricing", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionBillingRead),
	}},
	{http.MethodPost, "/leads", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionAccountManage),
	}},
	{http.MethodPost, "/sdks/generate", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionAppSDKCreate),
	}},
	{http.MethodGet, "/sdks/{app_id}/download", false, nil},
	{http.MethodGet, "/sdks/job/{job_id}/stream", false, []routeRequirement{
		workspaceRequirement(accesscontrol.PermissionAppSDKRead),
	}},
}

func controlAuthorizationMiddlewareWithAudit(authorizer accesscontrol.Authorizer, resolver controlRequirementResolver, recorder accesscontrol.AuditRecorder) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveControlAuthorizationRequest(w, r, next, authorizer, resolver, recorder)
		})
	}
}

// serveControlAuthorizationRequest admits only fully resolved, authorized
// requests; reviewed resolution failures stop here with their safe diagnostics.
func serveControlAuthorizationRequest(w http.ResponseWriter, r *http.Request, next http.Handler, authorizer accesscontrol.Authorizer, resolver controlRequirementResolver, recorder accesscontrol.AuditRecorder) {
	// Other request classes own their authorization boundaries.
	if classifyEngineRequest(r) != requestClassControl || isGraphQLControlPath(r.URL.Path) {
		next.ServeHTTP(w, r)
		return
	}
	started := time.Now()
	actor, ok := accesscontrol.ActorFromContext(r.Context())
	// Anonymous requests must never reach resource resolution.
	if !ok {
		denyUnauthenticatedControlRequest(w, r, recorder, started)
		return
	}
	requirements, policy, resolutionErr := resolveControlRESTPolicyWithError(r, resolver)
	// Audit, errors, and downstream plan capture must all use the same concrete permissions.
	if resolutionErr == nil {
		requirements, resolutionErr = accesscontrol.ResolveAppRequirements(r.Context(), actor, requirements)
	}
	// Unknown policies and unreviewed failures retain the existing fail-closed response.
	if !diagnosableControlResolution(resolutionErr) || authorizer == nil {
		denyUnclassifiedControlRequest(w, r, recorder, actor, policy, started)
		return
	}
	// Available app, service, and bucket grants take precedence over validation details.
	if !authorizeControlRequirements(w, r, recorder, actor, authorizer, resolver, requirements, policy, started, resolutionErr) {
		return
	}
	// A diagnostic is a terminal rejection, never permission to execute a partial plan.
	if resolutionErr != nil {
		writeControlResolutionError(w, r, recorder, actor, requirements, policy, resolutionErr)
		return
	}
	serveAuthorizedControlRequest(w, r, next, recorder, actor, requirements, policy)
}

// denyUnauthenticatedControlRequest records the canonical denial before writing
// either the generic or import-specific safe authorization envelope.
func denyUnauthenticatedControlRequest(w http.ResponseWriter, r *http.Request, recorder accesscontrol.AuditRecorder, started time.Time) {
	finishControlAuthorization(w, r, started, "", 0, "unauthenticated")
	_ = recordControlAudit(r.Context(), recorder, newControlAuditEvent(r, accesscontrol.Actor{}, controlAuditAction(r.Method), r.URL.Path, nil, accesscontrol.AuditDenied, http.StatusUnauthorized, "unauthenticated"))
	writeControlAuthorizationError(w, r, accesscontrol.ErrAuthenticationRequired)
}

// denyUnclassifiedControlRequest keeps fail-closed policy decisions observable
// while allowing import routes to retain their recovery fields.
func denyUnclassifiedControlRequest(w http.ResponseWriter, r *http.Request, recorder accesscontrol.AuditRecorder, actor accesscontrol.Actor, policy string, started time.Time) {
	finishControlAuthorization(w, r, started, policy, 0, "unclassified")
	_ = recordControlAudit(r.Context(), recorder, newControlAuditEvent(r, actor, controlAuditAction(r.Method), policy, nil, accesscontrol.AuditDenied, http.StatusForbidden, "policy_denied"))
	writeControlAuthorizationError(w, r, accesscontrol.ErrPolicyDenied)
}

// authorizeControlRequirements evaluates the resolved grants once and routes a
// denial through the surface-specific bounded response contract.
func authorizeControlRequirements(w http.ResponseWriter, r *http.Request, recorder accesscontrol.AuditRecorder, actor accesscontrol.Actor, authorizer accesscontrol.Authorizer, resolver controlRequirementResolver, requirements []accesscontrol.Requirement, policy string, started time.Time, resolutionErr error) bool {
	err := accesscontrol.AuthorizeAll(r.Context(), authorizer, requirements...)
	outcome := controlResolutionOutcome(resolutionErr)
	// A missing grant overrides any otherwise actionable resolution failure.
	if err != nil {
		outcome = "denied"
	}
	finishControlAuthorization(w, r, started, policy, len(requirements), outcome)
	// Successful grant checks still leave resolution errors terminal at the caller.
	if err == nil {
		return true
	}
	err = enrichControlPermissionDenial(r.Context(), actor, authorizer, resolver, err)
	event := newControlAuditEvent(r, actor, controlAuditAction(r.Method), policy, requirements, accesscontrol.AuditDenied, http.StatusForbidden, "permission_denied")
	setAuditMissingRequirements(&event, accesscontrol.MissingRequirements(err))
	_ = recordControlAudit(r.Context(), recorder, event)
	writeControlAuthorizationError(w, r, err)
	return false
}

// serveAuthorizedControlRequest holds secret disclosures until their final audit is durable.
func serveAuthorizedControlRequest(w http.ResponseWriter, r *http.Request, next http.Handler, recorder accesscontrol.AuditRecorder, actor accesscontrol.Actor, requirements []accesscontrol.Requirement, policy string) {
	mutation, sensitiveRead := controlRequestAuditMode(r, requirements)
	authorizedRequest := requestWithControlAuditEvidence(r, requirements, mutation)
	if !mutation && !sensitiveRead {
		next.ServeHTTP(w, authorizedRequest)
		return
	}
	// Mutations and sensitive reads fail before execution when the durable audit
	// sink is unavailable; otherwise a successful user action could be
	// impossible to reconstruct during incident response.
	if !recordAuthorizedControlAttempt(w, r, recorder, actor, requirements, policy) {
		return
	}
	streamingRead := sensitiveRead && isStreamingControlRequest(r.URL.Path)
	writer := newAuditStatusWriter(w, mutation || (sensitiveRead && !streamingRead), false, mutation)
	if recovered, panicked := serveAuditedHandler(next, writer, authorizedRequest); panicked {
		recordAuthorizedControlPanic(authorizedRequest, recorder, actor, requirements, policy)
		panic(recovered)
	}
	finalizeAuthorizedControlAudit(authorizedRequest, recorder, actor, requirements, policy, sensitiveRead && !streamingRead, writer)
}

func requestWithControlAuditEvidence(r *http.Request, requirements []accesscontrol.Requirement, mutation bool) *http.Request {
	authorizedContext := accesscontrol.ContextWithRequiredPermissions(r.Context(), requirements)
	if mutation {
		authorizedContext = accesscontrol.ContextWithMutationAuditEvidence(authorizedContext)
	}
	return r.WithContext(authorizedContext)
}

func isControlMutation(method string) bool {
	return method != http.MethodGet && method != http.MethodHead
}

// recordAuthorizedControlAttempt fails mutations closed when their durable
// attempt audit is unavailable and preserves import recovery metadata.
func recordAuthorizedControlAttempt(w http.ResponseWriter, r *http.Request, recorder accesscontrol.AuditRecorder, actor accesscontrol.Actor, requirements []accesscontrol.Requirement, policy string) bool {
	preflight := newControlAuditEvent(r, actor, controlAuditAction(r.Method), policy, requirements, accesscontrol.AuditAttempted, 0, "attempted")
	if err := requireControlAudit(r.Context(), recorder, preflight); err != nil {
		slog.ErrorContext(r.Context(), "control mutation blocked because audit is unavailable", slog.Any("error", err))
		// Import mutations use the same slim recovery contract even when Engine
		// blocks them before Registry can observe the operation.
		if isImportControlRoute(r) {
			writeImportControlError(w, http.StatusServiceUnavailable, "IMPORT_AUDIT_UNAVAILABLE", "import apply is unavailable because control audit could not be recorded", "authorization", "", "not_committed", "fused-cli import apply --help")
			return false
		}
		http.Error(w, `{"error":"audit service unavailable"}`, http.StatusServiceUnavailable)
		return false
	}
	return true
}

// importControlError is Engine's bounded pre-Registry projection of the same
// recovery fields returned by Registry apply and status handlers.
type importControlError struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Phase       string `json:"phase"`
	OperationID string `json:"operation_id"`
	CommitState string `json:"commit_state"`
	Recovery    string `json:"recovery"`
}

// writeControlAuthorizationError preserves shared denial behavior outside the
// import surface and emits the slim safe contract for import recovery routes.
func writeControlAuthorizationError(w http.ResponseWriter, r *http.Request, err error) {
	// Only import routes promise operation recovery metadata.
	if !isImportControlRoute(r) {
		// Authorization ends unsafe requests before their handlers, so their mutation state is proven uncommitted.
		if isControlMutation(r.Method) {
			accesscontrol.WriteAuthorizationMutationError(w, err, "authorization", "", "not_committed", r.Context())
			return
		}
		accesscontrol.WriteAuthorizationError(w, err)
		return
	}
	status, authorizationCode := accesscontrol.AuthorizationErrorStatusCode(err)
	code, message, recovery := importAuthorizationFailure(authorizationCode)
	operationID := importControlOperationID(r.URL.Path)
	commitState := "not_committed"
	// A denied status read says nothing about the referenced mutation's outcome.
	if r.Method == http.MethodGet {
		commitState = "unknown"
	}
	writeImportControlError(w, status, code, message, "authorization", operationID, commitState, recovery)
}

// isImportControlRoute limits route-specific envelopes to the two reviewed
// import operations without weakening generic Engine authorization responses.
func isImportControlRoute(r *http.Request) bool {
	// Nil requests cannot match either reviewed control operation.
	if r == nil {
		return false
	}
	// Apply is an exact mutation route; wrong methods retain generic fail-closed errors.
	if r.Method == http.MethodPost && r.URL.Path == importApplyControlPath {
		return true
	}
	// Status admits exactly one path segment so unrelated subtrees never inherit its contract.
	operationID := strings.TrimPrefix(r.URL.Path, importStatusControlPrefix)
	return r.Method == http.MethodGet && operationID != r.URL.Path && operationID != "" && !strings.Contains(operationID, "/")
}

// importAuthorizationFailure maps shared Engine denial codes to stable import
// selectors while keeping permission details out of the response message.
func importAuthorizationFailure(code string) (string, string, string) {
	// Authentication has a distinct remediation from an authenticated denial.
	if code == "authentication_required" {
		return "IMPORT_AUTHENTICATION_REQUIRED", "authentication is required for this import operation", "fused-cli login"
	}
	// Policy configuration failures remain server-owned rather than caller denials.
	if code == "authorization_policy_invalid" {
		return "IMPORT_AUTHORIZATION_POLICY_INVALID", "import authorization policy is unavailable", "fused-cli import apply --help"
	}
	// Permission cannot be self-granted; the workspace access command gives an
	// authorized owner the exact bounded path for assigning an importer role.
	return "IMPORT_AUTHORIZATION_DENIED", "permission is required for this import operation", "fused-cli team access workspace set --help"
}

// importControlOperationID returns only a canonical UUID from the status path
// so untrusted route text cannot enter error output or recovery commands.
func importControlOperationID(path string) string {
	value := strings.TrimPrefix(path, importStatusControlPrefix)
	operationID, err := uuid.Parse(value)
	// Apply paths and malformed status paths have no safe operation identity.
	if err != nil {
		return ""
	}
	return operationID.String()
}

// writeImportControlError emits only stable import recovery metadata and never
// includes authorization internals, request bodies, credentials, or raw errors.
func writeImportControlError(w http.ResponseWriter, status int, code, message, phase, operationID, commitState, recovery string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": importControlError{
		Code: code, Message: message, Phase: phase, OperationID: operationID,
		CommitState: commitState, Recovery: recovery,
	}})
}

func recordAuthorizedControlPanic(r *http.Request, recorder accesscontrol.AuditRecorder, actor accesscontrol.Actor, requirements []accesscontrol.Requirement, policy string) {
	event := newControlAuditEvent(r, actor, controlAuditAction(r.Method), policy, requirements, accesscontrol.AuditFailed, http.StatusInternalServerError, "handler_panic")
	_ = recordControlAudit(r.Context(), recorder, event)
}

func finalizeAuthorizedControlAudit(r *http.Request, recorder accesscontrol.AuditRecorder, actor accesscontrol.Actor, requirements []accesscontrol.Requirement, policy string, failClosed bool, writer *auditStatusWriter) {
	status := writer.statusCode()
	outcome := controlAuditOutcome(status)
	reason := controlAuditReason(outcome, status)
	if writer.bodyOverflow {
		status, outcome, reason = http.StatusServiceUnavailable, accesscontrol.AuditFailed, "response_too_large"
	}
	event := newControlAuditEvent(r, actor, controlAuditAction(r.Method), policy, requirements, outcome, status, reason)
	applyMutationAuditEvidence(r.Context(), &event)
	err := recordControlAudit(r.Context(), recorder, event)
	finishAuditedResponse(writer, failClosed, err)
}

// applyMutationAuditEvidence maps bounded handler result facts onto the one
// canonical final control audit event.
func applyMutationAuditEvidence(ctx context.Context, event *accesscontrol.AuditEvent) {
	evidence, ok := accesscontrol.MutationAuditEvidenceFromContext(ctx)
	if !ok {
		// Reads and unaudited paths have no mutation result to project.
		return
	}
	applyConnectBrandingAuditEvidence(event, evidence.ConnectBrandingChanges)
	applySecretExportAuditEvidence(event, evidence)
	// Preserve cancellation, rollback, and audit infrastructure reasons ahead of a Registry diagnosis.
	if event.Outcome == accesscontrol.AuditFailed && event.ReasonCode == "" && evidence.WorkspaceRegistryFailure != "" {
		event.ReasonCode = evidence.WorkspaceRegistryFailure
	}
	if event.Outcome == accesscontrol.AuditFailed && evidence.Cancelled {
		event.Outcome = accesscontrol.AuditCancelled
		event.ReasonCode = "request_cancelled"
		if evidence.RolledBack {
			// Cancellation is the primary result, while this bounded reason retains
			// the stronger transaction fact without persisting an error string.
			event.ReasonCode = "transaction_rolled_back"
		}
		return
	}
	if event.Outcome == accesscontrol.AuditFailed && evidence.RolledBack {
		event.Outcome = accesscontrol.AuditRolledBack
		event.ReasonCode = "transaction_rolled_back"
		return
	}
	if event.Outcome == accesscontrol.AuditSucceeded && evidence.Unchanged {
		// Immutable convergence remains a success. The existing allowlisted
		// boolean distinguishes it without inspecting a response or plan body.
		event.Metadata["changed"] = false
	}
}

// applyConnectBrandingAuditEvidence adds the fixed mutation diff only for the
// branding route; a zero count keeps unrelated control audit records unchanged.
func applyConnectBrandingAuditEvidence(event *accesscontrol.AuditEvent, changes accesscontrol.ConnectBrandingAuditChanges) {
	if !changes.Present {
		// Unrelated mutations retain their existing compact metadata shape.
		return
	}
	event.Metadata["display_name_changed"] = changes.DisplayName
	event.Metadata["logo_url_changed"] = changes.LogoURL
	event.Metadata["primary_color_changed"] = changes.PrimaryColor
	event.Metadata["support_url_changed"] = changes.SupportURL
	event.Metadata["privacy_url_changed"] = changes.PrivacyURL
	event.Metadata["changed_field_count"] = changes.Count
}

func isStreamingControlRequest(path string) bool {
	return strings.HasSuffix(strings.TrimSuffix(path, "/"), "/stream")
}

// requiresSensitiveReadAudit includes each supported app token type in the sensitive-read audit boundary.
func requiresSensitiveReadAudit(requirements []accesscontrol.Requirement) bool {
	for _, requirement := range requirements {
		switch requirement.Permission {
		case accesscontrol.PermissionBucketValuesRead,
			accesscontrol.PermissionCredentialsMetadataRead,
			accesscontrol.PermissionAppTokensManage,
			accesscontrol.PermissionAppSDKTokensManage,
			accesscontrol.PermissionAppUnifiedAppTokensManage,
			accesscontrol.PermissionAppMCPTokensManage,
			accesscontrol.PermissionAppAPITokensManage,
			accesscontrol.PermissionConnectionRead,
			accesscontrol.PermissionAccountRead,
			accesscontrol.PermissionBillingRead,
			accesscontrol.PermissionAuditRead,
			accesscontrol.PermissionAccessRead:
			return true
		}
	}
	return false
}

func firstControlRequirementResolver(resolvers []controlRequirementResolver) controlRequirementResolver {
	if len(resolvers) == 0 {
		return nil
	}
	return resolvers[0]
}

func isGraphQLControlPath(path string) bool {
	return path == "/graphql" || path == "/engine/graphql"
}

// resolveControlRESTPolicy preserves the boolean policy-check contract: even a
// reviewed validation error is unresolved and must never admit a handler.
func resolveControlRESTPolicy(r *http.Request, resolver controlRequirementResolver) ([]accesscontrol.Requirement, string, bool) {
	requirements, policy, err := resolveControlRESTPolicyWithError(r, resolver)
	return requirements, policy, err == nil
}

// resolveControlRESTPolicyWithError retains reviewed resolver diagnostics while
// returning the available grant requirements for the same fail-closed boundary.
func resolveControlRESTPolicyWithError(r *http.Request, resolver controlRequirementResolver) ([]accesscontrol.Requirement, string, error) {
	actor, ok := accesscontrol.ActorFromContext(r.Context())
	// Resource resolution requires an authenticated workspace identity.
	if !ok {
		return nil, "", accesscontrol.ErrPolicyDenied
	}
	// Only server-owned route patterns can establish an authorization policy.
	for _, policy := range controlRESTPolicies {
		params, matched := matchControlRoute(policy, r.Method, r.URL.Path)
		// Nonmatching routes cannot lend their grants to this request.
		if !matched {
			continue
		}
		requirements, valid := materializeRouteRequirements(policy.requirements, params, r.URL.Query(), actor.WorkspaceID)
		// Malformed resource identities do not define usable grant requirements.
		if !valid {
			continue
		}
		kind := dynamicControlRequirements[policy.method+" "+policy.pattern]
		// Dynamic routes must resolve their entire body-derived authority before dispatch.
		if kind != "" {
			// Body- and database-derived requirements are part of the same all-or-
			// nothing authorization decision. Missing resolution is a denial, never
			// permission to run with only the static subset.
			if resolver == nil {
				return nil, policy.pattern, accesscontrol.ErrPolicyDenied
			}
			dynamic, err := resolver.ResolveControlRequirements(r.Context(), actor, kind, params, r)
			return append(requirements, dynamic...), policy.pattern, err
		}
		return requirements, policy.pattern, nil
	}
	return nil, "", accesscontrol.ErrPolicyDenied
}

func matchControlRoute(policy controlRoutePolicy, method, path string) (map[string]string, bool) {
	if policy.method != method {
		return nil, false
	}
	if policy.subtree {
		return matchRoutePrefix(policy.pattern, path)
	}
	return matchRouteSegments(policy.pattern, path)
}

func matchRoutePrefix(pattern, path string) (map[string]string, bool) {
	patternParts := splitRoutePath(pattern)
	pathParts := splitRoutePath(path)
	if len(pathParts) < len(patternParts) {
		return nil, false
	}
	return matchRouteParts(patternParts, pathParts[:len(patternParts)])
}

func matchRouteSegments(pattern, path string) (map[string]string, bool) {
	patternParts := splitRoutePath(pattern)
	pathParts := splitRoutePath(path)
	if len(patternParts) != len(pathParts) {
		return nil, false
	}
	return matchRouteParts(patternParts, pathParts)
}

func matchRouteParts(patternParts, pathParts []string) (map[string]string, bool) {
	params := make(map[string]string)
	for i, patternPart := range patternParts {
		if strings.HasPrefix(patternPart, "{") && strings.HasSuffix(patternPart, "}") {
			params[strings.TrimSuffix(strings.TrimPrefix(patternPart, "{"), "}")] = pathParts[i]
			continue
		}
		if patternPart != pathParts[i] {
			return nil, false
		}
	}
	return params, true
}

func splitRoutePath(path string) []string {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func materializeRouteRequirements(templates []routeRequirement, params map[string]string, query map[string][]string, workspaceID uuid.UUID) ([]accesscontrol.Requirement, bool) {
	requirements := make([]accesscontrol.Requirement, 0, len(templates))
	for _, template := range templates {
		resourceID := workspaceID
		if template.source == resourceFromPath {
			parsed, err := uuid.Parse(params[template.pathParam])
			if err != nil {
				// Invalid resource identities cannot be authorized safely. Leave
				// request-shape errors to the handler only after a valid policy exists.
				return nil, false
			}
			resourceID = parsed
		}
		if template.source == resourceFromQuery {
			parsed, err := uuid.Parse(firstQueryValue(query[template.pathParam]))
			if err != nil {
				return nil, false
			}
			resourceID = parsed
		}
		requirements = append(requirements, accesscontrol.Requirement{
			Permission: template.permission,
			Resource:   accesscontrol.ResourceRef{Type: template.resourceType, ID: resourceID},
		})
	}
	return requirements, true
}

func firstQueryValue(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func finishControlAuthorization(w http.ResponseWriter, r *http.Request, started time.Time, policy string, requirements int, outcome string) {
	w.Header().Add("Server-Timing", fmt.Sprintf("engine_authz;dur=%.3f", float64(time.Since(started).Microseconds())/1000))
	trace.SpanFromContext(r.Context()).AddEvent("engine.authorization.route", trace.WithAttributes(
		attribute.String("engine.authorization.policy", policy),
		attribute.String("engine.authorization.method", r.Method),
		attribute.Int("engine.authorization.requirements", requirements),
		attribute.String("engine.authorization.outcome", outcome),
	))
}

func validateControlRESTPolicies() error {
	seen := make(map[string]struct{}, len(controlRESTPolicies))
	for _, policy := range controlRESTPolicies {
		if err := validateControlRESTPolicy(policy, seen); err != nil {
			return err
		}
	}
	if err := validateDynamicPolicyReferences(seen); err != nil {
		return err
	}
	return validateAuthenticatedOnlyPolicyReferences(seen)
}

func validateControlRESTPolicy(policy controlRoutePolicy, seen map[string]struct{}) error {
	key := policy.method + " " + policy.pattern
	if _, duplicate := seen[key]; duplicate {
		return fmt.Errorf("duplicate control route policy: %s", key)
	}
	seen[key] = struct{}{}
	if err := validateControlRequirementMode(key, policy); err != nil {
		return err
	}
	if err := validateRouteRequirements(policy); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if policy.subtree && isRegistryProxyPolicy(policy.pattern) {
		return fmt.Errorf("Registry proxy policy must be exact: %s", key)
	}
	return nil
}

func validateControlRequirementMode(key string, policy controlRoutePolicy) error {
	_, authenticatedOnly := authenticatedOnlyControlRoutes[key]
	if authenticatedOnly && len(policy.requirements) != 0 {
		return fmt.Errorf("authenticated-only route has RBAC requirements: %s", key)
	}
	if len(policy.requirements) == 0 && dynamicControlRequirements[key] == "" && !authenticatedOnly {
		return fmt.Errorf("control route policy has no requirements: %s", key)
	}
	return nil
}

func isRegistryProxyPolicy(pattern string) bool {
	for _, prefix := range []string{"/integrations", "/account", "/credits", "/leads", "/sdks"} {
		if pattern == prefix || strings.HasPrefix(pattern, prefix+"/") {
			return true
		}
	}
	return false
}

func validateDynamicPolicyReferences(policies map[string]struct{}) error {
	for key := range dynamicControlRequirements {
		if _, ok := policies[key]; !ok {
			return fmt.Errorf("dynamic resolver has no route policy: %s", key)
		}
	}
	return nil
}

func validateAuthenticatedOnlyPolicyReferences(policies map[string]struct{}) error {
	for key := range authenticatedOnlyControlRoutes {
		if _, ok := policies[key]; !ok {
			return fmt.Errorf("authenticated-only route has no policy: %s", key)
		}
		if dynamicControlRequirements[key] != "" {
			return fmt.Errorf("authenticated-only route has dynamic requirements: %s", key)
		}
	}
	return nil
}

func validateRouteRequirements(policy controlRoutePolicy) error {
	for _, requirement := range policy.requirements {
		if err := validateRouteRequirement(policy.pattern, requirement); err != nil {
			return err
		}
	}
	return nil
}

// validateRouteRequirement accepts trusted app action templates while rejecting malformed route policies.
func validateRouteRequirement(pattern string, requirement routeRequirement) error {
	if err := accesscontrol.ValidatePolicyPermission(requirement.permission); err != nil {
		return err
	}
	if err := accesscontrol.ValidateResourceType(requirement.resourceType); err != nil {
		return err
	}
	switch requirement.source {
	case resourceFromWorkspace:
		if requirement.resourceType != accesscontrol.ResourceWorkspace {
			return fmt.Errorf("workspace source must use workspace resource type")
		}
	case resourceFromPath:
		if !strings.Contains(pattern, "{"+requirement.pathParam+"}") {
			return fmt.Errorf("path parameter %q is absent", requirement.pathParam)
		}
	case resourceFromQuery:
		if requirement.pathParam == "" {
			return fmt.Errorf("query parameter is required")
		}
	default:
		return fmt.Errorf("unknown resource source %q", requirement.source)
	}
	return nil
}
