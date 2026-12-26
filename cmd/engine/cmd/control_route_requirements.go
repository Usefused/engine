package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/api"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/secretref"
)

const maxAuthorizationBodyBytes = 16 << 20

type defaultBucketLoader interface {
	LoadDefaultBucketID(context.Context) (uuid.UUID, error)
}

type storeBackedControlRequirementResolver struct {
	store       store.Store
	configStore store.ConfigRepository
}

type authorizationDisplayNameStore interface {
	ResolveAuthorizationResourceDisplayNames(context.Context, []accesscontrol.ResourceRef) (map[accesscontrol.ResourceRef]string, error)
}

func enrichControlPermissionDenial(ctx context.Context, actor accesscontrol.Actor, authorizer accesscontrol.Authorizer, resolver controlRequirementResolver, authorizationErr error) error {
	var denied *accesscontrol.PermissionDeniedError
	if !errors.As(authorizationErr, &denied) || authorizer == nil {
		return authorizationErr
	}
	storeResolver, ok := resolver.(*storeBackedControlRequirementResolver)
	if !ok {
		return authorizationErr
	}
	displayStore, ok := storeResolver.store.(authorizationDisplayNameStore)
	if !ok {
		return authorizationErr
	}
	resources := readableDeniedResources(ctx, actor, authorizer, denied.Missing)
	if len(resources) == 0 {
		return authorizationErr
	}
	names, err := displayStore.ResolveAuthorizationResourceDisplayNames(ctx, resources)
	if err == nil {
		denied.DisplayNames = names
	}
	return authorizationErr
}

func readableDeniedResources(ctx context.Context, actor accesscontrol.Actor, authorizer accesscontrol.Authorizer, missing []accesscontrol.Requirement) []accesscontrol.ResourceRef {
	unique := make(map[accesscontrol.ResourceRef]struct{}, len(missing))
	for _, requirement := range missing {
		readPermission := resourceReadPermission(requirement.Resource.Type)
		if readPermission == "" {
			continue
		}
		read := accesscontrol.Requirement{Permission: readPermission, Resource: requirement.Resource}
		if authorizer.CheckAll(ctx, actor, read) == nil {
			unique[requirement.Resource] = struct{}{}
		}
	}
	resources := make([]accesscontrol.ResourceRef, 0, len(unique))
	for resource := range unique {
		resources = append(resources, resource)
	}
	sort.Slice(resources, func(i, j int) bool {
		return string(resources[i].Type)+resources[i].ID.String() < string(resources[j].Type)+resources[j].ID.String()
	})
	return resources
}

func resourceReadPermission(resourceType accesscontrol.ResourceType) accesscontrol.Permission {
	switch resourceType {
	case accesscontrol.ResourceWorkspace:
		return accesscontrol.PermissionWorkspaceRead
	case accesscontrol.ResourceService:
		return accesscontrol.PermissionServiceRead
	case accesscontrol.ResourceBucket:
		return accesscontrol.PermissionBucketRead
	case accesscontrol.ResourceApp:
		return accesscontrol.PermissionAppRead
	default:
		return ""
	}
}

func newControlRequirementResolver(s store.Store, configStore store.ConfigRepository) controlRequirementResolver {
	return &storeBackedControlRequirementResolver{store: s, configStore: configStore}
}

func (r *storeBackedControlRequirementResolver) ResolveControlRequirements(
	ctx context.Context,
	actor accesscontrol.Actor,
	kind dynamicRequirementKind,
	params map[string]string,
	request *http.Request,
) ([]accesscontrol.Requirement, error) {
	switch kind {
	case dynamicServiceCreate:
		return serviceCreateRequirements(request)
	case dynamicBucketByName:
		return r.bucketByNameRequirements(ctx, params)
	case dynamicSecretWrite:
		return r.secretWriteRequirements(ctx, request)
	case dynamicWorkspaceApply:
		return r.workspaceApplyRequirements(ctx, actor, request)
	case dynamicWorkspacePlan:
		return r.workspacePlanRequirements(ctx, actor, request)
	case dynamicAppAccess:
		return r.appAccessRequirements(ctx, actor, params, request)
	case dynamicAppTokenAccess:
		return r.appTokenAccessRequirements(ctx, actor, request)
	default:
		return r.resolveDesiredConfigRequirements(ctx, actor, kind, params, request)
	}
}

func (r *storeBackedControlRequirementResolver) resolveDesiredConfigRequirements(ctx context.Context, actor accesscontrol.Actor, kind dynamicRequirementKind, params map[string]string, request *http.Request) ([]accesscontrol.Requirement, error) {
	switch kind {
	case dynamicConfigPlanAction:
		return r.configPlanActionRequirements(ctx, actor, params, request)
	case dynamicDesiredConfigPlan:
		return r.desiredConfigPlanRequestRequirements(ctx, actor, request)
	case dynamicDesiredConfigApply:
		return r.desiredConfigApplyRequirements(ctx, actor, request)
	case dynamicSDKGenerate:
		return r.sdkGenerateRequirements(ctx, actor, request)
	default:
		return nil, accesscontrol.ErrPolicyDenied
	}
}

// appAccessRequirements separates ordinary reads, receipt messages, private source and schedules, and diagnostics at the persisted family boundary.
func (r *storeBackedControlRequirementResolver) appAccessRequirements(ctx context.Context, actor accesscontrol.Actor, params map[string]string, request *http.Request) ([]accesscontrol.Requirement, error) {
	appID, err := uuid.Parse(params["app_id"])
	// Malformed immutable identity must not fall back to a broader workspace permission.
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	permission := accesscontrol.PermissionAppManage
	// Private config and saved schedule inputs require management even on GET.
	if request.Method == http.MethodGet && !strings.HasSuffix(request.URL.Path, "/config") && !strings.HasSuffix(request.URL.Path, "/schedules") {
		permission = accesscontrol.PermissionAppRead
	}
	requirements, err := r.appFamilyRequirement(ctx, actor.AccountID, appID, permission)
	// Resolve ownership before selecting the diagnostics grant; an untrusted URL cannot supply family identity.
	if err != nil {
		return nil, err
	}
	// Diagnostic access is independently grantable and must not inherit ordinary app read authority.
	if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/diagnostics") {
		requirements[0].Permission = accesscontrol.PermissionUnifiedAppDiagnosticsRead
	}
	// Match the message handler's two grants without requiring access to private diagnostic payloads.
	if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/failure") {
		requirements[0].Permission = accesscontrol.PermissionAppUnifiedAppRead
		requirements = append(requirements, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionAuditRead,
			Resource:   requirements[0].Resource,
		})
	}
	return requirements, nil
}

