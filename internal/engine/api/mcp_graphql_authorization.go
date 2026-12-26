package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
)

var (
	errInvalidGraphQLRequest = errors.New("invalid GraphQL request")
	errGraphQLPolicyMissing  = errors.New("GraphQL authorization policy missing")
)

type graphQLRequestPayload struct {
	Query         string         `json:"query"`
	OperationName string         `json:"operationName"`
	Variables     map[string]any `json:"variables"`
}

type graphQLFieldPolicy struct {
	permissions         []accesscontrol.Permission
	authenticated       bool
	scope               graphQLScopeMode
	resource            accesscontrol.ResourceType
	argument            string
	relatedPermission   accesscontrol.Permission
	relatedResource     accesscontrol.ResourceType
	relatedArgument     string
	protectedArgument   string
	protectedValue      string
	protectedPermission accesscontrol.Permission
	// excludeDelegatedClient marks a root field that a delegated OAuth token
	// (oauthprovider.IsOAuthClientActor) must never reach regardless of its
	// claimed scope, since that scope can include the very permission this
	// field checks (scopes are drawn from the same permission catalogue).
	excludeDelegatedClient bool
}

type graphQLScopeMode string

const (
	graphQLScopeWorkspace   graphQLScopeMode = "workspace"
	graphQLScopeArgument    graphQLScopeMode = "argument"
	graphQLScopeAppArgument graphQLScopeMode = "app_argument"
	// Collection roots pass the actor's complete authorized scope into SQL so
	// filtering happens before pagination and totals are calculated.
	graphQLScopeCollection graphQLScopeMode = "collection"
	graphQLScopeDeployment graphQLScopeMode = "deployment"
	graphQLScopeRelated    graphQLScopeMode = "related"
	graphQLScopeConnection graphQLScopeMode = "connection"
)

type graphQLAuthorizationPolicy struct {
	queryRoots    map[string]graphQLFieldPolicy
	mutationRoots map[string]graphQLFieldPolicy
	protected     map[string]graphQLFieldPolicy
}

