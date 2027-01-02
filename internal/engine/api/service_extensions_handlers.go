package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// maxPublishServiceBodyBytes bounds incoming /services/plan and /services/publish JSON bodies to 256 KiB.
const maxPublishServiceBodyBytes = 256 << 10

// publishServiceRequest is the strict JSON payload accepted by POST /services/plan and POST /services/publish.
// Read/get/list operations for published services live exclusively on Engine GraphQL (/engine/graphql).
type publishServiceRequest struct {
	ServiceRef             string                            `json:"service_ref"`
	Version                string                            `json:"version"`
	OwnerTeamSlug          string                            `json:"owner_team,omitempty"`
	ParentServiceID        string                            `json:"parent_service_id"`
	ParentServiceVersionID string                            `json:"parent_service_version_id"`
	DefaultHeaders         map[string]string                 `json:"default_headers,omitempty"`
	DynamicHeaders         map[string]string                 `json:"dynamic_headers,omitempty"`
	AuthPolicy             map[string]any                    `json:"auth_policy,omitempty"`
	RetryConfig            *retrypolicy.Config               `json:"retry_config,omitempty"`
	RetryAttempts          *int                              `json:"retry_attempts,omitempty"`
	TimeoutMs              *int                              `json:"timeout_ms,omitempty"`
	CachePolicy            map[string]any                    `json:"cache_policy,omitempty"`
	OperationPolicies      map[string]map[string]any         `json:"operation_policies,omitempty"`
	HookBundle             *store.PublishedServiceHookBundle `json:"hook_bundle,omitempty"`
	PlanID                 string                            `json:"plan_id,omitempty"`
	PlanDigest             string                            `json:"plan_digest,omitempty"`
	Digest                 string                            `json:"digest,omitempty"`
	SourceHash             string                            `json:"source_hash"`
}

// PlanServiceHandler handles POST /services/plan to validate a published service specification,
// check immutable version conflicts and parent workspace owner alignment, and return a canonical plan digest.
func PlanServiceHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.services.plan")
		defer span.End()

		actor, repo, ok := authorizeServiceExtensionMutation(w, ctx, span, s)
		// Stop immediately when authentication, catalogue.manage authorization, or extension storage fails.
		if !ok {
			return
		}
		req, err := decodePublishServiceRequest(w, r)
		// Reject malformed, oversized, or unknown-field JSON payloads fail-closed.
		if err != nil {
			span.SetStatus(codes.Error, "invalid_request")
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}, ctx)
			return
		}
		svc, owner, err := resolveAndBuildPublishedService(ctx, s, actor, req)
		// Surface ownership conflicts, archived teams, and policy/header validation errors cleanly.
		if err != nil {
			span.SetStatus(codes.Error, "validation_failed")
			writeSDKConfigError(w, err, ctx)
			return
		}
		isNoop, err := checkExistingPublishedServiceConflict(ctx, repo, svc)
		// Fail early at plan time when an immutable (service_ref, version) already exists with drifted content or owner.
		if err != nil {
			span.SetStatus(codes.Error, "conflict")
			writeSDKConfigError(w, err, ctx)
			return
		}
		digest, err := computePublishedServicePlanDigest(svc)
		// Fail closed if canonical receipt hashing fails unexpectedly.
		if err != nil {
			span.SetStatus(codes.Error, "digest_failed")
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to compute service plan digest"}, ctx)
			return
		}
		span.SetAttributes(
			attribute.String("service.ref", svc.ServiceRef),
			attribute.String("service.version", svc.Version),
			attribute.Bool("plan.noop", isNoop),
		)
		writeJSON(w, buildServicePlanResponse(svc, owner, digest, isNoop))
	}
}