// appTokenAccessRequirements derives concrete type-specific authority from the trusted app configuration or family.
func (r *storeBackedControlRequirementResolver) appTokenAccessRequirements(ctx context.Context, actor accesscontrol.Actor, request *http.Request) ([]accesscontrol.Requirement, error) {
	familyID, err := uuid.Parse(request.URL.Query().Get("app_family_id"))
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	if r.store == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	family, err := r.store.GetAppFamily(ctx, familyID)
	if err != nil || family == nil || family.AccountID != actor.AccountID {
		return nil, accesscontrol.ErrPolicyDenied
	}
	return []accesscontrol.Requirement{{
		Permission: accesscontrol.AppPermission(store.AppPermissionType(family), accesscontrol.PermissionAppTokensManage),
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
	}}, nil
}

// appFamilyRequirement derives concrete type-specific authority from the trusted app configuration or family.
func (r *storeBackedControlRequirementResolver) appFamilyRequirement(ctx context.Context, accountID, appID uuid.UUID, permission accesscontrol.Permission) ([]accesscontrol.Requirement, error) {
	if r.store == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	app, err := r.store.GetApp(ctx, appID)
	if err != nil || app == nil || accountID != uuid.Nil && app.AccountID != accountID {
		return nil, accesscontrol.ErrPolicyDenied
	}
	family, err := r.store.GetAppFamily(ctx, app.AppFamilyID)
	// A version never supplies its own permission kind; the family is authoritative.
	if err != nil || family == nil || family.AccountID != app.AccountID {
		return nil, accesscontrol.ErrPolicyDenied
	}
	return []accesscontrol.Requirement{{
		Permission: accesscontrol.AppPermission(store.AppPermissionType(family), permission),
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: app.AppFamilyID},
	}}, nil
}

func (r *storeBackedControlRequirementResolver) sdkGenerateRequirements(ctx context.Context, actor accesscontrol.Actor, request *http.Request) ([]accesscontrol.Requirement, error) {
	var payload struct {
		Selections []struct {
			ServiceID uuid.UUID `json:"service_id"`
		} `json:"selections"`
		BucketID string `json:"bucket_id"`
		Bucket   string `json:"bucket"`
	}
	if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
		return nil, err
	}
	requirements := make([]accesscontrol.Requirement, 0, len(payload.Selections)+1)
	for _, selection := range payload.Selections {
		if selection.ServiceID == uuid.Nil {
			return nil, accesscontrol.ErrPolicyDenied
		}
		requirements = append(requirements, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionServiceConsume,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: selection.ServiceID},
		})
	}
	if request.URL.Path == "/sdks/generate" && len(payload.Selections) == 0 {
		return nil, accesscontrol.ErrPolicyDenied
	}
	if payload.BucketID != "" {
		bucket, err := oneResourceRequirement(accesscontrol.PermissionBucketUse, accesscontrol.ResourceBucket, payload.BucketID)
		if err != nil {
			return nil, err
		}
		return append(requirements, bucket...), nil
	}
	if payload.Bucket != "" {
		bucket, err := r.bucketNameRequirements(ctx, actor.WorkspaceID, []string{payload.Bucket}, accesscontrol.PermissionBucketUse)
		if err != nil {
			return nil, err
		}
		requirements = append(requirements, bucket...)
	}
	return requirements, nil
}

func serviceCreateRequirements(request *http.Request) ([]accesscontrol.Requirement, error) {
	var payload struct {
		ServiceID string `json:"service_id"`
	}
	if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
		return nil, err
	}
	return oneResourceRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, payload.ServiceID)
}

func (r *storeBackedControlRequirementResolver) bucketByNameRequirements(ctx context.Context, params map[string]string) ([]accesscontrol.Requirement, error) {
	name, err := url.PathUnescape(params["bucket_name"])
	if err != nil || name == "" || r.store == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	bucket, err := r.store.GetBucketByName(ctx, name)
	if err != nil || bucket == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	return oneResourceRequirement(accesscontrol.PermissionBucketManage, accesscontrol.ResourceBucket, bucket.ID.String())
}

func (r *storeBackedControlRequirementResolver) secretWriteRequirements(ctx context.Context, request *http.Request) ([]accesscontrol.Requirement, error) {
	rawBucketID := request.URL.Query().Get("bucket_id")
	if request.Method != http.MethodDelete {
		var payload struct {
			BucketID string `json:"bucket_id"`
		}
		if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
			return nil, err
		}
		rawBucketID = payload.BucketID
	}
	bucketID, err := r.resolveBucketID(ctx, rawBucketID)
	if err != nil {
		return nil, err
	}
	return oneResourceRequirement(accesscontrol.PermissionCredentialsManage, accesscontrol.ResourceBucket, bucketID.String())
}