// engineGraphQLPolicy is deliberately declared beside the Engine schema rather
// than inferred from operation names. Adding a root resolver without adding a
// policy is therefore a fail-closed server configuration error.
var engineGraphQLPolicy = graphQLAuthorizationPolicy{
	queryRoots: map[string]graphQLFieldPolicy{
		// Prompt may discover Registry operations before workspace activation, using the same catalogue grant as search.
		"classifyPromptOperation": permissions(accesscontrol.PermissionCatalogueRead),
		"appScaffoldRequirements": collectionPermissions(accesscontrol.ResourceService, accesscontrol.PermissionServiceRead),
		"currentActorAccess":      authenticatedOnly(),
		"app":                     collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		"apps":                    collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		// Family rows and totals obey the same app.read scope as exact versions.
		"appFamilies": collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		"appVersions": collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		"appServices": collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		// Operation discovery is exact-version state, so preflight resolves the app ID to its family authorization boundary.
		"mcpAppOperations":            appArgumentPermissions("app_id", accesscontrol.PermissionAppRead),
		"accessExplanation":           permissions(accesscontrol.PermissionAccessRead),
		"auditEvents":                 permissions(accesscontrol.PermissionAuditRead),
		"appBuildSelectors":           collectionPermissions(accesscontrol.ResourceWorkspace, accesscontrol.PermissionAppCreate),
		"appOwningTeams":              collectionPermissions(accesscontrol.ResourceWorkspace, accesscontrol.PermissionAppCreate),
		"users":                       permissions(accesscontrol.PermissionAccessRead),
		"user":                        permissions(accesscontrol.PermissionAccessRead),
		"userEffectiveAccess":         permissions(accesscontrol.PermissionAccessRead),
		"teamMembers":                 permissions(accesscontrol.PermissionAccessRead),
		"teams":                       permissions(accesscontrol.PermissionAccessRead),
		"team":                        permissions(accesscontrol.PermissionAccessRead),
		"operationGrants":             excludeDelegatedClients(permissions(accesscontrol.PermissionAccessRead)),
		"operationGrantImpact":        excludeDelegatedClients(permissions(accesscontrol.PermissionAccessRead)),
		"workspaceShares":             permissions(accesscontrol.PermissionAccessRead),
		"bucketReference":             collectionPermissions(accesscontrol.ResourceBucket, accesscontrol.PermissionBucketRead),
		"serviceReference":            collectionPermissions(accesscontrol.ResourceService, accesscontrol.PermissionServiceRead),
		"appReference":                collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		"appFamilyReference":          collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		"workspaceConnectionProfile":  argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead),
		"workspaceConnectionProfiles": permissions(accesscontrol.PermissionServiceRead),
		"mcpServers":                  collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		"mcpServerByName":             permissions(accesscontrol.PermissionAppMCPRead),
		"mcpAnalytics":                appArgumentPermissions("app_id", accesscontrol.PermissionAppRead, accesscontrol.PermissionAuditRead),
		"mcpSessions":                 appArgumentPermissions("app_id", accesscontrol.PermissionAppRead, accesscontrol.PermissionAuditRead),
		"bucketSummaries":             collectionPermissions(accesscontrol.ResourceBucket, accesscontrol.PermissionBucketRead),
		"bucketSummary":               argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionBucketRead),
		"bucketSummaryPage":           collectionPermissions(accesscontrol.ResourceBucket, accesscontrol.PermissionBucketRead),
		"bucketConnectSummary":        argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionBucketRead, accesscontrol.PermissionConnectionRead),
		"workspaceServices":           collectionPermissions(accesscontrol.ResourceService, accesscontrol.PermissionServiceRead),
		"workspaceServiceIds":         collectionPermissions(accesscontrol.ResourceService, accesscontrol.PermissionServiceRead),
		"workspaceServicePage":        collectionPermissions(accesscontrol.ResourceService, accesscontrol.PermissionServiceRead),
		// Exact registration reads retain the service resource boundary before any storage lookup.
		"workspaceWebhook":  argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead),
		"workspaceWebhooks": argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead),
		// The collection resolver passes the complete service scope into SQL before paging.
		"workspaceWebhookPage":        collectionPermissions(accesscontrol.ResourceService, accesscontrol.PermissionServiceRead),
		"webhookEvents":               argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead, accesscontrol.PermissionAuditRead),
		"webhookAnalytics":            argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead, accesscontrol.PermissionAuditRead),
		"engineExecutionEvents":       argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead, accesscontrol.PermissionAuditRead),
		"appExecutionEvents":          appArgumentPermissions("app_id", accesscontrol.PermissionAppRead, accesscontrol.PermissionAuditRead),
		"appExecutionAnalytics":       appArgumentPermissions("app_id", accesscontrol.PermissionAppRead, accesscontrol.PermissionAuditRead),
		"engineExecutionAnalytics":    argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead, accesscontrol.PermissionAuditRead),
		"workspaceExecutionAnalytics": permissions(accesscontrol.PermissionAuditRead),
		"publicServiceInsights":       argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead, accesscontrol.PermissionAuditRead),
		"serviceConsumers":            argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceRead),
		"workspaceNotifications":      permissions(accesscontrol.PermissionWorkspaceRead),
		"appTokens":                   argumentPermissions(accesscontrol.ResourceApp, "app_family_id", accesscontrol.PermissionAppTokensManage),
		"sdkBuckets":                  relatedCollectionPermissions(accesscontrol.ResourceApp, "app_family_id", accesscontrol.PermissionAppRead, accesscontrol.ResourceBucket, accesscontrol.PermissionBucketRead),
		"bucketSDKPage":               relatedCollectionPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionBucketRead, accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
		"bucketServicePage":           relatedCollectionPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionBucketRead, accesscontrol.ResourceService, accesscontrol.PermissionServiceRead),
		"bucketValues":                argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionBucketValuesRead),
		"bucketValuePage":             argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionBucketValuesRead),
		"secretMetas":                 argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionCredentialsMetadataRead),
		"secretMetaPage":              argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionCredentialsMetadataRead),
		"authConnections":             argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionConnectionRead),
		"authConnectionPage":          argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionConnectionRead),
		"connectionResources":         connectionPermissions("connection_id", accesscontrol.PermissionConnectionRead),
		// Viewing registered clients only needs access.read, matching teams/team;
		// creating or revoking a client needs access.manage (see mutationRoots).
		"oauthClients": excludeDelegatedClients(permissions(accesscontrol.PermissionAccessRead)),
		// The scope catalog only labels permission strings for the registration
		// form; gate it the same as oauthClients so it's reachable wherever that
		// page is, and never through a delegated OAuth token.
		"oauthScopeCatalog": excludeDelegatedClients(permissions(accesscontrol.PermissionAccessRead)),
		// Fused-as-code sync reads strictly enforce collection-level service.read and app.read scopes.
		"projectServiceContracts": collectionPermissions(accesscontrol.ResourceService, accesscontrol.PermissionServiceRead),
		"projectAppContracts":     collectionPermissions(accesscontrol.ResourceApp, accesscontrol.PermissionAppRead),
	},
	mutationRoots: map[string]graphQLFieldPolicy{
		// User/team identity and access management, and credential issuance,
		// must never be reachable through a delegated OAuth token: its scope is
		// drawn from this same permission catalogue, so a third party granted
		// e.g. access.manage for its own narrow purpose must not be able to use
		// that grant to create users, rotate credentials, or manage teams.
		"createUser":                        excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"updateUser":                        excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"suspendUser":                       excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"reactivateUser":                    excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"addTeamMember":                     excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"removeTeamMember":                  excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"issueUserCredential":               excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"revokeUserCredential":              excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"createTeam":                        excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"updateTeam":                        excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"archiveTeam":                       excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"setTeamWorkspaceRole":              excludeDelegatedClients(protectedValuePermissions("role", "OWNER", accesscontrol.PermissionAccountManage, accesscontrol.PermissionAccessManage)),
		"grantTeamServiceAccess":            excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"revokeTeamServiceAccess":           excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"grantTeamBucketAccess":             excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"revokeTeamBucketAccess":            excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"grantTeamAppAccess":                excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"revokeTeamAppAccess":               excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"grantOperationAccess":              excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"revokeOperationAccess":             excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"grantWorkspaceBucketAccess":        excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"revokeWorkspaceBucketAccess":       excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"grantWorkspaceAppAccess":           excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"revokeWorkspaceAppAccess":          excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"setWorkspaceConnectionProfile":     argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceManage),
		"resetWorkspaceConnectionProfile":   argumentPermissions(accesscontrol.ResourceService, "service_id", accesscontrol.PermissionServiceManage),
		"updateWorkspaceNotificationStatus": permissions(accesscontrol.PermissionNotificationUpdate),
		"deployMcpServer":                   deploymentPermissions(accesscontrol.PermissionWorkspaceRead),
		"deprecateApp":                      appArgumentPermissions("app_id", accesscontrol.PermissionAppManage),
		"undeprecateApp":                    appArgumentPermissions("app_id", accesscontrol.PermissionAppManage),
		"deactivateApp":                     appArgumentPermissions("app_id", accesscontrol.PermissionAppManage),
		"upsertSecrets":                     argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionCredentialsManage),
		"deleteSecrets":                     argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionCredentialsManage),
		"startConnectSession":               connectSessionPermissions(),
		"deleteAuthConnection":              argumentPermissions(accesscontrol.ResourceBucket, "bucket_id", accesscontrol.PermissionConnectionManage),
		"setDefaultConnectionResource":      connectionPermissions("connection_id", accesscontrol.PermissionConnectionManage),
		"rediscoverConnectionResources":     connectionPermissions("connection_id", accesscontrol.PermissionConnectionManage),
		"refreshMissingServiceContracts":    permissions(accesscontrol.PermissionServiceManage),
		// Registering or revoking an OAuth client is itself the capability a
		// delegated OAuth token must never carry, regardless of its scope.
		"createOAuthClient": excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
		"revokeOAuthClient": excludeDelegatedClients(permissions(accesscontrol.PermissionAccessManage)),
	},
	protected: map[string]graphQLFieldPolicy{
		// An MCP execution token is a credential, even when reached through a
		// read-only root or a fragment, so selecting it requires token management.
		"MCPServer.execution_token": excludeDelegatedClients(permissions(accesscontrol.PermissionAppMCPTokensManage)),
		"BucketValue.value":         permissions(accesscontrol.PermissionBucketValuesRead),
		// Literal connection bindings can contain configuration values that are
		// more sensitive than the surrounding connection-profile metadata.
		"WorkspaceConnectionBinding.literal_value": permissions(accesscontrol.PermissionCredentialsMetadataRead),
		"WorkspaceConnectionProfile.profile":       permissions(accesscontrol.PermissionCredentialsMetadataRead),
	},
}