// PublishServiceHandler handles POST /services/publish to persist an immutable (service_ref, version)
// service policy record into fused_published_services with optional reviewed plan-digest verification.
func PublishServiceHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.services.publish")
		defer span.End()

		actor, repo, ok := authorizeServiceExtensionMutation(w, ctx, span, s)
		// Stop immediately when authentication, catalogue.manage authorization, or extension storage fails.
		if !ok {
			return
		}
		req, err := decodePublishServiceRequest(w, r)
		// Reject malformed, oversized, or unknown-field payloads before resolving teams or mutating state.
		if err != nil {
			span.SetStatus(codes.Error, "invalid_request")
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}, ctx)
			return
		}
		expectedReceipt, receiptErr := extractOptionalServicePlanReceipt(req)
		// Reject conflicting receipt strings when callers pass multiple digest spellings simultaneously.
		if receiptErr != nil {
			span.SetStatus(codes.Error, "invalid_receipt")
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: receiptErr.Error()}, ctx)
			return
		}
		svc, _, err := resolveAndBuildPublishedService(ctx, s, actor, req)
		// Surface ownership conflicts, archived teams, and policy/header validation errors before persistence.
		if err != nil {
			span.SetStatus(codes.Error, "validation_failed")
			writeSDKConfigError(w, err, ctx)
			return
		}
		// Verify the caller's reviewed /services/plan receipt digest when supplied so stale plans fail closed.
		if expectedReceipt != "" {
			actualDigest, digestErr := computePublishedServicePlanDigest(svc)
			// Fail closed if canonical receipt hashing fails unexpectedly.
			if digestErr != nil {
				span.SetStatus(codes.Error, "digest_failed")
				writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to compute service plan digest"}, ctx)
				return
			}
			// Reject payloads whose canonical digest drifted from the reviewed plan receipt.
			if actualDigest != expectedReceipt {
				span.SetStatus(codes.Error, "plan_digest_mismatch")
				writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusConflict, message: "service plan digest mismatch; re-run service plan"}, ctx)
				return
			}
		}

		published, err := repo.PublishService(ctx, svc)
		// Translate immutable conflicts, owner mismatches, archived teams, and validation sentinels cleanly.
		if err != nil {
			span.SetStatus(codes.Error, "publish_failed")
			writeSDKConfigError(w, publishedServiceHTTPError(err), ctx)
			return
		}
		span.SetAttributes(
			attribute.String("service.ref", published.ServiceRef),
			attribute.String("service.version", published.Version),
		)
		writeJSON(w, published)
	}
}

// authorizeServiceExtensionMutation verifies an authenticated workspace control actor holds
// catalogue.manage and that the backing store supports ServiceExtensionStore.
func authorizeServiceExtensionMutation(
	w http.ResponseWriter,
	ctx context.Context,
	span trace.Span,
	s store.Store,
) (accesscontrol.Actor, store.ServiceExtensionStore, bool) {
	actor, err := requireWorkspaceControlActor(ctx, s)
	// Unauthenticated or mismatched workspace actors cannot plan or publish service extensions.
	if err != nil {
		span.SetStatus(codes.Error, "unauthorized")
		writeSDKConfigError(w, err, ctx)
		return accesscontrol.Actor{}, nil, false
	}
	// Publishing shared service policies requires workspace-scoped catalogue.manage authority.
	if err := accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, accesscontrol.Requirement{
		Permission: accesscontrol.PermissionCatalogueManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
	}); err != nil {
		span.SetStatus(codes.Error, "forbidden")
		writeSDKConfigError(w, err, ctx)
		return accesscontrol.Actor{}, nil, false
	}
	repo, ok := s.(store.ServiceExtensionStore)
	// Fail explicitly when the backing store lacks published-service storage.
	if !ok {
		span.SetStatus(codes.Error, "store_unavailable")
		writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "service extension storage is unavailable"}, ctx)
		return accesscontrol.Actor{}, nil, false
	}
	return actor, repo, true
}

// decodePublishServiceRequest reads one bounded strict JSON payload for POST /services/plan or /services/publish.
func decodePublishServiceRequest(w http.ResponseWriter, r *http.Request) (publishServiceRequest, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPublishServiceBodyBytes))
	// Reject empty or oversized payloads before invoking strict JSON decoding.
	if err != nil || len(raw) == 0 {
		return publishServiceRequest{}, errors.New("publish service payload must be a bounded JSON object")
	}
	var req publishServiceRequest
	// Reuse strictjson so unknown fields and trailing tokens fail closed.
	if err := strictjson.Decode(raw, &req, "publish service request"); err != nil {
		return publishServiceRequest{}, err
	}
	return req, nil
}