func (r *storeBackedControlRequirementResolver) resolveBucketID(ctx context.Context, raw string) (uuid.UUID, error) {
	if raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return uuid.Nil, accesscontrol.ErrPolicyDenied
		}
		return id, nil
	}
	loader, ok := r.store.(defaultBucketLoader)
	if !ok {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	id, err := loader.LoadDefaultBucketID(ctx)
	if err != nil {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	return id, nil
}

func (r *storeBackedControlRequirementResolver) workspaceApplyRequirements(ctx context.Context, actor accesscontrol.Actor, request *http.Request) ([]accesscontrol.Requirement, error) {
	plan, err := r.planFromRequest(ctx, request)
	if err != nil || plan.ConfigType != store.ConfigTypeWorkspace {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// The handler must execute the exact action revision authorized here. The
	// request context is the immutable hand-off across the middleware boundary.
	*request = *request.WithContext(api.ContextWithAuthorizedPlanRevision(request.Context(), plan.Revision))
	requirements, err := workspaceActionRequirements(actor.WorkspaceID, plan.Actions)
	if err != nil {
		return nil, err
	}
	credentialRequirements, err := r.workspaceCredentialMaterialRequirements(ctx, actor.WorkspaceID, request)
	if err != nil {
		return nil, err
	}
	return append(requirements, credentialRequirements...), nil
}

// configPlanActionRequirements authorizes plan edits against the saved dependency scope.
func (r *storeBackedControlRequirementResolver) configPlanActionRequirements(
	ctx context.Context,
	actor accesscontrol.Actor,
	params map[string]string,
	request *http.Request,
) ([]accesscontrol.Requirement, error) {
	planID, err := uuid.Parse(params["plan_id"])
	if err != nil || r.configStore == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	plan, err := r.configStore.GetConfigPlan(ctx, planID)
	if err != nil || plan == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	if plan.ConfigType != store.ConfigTypeWorkspace {
		requirements, err := r.desiredConfigPlanRequirements(ctx, actor.WorkspaceID, plan)
		if err != nil {
			return nil, err
		}
		selections, err := storedDesiredConfigSelectionRequirements(plan, actor.WorkspaceID, accesscontrol.PermissionServiceConsume, accesscontrol.PermissionBucketUse)
		if err != nil {
			return nil, err
		}
		return append(requirements, selections...), nil
	}
	var payload struct {
		Actions json.RawMessage `json:"actions"`
	}
	if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
		return nil, err
	}
	return workspaceActionRequirements(actor.WorkspaceID, payload.Actions)
}

// desiredConfigApplyRequirements binds publication to the reviewed plan and current caller authority.
func (r *storeBackedControlRequirementResolver) desiredConfigApplyRequirements(ctx context.Context, actor accesscontrol.Actor, request *http.Request) ([]accesscontrol.Requirement, error) {
	plan, err := r.planFromRequest(ctx, request)
	if err != nil || plan.ConfigType == store.ConfigTypeWorkspace {
		return nil, accesscontrol.ErrPolicyDenied
	}
	if !requestMatchesConfigType(request.URL.Path, plan.ConfigType) {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Bind the exact plan revision inspected here to the downstream handler.
	// A concurrent action replacement must not make apply execute a different
	// permission snapshot from the one authorized at this boundary.
	*request = *request.WithContext(api.ContextWithAuthorizedPlanRevision(request.Context(), plan.Revision))
	requirements, err := r.desiredConfigPlanRequirements(ctx, actor.WorkspaceID, plan)
	if err != nil {
		return nil, err
	}
	selections, err := storedDesiredConfigSelectionRequirements(plan, actor.WorkspaceID, accesscontrol.PermissionServiceConsume, accesscontrol.PermissionBucketUse)
	if err != nil {
		return nil, err
	}
	return append(requirements, selections...), nil
}

// desiredConfigPlanRequestRequirements maps registered routes to canonical config kinds before authorizing mutation and selection.
func (r *storeBackedControlRequirementResolver) desiredConfigPlanRequestRequirements(ctx context.Context, actor accesscontrol.Actor, request *http.Request) ([]accesscontrol.Requirement, error) {
	var envelope struct {
		ConfigKey string          `json:"config_key"`
		Config    json.RawMessage `json:"config"`
		Project   json.RawMessage `json:"project"`
	}
	// Unreadable envelopes cannot establish a trustworthy authorization target.
	if err := decodeAndRestoreAuthorizationBody(request, &envelope); err != nil {
		return nil, err
	}
	configType := strings.TrimSuffix(strings.TrimPrefix(request.URL.Path, "/"), "-config/plan")
	// The public Unified App URL uses hyphens, but its stored config kind and permission namespace use an underscore.
	if configType == "unified-app" {
		configType = string(store.ConfigTypeUnifiedApp)
	}
	hasConfig := hasNonNullJSONValue(envelope.Config)
	hasProject := hasNonNullJSONValue(envelope.Project)
	// Reject ambiguous requests that mix a legacy config document with a Fused-as-Code v2 project envelope.
	if hasConfig && hasProject {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Only Unified App planning accepts Fused-as-Code v2 multi-file project envelopes.
	if hasProject {
		// Fail closed when another config route receives a v2 project payload.
		if configType != string(store.ConfigTypeUnifiedApp) {
			return nil, accesscontrol.ErrPolicyDenied
		}
		return r.unifiedAppProjectPlanRequirements(ctx, actor, envelope.ConfigKey, envelope.Project)
	}
	appType, err := accesscontrol.AppTypeFromConfig(configType, envelope.Config)
	// Reject mismatched route/document types before looking up resources.
	if err != nil {
		return nil, err
	}
	mutation, err := r.desiredConfigPlanMutationRequirement(ctx, actor.WorkspaceID, envelope.ConfigKey, appType)
	// App ownership must resolve before selection diagnostics are considered.
	if err != nil {
		return nil, err
	}
	selections, err := r.desiredConfigDocumentRequirements(ctx, actor, store.ConfigType(configType), envelope.Config, accesscontrol.PermissionServiceRead, accesscontrol.PermissionBucketRead)
	return append(mutation, selections...), err
}

// hasNonNullJSONValue reports whether an optional JSON envelope field was provided with a non-null payload.
func hasNonNullJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	// Treat omitted fields and explicit JSON null identically so mutual-exclusivity checks match handler decoding.
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// unifiedAppProjectPlanRequirements gates Fused-as-Code v2 Unified App project planning on create/manage authority
// while delegating AST-discovered service, operation-grant, bucket, and useApp checks to UnifiedAppConfigPlanHandler.
func (r *storeBackedControlRequirementResolver) unifiedAppProjectPlanRequirements(
	ctx context.Context,
	actor accesscontrol.Actor,
	configKey string,
	rawProject json.RawMessage,
) ([]accesscontrol.Requirement, error) {
	var project map[string]json.RawMessage
	// Reject malformed, non-object, or empty project envelopes before admitting the compiler handler.
	if json.Unmarshal(rawProject, &project) != nil || len(project) == 0 {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Fail closed immediately when the caller lacks an authenticated workspace scope before checking create or manage authority.
	if actor.WorkspaceID == uuid.Nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	appType := string(store.ConfigTypeUnifiedApp)
	// When the caller supplies config_key, resolve create vs. existing-family manage authority from Engine state.
	if strings.TrimSpace(configKey) != "" {
		return r.desiredConfigPlanMutationRequirement(ctx, actor.WorkspaceID, configKey, appType)
	}
	// When config_key is omitted, gate on workspace create authority; UnifiedAppConfigPlanHandler derives
	// the authoritative config_key from app(...) and enforces full ownership and operation grants.
	return []accesscontrol.Requirement{
		workspaceAccessRequirement(actor.WorkspaceID, accesscontrol.AppPermission(appType, accesscontrol.PermissionAppCreate)),
	}, nil
}

// desiredConfigPlanMutationRequirement derives concrete type-specific authority from the trusted app configuration or family.
func (r *storeBackedControlRequirementResolver) desiredConfigPlanMutationRequirement(ctx context.Context, workspaceID uuid.UUID, configKey string, appType string) ([]accesscontrol.Requirement, error) {
	if r.configStore == nil || strings.TrimSpace(configKey) == "" {
		return nil, accesscontrol.ErrPolicyDenied
	}
	state, err := r.configStore.GetConfigState(ctx, configKey)
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Engine state, not a client-supplied app ID, decides whether this is
	// a create or update. The handler repeats this distinction during ownership
	// preflight before persisting a plan.
	if state == nil {
		return []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.AppPermission(appType, accesscontrol.PermissionAppCreate))}, nil
	}
	if state.LatestResourceID != nil && *state.LatestResourceID != uuid.Nil {
		return r.appFamilyRequirement(ctx, uuid.Nil, *state.LatestResourceID, accesscontrol.PermissionAppManage)
	}
	return []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.AppPermission(appType, accesscontrol.PermissionAppManage))}, nil
}