func permissions(values ...accesscontrol.Permission) graphQLFieldPolicy {
	return graphQLFieldPolicy{permissions: values, scope: graphQLScopeWorkspace}
}

// excludeDelegatedClients wraps any policy constructor to additionally deny
// the field to a delegated OAuth token actor, independent of its granted
// scope. Use it for sensitive control-plane mutations (credential rotation,
// user/team management, OAuth client management itself) that a third party
// must never reach through a token issued to a Fused user.
func excludeDelegatedClients(policy graphQLFieldPolicy) graphQLFieldPolicy {
	policy.excludeDelegatedClient = true
	return policy
}

func protectedValuePermissions(argument, value string, protected accesscontrol.Permission, values ...accesscontrol.Permission) graphQLFieldPolicy {
	return graphQLFieldPolicy{
		permissions: values, scope: graphQLScopeWorkspace,
		protectedArgument: argument, protectedValue: value, protectedPermission: protected,
	}
}

func authenticatedOnly() graphQLFieldPolicy {
	return graphQLFieldPolicy{authenticated: true, scope: graphQLScopeWorkspace}
}

func argumentPermissions(resource accesscontrol.ResourceType, argument string, values ...accesscontrol.Permission) graphQLFieldPolicy {
	return graphQLFieldPolicy{permissions: values, scope: graphQLScopeArgument, resource: resource, argument: argument}
}

func appArgumentPermissions(argument string, values ...accesscontrol.Permission) graphQLFieldPolicy {
	return graphQLFieldPolicy{permissions: values, scope: graphQLScopeAppArgument, resource: accesscontrol.ResourceApp, argument: argument}
}

func collectionPermissions(resource accesscontrol.ResourceType, values ...accesscontrol.Permission) graphQLFieldPolicy {
	return graphQLFieldPolicy{permissions: values, scope: graphQLScopeCollection, resource: resource}
}

func deploymentPermissions(values ...accesscontrol.Permission) graphQLFieldPolicy {
	return graphQLFieldPolicy{permissions: values, scope: graphQLScopeDeployment}
}

func connectionPermissions(argument string, values ...accesscontrol.Permission) graphQLFieldPolicy {
	return graphQLFieldPolicy{
		permissions: values, scope: graphQLScopeConnection, resource: accesscontrol.ResourceBucket, argument: argument,
	}
}

// connectSessionPermissions requires both bucket ownership and target-service consumption before consent begins.
func connectSessionPermissions() graphQLFieldPolicy {
	return graphQLFieldPolicy{
		permissions: []accesscontrol.Permission{accesscontrol.PermissionConnectionManage, accesscontrol.PermissionBucketUse},
		scope:       graphQLScopeArgument, resource: accesscontrol.ResourceBucket, argument: "bucket_id",
		relatedPermission: accesscontrol.PermissionServiceConsume, relatedResource: accesscontrol.ResourceService, relatedArgument: "service_id",
	}
}

func relatedCollectionPermissions(resource accesscontrol.ResourceType, argument string, permission accesscontrol.Permission, relatedResource accesscontrol.ResourceType, relatedPermission accesscontrol.Permission) graphQLFieldPolicy {
	return graphQLFieldPolicy{
		permissions: []accesscontrol.Permission{permission}, scope: graphQLScopeRelated, resource: resource, argument: argument,
		relatedPermission: relatedPermission, relatedResource: relatedResource,
	}
}