// extractOptionalServicePlanReceipt normalizes optional plan_id/plan_digest/digest aliases and rejects conflicts.
func extractOptionalServicePlanReceipt(req publishServiceRequest) (string, error) {
	var receipt string
	for _, cand := range []string{req.PlanDigest, req.Digest, req.PlanID} {
		trimmed := strings.TrimSpace(cand)
		// Skip unset receipt aliases when callers supply zero or one digest spelling.
		if trimmed == "" {
			continue
		}
		// Reject requests supplying two different digest strings across aliases.
		if receipt != "" && receipt != trimmed {
			return "", errors.New("conflicting plan_id/plan_digest values in publish service request")
		}
		receipt = trimmed
	}
	return receipt, nil
}

// resolveAndBuildPublishedService validates parent UUIDs, aligns team ownership with any locked
// parent fused_workspace_services.owner_team_id, compiles layered retry/header/timeout policy,
// and validates the complete store.PublishedService record.
func resolveAndBuildPublishedService(
	ctx context.Context,
	s store.Store,
	actor accesscontrol.Actor,
	req publishServiceRequest,
) (store.PublishedService, configOwner, error) {
	parentServiceID, err := uuid.Parse(strings.TrimSpace(req.ParentServiceID))
	// Reject malformed or nil parent service IDs so lineage always anchors to a concrete service.
	if err != nil || parentServiceID == uuid.Nil {
		return store.PublishedService{}, configOwner{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "parent_service_id must be a valid UUID"}
	}
	parentVersionID, err := uuid.Parse(strings.TrimSpace(req.ParentServiceVersionID))
	// Reject malformed or nil parent version IDs so policies stay pinned to an immutable snapshot.
	if err != nil || parentVersionID == uuid.Nil {
		return store.PublishedService{}, configOwner{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "parent_service_version_id must be a valid UUID"}
	}

	owner, err := resolvePublishedServiceOwner(ctx, s, actor, parentServiceID, req.OwnerTeamSlug)
	// Reject archived/unknown teams, missing principals, or parent workspace owner mismatches.
	if err != nil {
		return store.PublishedService{}, configOwner{}, err
	}

	// Validate headers, timeout, and mutually exclusive retry_config/retry_attempts through shared policy compilation.
	compiledPolicy, err := CompileOperationPolicy("GET", "read", PolicyLayerInput{
		DefaultHeaders: req.DefaultHeaders,
		Retry:          req.RetryAttempts,
		RetryConfig:    req.RetryConfig,
		TimeoutMs:      req.TimeoutMs,
		Source:         "published_service",
	})
	// Surface header/retry/timeout policy rejections as caller-actionable 400 Bad Request errors.
	if err != nil {
		return store.PublishedService{}, configOwner{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}

	svc := store.PublishedService{
		ServiceRef:             strings.TrimSpace(req.ServiceRef),
		Version:                strings.TrimSpace(req.Version),
		OwnerTeamID:            owner.teamID,
		OwnerSubjectID:         owner.subjectID,
		ParentServiceID:        parentServiceID,
		ParentServiceVersionID: parentVersionID,
		DefaultHeaders:         compiledPolicy.DefaultHeaders,
		DynamicHeaders:         req.DynamicHeaders,
		AuthPolicy:             req.AuthPolicy,
		RetryConfig:            compiledPolicy.RetryConfig,
		TimeoutMs:              compiledPolicy.TimeoutMs,
		CachePolicy:            req.CachePolicy,
		OperationPolicies:      req.OperationPolicies,
		HookBundle:             req.HookBundle,
		SourceHash:             strings.TrimSpace(req.SourceHash),
	}
	// Rely on store.ValidatePublishedService as the final single source of truth over all persisted fields.
	if err := store.ValidatePublishedService(&svc); err != nil {
		return store.PublishedService{}, configOwner{}, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	return svc, owner, nil
}

// resolvePublishedServiceOwner resolves the owning principal while composing strictly with
// fused_workspace_services.owner_team_id whenever the parent workspace service is team-locked.
func resolvePublishedServiceOwner(
	ctx context.Context,
	s store.Store,
	actor accesscontrol.Actor,
	parentServiceID uuid.UUID,
	requestedTeamSlug string,
) (configOwner, error) {
	trimmedSlug := strings.TrimSpace(requestedTeamSlug)
	if ownerStore := workspaceServiceOwnerRepo(s); ownerStore != nil {
		owners, err := ownerStore.GetWorkspaceServiceOwners(ctx, []uuid.UUID{parentServiceID})
		// Fail closed if workspace service ownership cannot be verified.
		if err != nil {
			return configOwner{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to verify parent workspace service ownership"}
		}
		if parentOwner, exists := owners[parentServiceID]; exists && parentOwner.OwnerTeamID != nil {
			// When caller omits owner_team on a team-locked parent service, inherit that owning team automatically.
			if trimmedSlug == "" {
				// Re-verify active status via slug lookup when available so archived owning teams still fail closed.
				if strings.TrimSpace(parentOwner.OwnerTeamSlug) != "" {
					return resolveConfigPlanOwner(ctx, s, nil, actor, parentOwner.OwnerTeamSlug)
				}
				return configOwner{teamID: uuidPointer(*parentOwner.OwnerTeamID)}, nil
			}
			// When caller supplies owner_team, enforce exact alignment with the parent service's team lock.
			owner, ownerErr := resolveConfigPlanOwner(ctx, s, nil, actor, trimmedSlug)
			if ownerErr != nil {
				return configOwner{}, ownerErr
			}
			if owner.teamID == nil || *owner.teamID != *parentOwner.OwnerTeamID {
				return configOwner{}, workspaceConfigHTTPError{
					status:  http.StatusConflict,
					message: store.ErrPublishedServiceOwnerMismatch.Error(),
				}
			}
			return owner, nil
		}
	}
	return resolveConfigPlanOwner(ctx, s, nil, actor, trimmedSlug)
}

// buildServicePlanResponse formats the secret-free POST /services/plan JSON preview payload.
func buildServicePlanResponse(svc store.PublishedService, owner configOwner, digest string, isNoop bool) map[string]any {
	ownerType := "personal"
	// Report team ownership whenever the resolved principal binds to an active team UUID.
	if svc.OwnerTeamID != nil {
		ownerType = "team"
	}
	resp := map[string]any{
		"plan_id":                   digest,
		"digest":                    digest,
		"plan_digest":               digest,
		"noop":                      isNoop,
		"owner_type":                ownerType,
		"service_ref":               svc.ServiceRef,
		"version":                   svc.Version,
		"source_hash":               svc.SourceHash,
		"parent_service_id":         svc.ParentServiceID.String(),
		"parent_service_version_id": svc.ParentServiceVersionID.String(),
	}
	// Include owner_team slug only when resolved to a team principal.
	if owner.teamSlug != "" {
		resp["owner_team"] = owner.teamSlug
	}
	// Emit optional policy blocks only when configured so previews stay compact and canonical.
	if len(svc.DefaultHeaders) > 0 {
		resp["default_headers"] = svc.DefaultHeaders
	}
	if len(svc.DynamicHeaders) > 0 {
		resp["dynamic_headers"] = svc.DynamicHeaders
	}
	if len(svc.AuthPolicy) > 0 {
		resp["auth_policy"] = svc.AuthPolicy
	}
	if svc.RetryConfig != nil {
		resp["retry_config"] = svc.RetryConfig
	}
	if svc.TimeoutMs != nil {
		resp["timeout_ms"] = *svc.TimeoutMs
	}
	if len(svc.CachePolicy) > 0 {
		resp["cache_policy"] = svc.CachePolicy
	}
	if len(svc.OperationPolicies) > 0 {
		resp["operation_policies"] = svc.OperationPolicies
	}
	return resp
}

// checkExistingPublishedServiceConflict checks whether (service_ref, version) already exists,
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

// computePublishedServicePlanDigest computes a deterministic canonical sha256 receipt over a PublishedService.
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
	// Immutable overwrites and parent workspace owner mismatches return 409 Conflict.
	if errors.Is(err, store.ErrPublishedServiceConflict) || errors.Is(err, store.ErrPublishedServiceOwnerMismatch) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: err.Error()}
	}
	// Schema, policy, and archived/unknown team rejections are caller-fixable 400 Bad Request errors.
	if errors.Is(err, store.ErrInvalidPublishedService) || errors.Is(err, store.ErrTeamNotFound) || errors.Is(err, store.ErrTeamArchived) {
		return workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Absent extensions mean the caller addressed an unpublished ref/version rather than a server outage.
	if errors.Is(err, store.ErrPublishedServiceNotFound) {
		return workspaceConfigHTTPError{status: http.StatusNotFound, message: err.Error()}
	}
	return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to publish service"}
}
