package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

// maxPublishServiceBodyBytes bounds incoming /services/plan and /services/publish payloads around a 256 KiB v2 project envelope.
const maxPublishServiceBodyBytes = MaxUnifiedAppPlanRequestBytes

type planServiceRequest struct {
	ConfigKey              string                 `json:"config_key,omitempty"`
	ServiceRef             string                 `json:"service_ref,omitempty"`
	Version                string                 `json:"version,omitempty"`
	OwnerTeamSlug          string                 `json:"owner_team,omitempty"`
	ParentServiceID        string                 `json:"parent_service_id,omitempty"`
	ParentServiceVersionID string                 `json:"parent_service_version_id,omitempty"`
	DisabledFeatures       []string               `json:"disabled_features,omitempty"`
	SourceHash             string                 `json:"source_hash,omitempty"`
	Project                *ProjectSourceEnvelope `json:"project,omitempty"`
}

type publishServiceRequest struct {
	ConfigKey              string                            `json:"config_key,omitempty"`
	ServiceRef             string                            `json:"service_ref,omitempty"`
	Version                string                            `json:"version,omitempty"`
	OwnerTeamSlug          string                            `json:"owner_team,omitempty"`
	ParentServiceID        string                            `json:"parent_service_id,omitempty"`
	ParentServiceVersionID string                            `json:"parent_service_version_id,omitempty"`
	DefaultHeaders         map[string]string                 `json:"default_headers,omitempty"`
	DynamicHeaders         map[string]string                 `json:"dynamic_headers,omitempty"`
	AuthPolicy             map[string]any                    `json:"auth_policy,omitempty"`
	RetryConfig            *retrypolicy.Config               `json:"retry_config,omitempty"`
	TimeoutMs              *int                              `json:"timeout_ms,omitempty"`
	CachePolicy            map[string]any                    `json:"cache_policy,omitempty"`
	OperationPolicies      map[string]map[string]any         `json:"operation_policies,omitempty"`
	HookBundle             *store.PublishedServiceHookBundle `json:"hook_bundle,omitempty"`
	DisabledFeatures       []string                          `json:"disabled_features,omitempty"`
	PlanID                 string                            `json:"plan_id,omitempty"`
	PlanDigest             string                            `json:"plan_digest,omitempty"`
	Digest                 string                            `json:"digest,omitempty"`
	SourceHash             string                            `json:"source_hash,omitempty"`
	Project                *ProjectSourceEnvelope            `json:"project,omitempty"`
}

// PlanServiceHandler handles POST /services/plan to compile, validate, and preview a v2 service(...) project envelope.
func PlanServiceHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.services.plan")
		defer span.End()

		actor, repo, ok := authorizeServiceExtensionMutation(w, ctx, span, s, "service_plan")
		// Stop immediately when authentication, catalogue.manage authorization, or extension storage fails.
		if !ok {
			return
		}
		req, err := decodePlanServiceRequest(w, r)
		// Reject malformed, oversized, or project-missing payloads before invoking compiler passes.
		if err != nil {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()})
			return
		}
		compiled, resolvedTeamSlug, err := compilePublishedServiceFromProject(ctx, s, actor, req)
		// Surface compiler diagnostics, ownership failures, or parent lookup errors cleanly.
		if err != nil {
			writeSDKConfigError(w, err)
			return
		}
		isNoop, err := checkExistingPublishedServiceConflict(ctx, repo, compiled)
		// Fail early at plan time if an immutable (service_ref, version) already exists with different content or owner.
		if err != nil {
			writeSDKConfigError(w, err)
			return
		}
		digest, err := computePublishedServicePlanDigest(compiled)
		// Fail closed if canonical receipt hashing fails unexpectedly.
		if err != nil {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to compute service plan digest"})
			return
		}
		hooks := []store.PublishedServiceHookDecl{}
		// Surface a non-null JSON array of compiled lifecycle hook summaries in the plan preview.
		if compiled.HookBundle != nil && len(compiled.HookBundle.Declarations) > 0 {
			hooks = compiled.HookBundle.Declarations
		}
		ownerType := "personal"
		// Report team ownership whenever the resolved principal binds to an active team UUID.
		if compiled.OwnerTeamID != nil {
			ownerType = "team"
		}
		resp := map[string]any{
			"plan_id":                   digest,
			"digest":                    digest,
			"plan_digest":               digest,
			"noop":                      isNoop,
			"owner_type":                ownerType,
			"service_ref":               compiled.ServiceRef,
			"version":                   compiled.Version,
			"source_hash":               compiled.SourceHash,
			"parent_service_id":         compiled.ParentServiceID.String(),
			"parent_service_version_id": compiled.ParentServiceVersionID.String(),
			"hooks":                     hooks,
		}
		// Include owner_team only when the extension binds to an active team slug.
		if resolvedTeamSlug != "" {
			resp["owner_team"] = resolvedTeamSlug
		}
		// Omit empty policy maps from the JSON preview so unset layers stay absent rather than "{}".
		if len(compiled.DefaultHeaders) > 0 {
			resp["default_headers"] = compiled.DefaultHeaders
		}
		// Surface templated dynamic headers when configured on the published service.
		if len(compiled.DynamicHeaders) > 0 {
			resp["dynamic_headers"] = compiled.DynamicHeaders
		}
		// Surface lowered auth policy requirements when configured on the published service.
		if len(compiled.AuthPolicy) > 0 {
			resp["auth_policy"] = compiled.AuthPolicy
		}
		// Surface compiled retry policy rules when configured on the published service.
		if compiled.RetryConfig != nil {
			resp["retry_config"] = compiled.RetryConfig
		}
		// Surface service-level timeout in milliseconds when configured.
		if compiled.TimeoutMs != nil {
			resp["timeout_ms"] = *compiled.TimeoutMs
		}
		// Surface service-level read cache defaults when configured.
		if len(compiled.CachePolicy) > 0 {
			resp["cache_policy"] = compiled.CachePolicy
		}
		// Surface per-operation .use(...) policy overrides when configured.
		if len(compiled.OperationPolicies) > 0 {
			resp["operation_policies"] = compiled.OperationPolicies
		}
		writeJSON(w, resp)
	}
}