func (r *storeBackedControlRequirementResolver) workspacePlanRequirements(ctx context.Context, actor accesscontrol.Actor, request *http.Request) ([]accesscontrol.Requirement, error) {
	var envelope struct {
		ConfigKey string          `json:"config_key"`
		Config    json.RawMessage `json:"config"`
	}
	if err := decodeAndRestoreAuthorizationBody(request, &envelope); err != nil {
		return nil, err
	}
	var doc struct {
		Services     map[string]json.RawMessage `json:"services"`
		Buckets      map[string]json.RawMessage `json:"buckets"`
		Deprecations json.RawMessage            `json:"deprecations"`
	}
	if json.Unmarshal(envelope.Config, &doc) != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// A workspace.yaml normally names services by bare slug (or "@provider/
	// slug"), not by service_id -- the handler only learns the real ID later,
	// inside resolveWorkspaceServiceSlugs (workspace_config_handlers.go),
	// which runs after this middleware has already decided whether to allow
	// the request. Resolving slug-only entries against the Engine's own
	// local fused_workspace_services mirror here means authorization
	// inspects the identity the request will actually act on, for every
	// service this workspace already knows about, instead of rejecting the
	// request before that identity exists. This is local-only (no Registry
	// call): a slug the mirror doesn't recognize is left unresolved and
	// falls through to workspacePlanChangedResources, which requires
	// workspace-level authority for it instead -- see the comment there for
	// why a per-resource grant can't apply to a service that isn't part of
	// the workspace yet.
	if err := r.resolveWorkspacePlanServiceSlugs(ctx, doc.Services); err != nil {
		return nil, err
	}
	configKey := envelope.ConfigKey
	if configKey == "" {
		configKey = "workspace"
	}
	if r.configStore == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	current, err := r.configStore.GetConfigState(ctx, configKey)
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	serviceIDs, needsServiceCreateAuthority, bucketNames, err := workspacePlanChangedResources(doc.Services, doc.Buckets, doc.Deprecations, current)
	if err != nil {
		return nil, err
	}
	return r.workspacePlanResourceRequirements(ctx, actor.WorkspaceID, serviceIDs, needsServiceCreateAuthority, bucketNames)
}

func (r *storeBackedControlRequirementResolver) workspacePlanResourceRequirements(ctx context.Context, workspaceID uuid.UUID, serviceIDs []string, needsServiceCreateAuthority bool, bucketNames []string) ([]accesscontrol.Requirement, error) {
	requirements := []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.PermissionWorkspaceRead)}
	for _, serviceID := range serviceIDs {
		resolved, err := oneResourceRequirement(accesscontrol.PermissionServiceManage, accesscontrol.ResourceService, serviceID)
		if err != nil {
			return nil, err
		}
		requirements = append(requirements, resolved...)
	}
	if needsServiceCreateAuthority {
		// At least one changed entry names a service this workspace has
		// never added before, so it has no service_id and no per-resource
		// grant could possibly have been issued for it yet. Adding a new
		// service to a workspace is a workspace-level decision -- same
		// reasoning bucketNameRequirements already applies to buckets below.
		requirements = append(requirements, workspaceAccessRequirement(workspaceID, accesscontrol.PermissionServiceManage))
	}
	bucketRequirements, err := r.bucketNameRequirements(ctx, workspaceID, bucketNames, accesscontrol.PermissionBucketManage)
	if err != nil {
		return nil, err
	}
	return append(requirements, bucketRequirements...), nil
}

// resolveWorkspacePlanServiceSlugs mutates services in place, filling in
// service_id for any entry that names its service by slug alone and that
// the Engine's local fused_workspace_services mirror already recognizes.
// Entries that already carry a service_id (every entry from a
// second-or-later plan for a config that previously applied successfully,
// or any entry a caller pre-resolved itself) are left untouched and never
// trigger a lookup. A slug the mirror doesn't recognize -- most likely
// because the service has never been added to this workspace -- is left as
// is; the caller falls back to requiring workspace-level authority for it
// rather than treating an unresolved slug as an outright denial.
func (r *storeBackedControlRequirementResolver) resolveWorkspacePlanServiceSlugs(ctx context.Context, services map[string]json.RawMessage) error {
	if r.store == nil {
		return nil
	}
	unresolvedKeys := make([]string, 0, len(services))
	for key, raw := range services {
		var probe struct {
			ServiceID string `json:"service_id"`
		}
		if json.Unmarshal(raw, &probe) != nil {
			return accesscontrol.ErrPolicyDenied
		}
		if strings.TrimSpace(probe.ServiceID) == "" {
			unresolvedKeys = append(unresolvedKeys, key)
		}
	}
	if len(unresolvedKeys) == 0 {
		return nil
	}
	local, err := r.store.ResolveWorkspaceServiceIDsByKeys(ctx, unresolvedKeys)
	if err != nil {
		return accesscontrol.ErrPolicyDenied
	}
	for key, id := range local {
		if id == uuid.Nil {
			continue
		}
		merged, err := mergeServiceID(services[key], id)
		if err != nil {
			return accesscontrol.ErrPolicyDenied
		}
		services[key] = merged
	}
	return nil
}