func validateGraphQLAuthorizationPolicy(schema *graphql.Schema, policy graphQLAuthorizationPolicy) error {
	if err := validateRootPolicies(schema.QueryType(), policy.queryRoots); err != nil {
		return err
	}
	if err := validateRootPolicies(schema.MutationType(), policy.mutationRoots); err != nil {
		return err
	}
	for path, fieldPolicy := range policy.protected {
		parts := strings.Split(path, ".")
		if len(parts) != 2 || !schemaHasObjectField(schema, parts[0], parts[1]) {
			return fmt.Errorf("%w: protected field %q does not exist", errGraphQLPolicyMissing, path)
		}
		if err := validateFieldPolicy(path, fieldPolicy); err != nil {
			return err
		}
	}
	return nil
}

func validateRootPolicies(root *graphql.Object, policies map[string]graphQLFieldPolicy) error {
	if root == nil {
		return fmt.Errorf("%w: root type is absent", errGraphQLPolicyMissing)
	}
	for fieldName := range root.Fields() {
		// Schema-to-policy coverage prevents a newly added resolver from becoming
		// reachable before its permissions are deliberately classified.
		fieldPolicy, ok := policies[fieldName]
		if !ok {
			return fmt.Errorf("%w: %s.%s", errGraphQLPolicyMissing, root.Name(), fieldName)
		}
		if err := validateFieldPolicy(root.Name()+"."+fieldName, fieldPolicy); err != nil {
			return err
		}
	}
	for fieldName := range policies {
		// Policy-to-schema coverage rejects stale declarations so renames cannot
		// silently leave reviewers believing a removed rule is still enforced.
		if _, ok := root.Fields()[fieldName]; !ok {
			return fmt.Errorf("%w: stale %s.%s", errGraphQLPolicyMissing, root.Name(), fieldName)
		}
	}
	return nil
}

// validateFieldPolicy validates trusted shared-app templates before a GraphQL schema is mounted.
func validateFieldPolicy(path string, policy graphQLFieldPolicy) error {
	if policy.authenticated {
		if len(policy.permissions) != 0 || policy.scope != graphQLScopeWorkspace {
			return fmt.Errorf("%w: %s has an invalid authenticated-only policy", errGraphQLPolicyMissing, path)
		}
		return nil
	}
	if len(policy.permissions) == 0 {
		return fmt.Errorf("%w: %s has no permission", errGraphQLPolicyMissing, path)
	}
	for _, permission := range policy.permissions {
		if err := accesscontrol.ValidatePolicyPermission(permission); err != nil {
			return fmt.Errorf("%w: %s: %v", errGraphQLPolicyMissing, path, err)
		}
	}
	if err := validateProtectedValuePolicy(path, policy); err != nil {
		return err
	}
	if err := validateRelatedArgumentPolicy(path, policy); err != nil {
		return err
	}
	return validatePolicyScope(path, policy)
}

// validateRelatedArgumentPolicy verifies an optional second exact resource declared beside an ordinary argument scope.
func validateRelatedArgumentPolicy(path string, policy graphQLFieldPolicy) error {
	// Most fields have one resource and require no secondary validation.
	if policy.relatedArgument == "" {
		return nil
	}
	// A secondary exact resource is meaningful only beside an exact primary argument.
	if policy.scope != graphQLScopeArgument {
		return fmt.Errorf("%w: %s has a related argument outside argument scope", errGraphQLPolicyMissing, path)
	}
	// Secondary resources must remain exact non-workspace identities.
	if accesscontrol.ValidateResourceType(policy.relatedResource) != nil || policy.relatedResource == accesscontrol.ResourceWorkspace {
		return fmt.Errorf("%w: %s has an invalid related argument resource", errGraphQLPolicyMissing, path)
	}
	// An invalid secondary capability must fail schema construction before the route mounts.
	if err := accesscontrol.ValidatePolicyPermission(policy.relatedPermission); err != nil {
		return fmt.Errorf("%w: %s has an invalid related argument permission: %v", errGraphQLPolicyMissing, path, err)
	}
	return nil
}

// validateProtectedValuePolicy ensures sensitive field policies remain valid before requests can execute.
func validateProtectedValuePolicy(path string, policy graphQLFieldPolicy) error {
	configured := policy.protectedArgument != "" || policy.protectedValue != "" || policy.protectedPermission != ""
	if !configured {
		return nil
	}
	if policy.protectedArgument == "" || policy.protectedValue == "" {
		return fmt.Errorf("%w: %s has an incomplete protected value policy", errGraphQLPolicyMissing, path)
	}
	if err := accesscontrol.ValidatePolicyPermission(policy.protectedPermission); err != nil {
		return fmt.Errorf("%w: %s has an invalid protected permission: %v", errGraphQLPolicyMissing, path, err)
	}
	return nil
}

func validatePolicyScope(path string, policy graphQLFieldPolicy) error {
	switch policy.scope {
	case graphQLScopeWorkspace, graphQLScopeDeployment:
		return nil
	case graphQLScopeCollection:
		return validateCollectionPolicyScope(path, policy)
	case graphQLScopeArgument, graphQLScopeAppArgument, graphQLScopeConnection:
		return validateArgumentPolicyScope(path, policy)
	case graphQLScopeRelated:
		return validateRelatedPolicyScope(path, policy)
	default:
		return fmt.Errorf("%w: %s has unknown scope mode %q", errGraphQLPolicyMissing, path, policy.scope)
	}
}

// validateCollectionPolicyScope permits a read-only any-type creation gate for builder discovery.
func validateCollectionPolicyScope(path string, policy graphQLFieldPolicy) error {
	// These selectors disclose no app rows and need any explicit workspace create grant.
	if (path == "EngineQuery.appBuildSelectors" || path == "EngineQuery.appOwningTeams") && policy.resource == accesscontrol.ResourceWorkspace && len(policy.permissions) == 1 && policy.permissions[0] == accesscontrol.PermissionAppCreate {
		return nil
	}
	if accesscontrol.ValidateResourceType(policy.resource) != nil || policy.resource == accesscontrol.ResourceWorkspace {
		return fmt.Errorf("%w: %s has an invalid collection scope", errGraphQLPolicyMissing, path)
	}
	return nil
}