// PublishServiceHandler handles POST /services/publish to persist immutable cross-repo service defaults
// from either a direct JSON specification or a v2 service(...) project source envelope.
func PublishServiceHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.services.publish")
		defer span.End()

		actor, repo, ok := authorizeServiceExtensionMutation(w, ctx, span, s, "service_publish")
		// Stop immediately when authentication, catalogue.manage authorization, or extension storage fails.
		if !ok {
			return
		}
		req, err := decodePublishServiceRequest(w, r)
		// Reject malformed or unknown-field payloads before resolving teams or mutating state.
		if err != nil {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()})
			return
		}

		var svc store.PublishedService
		// Branch between v2 service(...) project envelope compilation and direct JSON publishing.
		if req.Project != nil {
			// Reject ambiguous payloads mixing authored TypeScript source envelopes with raw inline policy fields.
			if hasDirectPublishPolicyFields(req) {
				writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "project envelope and inline policy fields are mutually exclusive"})
				return
			}
			expectedReceipt, receiptErr := extractOptionalServicePlanReceipt(req)
			// Reject conflicting receipt fields when callers pass multiple digest spellings simultaneously.
			if receiptErr != nil {
				writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: receiptErr.Error()})
				return
			}
			compiled, _, compileErr := compilePublishedServiceFromProject(ctx, s, actor, planServiceRequest{
				ConfigKey:              req.ConfigKey,
				ServiceRef:             req.ServiceRef,
				Version:                req.Version,
				OwnerTeamSlug:          req.OwnerTeamSlug,
				ParentServiceID:        req.ParentServiceID,
				ParentServiceVersionID: req.ParentServiceVersionID,
				DisabledFeatures:       req.DisabledFeatures,
				SourceHash:             req.SourceHash,
				Project:                req.Project,
			})
			// Surface compiler diagnostics, ownership failures, or parent resolution errors before persistence.
			if compileErr != nil {
				writeSDKConfigError(w, compileErr)
				return
			}
			// Verify the caller's reviewed /services/plan receipt digest when supplied so stale plans fail closed.
			if expectedReceipt != "" {
				actualDigest, digestErr := computePublishedServicePlanDigest(compiled)
				// Fail closed if canonical receipt hashing fails unexpectedly.
				if digestErr != nil {
					writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to compute service plan digest"})
					return
				}
				// Reject mutated project envelopes whose compiled digest drifted from the reviewed plan receipt.
				if actualDigest != expectedReceipt {
					writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusConflict, message: "service plan digest mismatch; re-run service plan"})
					return
				}
			}
			svc = compiled
		} else {
			owner, ownerErr := resolveConfigPlanOwner(ctx, s, nil, actor, req.OwnerTeamSlug)
			// Reject archived/unknown team slugs or missing subject identity before writing.
			if ownerErr != nil {
				writeSDKConfigError(w, ownerErr)
				return
			}
			built, buildErr := buildPublishedServiceFromRequest(req, owner)
			// Validate parent UUIDs, headers, retry policy, hooks, and timeout bounds before persistence.
			if buildErr != nil {
				writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: buildErr.Error()})
				return
			}
			svc = built
		}

		published, err := repo.PublishService(ctx, svc)
		// Translate immutable conflict and validation sentinels cleanly for CLI callers.
		if err != nil {
			writeSDKConfigError(w, publishedServiceHTTPError(err))
			return
		}
		writeJSON(w, published)
	}
}

// ListPublishedServicesHandler handles GET /services/published with optional ?service_ref= filtering.
// Published service extensions are intentionally workspace-wide shared defaults (matching ListWorkspaceServices),
// so any authenticated workspace actor may inspect catalogue metadata regardless of owning team.
func ListPublishedServicesHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.services.list_published")
		defer span.End()

		// Require an authenticated workspace actor even for catalogue metadata reads.
		if _, ok := requireConfigActor(w, ctx, span, "service_list_published"); !ok {
			return
		}
		repo, ok := s.(store.ServiceExtensionStore)
		// Fail explicitly when the backing store lacks published-service storage.
		if !ok {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "service extension storage is unavailable"})
			return
		}
		items, err := repo.ListPublishedServices(ctx, r.URL.Query().Get("service_ref"))
		// Surface storage outages rather than returning an empty published list.
		if err != nil {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to list published services"})
			return
		}
		writeJSON(w, map[string]any{"services": items})
	}
}