// mergeServiceID adds/overwrites service_id on a raw service entry without
// otherwise touching the entry's shape, so downstream diffing
// (workspacePlanChangedResources) still compares the same fields the client
// sent -- just with a resolved identity where the client only sent a slug.
func mergeServiceID(raw json.RawMessage, id uuid.UUID) (json.RawMessage, error) {
	fields := make(map[string]json.RawMessage)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
	}
	encodedID, err := json.Marshal(id.String())
	if err != nil {
		return nil, err
	}
	fields["service_id"] = encodedID
	return json.Marshal(fields)
}

func workspacePlanChangedResources(desiredServices, desiredBuckets map[string]json.RawMessage, desiredDeprecations json.RawMessage, current *store.ConfigState) ([]string, bool, []string, error) {
	var prior struct {
		Services     map[string]json.RawMessage `json:"services"`
		Buckets      map[string]json.RawMessage `json:"buckets"`
		Deprecations json.RawMessage            `json:"deprecations"`
	}
	if current != nil && json.Unmarshal(current.DesiredState, &prior) != nil {
		return nil, false, nil, accesscontrol.ErrPolicyDenied
	}
	serviceIDs := make(map[string]struct{})
	needsServiceCreateAuthority, err := addChangedServiceIDs(serviceIDs, desiredServices, prior.Services)
	if err != nil {
		return nil, false, nil, err
	}
	if !jsonValuesEqual(desiredDeprecations, prior.Deprecations) {
		if err := addDeprecationServiceIDs(serviceIDs, desiredDeprecations, prior.Deprecations); err != nil {
			return nil, false, nil, err
		}
	}
	return mapKeys(serviceIDs), needsServiceCreateAuthority, changedJSONKeys(desiredBuckets, prior.Buckets), nil
}

// addChangedServiceIDs collects the resolved service_id of every changed
// entry into serviceIDs, and reports (via its bool return) whether any
// changed *desired* entry still has no service_id after local slug
// resolution -- i.e. names a service this workspace has never added before.
// That case is not a denial here: the caller substitutes a workspace-level
// requirement for it instead, since a resource-scoped grant can't possibly
// exist yet for a resource that doesn't exist yet. A missing service_id on
// the *prior* (already-applied, previously-resolved) side is different --
// that's unexpected, persisted state and still denied outright.
func addChangedServiceIDs(serviceIDs map[string]struct{}, desired, prior map[string]json.RawMessage) (bool, error) {
	needsServiceCreateAuthority := false
	for _, key := range changedJSONKeys(desired, prior) {
		if raw := desired[key]; len(raw) > 0 {
			id, err := extractServiceID(raw)
			if err != nil {
				return false, accesscontrol.ErrPolicyDenied
			}
			if id == "" {
				needsServiceCreateAuthority = true
			} else {
				serviceIDs[id] = struct{}{}
			}
		}
		if raw := prior[key]; len(raw) > 0 {
			id, err := extractServiceID(raw)
			if err != nil || id == "" {
				return false, accesscontrol.ErrPolicyDenied
			}
			serviceIDs[id] = struct{}{}
		}
	}
	return needsServiceCreateAuthority, nil
}

func extractServiceID(raw json.RawMessage) (string, error) {
	var service struct {
		ServiceID string `json:"service_id"`
	}
	if err := json.Unmarshal(raw, &service); err != nil {
		return "", err
	}
	return service.ServiceID, nil
}

func addDeprecationServiceIDs(serviceIDs map[string]struct{}, payloads ...json.RawMessage) error {
	for _, raw := range payloads {
		var deprecations []struct {
			ServiceID string `json:"service_id"`
		}
		if len(raw) > 0 && json.Unmarshal(raw, &deprecations) != nil {
			return accesscontrol.ErrPolicyDenied
		}
		for _, deprecation := range deprecations {
			if deprecation.ServiceID == "" {
				return accesscontrol.ErrPolicyDenied
			}
			serviceIDs[deprecation.ServiceID] = struct{}{}
		}
	}
	return nil
}

func changedJSONKeys(desired, prior map[string]json.RawMessage) []string {
	keys := make(map[string]struct{}, len(desired)+len(prior))
	for key := range desired {
		keys[key] = struct{}{}
	}
	for key := range prior {
		keys[key] = struct{}{}
	}
	changed := make(map[string]struct{})
	for key := range keys {
		if !jsonValuesEqual(desired[key], prior[key]) {
			changed[key] = struct{}{}
		}
	}
	return mapKeys(changed)
}

func jsonValuesEqual(first, second json.RawMessage) bool {
	if len(first) == 0 || len(second) == 0 {
		return len(first) == len(second)
	}
	var left any
	var right any
	if json.Unmarshal(first, &left) != nil || json.Unmarshal(second, &right) != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}

// desiredConfigDocumentRequirements resolves each submitted key through the
// canonical matcher and keeps validation separate from actual grant denials.
func (r *storeBackedControlRequirementResolver) desiredConfigDocumentRequirements(
	ctx context.Context,
	actor accesscontrol.Actor,
	configType store.ConfigType,
	raw json.RawMessage,
	servicePermission accesscontrol.Permission,
	bucketPermission accesscontrol.Permission,
) ([]accesscontrol.Requirement, error) {
	var doc struct {
		Bucket   string `json:"bucket"`
		Services map[string]struct {
			Secret string `json:"secret"`
		} `json:"services"`
		UnifiedApps map[string]models.UnifiedAppReference `json:"unified_apps"`
		Bridges     map[string]models.BridgeReference     `json:"bridges"`
		Agents      map[string]models.AgentReference      `json:"agents"`
	}
	// Incomplete documents cannot safely establish service authorization targets.
	if json.Unmarshal(raw, &doc) != nil || r.store == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Registered agents and other attachments provide explicit scope without provider services.
	if !hasDesiredExecutionScope(len(doc.Services), len(doc.UnifiedApps), len(doc.Bridges), len(doc.Agents)) {
		return nil, accesscontrol.ErrPolicyDenied
	}
	attachments, err := r.desiredAppAttachmentRequirements(ctx, actor, configType, doc.UnifiedApps, len(doc.Bridges))
	// Unavailable or cross-account dependencies cannot establish authorization scope.
	if err != nil {
		return nil, err
	}
	agents, err := agentWorkspaceRequirements(configType, actor.WorkspaceID, len(doc.Agents))
	// Agent selections require catalogue visibility, never a caller grant during creation.
	if err != nil {
		return nil, err
	}
	attachments = append(attachments, agents...)
	// Attachment-only consumers need bucket authority only for an explicitly named binding.
	if len(doc.Services) == 0 {
		return r.appendDesiredConfigBucketRequirements(ctx, actor.WorkspaceID, attachments, doc.Bucket, doc.Services, bucketPermission)
	}
	serviceNames := mapKeys(doc.Services)
	services, err := r.store.ResolveWorkspaceServiceIDsByKeys(ctx, serviceNames)
	// Store outages are retryable dependency failures, never evidence of a typo.
	if err != nil {
		return nil, serviceResolutionUnavailable()
	}
	requirements, unresolved := desiredServiceRequirements(serviceNames, services, servicePermission)
	requirements = append(requirements, attachments...)
	requirements, err = r.appendDesiredConfigBucketRequirements(ctx, actor.WorkspaceID, requirements, doc.Bucket, doc.Services, bucketPermission)
	// Invalid bucket references still fail closed before any diagnostic is emitted.
	if err != nil {
		return nil, err
	}
	// Only unresolved keys are echoed; no workspace candidates or hidden names are disclosed.
	if len(unresolved) > 0 {
		return requirements, unresolvedConfigServices(unresolved)
	}
	return r.appendDesiredServiceCandidateRequirements(ctx, serviceNames, requirements, servicePermission)
}

