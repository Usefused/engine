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
	"github.com/Usefused/engine/internal/shared/canonical"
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
	case dynamicExecutionGrantWrite:
		// Execution Grant creation and updates authorize all outbound and webhook buckets declared in the body AND bound on an existing Grant during PUT.
		return r.executionGrantWriteRequirements(ctx, params, request)
	case dynamicGrantOIDCBindingWrite:
		// Grant-backed static token creation and OIDC trust binding attachment authorize all buckets bound on the target Execution Grant.
		return r.grantExistingBucketRequirements(ctx, params)
	case dynamicGrantConfigPlan:
		// Declarative Grant planning authorizes buckets declared in the config document AND any buckets already bound on an existing Grant of the same name.
		return r.grantConfigPlanRequirements(ctx, request)
	case dynamicGrantConfigApply:
		// Declarative Grant apply pins the authorized plan revision and authorizes planned AND existing live Grant buckets.
		return r.grantConfigApplyRequirements(ctx, request)
	case dynamicTriggerWrite:
		// Trigger creation authorizes outbound and webhook buckets bound on the target Execution Token.
		return r.triggerWriteRequirements(ctx, request)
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
	default:
		return nil, accesscontrol.ErrPolicyDenied
	}
}

// appAccessRequirements resolves an exact Capability App version ID to its owning family boundary.
func (r *storeBackedControlRequirementResolver) appAccessRequirements(ctx context.Context, actor accesscontrol.Actor, params map[string]string, request *http.Request) ([]accesscontrol.Requirement, error) {
	appID, err := uuid.Parse(params["app_id"])
	// Malformed immutable identity must not fall back to a broader workspace permission.
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	permission := accesscontrol.PermissionAppManage
	// Read-only traffic discovery requires only family-scoped app.read.
	if request.Method == http.MethodGet {
		permission = accesscontrol.PermissionAppRead
	}
	return r.appFamilyRequirement(ctx, actor.AccountID, appID, permission)
}

// grantConfigPlanRequirements inspects the {"config_key", "config"} envelope for POST /grant-config/plan
// and authorizes every outbound and webhook bucket referenced in config AND on any existing Grant with the same name.
func (r *storeBackedControlRequirementResolver) grantConfigPlanRequirements(ctx context.Context, request *http.Request) ([]accesscontrol.Requirement, error) {
	var envelope struct {
		ConfigKey string          `json:"config_key,omitempty"`
		Config    json.RawMessage `json:"config"`
	}
	// Restore the request body after inspecting config buckets so the downstream handler reads the exact payload.
	if err := decodeAndRestoreAuthorizationBody(request, &envelope); err != nil {
		return nil, err
	}
	// Reject empty config bodies fail-closed before evaluating bucket permissions.
	if len(bytes.TrimSpace(envelope.Config)) == 0 {
		return nil, accesscontrol.ErrPolicyDenied
	}
	var cfg struct {
		Name            string            `json:"name"`
		DefaultBucketID *string           `json:"default_bucket_id"`
		DefaultBucket   string            `json:"default_bucket"`
		ServiceBuckets  map[string]string `json:"service_buckets"`
		WebhookBuckets  map[string]string `json:"webhook_buckets"`
	}
	if err := json.Unmarshal(envelope.Config, &cfg); err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}

	outboundBuckets := make(map[uuid.UUID]struct{})
	webhookBuckets := make(map[uuid.UUID]struct{})

	// When updating an existing Execution Grant by name, also require authorization on every bucket currently bound to it.
	if name := strings.TrimSpace(cfg.Name); name != "" {
		if err := r.collectExistingGrantBucketsForAuthz(ctx, name, outboundBuckets, webhookBuckets); err != nil {
			return nil, err
		}
	}
	// Authorize default_bucket_id, default_bucket, service_buckets, and webhook_buckets declared in the config document.
	if cfg.DefaultBucketID != nil && strings.TrimSpace(*cfg.DefaultBucketID) != "" {
		id, err := r.resolveExecutionTokenBucketRef(ctx, *cfg.DefaultBucketID)
		if err != nil {
			return nil, err
		}
		outboundBuckets[id] = struct{}{}
	}
	if strings.TrimSpace(cfg.DefaultBucket) != "" {
		id, err := r.resolveExecutionTokenBucketRef(ctx, cfg.DefaultBucket)
		if err != nil {
			return nil, err
		}
		outboundBuckets[id] = struct{}{}
	}
	for _, ref := range cfg.ServiceBuckets {
		id, err := r.resolveExecutionTokenBucketRef(ctx, ref)
		if err != nil {
			return nil, err
		}
		outboundBuckets[id] = struct{}{}
	}
	for _, ref := range cfg.WebhookBuckets {
		id, err := r.resolveExecutionTokenBucketRef(ctx, ref)
		if err != nil {
			return nil, err
		}
		webhookBuckets[id] = struct{}{}
	}
	return buildExecutionTokenBucketRequirements(outboundBuckets, webhookBuckets), nil
}