// authorizeServiceExtensionMutation verifies an authenticated workspace actor holds catalogue.manage
// and that the backing store supports ServiceExtensionStore.
func authorizeServiceExtensionMutation(
	w http.ResponseWriter,
	ctx context.Context,
	span trace.Span,
	s store.Store,
	stage string,
) (accesscontrol.Actor, store.ServiceExtensionStore, bool) {
	reqCtx, ok := requireConfigActor(w, ctx, span, stage)
	// Unauthenticated callers cannot plan or publish shared service extensions.
	if !ok {
		return accesscontrol.Actor{}, nil, false
	}
	// Mirror catalogue publish handlers: planning/publishing shared cross-repo service defaults
	// requires workspace-scoped catalogue.manage authority.
	if err := accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, accesscontrol.Requirement{
		Permission: accesscontrol.PermissionCatalogueManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: reqCtx.WorkspaceID},
	}); err != nil {
		writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusForbidden, message: "permission denied"})
		return accesscontrol.Actor{}, nil, false
	}
	repo, ok := s.(store.ServiceExtensionStore)
	// Fail explicitly when the backing store lacks published-service storage.
	if !ok {
		writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "service extension storage is unavailable"})
		return accesscontrol.Actor{}, nil, false
	}
	return reqCtx, repo, true
}

// decodePlanServiceRequest strictly decodes one bounded POST /services/plan payload and requires a v2 project envelope.
func decodePlanServiceRequest(w http.ResponseWriter, r *http.Request) (planServiceRequest, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPublishServiceBodyBytes))
	// Reject empty or oversized payloads before invoking JSON decoding.
	if err != nil || len(raw) == 0 {
		return planServiceRequest{}, errors.New("plan service payload must be a bounded JSON object")
	}
	var req planServiceRequest
	// Reuse strictjson so unknown fields and trailing tokens are rejected consistently.
	if err := strictjson.Decode(raw, &req, "plan service request"); err != nil {
		return planServiceRequest{}, err
	}
	// Planning a service extension requires a v2 project source envelope.
	if req.Project == nil {
		return planServiceRequest{}, errors.New("project envelope is required for service plan")
	}
	return req, nil
}

// decodePublishServiceRequest reads one bounded strict JSON publish payload.
func decodePublishServiceRequest(w http.ResponseWriter, r *http.Request) (publishServiceRequest, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPublishServiceBodyBytes))
	// Reject empty or oversized payloads before invoking JSON decoding.
	if err != nil || len(raw) == 0 {
		return publishServiceRequest{}, errors.New("publish service payload must be a bounded JSON object")
	}
	var req publishServiceRequest
	// Reuse strictjson so unknown fields and trailing tokens are rejected consistently.
	if err := strictjson.Decode(raw, &req, "publish service request"); err != nil {
		return publishServiceRequest{}, err
	}
	return req, nil
}

// hasDirectPublishPolicyFields reports whether req carries raw inline policy/hook fields incompatible with a project envelope.
func hasDirectPublishPolicyFields(req publishServiceRequest) bool {
	return len(req.DefaultHeaders) > 0 ||
		len(req.DynamicHeaders) > 0 ||
		len(req.AuthPolicy) > 0 ||
		req.RetryConfig != nil ||
		req.TimeoutMs != nil ||
		len(req.CachePolicy) > 0 ||
		len(req.OperationPolicies) > 0 ||
		req.HookBundle != nil
}

// extractOptionalServicePlanReceipt normalizes optional plan_id/plan_digest/digest fields and rejects conflicting values.
func extractOptionalServicePlanReceipt(req publishServiceRequest) (string, error) {
	var receipt string
	for _, cand := range []string{req.PlanDigest, req.Digest, req.PlanID} {
		trimmed := strings.TrimSpace(cand)
		// Skip unset receipt aliases when callers supply zero or one digest field.
		if trimmed == "" {
			continue
		}
		// Reject requests supplying two different receipt strings across plan_id/plan_digest/digest.
		if receipt != "" && receipt != trimmed {
			return "", errors.New("conflicting plan_id/plan_digest values in publish service request")
		}
		receipt = trimmed
	}
	return receipt, nil
}

// buildPublishedServiceFromRequest parses parent UUIDs and delegates header, retry,
// policy, hook, and timeout validation to store.ValidatePublishedService as the single source of truth.
func buildPublishedServiceFromRequest(req publishServiceRequest, owner configOwner) (store.PublishedService, error) {
	parentServiceID, err := uuid.Parse(strings.TrimSpace(req.ParentServiceID))
	// Reject malformed or nil parent service IDs so lineage always anchors to a real service.
	if err != nil || parentServiceID == uuid.Nil {
		return store.PublishedService{}, errors.New("parent_service_id must be a valid UUID")
	}
	parentVersionID, err := uuid.Parse(strings.TrimSpace(req.ParentServiceVersionID))
	// Reject malformed or nil parent version IDs so defaults stay pinned to an immutable snapshot.
	if err != nil || parentVersionID == uuid.Nil {
		return store.PublishedService{}, errors.New("parent_service_version_id must be a valid UUID")
	}
	svc := store.PublishedService{
		ServiceRef:             strings.TrimSpace(req.ServiceRef),
		Version:                strings.TrimSpace(req.Version),
		OwnerTeamID:            owner.teamID,
		OwnerSubjectID:         owner.subjectID,
		ParentServiceID:        parentServiceID,
		ParentServiceVersionID: parentVersionID,
		DefaultHeaders:         req.DefaultHeaders,
		DynamicHeaders:         req.DynamicHeaders,
		AuthPolicy:             req.AuthPolicy,
		RetryConfig:            req.RetryConfig,
		TimeoutMs:              req.TimeoutMs,
		CachePolicy:            req.CachePolicy,
		OperationPolicies:      req.OperationPolicies,
		HookBundle:             req.HookBundle,
		SourceHash:             strings.TrimSpace(req.SourceHash),
	}
	// Rely on store.ValidatePublishedService to normalize headers and enforce header/retry/timeout/hook rules once.
	if err := store.ValidatePublishedService(&svc); err != nil {
		return store.PublishedService{}, err
	}
	return svc, nil
}