func (r *storeBackedControlRequirementResolver) appendDesiredConfigBucketRequirements(
	ctx context.Context,
	workspaceID uuid.UUID,
	requirements []accesscontrol.Requirement,
	defaultBucket string,
	services map[string]struct {
		Secret string `json:"secret"`
	},
	bucketPermission accesscontrol.Permission,
) ([]accesscontrol.Requirement, error) {
	bucketNames, err := desiredConfigBucketNames(defaultBucket, services)
	if err != nil || len(bucketNames) == 0 {
		if err != nil {
			return nil, err
		}
		return requirements, nil
	}
	buckets, err := r.bucketNameRequirements(ctx, workspaceID, bucketNames, bucketPermission)
	if err != nil {
		return nil, err
	}
	return append(requirements, buckets...), nil
}

func desiredConfigBucketNames(topLevel string, services map[string]struct {
	Secret string `json:"secret"`
}) ([]string, error) {
	names := make(map[string]struct{})
	if strings.TrimSpace(topLevel) != "" {
		names[topLevel] = struct{}{}
	}
	for _, service := range services {
		if strings.TrimSpace(service.Secret) == "" {
			continue
		}
		ref, err := secretref.Parse(service.Secret)
		if err != nil || ref.Kind != secretref.KindSecret {
			return nil, accesscontrol.ErrPolicyDenied
		}
		names[ref.Bucket] = struct{}{}
	}
	return mapKeys(names), nil
}

// storedSelectionServiceRef projects only the resolved service identity needed to validate saved plan selections.
type storedSelectionServiceRef struct {
	ServiceID uuid.UUID `json:"service_id"`
}

// storedDesiredConfigSelectionRequirements authorizes every saved dependency, including agent-only scope and Manifest v2 Unified Apps, at apply time.
func storedDesiredConfigSelectionRequirements(
	plan *store.ConfigPlan,
	workspaceID uuid.UUID,
	servicePermission accesscontrol.Permission,
	bucketPermission accesscontrol.Permission,
) ([]accesscontrol.Requirement, error) {
	// Webhook plans have their own ingress permission projection.
	if plan.ConfigType == store.ConfigTypeWebhook {
		return storedWebhookSelectionRequirements(plan, servicePermission, bucketPermission)
	}
	var payload struct {
		BucketID        uuid.UUID                   `json:"bucket_id"`
		Selections      []storedSelectionServiceRef `json:"selections"`
		UnifiedApps     []models.UnifiedAppBinding  `json:"unified_apps"`
		Bridges         []models.BridgeBinding      `json:"bridges"`
		Agents          []models.AgentBinding       `json:"agents"`
		ExecutionBundle *struct {
			Manifest json.RawMessage `json:"manifest"`
		} `json:"execution_bundle"`
	}
	// Never infer a service-free plan from an unreadable authorization snapshot.
	if json.Unmarshal(plan.ResolvedPayload, &payload) != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Manifest v2 Unified Apps authorize provider operations via live two-tier operation grants in the apply handler
	// and allow pure-function or useApp-only apps without coarse service.consume or mandatory buckets.
	if plan.ConfigType == store.ConfigTypeUnifiedApp && payload.ExecutionBundle != nil && hasNonNullJSONValue(payload.ExecutionBundle.Manifest) {
		manifest, isV2, err := parseStoredUnifiedAppManifestV2(payload.ExecutionBundle.Manifest)
		// Malformed or invalid Manifest v2 snapshots must fail closed rather than falling back to legacy rules.
		if err != nil {
			return nil, accesscontrol.ErrPolicyDenied
		}
		// Apply Manifest v2 dependency rules only when the persisted bundle strictly validates as schemaVersion 2.
		if isV2 {
			return storedUnifiedAppManifestV2SelectionRequirements(manifest, workspaceID, payload.BucketID, payload.Selections, payload.UnifiedApps, payload.Bridges, payload.Agents, bucketPermission)
		}
	}
	// Use the same service boundary as planning and persistence before evaluating attachment grants.
	if payload.BucketID == uuid.Nil && store.AppKind(plan.ConfigType).RequiresBucket(len(payload.Selections)) {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Saved agent and attachment scope permits publication while empty apps remain invalid.
	if !hasDesiredExecutionScope(len(payload.Selections), len(payload.UnifiedApps), len(payload.Bridges), len(payload.Agents)) {
		return nil, accesscontrol.ErrPolicyDenied
	}
	requirements, err := storedPlanAttachmentAndAgentRequirements(plan.ConfigType, workspaceID, payload.UnifiedApps, payload.Bridges, payload.Agents)
	// Invalid hosted, bridge, or agent attachments cannot be skipped even when physical selections are also present.
	if err != nil {
		return nil, err
	}
	requirements, err = appendStoredSelectionServiceRequirements(requirements, payload.Selections, servicePermission)
	// Unresolved physical service identities must fail closed before apply.
	if err != nil {
		return nil, err
	}
	return appendOptionalBucketRequirement(requirements, payload.BucketID, bucketPermission), nil
}

// storedPlanAttachmentAndAgentRequirements evaluates saved hosted-app, bridge, and agent attachment authority once across legacy and v2 plans.
func storedPlanAttachmentAndAgentRequirements(
	configType store.ConfigType,
	workspaceID uuid.UUID,
	unifiedApps []models.UnifiedAppBinding,
	bridges []models.BridgeBinding,
	agents []models.AgentBinding,
) ([]accesscontrol.Requirement, error) {
	requirements, err := storedAppAttachmentRequirements(configType, unifiedApps, bridges)
	// Invalid hosted or bridge identities must fail closed regardless of plan schema version.
	if err != nil {
		return nil, err
	}
	agentRequirements, err := agentWorkspaceRequirements(configType, workspaceID, len(agents))
	// Recheck catalogue visibility or reject unsupported agent attachments on every apply path.
	if err != nil {
		return nil, err
	}
	return append(requirements, agentRequirements...), nil
}

// appendStoredSelectionServiceRequirements validates that every saved provider selection names a real service UUID
// and appends coarse servicePermission grants when requested (omitted for Manifest v2 per-operation grant plans).
func appendStoredSelectionServiceRequirements(
	requirements []accesscontrol.Requirement,
	selections []storedSelectionServiceRef,
	servicePermission accesscontrol.Permission,
) ([]accesscontrol.Requirement, error) {
	for _, selection := range selections {
		// Every stored provider selection must target a real, already-resolved service identity.
		if selection.ServiceID == uuid.Nil {
			return nil, accesscontrol.ErrPolicyDenied
		}
		// Emit coarse service grants only for plans not governed by Manifest v2 per-entry operation grants.
		if servicePermission != "" {
			requirements = append(requirements, accesscontrol.Requirement{
				Permission: servicePermission,
				Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: selection.ServiceID},
			})
		}
	}
	return requirements, nil
}