func validateArgumentPolicyScope(path string, policy graphQLFieldPolicy) error {
	if policy.argument == "" || accesscontrol.ValidateResourceType(policy.resource) != nil || policy.resource == accesscontrol.ResourceWorkspace {
		return fmt.Errorf("%w: %s has an invalid argument scope", errGraphQLPolicyMissing, path)
	}
	return nil
}

// validateRelatedPolicyScope validates both sides of a related-resource authorization boundary.
func validateRelatedPolicyScope(path string, policy graphQLFieldPolicy) error {
	if policy.argument == "" || accesscontrol.ValidateResourceType(policy.resource) != nil || accesscontrol.ValidateResourceType(policy.relatedResource) != nil {
		return fmt.Errorf("%w: %s has an invalid related scope", errGraphQLPolicyMissing, path)
	}
	if err := accesscontrol.ValidatePolicyPermission(policy.relatedPermission); err != nil {
		return fmt.Errorf("%w: %s has invalid related permission: %v", errGraphQLPolicyMissing, path, err)
	}
	return nil
}

func schemaHasObjectField(schema *graphql.Schema, typeName, fieldName string) bool {
	named, ok := schema.TypeMap()[typeName]
	if !ok {
		return false
	}
	object, ok := named.(*graphql.Object)
	if !ok {
		return false
	}
	_, ok = object.Fields()[fieldName]
	return ok
}

type graphQLAuthorizationPlan struct {
	requirements            []accesscontrol.Requirement
	scopes                  []graphQLScopeRequest
	rootFields              int
	deployments             []sdkConfigDocument
	connections             []graphQLConnectionRequirement
	apps                    []graphQLAppRequirement
	resolvedConnections     map[uuid.UUID]store.AuthConnection
	excludesDelegatedClient bool
}

type graphQLAppRequirement struct {
	appID      uuid.UUID
	permission accesscontrol.Permission
}

type graphQLScopeRequest struct {
	permission accesscontrol.Permission
	resource   accesscontrol.ResourceType
}

type graphQLConnectionRequirement struct {
	connectionID uuid.UUID
	permission   accesscontrol.Permission
}

type graphQLPlanBuilder struct {
	schema                  *graphql.Schema
	policy                  graphQLAuthorizationPolicy
	fragments               map[string]*ast.FragmentDefinition
	requirements            map[accesscontrol.Requirement]struct{}
	scopes                  map[graphQLScopeRequest]struct{}
	visiting                map[string]bool
	variables               map[string]any
	workspaceID             uuid.UUID
	introspection           bool
	rootFields              int
	deployments             []sdkConfigDocument
	connections             []graphQLConnectionRequirement
	apps                    []graphQLAppRequirement
	excludesDelegatedClient bool
}

func buildGraphQLAuthorizationPlan(schema *graphql.Schema, body []byte, workspaceID uuid.UUID) (graphQLAuthorizationPlan, error) {
	return buildGraphQLAuthorizationPlanWithOptions(schema, body, workspaceID, false)
}

func buildGraphQLAuthorizationPlanWithOptions(schema *graphql.Schema, body []byte, workspaceID uuid.UUID, allowIntrospection bool) (graphQLAuthorizationPlan, error) {
	var payload graphQLRequestPayload
	if err := json.Unmarshal(body, &payload); err != nil || strings.TrimSpace(payload.Query) == "" {
		return graphQLAuthorizationPlan{}, fmt.Errorf("%w: malformed payload", errInvalidGraphQLRequest)
	}
	document, err := parser.Parse(parser.ParseParams{Source: payload.Query})
	if err != nil {
		return graphQLAuthorizationPlan{}, fmt.Errorf("%w: parse query: %v", errInvalidGraphQLRequest, err)
	}
	operation, fragments, err := selectGraphQLOperation(document, payload.OperationName)
	if err != nil {
		return graphQLAuthorizationPlan{}, err
	}
	builder := graphQLPlanBuilder{
		schema: schema, policy: engineGraphQLPolicy, fragments: fragments, variables: payload.Variables, workspaceID: workspaceID,
		requirements: make(map[accesscontrol.Requirement]struct{}), scopes: make(map[graphQLScopeRequest]struct{}), visiting: make(map[string]bool), introspection: allowIntrospection,
	}
	if err := builder.collectOperation(operation); err != nil {
		return graphQLAuthorizationPlan{}, err
	}
	return builder.plan()
}

func selectGraphQLOperation(document *ast.Document, operationName string) (*ast.OperationDefinition, map[string]*ast.FragmentDefinition, error) {
	operations := make([]*ast.OperationDefinition, 0, 1)
	fragments := make(map[string]*ast.FragmentDefinition)
	for _, definition := range document.Definitions {
		switch typed := definition.(type) {
		case *ast.OperationDefinition:
			operations = append(operations, typed)
		case *ast.FragmentDefinition:
			fragments[typed.Name.Value] = typed
		}
	}
	operation := namedOperation(operations, operationName)
	if operation == nil {
		return nil, nil, fmt.Errorf("%w: operationName is required or does not match", errInvalidGraphQLRequest)
	}
	return operation, fragments, nil
}