// compilePublishedServiceFromProject validates and compiles a v2 service(...) project envelope
// through Pass 1 discovery, parent service resolution, Pass 2 analysis, and optional hook bundle verification.
func compilePublishedServiceFromProject(
	ctx context.Context,
	s store.Store,
	actor accesscontrol.Actor,
	req planServiceRequest,
) (store.PublishedService, string, error) {
	fileMap, err := validateProjectEnvelope(req.Project)
	// Reject malformed paths, invalid UTF-8, unreachable modules, or source_hash mismatches before spawning Node.
	if err != nil {
		return store.PublishedService{}, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Reject caller-supplied top-level source_hash hints that disagree with the envelope digest.
	if trimmedHash := strings.TrimSpace(req.SourceHash); trimmedHash != "" && trimmedHash != req.Project.SourceHash {
		return store.PublishedService{}, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "source_hash disagrees with recomputed project source digest"}
	}

	discovery, err := runProjectDiscoverPassRaw(ctx, fileMap, req.Project.EntryPath, req.DisabledFeatures)
	// Propagate Pass 1 AST syntax or discovery diagnostics directly.
	if err != nil {
		return store.PublishedService{}, "", err
	}
	// Service endpoints accept only `export default service(...)` roots, never app(...) declarations.
	if discovery.Kind != "service" || discovery.Identity == nil {
		return store.PublishedService{}, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "service project must export default service(name, { version }, setup)"}
	}
	// Cross-check multi-file import reachability using Pass 1 AST import edges.
	if err := validateDiscoveredImportGraph(req.Project.EntryPath, fileMap, discovery.Imports); err != nil {
		return store.PublishedService{}, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Reject disagreements between CLI/API hints and the authored service(...) name/team/version literals.
	if err := validateServiceDiscoverHints(req, discovery); err != nil {
		return store.PublishedService{}, "", err
	}

	teamSlug := strings.TrimSpace(req.OwnerTeamSlug)
	// Default owner team to the authored service({ team }) literal when caller omitted owner_team.
	if teamSlug == "" {
		teamSlug = strings.TrimSpace(discovery.Identity.Team)
	}
	owner, err := resolveConfigPlanOwner(ctx, s, nil, actor, teamSlug)
	// Reject archived/unknown owning teams or missing personal subject principals before resolving contracts.
	if err != nil {
		return store.PublishedService{}, "", err
	}

	parentSvc, parentID, parentVersionID, innerParentRef, err := resolvePublishedServiceParentContract(ctx, s, req, discovery)
	// Surface missing, inactive, or ambiguous parent service errors immediately.
	if err != nil {
		return store.PublishedService{}, "", err
	}

	// Run Pass 2 AST analysis to validate lifecycle hook calls, merge service policies, and normalize cache policies.
	analysis, manifest, err := runAnalyzePass(ctx, fileMap, req.Project.EntryPath, req.DisabledFeatures, []resolvedServiceContract{parentSvc}, nil)
	// Propagate Pass 2 operation-verification or policy-lowering diagnostics directly.
	if err != nil {
		return store.PublishedService{}, "", err
	}
	// Enforce plan-time cache eligibility (read methods, non-SSE, non-zero digest, valid clearedBy targets).
	if err := checkCachePolicyEligibility(manifest, []resolvedServiceContract{parentSvc}); err != nil {
		return store.PublishedService{}, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}

	opPolicies, err := compilePublishedOperationPolicies(discovery, parentSvc, manifest)
	// Surface invalid per-operation .use(...) targets or ineligible operation cache policies as 400 Bad Request.
	if err != nil {
		return store.PublishedService{}, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}

	hookBundle, err := compilePublishedServiceHookBundle(ctx, fileMap, req.Project, discovery, analysis, manifest, innerParentRef)
	// Abort if lifecycle hook TypeScript bundling or QuickJS sandbox verification fails.
	if err != nil {
		return store.PublishedService{}, "", err
	}

	svc := assembleCompiledPublishedService(discovery, owner, parentID, parentVersionID, req.Project.SourceHash, manifest, opPolicies, hookBundle)
	// Run canonical store validation as the final single source of truth over all persisted fields.
	if err := store.ValidatePublishedService(&svc); err != nil {
		return store.PublishedService{}, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	return svc, teamSlug, nil
}

// validateServiceDiscoverHints rejects disagreements between request hints and authored service(...) identity.
func validateServiceDiscoverHints(req planServiceRequest, discovery *compilerDiscoverResult) error {
	// Reject explicit owner_team hints that disagree with authored service({ team }).
	if reqTeam := strings.TrimSpace(req.OwnerTeamSlug); reqTeam != "" && discovery.Identity.Team != "" && reqTeam != discovery.Identity.Team {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("owner_team %q disagrees with authored team %q", reqTeam, discovery.Identity.Team)}
	}
	// Reject explicit service_ref hints that disagree with the authored service name.
	if reqRef := strings.TrimSpace(req.ServiceRef); reqRef != "" && reqRef != discovery.Identity.Name {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("service_ref %q disagrees with authored service name %q", reqRef, discovery.Identity.Name)}
	}
	// Reject explicit version hints that disagree with authored service({ version }).
	if reqVer := strings.TrimSpace(req.Version); reqVer != "" && reqVer != discovery.Identity.Version {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("version %q disagrees with authored version %q", reqVer, discovery.Identity.Version)}
	}
	// Require valid SemVer tags so cross-repo major compatibility matching remains deterministic.
	if !validAppVersion(discovery.Identity.Version) {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "service version must be valid SemVer"}
	}
	return nil
}