// appendOptionalBucketRequirement appends bucketPermission when the stored plan binds an explicit bucket UUID.
func appendOptionalBucketRequirement(
	requirements []accesscontrol.Requirement,
	bucketID uuid.UUID,
	bucketPermission accesscontrol.Permission,
) []accesscontrol.Requirement {
	// Service-free plans may omit a bucket; explicit bindings always require permission on that exact ID.
	if bucketID == uuid.Nil {
		return requirements
	}
	return append(requirements, accesscontrol.Requirement{
		Permission: bucketPermission,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID},
	})
}

// parseStoredUnifiedAppManifestV2 distinguishes valid Manifest v2 contracts from legacy v1 manifests while failing closed on malformed v2 snapshots.
func parseStoredUnifiedAppManifestV2(raw json.RawMessage) (*api.UnifiedAppManifestV2, bool, error) {
	manifest, err := api.ParseUnifiedAppManifestV2(raw)
	// Valid Manifest v2 snapshots match the exact contract enforced during apply-time operation-grant checks.
	if err == nil {
		return manifest, true, nil
	}
	var validationErr *api.ManifestV2ValidationError
	// Only non-v2 schemaVersion values fall back to legacy coarse service.consume rules; malformed v2 manifests fail closed.
	if errors.As(err, &validationErr) && validationErr.Code == api.ManifestV2ErrUnsupportedSchema {
		return nil, false, nil
	}
	return nil, false, err
}

// storedUnifiedAppManifestV2SelectionRequirements authorizes bucket and cross-app attachments for a Manifest v2 Unified App
// without requiring coarse service.consume, because UnifiedAppConfigApplyHandler atomically enforces two-tier operation grants.
func storedUnifiedAppManifestV2SelectionRequirements(
	manifest *api.UnifiedAppManifestV2,
	workspaceID uuid.UUID,
	bucketID uuid.UUID,
	selections []storedSelectionServiceRef,
	unifiedApps []models.UnifiedAppBinding,
	bridges []models.BridgeBinding,
	agents []models.AgentBinding,
	bucketPermission accesscontrol.Permission,
) ([]accesscontrol.Requirement, error) {
	// Service-backed Manifest v2 apps still require a resolved bucket ID; pure-function and useApp-only apps may omit one.
	if bucketID == uuid.Nil && (len(selections) > 0 || len(manifest.Services) > 0 || len(manifest.Operations) > 0) {
		return nil, accesscontrol.ErrPolicyDenied
	}
	requirements, err := storedPlanAttachmentAndAgentRequirements(store.ConfigTypeUnifiedApp, workspaceID, unifiedApps, bridges, agents)
	// Invalid hosted, bridge, or agent attachments must fail closed on Manifest v2 plans.
	if err != nil {
		return nil, err
	}
	// Validate every stored provider selection carries a real service identity without requiring coarse service.consume.
	requirements, err = appendStoredSelectionServiceRequirements(requirements, selections, "")
	if err != nil {
		return nil, err
	}
	// Also enforce app.unified_app.use for every cross-app dependency pinned in manifest.Apps.
	seenApps := make(map[uuid.UUID]bool, len(unifiedApps)+len(manifest.Apps))
	for _, requirement := range requirements {
		// Track families already required via payload.UnifiedApps to avoid emitting duplicate grants.
		if requirement.Permission == accesscontrol.PermissionAppUnifiedAppUse && requirement.Resource.Type == accesscontrol.ResourceApp {
			seenApps[requirement.Resource.ID] = true
		}
	}
	for _, dep := range manifest.Apps {
		familyID, parseErr := uuid.Parse(dep.TargetFamilyID)
		// Malformed or zero cross-app family IDs in Manifest v2 must fail closed.
		if parseErr != nil || familyID == uuid.Nil {
			return nil, accesscontrol.ErrPolicyDenied
		}
		// Emit app.unified_app.use once per distinct dependency family referenced by manifest.Apps.
		if !seenApps[familyID] {
			requirements = append(requirements, accesscontrol.Requirement{
				Permission: accesscontrol.PermissionAppUnifiedAppUse,
				Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
			})
			seenApps[familyID] = true
		}
	}
	return appendOptionalBucketRequirement(requirements, bucketID, bucketPermission), nil
}