// grantConfigApplyRequirements loads the reviewed Grant ConfigPlan, pins its exact revision into request context,
// and authorizes every bucket in the planned spec AND on the live existing Grant (if updating).
func (r *storeBackedControlRequirementResolver) grantConfigApplyRequirements(ctx context.Context, request *http.Request) ([]accesscontrol.Requirement, error) {
	plan, err := r.planFromRequest(ctx, request)
	// Reject missing plans or plans of another config type fail-closed.
	if err != nil || plan == nil || plan.ConfigType != store.ConfigTypeGrant {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Pin the exact plan revision authorized here into context so the apply handler cannot apply a drifted revision.
	*request = *request.WithContext(api.ContextWithAuthorizedPlanRevision(request.Context(), plan.Revision))

	var resolved struct {
		ExistingGrantID *uuid.UUID `json:"existing_grant_id"`
		Spec            struct {
			DefaultBucketID *uuid.UUID           `json:"default_bucket_id"`
			ServiceBuckets  map[string]uuid.UUID `json:"service_buckets"`
			WebhookBuckets  map[string]uuid.UUID `json:"webhook_buckets"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(plan.ResolvedPayload, &resolved); err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}

	outboundBuckets := make(map[uuid.UUID]struct{})
	webhookBuckets := make(map[uuid.UUID]struct{})
	if resolved.Spec.DefaultBucketID != nil && *resolved.Spec.DefaultBucketID != uuid.Nil {
		outboundBuckets[*resolved.Spec.DefaultBucketID] = struct{}{}
	}
	for _, id := range resolved.Spec.ServiceBuckets {
		if id != uuid.Nil {
			outboundBuckets[id] = struct{}{}
		}
	}
	for _, id := range resolved.Spec.WebhookBuckets {
		if id != uuid.Nil {
			webhookBuckets[id] = struct{}{}
		}
	}
	// Also authorize every bucket currently bound on the live Grant when applying an update plan.
	if resolved.ExistingGrantID != nil && *resolved.ExistingGrantID != uuid.Nil {
		if err := r.collectExistingGrantBucketsForAuthz(ctx, resolved.ExistingGrantID.String(), outboundBuckets, webhookBuckets); err != nil {
			return nil, err
		}
	}
	return buildExecutionTokenBucketRequirements(outboundBuckets, webhookBuckets), nil
}

// executionGrantWriteRequirements authorizes every outbound and webhook bucket referenced in a Grant create/update body
// AND (for PUT /v1/grants/{grant_id}) every bucket already bound on the existing Grant so updates cannot inherit unpermitted buckets.
func (r *storeBackedControlRequirementResolver) executionGrantWriteRequirements(
	ctx context.Context,
	params map[string]string,
	request *http.Request,
) ([]accesscontrol.Requirement, error) {
	var payload struct {
		DefaultBucketID *string           `json:"default_bucket_id"`
		DefaultBucket   string            `json:"default_bucket"`
		ServiceBuckets  map[string]string `json:"service_buckets"`
		WebhookBuckets  map[string]string `json:"webhook_buckets"`
	}
	// Restore the request body after inspecting bucket references so the downstream handler reads the exact payload.
	if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
		return nil, err
	}

	outboundBuckets := make(map[uuid.UUID]struct{})
	webhookBuckets := make(map[uuid.UUID]struct{})

	// On PUT updates, merge every bucket already bound on the existing Grant so callers cannot mutate a Grant backed by buckets they lack access to.
	if request != nil && request.Method == http.MethodPut {
		if err := r.collectExistingGrantBucketsForAuthz(ctx, params["grant_id"], outboundBuckets, webhookBuckets); err != nil {
			return nil, err
		}
	}

	// Authorize default_bucket_id when provided in the request body.
	if payload.DefaultBucketID != nil && strings.TrimSpace(*payload.DefaultBucketID) != "" {
		id, err := r.resolveExecutionTokenBucketRef(ctx, *payload.DefaultBucketID)
		if err != nil {
			return nil, err
		}
		outboundBuckets[id] = struct{}{}
	}
	// Authorize friendly default_bucket name references identically to default_bucket_id.
	if strings.TrimSpace(payload.DefaultBucket) != "" {
		id, err := r.resolveExecutionTokenBucketRef(ctx, payload.DefaultBucket)
		if err != nil {
			return nil, err
		}
		outboundBuckets[id] = struct{}{}
	}
	// Authorize every per-service outbound bucket supplied in the request body.
	for _, ref := range payload.ServiceBuckets {
		id, err := r.resolveExecutionTokenBucketRef(ctx, ref)
		if err != nil {
			return nil, err
		}
		outboundBuckets[id] = struct{}{}
	}
	// Authorize every webhook bucket supplied in the request body.
	for _, ref := range payload.WebhookBuckets {
		id, err := r.resolveExecutionTokenBucketRef(ctx, ref)
		if err != nil {
			return nil, err
		}
		webhookBuckets[id] = struct{}{}
	}

	return buildExecutionTokenBucketRequirements(outboundBuckets, webhookBuckets), nil
}

// grantExistingBucketRequirements requires bucket.use / bucket.webhooks.subscribe on every bucket currently bound to the target Grant.
func (r *storeBackedControlRequirementResolver) grantExistingBucketRequirements(
	ctx context.Context,
	params map[string]string,
) ([]accesscontrol.Requirement, error) {
	outboundBuckets := make(map[uuid.UUID]struct{})
	webhookBuckets := make(map[uuid.UUID]struct{})
	// Fail closed unless existing Grant buckets can be resolved cleanly.
	if err := r.collectExistingGrantBucketsForAuthz(ctx, params["grant_id"], outboundBuckets, webhookBuckets); err != nil {
		return nil, err
	}
	return buildExecutionTokenBucketRequirements(outboundBuckets, webhookBuckets), nil
}

// collectExistingGrantBucketsForAuthz loads an existing Execution Grant by UUID or name and records all its bound buckets.
func (r *storeBackedControlRequirementResolver) collectExistingGrantBucketsForAuthz(
	ctx context.Context,
	rawGrantRef string,
	outboundBuckets, webhookBuckets map[uuid.UUID]struct{},
) error {
	grantRef := strings.TrimSpace(rawGrantRef)
	// Reject empty Grant references fail-closed.
	if grantRef == "" {
		return accesscontrol.ErrPolicyDenied
	}
	if decoded, err := url.PathUnescape(grantRef); err == nil {
		grantRef = strings.TrimSpace(decoded)
	}
	grantStore, ok := r.store.(store.ExecutionGrantStore)
	// Fail closed if Execution Grant lookup storage is unavailable.
	if !ok {
		return accesscontrol.ErrPolicyDenied
	}
	grant, err := grantStore.GetExecutionGrant(ctx, grantRef)
	// Allow missing Grants to reach the handler for a clean 404 after static token.manage RBAC passes; fail closed on storage errors.
	if errors.Is(err, store.ErrExecutionGrantNotFound) {
		return nil
	}
	if err != nil || grant == nil {
		return accesscontrol.ErrPolicyDenied
	}
	// Require bucket.use on the existing Grant's default outbound bucket when set.
	if grant.DefaultBucketID != nil && *grant.DefaultBucketID != uuid.Nil {
		outboundBuckets[*grant.DefaultBucketID] = struct{}{}
	}
	// Require bucket.use on every existing per-service outbound bucket.
	for _, id := range grant.ServiceBuckets {
		if id != uuid.Nil {
			outboundBuckets[id] = struct{}{}
		}
	}
	// Require bucket.webhooks.subscribe on every existing webhook bucket.
	for _, id := range grant.WebhookBuckets {
		if id != uuid.Nil {
			webhookBuckets[id] = struct{}{}
		}
	}
	return nil
}

// triggerWriteRequirements resolves the execution_token_id and (for webhook triggers) bucket_webhook_id
// referenced by POST /v1/triggers, requiring bucket.use on outbound token buckets and
// bucket.webhooks.subscribe on both webhook-only token buckets and the referenced webhook's owning bucket.
func (r *storeBackedControlRequirementResolver) triggerWriteRequirements(ctx context.Context, request *http.Request) ([]accesscontrol.Requirement, error) {
	var payload struct {
		Kind             store.TriggerKind `json:"kind"`
		BucketWebhookID  *string           `json:"bucket_webhook_id"`
		ExecutionTokenID string            `json:"execution_token_id"`
	}
	// Restore the request body after inspecting trigger references so the downstream handler decodes the exact payload.
	if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
		return nil, err
	}
	kind := store.TriggerKind(strings.ToLower(strings.TrimSpace(string(payload.Kind))))
	// Reject missing or unrecognized trigger kinds fail-closed so webhook authorization can never be bypassed.
	if !kind.Valid() {
		return nil, accesscontrol.ErrPolicyDenied
	}
	tokenID, err := uuid.Parse(strings.TrimSpace(payload.ExecutionTokenID))
	// Reject missing, malformed, or nil execution_token_id references fail-closed.
	if err != nil || tokenID == uuid.Nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	execStore, ok := r.store.(store.ExecutionTokenStore)
	// Fail closed when execution token lookup storage is unavailable.
	if !ok || execStore.ExecutionTokens() == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	token, err := execStore.ExecutionTokens().GetToken(ctx, tokenID)
	// Deny trigger writes targeting nonexistent or revoked execution tokens before reaching the handler.
	if err != nil || token == nil || token.RevokedAt != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}

	outboundBuckets := make(map[uuid.UUID]struct{})
	webhookBuckets := make(map[uuid.UUID]struct{})
	// Require bucket.use on the execution token's default outbound bucket when set.
	if token.DefaultBucketID != nil && *token.DefaultBucketID != uuid.Nil {
		outboundBuckets[*token.DefaultBucketID] = struct{}{}
	}
	// Require bucket.use on every per-service outbound bucket bound on the execution token.
	for _, id := range token.ServiceBuckets {
		// Ignore defensive nil UUID entries without widening authorization.
		if id != uuid.Nil {
			outboundBuckets[id] = struct{}{}
		}
	}
	// Require bucket.webhooks.subscribe on webhook-only buckets bound on the execution token.
	for _, id := range token.WebhookBuckets {
		// Ignore defensive nil UUID entries without widening authorization.
		if id != uuid.Nil {
			webhookBuckets[id] = struct{}{}
		}
	}
	// Webhook triggers must additionally authorize bucket.webhooks.subscribe on the referenced webhook's owning bucket
	// to prevent cross-bucket subscription bypasses when bucket_webhook_id belongs to a different bucket than the token.
	if kind == store.TriggerKindWebhook {
		hookBucketID, err := r.resolveTriggerWebhookBucket(ctx, payload.BucketWebhookID)
		// Fail closed when bucket_webhook_id is missing, invalid, unknown, or webhook storage is unavailable.
		if err != nil {
			return nil, err
		}
		webhookBuckets[hookBucketID] = struct{}{}
	}
	return buildExecutionTokenBucketRequirements(outboundBuckets, webhookBuckets), nil
}

// resolveTriggerWebhookBucket loads the owning bucket_id for a webhook trigger's bucket_webhook_id fail-closed.
func (r *storeBackedControlRequirementResolver) resolveTriggerWebhookBucket(ctx context.Context, rawWebhookID *string) (uuid.UUID, error) {
	// Webhook triggers require an explicit non-empty bucket_webhook_id UUID.
	if rawWebhookID == nil || strings.TrimSpace(*rawWebhookID) == "" {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	webhookID, err := uuid.Parse(strings.TrimSpace(*rawWebhookID))
	// Reject malformed or all-zero nil webhook UUIDs fail-closed.
	if err != nil || webhookID == uuid.Nil {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	bwStore, ok := r.store.(store.BucketWebhookStore)
	// Fail closed when bucket-webhook storage is absent on the Engine store.
	if !ok || bwStore.BucketWebhooks() == nil {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	reader, ok := bwStore.BucketWebhooks().(store.BucketWebhookByIDReader)
	// Fail closed when the repository cannot resolve webhooks by global primary key ID.
	if !ok {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	hook, err := reader.GetBucketWebhookByID(ctx, webhookID)
	// Unknown webhooks or records lacking a valid bucket_id fail closed at middleware authorization.
	if err != nil || hook == nil || hook.BucketID == uuid.Nil {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	return hook.BucketID, nil
}

// resolveExecutionTokenBucketRef resolves a bucket UUID or workspace bucket name fail-closed.
func (r *storeBackedControlRequirementResolver) resolveExecutionTokenBucketRef(ctx context.Context, raw string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	// Empty bucket references cannot be authorized.
	if trimmed == "" {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	// Accept explicit UUID bucket identifiers directly while rejecting the all-zero nil UUID.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		if parsed == uuid.Nil {
			return uuid.Nil, accesscontrol.ErrPolicyDenied
		}
		return parsed, nil
	}
	// Resolve friendly bucket names through the authoritative store.
	if r.store == nil {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	bucket, err := r.store.GetBucketByName(ctx, trimmed)
	// Deny unresolvable bucket names or malformed store records fail-closed.
	if err != nil || bucket == nil || bucket.ID == uuid.Nil {
		return uuid.Nil, accesscontrol.ErrPolicyDenied
	}
	return bucket.ID, nil
}

// buildExecutionTokenBucketRequirements emits sorted bucket.use grants for outbound buckets
// and bucket.webhooks.subscribe grants for buckets bound solely for webhook delivery.
func buildExecutionTokenBucketRequirements(outboundBuckets, webhookBuckets map[uuid.UUID]struct{}) []accesscontrol.Requirement {
	outboundIDs := sortedUUIDSet(outboundBuckets)
	webhookOnly := make(map[uuid.UUID]struct{}, len(webhookBuckets))
	for id := range webhookBuckets {
		// Buckets already requiring outbound bucket.use do not additionally require webhook-only subscription grants.
		if _, isOutbound := outboundBuckets[id]; !isOutbound {
			webhookOnly[id] = struct{}{}
		}
	}
	webhookOnlyIDs := sortedUUIDSet(webhookOnly)
	requirements := make([]accesscontrol.Requirement, 0, len(outboundIDs)+len(webhookOnlyIDs))
	for _, id := range outboundIDs {
		requirements = append(requirements, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionBucketUse,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: id},
		})
	}
	for _, id := range webhookOnlyIDs {
		requirements = append(requirements, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionBucketWebhooksSubscribe,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: id},
		})
	}
	return requirements
}

// sortedUUIDSet returns deterministic lexical ordering of a UUID set for reproducible authorization checks.
func sortedUUIDSet(values map[uuid.UUID]struct{}) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(values))
	for id := range values {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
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
		return r.desiredConfigPlanRequirements(ctx, actor.AccountID, actor.WorkspaceID, plan)
	}
	var payload struct {
		Actions json.RawMessage `json:"actions"`
	}
	if err := decodeAndRestoreAuthorizationBody(request, &payload); err != nil {
		return nil, err
	}
	return workspaceActionRequirements(actor.WorkspaceID, payload.Actions)
}

// desiredConfigApplyRequirements binds Capability App publication to the reviewed plan and caller authority.
func (r *storeBackedControlRequirementResolver) desiredConfigApplyRequirements(ctx context.Context, actor accesscontrol.Actor, request *http.Request) ([]accesscontrol.Requirement, error) {
	plan, err := r.planFromRequest(ctx, request)
	// Reject workspace plans or missing plans at the Capability App apply boundary.
	if err != nil || plan.ConfigType == store.ConfigTypeWorkspace {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Reject plan kinds that do not match the invoked control endpoint.
	if !requestMatchesConfigType(request.URL.Path, plan.ConfigType) {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Bind the exact plan revision inspected here to the downstream handler.
	*request = *request.WithContext(api.ContextWithAuthorizedPlanRevision(request.Context(), plan.Revision))
	return r.desiredConfigPlanRequirements(ctx, actor.AccountID, actor.WorkspaceID, plan)
}

// desiredConfigPlanRequestRequirements enforces workspace create or family manage authority for Capability App plans.
func (r *storeBackedControlRequirementResolver) desiredConfigPlanRequestRequirements(ctx context.Context, actor accesscontrol.Actor, request *http.Request) ([]accesscontrol.Requirement, error) {
	var envelope struct {
		ConfigKey string          `json:"config_key,omitempty"`
		Config    json.RawMessage `json:"config"`
	}
	// Strictly validate the {"config": {...}, "config_key": "..."} envelope so middleware and handler share one contract.
	if err := decodeStrictAndRestoreAuthorizationBody(request, &envelope); err != nil {
		return nil, err
	}
	// Only POST /unified-app-config/plan is admitted on this route family.
	if request.URL.Path != "/unified-app-config/plan" {
		return nil, accesscontrol.ErrPolicyDenied
	}
	trimmedConfig := bytes.TrimSpace(envelope.Config)
	// Reject envelopes missing a non-null config document fail-closed.
	if len(trimmedConfig) == 0 || bytes.Equal(trimmedConfig, []byte("null")) {
		return nil, accesscontrol.ErrPolicyDenied
	}
	appType, err := accesscontrol.AppTypeFromConfig(string(store.ConfigTypeUnifiedApp), trimmedConfig)
	// Reject mismatched document kinds before touching storage.
	if err != nil {
		return nil, err
	}
	var doc struct {
		APIVersion  string `json:"apiVersion"`
		Kind        string `json:"kind"`
		Name        string `json:"name"`
		Version     string `json:"version"`
		Description string `json:"description,omitempty"`
		Source      string `json:"source,omitempty"`
		OwnerTeam   string `json:"owner_team,omitempty"`
	}
	// Reject legacy, bundle_digest, or unknown fields inside config so retired schemas fail closed at authorization.
	if err := decodeOneStrictAuthorizationJSON(trimmedConfig, &doc); err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Require non-empty app name and version to derive canonical family and config-key identities.
	if strings.TrimSpace(doc.Name) == "" || strings.TrimSpace(doc.Version) == "" {
		return nil, accesscontrol.ErrPolicyDenied
	}
	canonicalName, _, err := canonical.AppName(doc.Name)
	// Reject invalid app names fail-closed before family lookup.
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	expectedConfigKey := "unified_app:" + canonicalName + ":" + strings.TrimSpace(doc.Version)
	// Reject caller-supplied config_key values that disagree with the canonical document identity.
	if providedKey := strings.TrimSpace(envelope.ConfigKey); providedKey != "" && providedKey != expectedConfigKey {
		return nil, accesscontrol.ErrPolicyDenied
	}
	return r.unifiedAppFamilyOrCreateRequirements(ctx, actor.AccountID, actor.WorkspaceID, appType, canonicalName)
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

// requestMatchesConfigType verifies a plan apply route matches the stored Capability App config type.
func requestMatchesConfigType(path string, configType store.ConfigType) bool {
	return path == "/unified-app-config/apply" && configType == store.ConfigTypeUnifiedApp
}

// desiredConfigPlanRequirements derives concrete type-specific authority from the trusted app configuration or family.
func (r *storeBackedControlRequirementResolver) desiredConfigPlanRequirements(ctx context.Context, accountID, workspaceID uuid.UUID, plan *store.ConfigPlan) ([]accesscontrol.Requirement, error) {
	appType, err := accesscontrol.AppTypeFromConfig(string(plan.ConfigType), plan.DesiredState)
	// Apply uses the immutable stored document rather than a caller-supplied type.
	if err != nil {
		return nil, err
	}
	// Generation 0 covers both brand-new families and new immutable versions (v2+) on an existing family.
	if plan.BaseGeneration == 0 {
		// Check whether the Capability App family already exists so v2+ publishes require family manage rather than workspace create.
		if plan.ConfigType == store.ConfigTypeUnifiedApp {
			return r.unifiedAppPlanIdentityRequirements(ctx, accountID, workspaceID, appType, plan.DesiredState)
		}
		return []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.AppPermission(appType, accesscontrol.PermissionAppCreate))}, nil
	}
	// Non-zero generations require reading persisted state to resolve the owning family resource.
	if r.configStore == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	state, err := r.configStore.GetConfigState(ctx, plan.ConfigKey)
	// Missing or unreadable config state for a non-zero generation fails closed.
	if err != nil || state == nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Fall back to workspace manage when config state does not reference a published version resource yet.
	if state.LatestResourceID == nil || *state.LatestResourceID == uuid.Nil {
		return []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.AppPermission(appType, accesscontrol.PermissionAppManage))}, nil
	}
	return r.appFamilyRequirement(ctx, uuid.Nil, *state.LatestResourceID, accesscontrol.PermissionAppManage)
}

// unifiedAppPlanIdentityRequirements extracts the canonical app name from stored desired state
// and selects family-scoped manage authority for existing families or workspace create for new ones.
func (r *storeBackedControlRequirementResolver) unifiedAppPlanIdentityRequirements(
	ctx context.Context,
	accountID, workspaceID uuid.UUID,
	appType string,
	desiredState json.RawMessage,
) ([]accesscontrol.Requirement, error) {
	var doc struct {
		Name string `json:"name"`
	}
	// Reject malformed stored desired state or missing app names fail-closed.
	if json.Unmarshal(desiredState, &doc) != nil || strings.TrimSpace(doc.Name) == "" {
		return nil, accesscontrol.ErrPolicyDenied
	}
	canonicalName, _, err := canonical.AppName(doc.Name)
	// Reject invalid stored app slugs fail-closed before family lookup.
	if err != nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	return r.unifiedAppFamilyOrCreateRequirements(ctx, accountID, workspaceID, appType, canonicalName)
}

// unifiedAppFamilyOrCreateRequirements checks whether canonicalName already belongs to a live family,
// returning family-scoped manage when present or workspace-scoped create when absent.
func (r *storeBackedControlRequirementResolver) unifiedAppFamilyOrCreateRequirements(
	ctx context.Context,
	accountID, workspaceID uuid.UUID,
	appType string,
	canonicalName string,
) ([]accesscontrol.Requirement, error) {
	// Query existing family ownership only when a backing store is wired into the resolver.
	if r.store != nil {
		family, err := r.store.GetAppFamilyByIdentity(ctx, accountID, store.AppKindUnifiedApp.String(), canonicalName)
		// Existing families require family-scoped app.unified_app.manage rather than workspace-wide create.
		if err == nil && family != nil {
			return []accesscontrol.Requirement{{
				Permission: accesscontrol.AppPermission(appType, accesscontrol.PermissionAppManage),
				Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: family.AppFamilyID},
			}}, nil
		}
		// Propagate unexpected lookup errors as denials instead of falling back to create authority.
		if err != nil && !errors.Is(err, store.ErrAppFamilyNotFound) {
			return nil, accesscontrol.ErrPolicyDenied
		}
	}
	return []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.AppPermission(appType, accesscontrol.PermissionAppCreate))}, nil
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

// decodeStrictAndRestoreAuthorizationBody reads and restores request.Body while rejecting unknown fields or trailing tokens.
func decodeStrictAndRestoreAuthorizationBody(request *http.Request, destination any) error {
	// Missing request bodies cannot prove a valid authorization payload.
	if request.Body == nil {
		return accesscontrol.ErrPolicyDenied
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, maxAuthorizationBodyBytes+1))
	// Unreadable request bodies fail closed before inspecting policy targets.
	if err != nil {
		return accesscontrol.ErrPolicyDenied
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	// Reject oversized payloads fail-closed rather than silently truncating JSON.
	if len(body) > maxAuthorizationBodyBytes {
		return accesscontrol.ErrPolicyDenied
	}
	return decodeOneStrictAuthorizationJSON(body, destination)
}

// decodeOneStrictAuthorizationJSON parses exactly one JSON object without unknown fields or trailing tokens.
func decodeOneStrictAuthorizationJSON(raw []byte, destination any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	// Fail closed on syntax errors or disallowed envelope/document fields.
	if err := decoder.Decode(destination); err != nil {
		return accesscontrol.ErrPolicyDenied
	}
	var trailing any
	// Reject trailing tokens so concatenated JSON cannot smuggle alternate fields past middleware.
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return accesscontrol.ErrPolicyDenied
	}
	return nil
}