// resolvePublishedServiceParentContract resolves the single parent service contract extended by a service(...) project.
func resolvePublishedServiceParentContract(
	ctx context.Context,
	s store.Store,
	req planServiceRequest,
	discovery *compilerDiscoverResult,
) (resolvedServiceContract, uuid.UUID, uuid.UUID, string, error) {
	// A published service extension wraps one parent service contract; reject ambiguous multi-service declarations.
	if len(discovery.Services) > 1 {
		return resolvedServiceContract{}, uuid.Nil, uuid.Nil, "", workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: "service(...) extension may bind at most one parent service via useService(...)",
		}
	}

	var explicitSvcID, explicitVerID uuid.UUID
	// Parse optional explicit parent_service_id hint when supplied by callers.
	if trimmed := strings.TrimSpace(req.ParentServiceID); trimmed != "" {
		parsed, err := uuid.Parse(trimmed)
		// Reject malformed or nil parent service UUID hints early.
		if err != nil || parsed == uuid.Nil {
			return resolvedServiceContract{}, uuid.Nil, uuid.Nil, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "parent_service_id must be a valid UUID"}
		}
		explicitSvcID = parsed
	}
	// Parse optional explicit parent_service_version_id hint when supplied by callers.
	if trimmed := strings.TrimSpace(req.ParentServiceVersionID); trimmed != "" {
		parsed, err := uuid.Parse(trimmed)
		// Reject malformed or nil parent service version UUID hints early.
		if err != nil || parsed == uuid.Nil {
			return resolvedServiceContract{}, uuid.Nil, uuid.Nil, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "parent_service_version_id must be a valid UUID"}
		}
		explicitVerID = parsed
	}
	// Reject half-specified explicit parent UUID pairs.
	if (explicitSvcID == uuid.Nil) != (explicitVerID == uuid.Nil) {
		return resolvedServiceContract{}, uuid.Nil, uuid.Nil, "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "parent_service_id and parent_service_version_id must be provided together"}
	}

	// When explicit parent UUIDs are supplied without an inner useService(...) call, load that exact active snapshot.
	if len(discovery.Services) == 0 && explicitSvcID != uuid.Nil {
		contract, err := loadExplicitParentServiceContract(ctx, s, discovery.Identity.Name, explicitSvcID, explicitVerID, discovery.Policies)
		// Propagate inactive parent version or contract storage errors unchanged.
		if err != nil {
			return resolvedServiceContract{}, uuid.Nil, uuid.Nil, "", err
		}
		return contract, explicitSvcID, explicitVerID, contract.ServiceKey, nil
	}

	effectiveDiscovery := *discovery
	innerRef := ""
	// Default zero-useService extensions to resolving the authored service name against activated workspace services.
	if len(effectiveDiscovery.Services) == 0 {
		innerRef = discovery.Identity.Name
		effectiveDiscovery.Services = []compilerServiceRef{{Ref: innerRef}}
	} else {
		innerRef = effectiveDiscovery.Services[0].Ref
	}

	resolvedList, _, _, _, err := resolveProjectServices(ctx, s, &effectiveDiscovery)
	// Surface unresolved or inactive workspace/published parent services directly.
	if err != nil {
		return resolvedServiceContract{}, uuid.Nil, uuid.Nil, "", err
	}
	parentContract := resolvedList[0]
	svcID, _ := uuid.Parse(parentContract.ServiceID)
	verID, _ := uuid.Parse(parentContract.ServiceVersionID)
	// Reject explicit parent UUID hints that disagree with the useService(...) resolution.
	if explicitSvcID != uuid.Nil && (explicitSvcID != svcID || explicitVerID != verID) {
		return resolvedServiceContract{}, uuid.Nil, uuid.Nil, "", workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: "explicit parent_service_id/parent_service_version_id disagrees with authored useService(...) parent",
		}
	}
	return parentContract, svcID, verID, innerRef, nil
}