func storedWebhookSelectionRequirements(plan *store.ConfigPlan, servicePermission, bucketPermission accesscontrol.Permission) ([]accesscontrol.Requirement, error) {
	// Webhook references are name-shaped in YAML but identity-shaped in the
	// stored server snapshot. Apply must authorize those immutable IDs rather
	// than re-resolving a same-name bucket that could have been recreated.
	stored, err := accesscontrol.UnmarshalRequiredPermissions(plan.RequiredPermissions)
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	selected := make([]accesscontrol.Requirement, 0, len(stored))
	serviceCount := 0
	for _, requirement := range stored {
		switch {
		case requirement.Permission == servicePermission && requirement.Resource.Type == accesscontrol.ResourceService:
			selected = append(selected, requirement)
			serviceCount++
		case requirement.Permission == bucketPermission && requirement.Resource.Type == accesscontrol.ResourceBucket:
			selected = append(selected, requirement)
		}
	}
	if serviceCount == 0 {
		return nil, accesscontrol.ErrPolicyDenied
	}
	return selected, nil
}

func (r *storeBackedControlRequirementResolver) bucketNameRequirements(ctx context.Context, workspaceID uuid.UUID, names []string, permission accesscontrol.Permission) ([]accesscontrol.Requirement, error) {
	if len(names) == 0 {
		return nil, nil
	}
	buckets, err := r.store.GetBucketsByNames(ctx, names)
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	requirements := make([]accesscontrol.Requirement, 0, len(names))
	for _, bucket := range buckets {
		requirements = append(requirements, accesscontrol.Requirement{Permission: permission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID}})
	}
	// A missing named bucket is a create decision, which cannot carry a
	// resource UUID yet and therefore requires workspace authority.
	if len(buckets) != len(names) {
		requirements = append(requirements, workspaceAccessRequirement(workspaceID, permission))
	}
	return requirements, nil
}

// mapKeys returns the map's keys in sorted order for deterministic requirement emission.
func mapKeys[V any](values map[string]V) []string {
	return slices.Sorted(maps.Keys(values))
}

func requestMatchesConfigType(path string, configType store.ConfigType) bool {
	switch {
	case path == "/sdk-config/apply":
		return configType == store.ConfigTypeSDK
	case path == "/unified-app-config/apply":
		return configType == store.ConfigTypeUnifiedApp
	case path == "/mcp-config/apply":
		return configType == store.ConfigTypeMCP
	case path == "/webhook-config/apply":
		return configType == store.ConfigTypeWebhook
	default:
		return false
	}
}

// desiredConfigPlanRequirements derives concrete type-specific authority from the trusted app configuration or family.
func (r *storeBackedControlRequirementResolver) desiredConfigPlanRequirements(ctx context.Context, workspaceID uuid.UUID, plan *store.ConfigPlan) ([]accesscontrol.Requirement, error) {
	appType, err := accesscontrol.AppTypeFromConfig(string(plan.ConfigType), plan.DesiredState)
	// Apply uses the immutable stored document rather than a caller-supplied type.
	if err != nil {
		return nil, err
	}
	if plan.BaseGeneration == 0 {
		return []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.AppPermission(appType, accesscontrol.PermissionAppCreate))}, nil
	}
	if r.configStore == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	state, err := r.configStore.GetConfigState(ctx, plan.ConfigKey)
	if err != nil || state == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	if state.LatestResourceID == nil || *state.LatestResourceID == uuid.Nil {
		return []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.AppPermission(appType, accesscontrol.PermissionAppManage))}, nil
	}
	return r.appFamilyRequirement(ctx, uuid.Nil, *state.LatestResourceID, accesscontrol.PermissionAppManage)
}

func (r *storeBackedControlRequirementResolver) planFromRequest(ctx context.Context, request *http.Request) (*store.ConfigPlan, error) {
	if r.configStore == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	var payload struct {
		PlanID string `json:"plan_id"`
	}
	if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
		return nil, err
	}
	planID, err := uuid.Parse(payload.PlanID)
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	plan, err := r.configStore.GetConfigPlan(ctx, planID)
	if err != nil || plan == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	return plan, nil
}

func workspaceActionRequirements(workspaceID uuid.UUID, raw json.RawMessage) ([]accesscontrol.Requirement, error) {
	return accesscontrol.WorkspacePlanApplyRequirements(workspaceID, raw)
}

func (r *storeBackedControlRequirementResolver) workspaceCredentialMaterialRequirements(ctx context.Context, workspaceID uuid.UUID, request *http.Request) ([]accesscontrol.Requirement, error) {
	var payload struct {
		AuthMaterials         map[string]json.RawMessage `json:"auth_materials"`
		ProfileMaterials      map[string]json.RawMessage `json:"profile_materials"`
		BucketSecretMaterials map[string]json.RawMessage `json:"bucket_secret_materials"`
	}
	if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
		return nil, err
	}
	bucketNames := make(map[string]struct{})
	for _, materials := range []map[string]json.RawMessage{payload.AuthMaterials, payload.ProfileMaterials, payload.BucketSecretMaterials} {
		for key := range materials {
			parts := strings.SplitN(key, "\x00", 2)
			if len(parts) != 2 || parts[0] == "" {
				return nil, accesscontrol.ErrPolicyDenied
			}
			bucketNames[parts[0]] = struct{}{}
		}
	}
	bucketRequirements, err := r.bucketNameRequirements(ctx, workspaceID, mapKeys(bucketNames), accesscontrol.PermissionCredentialsManage)
	if err != nil {
		return nil, err
	}
	return bucketRequirements, nil
}

func workspaceAccessRequirement(workspaceID uuid.UUID, permission accesscontrol.Permission) accesscontrol.Requirement {
	return accesscontrol.Requirement{Permission: permission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}}
}

func oneResourceRequirement(permission accesscontrol.Permission, resourceType accesscontrol.ResourceType, rawID string) ([]accesscontrol.Requirement, error) {
	id, err := uuid.Parse(rawID)
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	return []accesscontrol.Requirement{{Permission: permission, Resource: accesscontrol.ResourceRef{Type: resourceType, ID: id}}}, nil
}

func decodeAndRestoreAuthorizationBody(request *http.Request, destination any) error {
	if request.Body == nil {
		return accesscontrol.ErrPolicyDenied
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, maxAuthorizationBodyBytes+1))
	if err != nil {
		return accesscontrol.ErrPolicyDenied
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	if len(body) > maxAuthorizationBodyBytes {
		return accesscontrol.ErrPolicyDenied
	}
	if err := json.Unmarshal(body, destination); err != nil {
		return accesscontrol.ErrPolicyDenied
	}
	return nil
}