func namedOperation(operations []*ast.OperationDefinition, operationName string) *ast.OperationDefinition {
	if operationName == "" && len(operations) == 1 {
		return operations[0]
	}
	for _, operation := range operations {
		if operation.Name != nil && operation.Name.Value == operationName {
			return operation
		}
	}
	return nil
}

func (b *graphQLPlanBuilder) collectOperation(operation *ast.OperationDefinition) error {
	rootType, policies := b.rootPolicy(operation.Operation)
	if rootType == nil {
		return fmt.Errorf("%w: unsupported operation %q", errInvalidGraphQLRequest, operation.Operation)
	}
	return b.collectRootSelections(operation.SelectionSet, rootType, policies)
}

func (b *graphQLPlanBuilder) rootPolicy(operation string) (*graphql.Object, map[string]graphQLFieldPolicy) {
	switch operation {
	case ast.OperationTypeQuery:
		return b.schema.QueryType(), b.policy.queryRoots
	case ast.OperationTypeMutation:
		return b.schema.MutationType(), b.policy.mutationRoots
	default:
		return nil, nil
	}
}

func (b *graphQLPlanBuilder) collectRootSelections(selectionSet *ast.SelectionSet, rootType *graphql.Object, policies map[string]graphQLFieldPolicy) error {
	return b.walkSelections(selectionSet, rootType, func(field *ast.Field, _ graphql.Type) (accesscontrol.ResourceRef, error) {
		policy, ok := policies[field.Name.Value]
		if !ok {
			return accesscontrol.ResourceRef{}, fmt.Errorf("%w: %s.%s", errGraphQLPolicyMissing, rootType.Name(), field.Name.Value)
		}
		if policy.excludeDelegatedClient {
			b.excludesDelegatedClient = true
		}
		if policy.scope == graphQLScopeCollection {
			b.addScopeRequests(policy)
			b.rootFields++
			return accesscontrol.ResourceRef{Type: policy.resource}, nil
		}
		if policy.scope == graphQLScopeDeployment {
			if err := b.collectDeployment(field); err != nil {
				return accesscontrol.ResourceRef{}, err
			}
		}
		if policy.scope == graphQLScopeConnection {
			return b.collectConnection(field, policy)
		}
		if policy.scope == graphQLScopeAppArgument {
			return b.collectApp(field, policy)
		}
		if policy.scope == graphQLScopeRelated {
			b.scopes[graphQLScopeRequest{permission: policy.relatedPermission, resource: policy.relatedResource}] = struct{}{}
		}
		resource, err := b.policyResource(field, policy)
		if err != nil {
			return accesscontrol.ResourceRef{}, err
		}
		b.addRequirements(policy.permissions, resource)
		if err := b.addSupplementalRequirements(field, policy, resource); err != nil {
			return accesscontrol.ResourceRef{}, err
		}
		b.rootFields++
		return resource, nil
	})
}

// addSupplementalRequirements collects protected-value and optional second-argument checks outside the root walker.
func (b *graphQLPlanBuilder) addSupplementalRequirements(field *ast.Field, policy graphQLFieldPolicy, resource accesscontrol.ResourceRef) error {
	// Protected values retain their established authorization check before any second argument is added.
	if err := b.addProtectedValueRequirement(field, policy, resource); err != nil {
		return err
	}
	// Fields without a second resource preserve their existing single-argument authorization plan.
	if policy.relatedArgument == "" {
		return nil
	}
	relatedID, err := b.uuidArgument(field, policy.relatedArgument)
	// Missing or malformed secondary IDs cannot degrade to workspace authorization.
	if err != nil {
		return err
	}
	// Bucket permissions and service consumption are independent capabilities and must both survive plan deduplication.
	b.addRequirements([]accesscontrol.Permission{policy.relatedPermission}, accesscontrol.ResourceRef{Type: policy.relatedResource, ID: relatedID})
	return nil
}

func (b *graphQLPlanBuilder) collectApp(field *ast.Field, policy graphQLFieldPolicy) (accesscontrol.ResourceRef, error) {
	appID, err := b.uuidArgument(field, policy.argument)
	if err != nil {
		return accesscontrol.ResourceRef{}, err
	}
	for _, permission := range policy.permissions {
		b.apps = append(b.apps, graphQLAppRequirement{appID: appID, permission: permission})
	}
	b.rootFields++
	return accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: appID}, nil
}

func (b *graphQLPlanBuilder) addProtectedValueRequirement(field *ast.Field, policy graphQLFieldPolicy, resource accesscontrol.ResourceRef) error {
	if policy.protectedArgument == "" {
		return nil
	}
	value, present, err := b.optionalStringArgument(field, policy.protectedArgument)
	if err != nil || !present || value != policy.protectedValue {
		return err
	}
	b.addRequirements([]accesscontrol.Permission{policy.protectedPermission}, resource)
	return nil
}

func (b *graphQLPlanBuilder) optionalStringArgument(field *ast.Field, name string) (string, bool, error) {
	for _, argument := range field.Arguments {
		if argument.Name.Value != name {
			continue
		}
		switch typed := argument.Value.(type) {
		case *ast.EnumValue:
			return typed.Value, true, nil
		case *ast.StringValue:
			return typed.Value, true, nil
		case *ast.Variable:
			value, present := b.variables[typed.Name.Value]
			if value == nil {
				return "", false, nil
			}
			text, ok := value.(string)
			if !present || !ok {
				return "", false, fmt.Errorf("%w: %s must be a string", errInvalidGraphQLRequest, name)
			}
			return text, true, nil
		default:
			return "", false, fmt.Errorf("%w: %s must be a string", errInvalidGraphQLRequest, name)
		}
	}
	return "", false, nil
}