// loadExplicitParentServiceContract loads an explicitly pinned parent (service_id, service_version_id) snapshot
// when a service(...) project relies on top-level policies without an inner useService(...) call.
func loadExplicitParentServiceContract(
	ctx context.Context,
	s store.Store,
	serviceKey string,
	serviceID, serviceVersionID uuid.UUID,
	globalPolicies []compilerPolicyDecl,
) (resolvedServiceContract, error) {
	endpointRepo, ok := s.(store.ServiceContractEndpointSelectionBatchStore)
	// Refuse compilation when immutable contract storage is unavailable.
	if !ok {
		return resolvedServiceContract{}, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "service contract lookup is unavailable"}
	}
	// Confirm the explicit parent version is active in this workspace.
	if _, err := workspaceServiceVersionLabel(ctx, s, serviceID, serviceVersionID); err != nil {
		// Map inactive workspace parent versions to a caller-fixable 400 Bad Request.
		if errors.Is(err, errWorkspaceServiceVersionNotActive) {
			return resolvedServiceContract{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "parent service version is not active in this workspace"}
		}
		return resolvedServiceContract{}, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "failed to verify parent service version"}
	}
	metaRepo, _ := s.(store.ServiceContractMetadataBatchStore)
	ops, _, _, contractDigest, err := loadServiceSnapshotOperations(
		ctx, endpointRepo, metaRepo, "parent service", "svc_0", serviceID, serviceVersionID, nil,
	)
	// Propagate endpoint or metadata lookup failures directly.
	if err != nil {
		return resolvedServiceContract{}, err
	}
	resolvedPol, _, err := mergeServicePolicyLayers(serviceKey, nil, globalPolicies, compilerServiceRef{Ref: serviceKey})
	// Reject invalid top-level service(...) header, retry, or timeout policies as 400 Bad Request.
	if err != nil {
		return resolvedServiceContract{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	return resolvedServiceContract{
		LocalID:          "svc_0",
		ServiceKey:       serviceKey,
		ServiceID:        serviceID.String(),
		ServiceVersionID: serviceVersionID.String(),
		ContractDigest:   contractDigest,
		DefaultHeaders:   resolvedPol.DefaultHeaders,
		CompiledPolicy:   buildServiceCompiledPolicy(resolvedPol, nil),
		Operations:       ops,
	}, nil
}

// compilePublishedOperationPolicies lowers per-operation .use(...) declarations into canonical
// Manifest v2 operation policy maps keyed by exact provider operation name and validates cache targets.
func compilePublishedOperationPolicies(
	discovery *compilerDiscoverResult,
	parentSvc resolvedServiceContract,
	manifest *UnifiedAppManifestV2,
) (map[string]map[string]any, error) {
	// Return nil when no inner useService(...) handle declared per-operation .use(...) overrides.
	if len(discovery.Services) == 0 || len(discovery.Services[0].OperationPolicies) == 0 {
		return nil, nil
	}
	rawMap := discovery.Services[0].OperationPolicies
	lifecycleOpIDs := collectLifecycleOperationIDs(manifest)
	out := make(map[string]map[string]any, len(rawMap))

	keys := sortedMapKeys(rawMap)
	for _, rawOpKey := range keys {
		decls := rawMap[rawOpKey]
		// Skip empty declaration lists that carry no policy overrides.
		if len(decls) == 0 {
			continue
		}
		targetOp, ok := matchResolvedOperationByNameOrAlias(parentSvc.Operations, rawOpKey)
		// Reject typos in jira.<op>.use(...) so invalid operation names fail at service plan/publish time.
		if !ok {
			return nil, fmt.Errorf("unknown operation %q in per-operation .use(...) policy", rawOpKey)
		}
		compiled := cloneJSONMap(targetOp.Policy)
		// Initialize a fresh policy map when the parent operation carries no inherited base policy.
		if compiled == nil {
			compiled = make(map[string]any)
		}
		for _, decl := range decls {
			// Lower each per-operation policy category into its canonical Manifest v2 field shape.
			switch decl.Category {
			case "cache":
				// Lower cache policies only when Pass 1 parsed a positive TTL duration.
				if decl.TTLMs != nil {
					clearedBy, err := normalizePublishedClearedBy(decl.InvalidationDeps, parentSvc.Operations)
					// Reject unknown or blank clearedBy invalidation operation names at plan/publish time.
					if err != nil {
						return nil, err
					}
					scope := decl.Scope
					// Default omitted cache scope to "global" matching execution/src/analyze.ts.
					if scope == "" {
						scope = "global"
					}
					keyList := []string{}
					// Copy explicit cache key field selectors when declared.
					if len(decl.Key) > 0 {
						keyList = append(keyList, decl.Key...)
					}
					cacheObj := map[string]any{
						"ttlMs":     *decl.TTLMs,
						"scope":     scope,
						"key":       keyList,
						"clearedBy": clearedBy,
					}
					// Attach optional stale-while-revalidate window in milliseconds when configured.
					if decl.StaleMs != nil {
						cacheObj["staleMs"] = *decl.StaleMs
					}
					// Enforce TTL ceilings, valid cache scope vocabulary, and valid clearedBy targets.
					if err := validateCachePolicyConfig(cacheObj, fmt.Sprintf("operation %q", targetOp.Operation), parentSvc.Operations); err != nil {
						return nil, err
					}
					syntheticPin := ManifestV2OperationPin{
						ID:               targetOp.ID,
						ServiceLocalID:   parentSvc.LocalID,
						Service:          parentSvc.ServiceKey,
						Operation:        targetOp.Operation,
						StableKey:        targetOp.StableKey,
						ServiceID:        parentSvc.ServiceID,
						ServiceVersionID: parentSvc.ServiceVersionID,
						EndpointID:       targetOp.EndpointID,
						Protocol:         targetOp.Protocol,
						ProtocolMeta:     targetOp.ProtocolMeta,
						ContractDigest:   targetOp.ContractDigest,
					}
					// Reject caching on non-read, SSE, SOAP, lifecycle-bound, or zero-digest operations.
					if err := validateExplicitOperationCacheTarget(syntheticPin, parentSvc, lifecycleOpIDs); err != nil {
						return nil, err
					}
					compiled["cache"] = cacheObj
				}
			case "timeout":
				// Record per-operation timeout override in milliseconds when present.
				if decl.DurationMs != nil {
					compiled["timeoutMs"] = *decl.DurationMs
				}
			case "retry":
				// Record per-operation retry attempt ceiling when present.
				if decl.Attempts != nil {
					compiled["retry"] = map[string]any{"attempts": *decl.Attempts}
				}
			}
		}
		// Persist the operation's compiled policy map only when at least one category produced an entry.
		if len(compiled) > 0 {
			out[targetOp.Operation] = compiled
		}
	}
	// Return nil rather than an empty map when zero operations carry non-empty policies.
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// matchResolvedOperationByNameOrAlias resolves an authored operation name or camelCase handle property
// against a service's resolved endpoint list using the shared 3-tier matcher.
func matchResolvedOperationByNameOrAlias(ops []resolvedOperationContract, candidate string) (resolvedOperationContract, bool) {
	return matchByOperationNameOrAlias(ops, func(op resolvedOperationContract) string { return op.Operation }, candidate)
}

// normalizePublishedClearedBy maps camelCase operation handle names in clearedBy onto canonical provider operation names.
func normalizePublishedClearedBy(rawDeps []string, ops []resolvedOperationContract) ([]string, error) {
	out := make([]string, 0, len(rawDeps))
	for _, dep := range rawDeps {
		trimmed := strings.TrimSpace(dep)
		// Reject empty invalidation entries immediately.
		if trimmed == "" {
			return nil, errors.New("cache clearedBy entries must be non-empty strings")
		}
		matched, ok := matchResolvedOperationByNameOrAlias(ops, trimmed)
		// Reject unknown clearedBy references so typos fail loudly at plan/publish time.
		if !ok {
			return nil, fmt.Errorf("cache clearedBy references unknown operation %q", trimmed)
		}
		out = append(out, matched.Operation)
	}
	return out, nil
}

// compilePublishedServiceHookBundle builds and QuickJS-verifies the immutable HookBundle
// whenever a service(...) project declares useConnect or useWebhook lifecycle hooks.
func compilePublishedServiceHookBundle(
	ctx context.Context,
	fileMap map[string]string,
	env *ProjectSourceEnvelope,
	discovery *compilerDiscoverResult,
	analysis *compilerAnalyzeResult,
	manifest *UnifiedAppManifestV2,
	innerParentRef string,
) (*store.PublishedServiceHookBundle, error) {
	// Omit hook_bundle when the service(...) declaration defines zero lifecycle hooks.
	if manifest == nil || len(manifest.Lifecycle) == 0 {
		return nil, nil
	}
	// Pre-bundle and QuickJS-inspect the wrapped service hooks now so any TS type error or runtime declaration
	// issue fails early during /services/plan or /services/publish rather than in downstream consumer apps.
	wrappedFiles, err := wrapServiceFilesForHookBundle(fileMap, env.EntryPath, discovery.Identity.Span.Line, discovery.Identity.Span.Column)
	// Reject malformed service entry roots that cannot be wrapped into an inspectable bundle.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	bundle, err := runBundlePass(ctx, wrappedFiles, env.EntryPath, analysis, nil)
	// Surface TypeScript typecheck or esbuild bundling diagnostics at service plan/publish time.
	if err != nil {
		return nil, err
	}
	// Verify top-level hook registration inside the confined QuickJS WASM sandbox with zero host authority.
	if _, err := sandbox.InspectCapabilityBundle(ctx, []byte(bundle.Code)); err != nil {
		return nil, unifiedAppBundleInspectionError(err)
	}

	opsByID := indexOperationsByID(manifest.Operations)
	decls := make([]store.PublishedServiceHookDecl, 0, len(manifest.Lifecycle))
	for _, lc := range manifest.Lifecycle {
		opNames := make([]string, 0, len(lc.OperationIDs))
		for _, opID := range lc.OperationIDs {
			// Resolve each lifecycle operation ID back to its canonical provider operation name.
			if pin, ok := opsByID[opID]; ok {
				opNames = append(opNames, pin.Operation)
			}
		}
		sort.Strings(opNames)
		decls = append(decls, store.PublishedServiceHookDecl{
			Phase:      lc.Phase,
			Operations: opNames,
		})
	}
	srcFiles := make([]store.PublishedServiceSourceFile, 0, len(env.Files))
	for _, f := range env.Files {
		srcFiles = append(srcFiles, store.PublishedServiceSourceFile{
			Path:    f.Path,
			Content: f.Content,
		})
	}
	return &store.PublishedServiceHookBundle{
		EntryPath:        env.EntryPath,
		ParentServiceRef: innerParentRef,
		RootLine:         discovery.Identity.Span.Line,
		RootColumn:       discovery.Identity.Span.Column,
		Files:            srcFiles,
		Declarations:     decls,
	}, nil
}

// assembleCompiledPublishedService extracts merged headers, auth, retry, timeout, cache, operation policies,
// and lifecycle hooks from the analyzed Manifest v2 into a store.PublishedService record.
func assembleCompiledPublishedService(
	discovery *compilerDiscoverResult,
	owner configOwner,
	parentID, parentVersionID uuid.UUID,
	sourceHash string,
	manifest *UnifiedAppManifestV2,
	opPolicies map[string]map[string]any,
	hookBundle *store.PublishedServiceHookBundle,
) store.PublishedService {
	svc := store.PublishedService{
		ServiceRef:             strings.TrimSpace(discovery.Identity.Name),
		Version:                strings.TrimSpace(discovery.Identity.Version),
		OwnerTeamID:            owner.teamID,
		OwnerSubjectID:         owner.subjectID,
		ParentServiceID:        parentID,
		ParentServiceVersionID: parentVersionID,
		OperationPolicies:      opPolicies,
		HookBundle:             hookBundle,
		SourceHash:             strings.TrimSpace(sourceHash),
	}
	// Populate service-level headers, auth, retry, timeout, and cache from the analyzed service binding.
	if manifest != nil && len(manifest.Services) > 0 {
		binding := manifest.Services[0]
		svc.DefaultHeaders = binding.DefaultHeaders
		svc.DynamicHeaders = binding.DynamicHeaders
		svc.AuthPolicy = cloneJSONMap(binding.AuthPolicy)
		// Extract optional integer timeoutMs from the analyzed service compiledPolicy map.
		if rawTimeout, ok := binding.CompiledPolicy["timeoutMs"]; ok {
			if ms, okInt := extractCompiledInt(rawTimeout); okInt {
				svc.TimeoutMs = &ms
			}
		}
		// Decode optional lowered retryConfig into the canonical retrypolicy.Config struct.
		if rawRetry, ok := binding.CompiledPolicy["retryConfig"]; ok && rawRetry != nil {
			if encoded, err := json.Marshal(rawRetry); err == nil {
				var cfg retrypolicy.Config
				if json.Unmarshal(encoded, &cfg) == nil {
					svc.RetryConfig = &cfg
				}
			}
		}
		// Copy optional normalized service-level cache policy defaults.
		if rawCache, ok := binding.CompiledPolicy["cache"].(map[string]any); ok && len(rawCache) > 0 {
			svc.CachePolicy = cloneJSONMap(rawCache)
		}
	}
	return svc
}

// extractCompiledInt converts a JSON-decoded integer value (float64, int, or json.Number) into a Go int.
func extractCompiledInt(raw any) (int, bool) {
	// Dispatch by Go numeric representation produced during JSON or in-memory policy decoding.
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		// Guard against non-finite or fractional floating-point numbers.
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case json.Number:
		parsed, err := v.Int64()
		// Reject non-integer json.Number tokens.
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}

// checkExistingPublishedServiceConflict checks whether (service_ref, version) already exists in storage,
// returning (true, nil) on identical idempotent no-op or 409 Conflict when content/owner differs.
func checkExistingPublishedServiceConflict(
	ctx context.Context,
	repo store.ServiceExtensionStore,
	candidate store.PublishedService,
) (bool, error) {
	existing, err := repo.GetPublishedService(ctx, candidate.ServiceRef, candidate.Version)
	// Missing rows indicate a brand-new immutable (service_ref, version) release.
	if errors.Is(err, store.ErrPublishedServiceNotFound) {
		return false, nil
	}
	// Translate unexpected backing-store lookup errors cleanly.
	if err != nil {
		return false, publishedServiceHTTPError(err)
	}
	// Reject conflicting source hashes or changed owners with 409 Conflict at plan time.
	if !existing.MatchesIdempotent(candidate) {
		return false, publishedServiceHTTPError(store.ErrPublishedServiceConflict)
	}
	return true, nil
}

// computePublishedServicePlanDigest computes a deterministic canonical sha256 receipt over a compiled PublishedService.
func computePublishedServicePlanDigest(svc store.PublishedService) (string, error) {
	normalized := svc
	// Zero CreatedAt so stateless plan receipts never depend on wall-clock timestamps.
	normalized.CreatedAt = store.PublishedService{}.CreatedAt
	raw, err := json.Marshal(normalized)
	// Propagate unexpected struct serialization errors.
	if err != nil {
		return "", err
	}
	canon, err := canonicaljson.CanonicalizeSchema(raw)
	// Propagate canonicalization failures if a policy map exceeded canonical depth/size bounds.
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// publishedServiceHTTPError maps store sentinels to client-actionable HTTP errors while keeping DB internals opaque.
func publishedServiceHTTPError(err error) error {
	// Immutable (service_ref, version) overwrites signal clients to bump the SemVer tag rather than retrying blindly.
	if errors.Is(err, store.ErrPublishedServiceConflict) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: err.Error()}
	}
	// Schema and policy rejections are caller-fixable input errors, so preserve the specific field reason.
	if errors.Is(err, store.ErrInvalidPublishedService) {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Absent extensions mean the caller addressed an unpublished ref/version rather than a server outage.
	if errors.Is(err, store.ErrPublishedServiceNotFound) {
		return workspaceConfigHTTPError{status: http.StatusNotFound, message: err.Error()}
	}
	return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to publish service"}
}