func (b *graphQLPlanBuilder) collectConnection(field *ast.Field, policy graphQLFieldPolicy) (accesscontrol.ResourceRef, error) {
	connectionID, err := b.uuidArgument(field, policy.argument)
	if err != nil {
		return accesscontrol.ResourceRef{}, err
	}
	for _, permission := range policy.permissions {
		b.connections = append(b.connections, graphQLConnectionRequirement{connectionID: connectionID, permission: permission})
		b.scopes[graphQLScopeRequest{permission: permission, resource: accesscontrol.ResourceBucket}] = struct{}{}
	}
	b.rootFields++
	// The connection's bucket is resolved in one batch before execution. An
	// empty ID here prevents the opaque connection ID being mistaken for a bucket.
	return accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket}, nil
}

func (b *graphQLPlanBuilder) collectDeployment(field *ast.Field) error {
	for _, argument := range field.Arguments {
		if argument.Name.Value != "config" {
			continue
		}
		variable, ok := argument.Value.(*ast.Variable)
		if !ok {
			return fmt.Errorf("%w: deployMcpServer config must use a variable", errInvalidGraphQLRequest)
		}
		raw, err := json.Marshal(b.variables[variable.Name.Value])
		if err != nil {
			return fmt.Errorf("%w: invalid deployMcpServer config", errInvalidGraphQLRequest)
		}
		var document sdkConfigDocument
		if err := json.Unmarshal(raw, &document); err != nil || strings.TrimSpace(document.Bucket) == "" {
			return fmt.Errorf("%w: invalid deployMcpServer config", errInvalidGraphQLRequest)
		}
		b.deployments = append(b.deployments, document)
		return nil
	}
	return fmt.Errorf("%w: deployMcpServer config is required", errInvalidGraphQLRequest)
}

func (b *graphQLPlanBuilder) addScopeRequests(policy graphQLFieldPolicy) {
	for _, permission := range policy.permissions {
		b.scopes[graphQLScopeRequest{permission: permission, resource: policy.resource}] = struct{}{}
	}
}

type graphQLFieldVisitor func(field *ast.Field, fieldType graphql.Type) (accesscontrol.ResourceRef, error)

func (b *graphQLPlanBuilder) walkSelections(selectionSet *ast.SelectionSet, parent *graphql.Object, visit graphQLFieldVisitor) error {
	if selectionSet == nil {
		return nil
	}
	for _, selection := range selectionSet.Selections {
		if err := b.walkSelection(selection, parent, visit); err != nil {
			return err
		}
	}
	return nil
}

func (b *graphQLPlanBuilder) walkSelection(selection ast.Selection, parent *graphql.Object, visit graphQLFieldVisitor) error {
	switch typed := selection.(type) {
	case *ast.Field:
		return b.walkField(typed, parent, visit)
	case *ast.InlineFragment:
		return b.walkInlineFragment(typed, parent, visit)
	case *ast.FragmentSpread:
		return b.walkFragment(typed.Name.Value, parent, visit)
	default:
		return fmt.Errorf("%w: unsupported selection", errInvalidGraphQLRequest)
	}
}

func (b *graphQLPlanBuilder) walkField(field *ast.Field, parent *graphql.Object, visit graphQLFieldVisitor) error {
	if field.Name.Value == "__typename" {
		return nil
	}
	if strings.HasPrefix(field.Name.Value, "__") {
		return b.collectIntrospection(field, parent)
	}
	definition, ok := parent.Fields()[field.Name.Value]
	if !ok {
		return fmt.Errorf("%w: unknown field %s.%s", errInvalidGraphQLRequest, parent.Name(), field.Name.Value)
	}
	resource, err := visit(field, definition.Type)
	if err != nil {
		return err
	}
	if protected, ok := b.policy.protected[parent.Name()+"."+field.Name.Value]; ok {
		if resource.ID == uuid.Nil && resource.Type != accesscontrol.ResourceWorkspace {
			// A protected child selected from a collection must not combine a
			// root grant for resource A with a protected-field grant for B. Until
			// per-root scope intersections are carried into repository queries,
			// require the protected permission workspace-wide and fail closed.
			workspace, err := b.workspaceResource()
			if err != nil {
				return err
			}
			b.addRequirements(protected.permissions, workspace)
		} else {
			b.addRequirements(protected.permissions, resource)
		}
	}
	child, ok := graphql.GetNamed(definition.Type).(*graphql.Object)
	if !ok {
		return nil
	}
	return b.walkSelections(field.SelectionSet, child, inheritedFieldPolicy(resource))
}

func (b *graphQLPlanBuilder) collectIntrospection(field *ast.Field, parent *graphql.Object) error {
	validRoot := parent == b.schema.QueryType() && (field.Name.Value == "__schema" || field.Name.Value == "__type")
	if !b.introspection || !validRoot {
		return fmt.Errorf("%w: introspection is disabled", errInvalidGraphQLRequest)
	}
	// Development introspection needs only the authenticated Actor already
	// required by the handler; it exposes schema metadata, not workspace data.
	b.rootFields++
	return nil
}

func inheritedFieldPolicy(resource accesscontrol.ResourceRef) graphQLFieldVisitor {
	return func(*ast.Field, graphql.Type) (accesscontrol.ResourceRef, error) {
		// Child fields without their own resolvers inherit the root resource.
		// Sensitive projections are additive and declared in policy.protected.
		return resource, nil
	}
}

func (b *graphQLPlanBuilder) walkInlineFragment(fragment *ast.InlineFragment, parent *graphql.Object, visit graphQLFieldVisitor) error {
	fragmentType, err := b.fragmentType(parent, fragment.TypeCondition)
	if err != nil {
		return err
	}
	return b.walkSelections(fragment.SelectionSet, fragmentType, visit)
}

func (b *graphQLPlanBuilder) walkFragment(name string, parent *graphql.Object, visit graphQLFieldVisitor) error {
	fragment := b.fragments[name]
	if fragment == nil || b.visiting[name] {
		return fmt.Errorf("%w: invalid fragment %q", errInvalidGraphQLRequest, name)
	}
	b.visiting[name] = true
	defer delete(b.visiting, name)
	fragmentType, err := b.fragmentType(parent, fragment.TypeCondition)
	if err != nil {
		return err
	}
	return b.walkSelections(fragment.SelectionSet, fragmentType, visit)
}

func (b *graphQLPlanBuilder) fragmentType(parent *graphql.Object, condition *ast.Named) (*graphql.Object, error) {
	if condition == nil {
		return parent, nil
	}
	typeName := condition.Name.Value
	named, ok := b.schema.TypeMap()[typeName]
	if !ok {
		return nil, fmt.Errorf("%w: unknown fragment type %q", errInvalidGraphQLRequest, typeName)
	}
	object, ok := named.(*graphql.Object)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported fragment type %q", errInvalidGraphQLRequest, typeName)
	}
	if object != parent {
		return nil, fmt.Errorf("%w: fragment type %q cannot apply to %q", errInvalidGraphQLRequest, typeName, parent.Name())
	}
	return object, nil
}

func (b *graphQLPlanBuilder) addRequirements(permissions []accesscontrol.Permission, resource accesscontrol.ResourceRef) {
	for _, permission := range permissions {
		b.requirements[accesscontrol.Requirement{Permission: permission, Resource: resource}] = struct{}{}
	}
}

// policyResource resolves the primary exact argument or the authenticated workspace boundary declared by a field policy.
func (b *graphQLPlanBuilder) policyResource(field *ast.Field, policy graphQLFieldPolicy) (accesscontrol.ResourceRef, error) {
	// Only explicit argument policies may turn caller input into an exact resource requirement.
	if policy.scope != graphQLScopeArgument && policy.scope != graphQLScopeRelated {
		return b.workspaceResource()
	}
	value, err := b.uuidArgument(field, policy.argument)
	if err != nil {
		return accesscontrol.ResourceRef{}, err
	}
	return accesscontrol.ResourceRef{Type: policy.resource, ID: value}, nil
}

func (b *graphQLPlanBuilder) workspaceResource() (accesscontrol.ResourceRef, error) {
	if b.workspaceID == uuid.Nil {
		return accesscontrol.ResourceRef{}, fmt.Errorf("%w: actor workspace is invalid", errGraphQLPolicyMissing)
	}
	return accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: b.workspaceID}, nil
}

func (b *graphQLPlanBuilder) uuidArgument(field *ast.Field, name string) (uuid.UUID, error) {
	for _, argument := range field.Arguments {
		if argument.Name.Value == name {
			return b.parseUUIDValue(argument.Value, name)
		}
	}
	return uuid.Nil, fmt.Errorf("%w: %s requires %s", errInvalidGraphQLRequest, field.Name.Value, name)
}

func (b *graphQLPlanBuilder) parseUUIDValue(value ast.Value, argumentName string) (uuid.UUID, error) {
	var raw string
	switch typed := value.(type) {
	case *ast.StringValue:
		raw = typed.Value
	case *ast.Variable:
		raw, _ = b.variables[typed.Name.Value].(string)
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: %s must be a UUID", errInvalidGraphQLRequest, argumentName)
	}
	return parsed, nil
}

func (b *graphQLPlanBuilder) plan() (graphQLAuthorizationPlan, error) {
	if b.workspaceID == uuid.Nil {
		return graphQLAuthorizationPlan{}, fmt.Errorf("%w: actor workspace is invalid", errGraphQLPolicyMissing)
	}
	requirements := make([]accesscontrol.Requirement, 0, len(b.requirements))
	for requirement := range b.requirements {
		requirements = append(requirements, requirement)
	}
	sort.Slice(requirements, func(i, j int) bool { return requirementSortKey(requirements[i]) < requirementSortKey(requirements[j]) })
	scopes := make([]graphQLScopeRequest, 0, len(b.scopes))
	for request := range b.scopes {
		scopes = append(scopes, request)
	}
	sort.Slice(scopes, func(i, j int) bool {
		return string(scopes[i].permission)+string(scopes[i].resource) < string(scopes[j].permission)+string(scopes[j].resource)
	})
	return graphQLAuthorizationPlan{
		requirements: requirements, scopes: scopes, rootFields: b.rootFields,
		deployments: b.deployments, connections: b.connections, apps: b.apps,
		excludesDelegatedClient: b.excludesDelegatedClient,
	}, nil
}

func requirementSortKey(requirement accesscontrol.Requirement) string {
	return string(requirement.Permission) + "\x00" + string(requirement.Resource.Type) + "\x00" + requirement.Resource.ID.String()
}

func (p *graphQLAuthorizationPlan) mergeRequirements(additional []accesscontrol.Requirement) {
	if len(additional) == 0 {
		return
	}
	unique := make(map[accesscontrol.Requirement]struct{}, len(p.requirements)+len(additional))
	for _, requirement := range p.requirements {
		unique[requirement] = struct{}{}
	}
	for _, requirement := range additional {
		unique[requirement] = struct{}{}
	}
	p.requirements = sortedRequirements(unique)
}
