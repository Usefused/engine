package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	grantConfigAPIVersion = "fused/v1"
	grantConfigKind       = "grant"
	grantConfigKeyPrefix  = "grant:"

	grantPlanActionCreate        = "create"
	grantPlanActionTighten       = "tighten"
	grantPlanActionUpdate        = "update"
	grantPlanActionStageWidening = "stage_widening"
	grantPlanActionNoop          = "noop"
)

// GrantConfigPlanRequest is the strict HTTP payload accepted by POST /grant-config/plan.
type GrantConfigPlanRequest struct {
	ConfigKey string          `json:"config_key,omitempty"`
	Config    json.RawMessage `json:"config"`
}

// GrantConfigDocument is the declarative v1 Execution Grant document planned and applied through /grant-config/{plan,apply}.
type GrantConfigDocument struct {
	APIVersion         string                          `json:"apiVersion"`
	Kind               string                          `json:"kind"`
	Name               string                          `json:"name"`
	OwnerTeam          string                          `json:"owner_team,omitempty"`
	DefaultBucketID    *uuid.UUID                      `json:"default_bucket_id,omitempty"`
	DefaultBucket      string                          `json:"default_bucket,omitempty"`
	ServiceBuckets     map[string]string               `json:"service_buckets,omitempty"`
	WebhookBuckets     map[string]string               `json:"webhook_buckets,omitempty"`
	Allow              []string                        `json:"allow,omitempty"`
	Events             []string                        `json:"events,omitempty"`
	Transports         []string                        `json:"transports,omitempty"`
	VersionPins        map[string]string               `json:"version_pins,omitempty"`
	BindingMode        store.ExecutionTokenBindingMode `json:"binding_mode,omitempty"`
	ActorMode          store.ExecutionGrantActorMode   `json:"actor_mode,omitempty"`
	DefaultTTLSec      *int                            `json:"default_ttl_sec,omitempty"`
	MaxTTLSec          *int                            `json:"max_ttl_sec,omitempty"`
	CapTTLToSubjectExp *bool                           `json:"cap_ttl_to_subject_exp,omitempty"`
	AllowStaticTokens  *bool                           `json:"allow_static_tokens,omitempty"`
	AllowDeveloperMint *bool                           `json:"allow_developer_mint,omitempty"`
	CanDelegate        *bool                           `json:"can_delegate,omitempty"`
	MaxChildTTLSec     *int                            `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM       *int                            `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit   *int                            `json:"concurrency_limit,omitempty"`
	Bindings           []ExecutionTokenBindingInput    `json:"bindings,omitempty"`
	OIDCBindings       []GrantOIDCBindingCreateRequest `json:"oidc_bindings,omitempty"`
}

// GrantConfigPlanResponse is the JSON contract returned by POST /grant-config/plan.
type GrantConfigPlanResponse struct {
	PlanID                string   `json:"plan_id"`
	PlanRevision          int      `json:"plan_revision"`
	ConfigKey             string   `json:"config_key"`
	SourceHash            string   `json:"source_hash"`
	Action                string   `json:"action"`
	RequiresApprovalTeams []string `json:"requires_approval_teams"`
	Changes               []string `json:"changes"`
	Warnings              []string `json:"warnings"`
}

// GrantConfigApplyRequest is the strict HTTP payload accepted by POST /grant-config/apply.
type GrantConfigApplyRequest struct {
	PlanID       string `json:"plan_id"`
	PlanRevision int    `json:"plan_revision"`
	SourceHash   string `json:"source_hash"`
}

// grantConfigResolvedPayload is the immutable reviewed plan snapshot stored inside fused_config_plans.resolved_payload.
type grantConfigResolvedPayload struct {
	UserConfigKey         string                  `json:"user_config_key"`
	GrantName             string                  `json:"grant_name"`
	ExistingGrantID       *uuid.UUID              `json:"existing_grant_id,omitempty"`
	BaseGrantRev          int64                   `json:"base_grant_rev,omitempty"`
	Action                string                  `json:"action"`
	OwnerTeamID           *uuid.UUID              `json:"owner_team_id,omitempty"`
	Spec                  store.ProposedGrantSpec `json:"spec"`
	ScopeDigest           string                  `json:"scope_digest"`
	RequiresApprovalTeams []string                `json:"requires_approval_teams"`
	Changes               []string                `json:"changes"`
	Warnings              []string                `json:"warnings"`
}

// MountGrantConfigRoutes attaches declarative Execution Grant plan/apply endpoints to the control router.
func MountGrantConfigRoutes(r chi.Router, configStore store.ConfigRepository, deps ExecutionGrantControlDeps) {
	r.Route("/grant-config", func(r chi.Router) {
		r.Post("/plan", GrantConfigPlanHandler(configStore, deps))
		r.Post("/apply", GrantConfigApplyHandler(configStore, deps))
	})
}

// GrantConfigPlanHandler validates a declarative Execution Grant config, resolves buckets, services, Capability Apps,
// and OIDC trust bindings, computes the diff action (create/tighten/stage_widening/noop), and persists a ConfigPlan.
func GrantConfigPlanHandler(configStore store.ConfigRepository, deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.grant_config.plan")
		defer span.End()

		actor, ok := accesscontrol.ActorFromContext(ctx)
		// Planning an Execution Grant requires an authenticated control-plane actor.
		if !ok {
			writeControlAPIError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to plan an Execution Grant.", "Log in or provide a valid Fused credential.")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		// Fail closed when config plan or Execution Grant storage is unavailable.
		if configStore == nil || grantStore == nil {
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant configuration planning is unavailable.", "Retry after Engine storage recovers.")
			return
		}

		var envelope GrantConfigPlanRequest
		// Strictly decode one bounded JSON plan envelope without unknown fields.
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxExecutionGrantBodyBytes), &envelope); err != nil {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_grant_config", "The grant config plan request body is invalid.", "Provide a JSON object containing a valid config document.")
			return
		}
		if len(bytes.TrimSpace(envelope.Config)) == 0 {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_grant_config", "The config field is required.", "Provide a fused/v1 kind: grant config object.")
			return
		}
		var doc GrantConfigDocument
		// Strictly decode the Grant document itself with DisallowUnknownFields so typos never silently drop constraints.
		if err := decodeOneStrictJSON(bytes.NewReader(envelope.Config), &doc); err != nil {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_grant_config", "The grant config document contains invalid JSON or unknown fields.", "Check apiVersion, kind, name, scope, buckets, and oidc_bindings fields.")
			return
		}
		// Enforce canonical v1 document identity invariants fail-closed.
		if strings.TrimSpace(doc.APIVersion) != grantConfigAPIVersion {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_grant_config", "Grant config apiVersion must be \"fused/v1\".", "Set apiVersion to \"fused/v1\".")
			return
		}
		if strings.TrimSpace(doc.Kind) != grantConfigKind {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_grant_config", "Grant config kind must be \"grant\".", "Set kind to \"grant\".")
			return
		}
		grantName := strings.TrimSpace(doc.Name)
		if grantName == "" {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_grant_config", "Grant config name is required.", "Provide a unique non-empty Execution Grant name.")
			return
		}

		// Defense-in-depth RBAC: require workspace token.manage permission before resolving Grant targets.
		if !actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionTokenManage) {
			accesscontrol.WriteAuthorizationError(w, &accesscontrol.PermissionDeniedError{
				Missing: []accesscontrol.Requirement{{
					Permission: accesscontrol.PermissionTokenManage,
					Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
				}},
			})
			return
		}

		ownerTeamID, err := resolveOptionalTeamID(ctx, deps.Store, doc.OwnerTeam)
		if err != nil {
			writeGrantConfigPlanError(w, ctx, span, err)
			return
		}

		spec, err := buildGrantSpecFromConfigDoc(ctx, deps.Store, doc, ownerTeamID)
		if err != nil {
			writeGrantConfigPlanError(w, ctx, span, err)
			return
		}

		// Resolve and validate every declared OIDC trust binding via anti-confused-deputy rules.
		oidcBindings, status, errCode, errMsg, remediation := resolveDeclarativeOIDCBindings(ctx, deps.Store, actor, doc.OIDCBindings)
		if status != http.StatusOK {
			span.SetStatus(codes.Error, errCode)
			writeControlAPIError(w, ctx, status, errCode, errMsg, remediation)
			return
		}
		spec.ReplaceOIDCBindings = true
		spec.OIDCBindings = oidcBindings

		// Load existing Grant by name if present to compare state and verify RBAC on existing buckets.
		existing, err := grantStore.GetExecutionGrant(ctx, grantName)
		if err != nil && !errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_config_plan_failed", "The Engine could not inspect existing Execution Grant state.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			existing = nil
		}
		// Revoked Grants are terminal and cannot be modified via declarative apply.
		if existing != nil && (existing.ApprovalStatus == store.ExecutionGrantRevoked || existing.RevokedAt != nil) {
			writeControlAPIError(w, ctx, http.StatusConflict, "execution_grant_revoked", "Revoked Execution Grants cannot be updated via grant-config.", "Create a new Execution Grant with a new name.")
			return
		}

		// Defense-in-depth RBAC: authorize every bucket in the planned config AND every bucket on the existing Grant.
		if authzErr := authorizeExecutionGrantBuckets(ctx, actor, spec.DefaultBucketID, spec.ServiceBuckets, spec.WebhookBuckets); authzErr != nil {
			accesscontrol.WriteAuthorizationError(w, authzErr)
			return
		}
		if existing != nil {
			if authzErr := authorizeExecutionGrantBuckets(ctx, actor, existing.DefaultBucketID, existing.ServiceBuckets, existing.WebhookBuckets); authzErr != nil {
				accesscontrol.WriteAuthorizationError(w, authzErr)
				return
			}
		}

		now := time.Now().UTC()
		projectedOIDC := projectCreateOIDCBindingsForDigest(oidcBindings)
		// Resolve direct and transitive services + Capability Apps, pinning resolved Capability App versions before hashing.
		approvalEval, err := evaluateGrantServiceApprovals(ctx, deps.Store, actor, &spec, projectedOIDC, now)
		if err != nil {
			writeGrantConfigPlanError(w, ctx, span, err)
			return
		}
		scopeDigest := ComputeExecutionGrantScopeDigest(spec, projectedOIDC)

		action, changes, warnings, reqTeams := classifyDeclarativeGrantPlan(existing, spec, ownerTeamID, projectedOIDC, scopeDigest, approvalEval, now)

		userConfigKey := strings.TrimSpace(envelope.ConfigKey)
		// Default user-facing config_key to the canonical Grant name when omitted.
		if userConfigKey == "" {
			userConfigKey = grantName
		}
		storedConfigKey := grantConfigKeyPrefix + userConfigKey
		existingState, err := configStore.GetConfigState(ctx, storedConfigKey)
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_config_plan_failed", "The Engine could not read grant configuration state.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		baseGeneration := 0
		if existingState != nil {
			baseGeneration = existingState.Generation
		}

		sourceHash, desiredJSON, err := canonicalGrantConfigHashAndJSON(doc)
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_config_plan_failed", "The Engine could not canonicalize the grant configuration.", "Retry and inspect Engine logs if the issue persists.")
			return
		}

		resolvedPayload := grantConfigResolvedPayload{
			UserConfigKey:         userConfigKey,
			GrantName:             grantName,
			Action:                action,
			OwnerTeamID:           ownerTeamID,
			Spec:                  spec,
			ScopeDigest:           scopeDigest,
			RequiresApprovalTeams: nonNilSlice(reqTeams),
			Changes:               nonNilSlice(changes),
			Warnings:              nonNilSlice(warnings),
		}
		if existing != nil {
			idCopy := existing.ID
			resolvedPayload.ExistingGrantID = &idCopy
			resolvedPayload.BaseGrantRev = existing.GrantRev
		}
		resolvedRaw, err := json.Marshal(resolvedPayload)
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_config_plan_failed", "The Engine could not serialize the grant plan snapshot.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		actionsRaw, _ := json.Marshal([]map[string]any{{"action": action, "grant_name": grantName, "changes": nonNilSlice(changes)}})
		warningsRaw, _ := json.Marshal(nonNilSlice(warnings))
		requiredPermsRaw, err := marshalGrantPlanRequiredPermissions(actor.WorkspaceID, existing, spec)
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_config_plan_failed", "The Engine could not compute plan permissions.", "Retry and inspect Engine logs if the issue persists.")
			return
		}

		plan, err := configStore.CreateConfigPlan(ctx, store.CreateConfigPlanParams{
			ConfigKey:           storedConfigKey,
			ConfigType:          store.ConfigTypeGrant,
			SourceHash:          sourceHash,
			BaseGeneration:      baseGeneration,
			Actions:             actionsRaw,
			DesiredState:        desiredJSON,
			ResolvedPayload:     resolvedRaw,
			Blockers:            json.RawMessage(`[]`),
			Warnings:            warningsRaw,
			RequiredPermissions: requiredPermsRaw,
			CreatedBy:           actor.AccountID,
			SupersedeExisting:   true,
		})
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_config_plan_failed", "The Engine could not persist the grant configuration plan.", "Retry and inspect Engine logs if the issue persists.")
			return
		}

		span.SetAttributes(
			attribute.String("outcome", "planned"),
			attribute.String("grant.plan_action", action),
			attribute.String("plan.id", plan.ID.String()),
		)
		writeJSONStatus(w, http.StatusOK, GrantConfigPlanResponse{
			PlanID:                plan.ID.String(),
			PlanRevision:          plan.Revision,
			ConfigKey:             userConfigKey,
			SourceHash:            plan.SourceHash,
			Action:                action,
			RequiresApprovalTeams: nonNilSlice(reqTeams),
			Changes:               nonNilSlice(changes),
			Warnings:              nonNilSlice(warnings),
		})
	}
}

// GrantConfigApplyHandler atomically applies a reviewed Grant ConfigPlan (create, tighten, stage_widening, or noop),
// reconciling OIDC trust bindings, bumping grant_rev, and synchronously invalidating caches/sessions when appropriate.
func GrantConfigApplyHandler(configStore store.ConfigRepository, deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.grant_config.apply")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to apply an Execution Grant plan.", "Log in or provide a valid Fused credential.", "grant_config_apply", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if configStore == nil || grantStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant configuration apply is unavailable.", "Retry after Engine storage recovers.", "grant_config_apply", "", "not_committed", "")
			return
		}

		var req GrantConfigApplyRequest
		// Strictly decode plan_id, plan_revision, and source_hash without unknown fields.
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxExecutionGrantBodyBytes), &req); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_grant_apply_request", "The grant config apply request body is invalid.", "Provide plan_id, plan_revision, and source_hash returned by POST /grant-config/plan.", "grant_config_apply", "", "not_committed", "")
			return
		}
		planID, err := uuid.Parse(strings.TrimSpace(req.PlanID))
		if err != nil || planID == uuid.Nil || req.PlanRevision <= 0 || strings.TrimSpace(req.SourceHash) == "" {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_grant_apply_request", "plan_id, positive plan_revision, and source_hash are required.", "Use the exact values returned by POST /grant-config/plan.", "grant_config_apply", "", "not_committed", "")
			return
		}

		// Enforce authorized plan revision pinning before reserving any lease or touching Grant rows.
		authorizedRev, hasAuthRev := AuthorizedPlanRevisionFromContext(ctx)
		if !hasAuthRev {
			accesscontrol.WriteAuthorizationMutationError(w, accesscontrol.ErrPolicyDenied, "authorization", "", "not_committed", ctx)
			return
		}
		if authorizedRev != req.PlanRevision {
			writeControlAPIMutationError(w, ctx, http.StatusConflict, "plan_revision_mismatch", "The requested plan_revision does not match the authorized plan revision.", "Re-run POST /grant-config/plan and apply the latest plan.", "grant_config_apply", "", "not_committed", "")
			return
		}

		plan, err := configStore.GetConfigPlan(ctx, planID)
		if errors.Is(err, store.ErrConfigPlanNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "config_plan_not_found", "The requested grant config plan was not found.", "Run POST /grant-config/plan to generate a new plan.", "grant_config_apply", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_config_apply_failed", "The Engine could not load the grant config plan.", "Retry and inspect Engine logs if the issue persists.", "grant_config_apply", "", "not_committed", "")
			return
		}
		// Reject plans of another config type, non-pending status, mismatched revision, or tampered source_hash.
		if plan.ConfigType != store.ConfigTypeGrant {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_grant_apply_request", "The specified plan is not an Execution Grant plan.", "Use a plan_id returned by POST /grant-config/plan.", "grant_config_apply", "", "not_committed", "")
			return
		}
		if plan.Status != store.ConfigPlanStatusPending || plan.Revision != req.PlanRevision || plan.SourceHash != strings.TrimSpace(req.SourceHash) {
			writeControlAPIMutationError(w, ctx, http.StatusConflict, "config_plan_stale", "The grant config plan is no longer pending or does not match source_hash/revision.", "Run POST /grant-config/plan to create a fresh plan.", "grant_config_apply", "", "not_committed", "")
			return
		}

		var resolved grantConfigResolvedPayload
		if err := json.Unmarshal(plan.ResolvedPayload, &resolved); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_config_apply_failed", "The persisted grant plan payload could not be decoded.", "Run POST /grant-config/plan to create a new plan.", "grant_config_apply", "", "not_committed", "")
			return
		}

		// Defense-in-depth RBAC: re-check token.manage and planned bucket permissions before acquiring a lease.
		if !actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionTokenManage) {
			accesscontrol.WriteAuthorizationMutationError(w, &accesscontrol.PermissionDeniedError{
				Missing: []accesscontrol.Requirement{{
					Permission: accesscontrol.PermissionTokenManage,
					Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
				}},
			}, "authorization", "", "not_committed", ctx)
			return
		}
		if authzErr := authorizeExecutionGrantBuckets(ctx, actor, resolved.Spec.DefaultBucketID, resolved.Spec.ServiceBuckets, resolved.Spec.WebhookBuckets); authzErr != nil {
			accesscontrol.WriteAuthorizationMutationError(w, authzErr, "authorization", "", "not_committed", ctx)
			return
		}

		lease, err := configStore.ReserveConfigPlanApply(ctx, plan.ID, authorizedRev)
		if err != nil {
			writeWorkspaceConfigError(w, withWorkspaceConfigErrorMetadata(configPlanApplyReservationHTTPError(err), "grant_config_apply", plan.ID.String(), "not_committed"), ctx)
			return
		}
		committed := false
		defer func() {
			// Release apply lease on any pre-commit failure so callers can retry cleanly.
			if !committed {
				releaseWorkspaceApplyLease(configStore, plan.ID, authorizedRev, lease.ID)
			}
		}()

		now := time.Now().UTC()
		spec := resolved.Spec
		spec.UpdateOwnerTeam = true
		spec.OwnerTeamID = resolved.OwnerTeamID
		spec.ReplaceOIDCBindings = true
		projectedOIDC := projectCreateOIDCBindingsForDigest(spec.OIDCBindings)

		// Execute create vs update path with live state re-verification so concurrent Grant edits fail closed with 409.
		if resolved.ExistingGrantID == nil {
			existingByName, lookupErr := grantStore.GetExecutionGrant(ctx, resolved.GrantName)
			if lookupErr == nil && existingByName != nil {
				writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_conflict", "An Execution Grant with this name was created since the plan was generated.", "Re-run POST /grant-config/plan.", "grant_config_apply", "", "not_committed", "")
				return
			}
			if lookupErr != nil && !errors.Is(lookupErr, store.ErrExecutionGrantNotFound) {
				writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_config_apply_failed", "The Engine could not verify Grant uniqueness.", "Retry and inspect Engine logs if the issue persists.", "grant_config_apply", "", "not_committed", "")
				return
			}

			approvalEval, evalErr := evaluateGrantServiceApprovals(ctx, deps.Store, actor, &spec, projectedOIDC, now)
			if evalErr != nil {
				writeExecutionGrantWriteError(w, ctx, span, "grant_config_apply", evalErr)
				return
			}
			scopeDigest := ComputeExecutionGrantScopeDigest(spec, projectedOIDC)
			for i := range approvalEval.Approvals {
				approvalEval.Approvals[i].ScopeDigest = scopeDigest
			}
			approvalStatus := store.ExecutionGrantApproved
			// Hold newly created Grants in pending_approval whenever external owning teams must approve.
			if approvalEval.PendingCount > 0 {
				approvalStatus = store.ExecutionGrantPendingApproval
			}

			created, createErr := grantStore.CreateExecutionGrant(ctx, store.CreateExecutionGrantParams{
				Grant: store.ExecutionGrant{
					Name:               resolved.GrantName,
					OwnerSubjectID:     optionalActorID(actor.SubjectID),
					OwnerTeamID:        resolved.OwnerTeamID,
					DefaultBucketID:    spec.DefaultBucketID,
					ServiceBuckets:     spec.ServiceBuckets,
					WebhookBuckets:     spec.WebhookBuckets,
					AllowedOperations:  spec.AllowedOperations,
					VersionPins:        spec.VersionPins,
					AllowedEvents:      spec.AllowedEvents,
					AllowedTransports:  spec.AllowedTransports,
					BindingMode:        spec.BindingMode,
					ActorMode:          spec.ActorMode,
					DefaultTTLSec:      spec.DefaultTTLSec,
					MaxTTLSec:          spec.MaxTTLSec,
					CapTTLToSubjectExp: spec.CapTTLToSubjectExp,
					AllowStaticTokens:  spec.AllowStaticTokens,
					AllowDeveloperMint: spec.AllowDeveloperMint,
					CanDelegate:        spec.CanDelegate,
					MaxChildTTLSec:     spec.MaxChildTTLSec,
					RateLimitRPM:       spec.RateLimitRPM,
					ConcurrencyLimit:   spec.ConcurrencyLimit,
					ApprovalStatus:     approvalStatus,
					ScopeDigest:        scopeDigest,
				},
				FixedBindings: spec.FixedBindings,
				OIDCBindings:  spec.OIDCBindings,
				Approvals:     approvalEval.Approvals,
			})
			if createErr != nil {
				writeExecutionGrantWriteError(w, ctx, span, "grant_config_apply", createErr)
				return
			}
			if err := finalizeGrantConfigPlan(ctx, configStore, plan, actor.AccountID, lease.ID, authorizedRev, created.ID); err != nil {
				slog.ErrorContext(ctx, "failed to finalize grant config plan after create", slog.String("error_code", "grant_config_plan_finalize_failed"))
			}
			committed = true
			if created.ApprovalStatus == store.ExecutionGrantPendingApproval {
				span.SetAttributes(attribute.String("outcome", "pending_approval"), attribute.String("grant.id", created.ID.String()))
				writeJSONStatus(w, http.StatusAccepted, map[string]any{"status": "pending_approval", "grant": created})
				return
			}
			span.SetAttributes(attribute.String("outcome", "applied"), attribute.String("grant.id", created.ID.String()))
			writeJSONStatus(w, http.StatusOK, map[string]any{"status": "applied", "grant": created})
			return
		}

		// Updating an existing Execution Grant: verify live Grant exists, is not revoked, and matches planned BaseGrantRev.
		live, err := grantStore.GetExecutionGrantByID(ctx, *resolved.ExistingGrantID)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_conflict", "The target Execution Grant was deleted since the plan was created.", "Re-run POST /grant-config/plan.", "grant_config_apply", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_config_apply_failed", "The Engine could not load the target Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "grant_config_apply", "", "not_committed", "")
			return
		}
		if live.ApprovalStatus == store.ExecutionGrantRevoked || live.RevokedAt != nil {
			writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_revoked", "The target Execution Grant is revoked and cannot be modified.", "Create a new Execution Grant with a new name.", "grant_config_apply", "", "not_committed", "")
			return
		}
		if live.GrantRev != resolved.BaseGrantRev {
			writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_conflict", "The Execution Grant changed since this plan was generated.", "Re-run POST /grant-config/plan against the latest Grant state.", "grant_config_apply", "", "not_committed", "")
			return
		}
		// Defense-in-depth RBAC: re-authorize buckets on the live existing Grant as well.
		if authzErr := authorizeExecutionGrantBuckets(ctx, actor, live.DefaultBucketID, live.ServiceBuckets, live.WebhookBuckets); authzErr != nil {
			accesscontrol.WriteAuthorizationMutationError(w, authzErr, "authorization", "", "not_committed", ctx)
			return
		}

		// Handle planned no-op cleanly without bumping grant_rev.
		if resolved.Action == grantPlanActionNoop {
			if err := finalizeGrantConfigPlan(ctx, configStore, plan, actor.AccountID, lease.ID, authorizedRev, live.ID); err != nil {
				slog.ErrorContext(ctx, "failed to finalize noop grant config plan", slog.String("error_code", "grant_config_plan_finalize_failed"))
			}
			committed = true
			span.SetAttributes(attribute.String("outcome", "noop"), attribute.String("grant.id", live.ID.String()))
			writeJSONStatus(w, http.StatusOK, map[string]any{"status": "applied", "grant": live})
			return
		}

		// Re-evaluate live service & Capability App ownership gates at apply time to catch post-plan ownership locks.
		approvalEval, evalErr := evaluateGrantServiceApprovals(ctx, deps.Store, actor, &spec, projectedOIDC, now)
		if evalErr != nil {
			writeExecutionGrantWriteError(w, ctx, span, "grant_config_apply", evalErr)
			return
		}
		nextDigest := ComputeExecutionGrantScopeDigest(spec, projectedOIDC)
		for i := range approvalEval.Approvals {
			approvalEval.Approvals[i].ScopeDigest = nextDigest
		}

		pureNarrowing := isDeclarativeGrantPureNarrowing(*live, spec, projectedOIDC, now)
		// Stage zero-downtime change request when widening an approved Grant that touches external locked services or Capability Apps.
		if live.ApprovalStatus == store.ExecutionGrantApproved && !pureNarrowing && approvalEval.PendingCount > 0 {
			cr, stageErr := grantStore.StageExecutionGrantChange(ctx, store.StageExecutionGrantChangeParams{
				GrantID:             live.ID,
				BaseGrantRev:        live.GrantRev,
				ProposedSpec:        spec,
				ProposedScopeDigest: nextDigest,
				RequestedBySubject:  optionalActorID(actor.SubjectID),
				Approvals:           approvalEval.Approvals,
			})
			if stageErr != nil {
				writeExecutionGrantWriteError(w, ctx, span, "grant_config_apply", stageErr)
				return
			}
			if err := finalizeGrantConfigPlan(ctx, configStore, plan, actor.AccountID, lease.ID, authorizedRev, live.ID); err != nil {
				slog.ErrorContext(ctx, "failed to finalize staged grant config plan", slog.String("error_code", "grant_config_plan_finalize_failed"))
			}
			committed = true
			span.SetAttributes(attribute.String("outcome", "staged"), attribute.String("grant.change_request_id", cr.ID.String()))
			writeJSONStatus(w, http.StatusAccepted, map[string]any{
				"status":         "pending_approval",
				"grant":          live,
				"change_request": cr,
			})
			return
		}

		// Apply immediately (tightening, unlocked/self-owned update, or pending/rejected Grant update) and bump grant_rev++.
		replaceApprovals := live.ApprovalStatus != store.ExecutionGrantApproved || !pureNarrowing
		nextStatus := live.ApprovalStatus
		if replaceApprovals {
			if approvalEval.PendingCount > 0 {
				nextStatus = store.ExecutionGrantPendingApproval
			} else {
				nextStatus = store.ExecutionGrantApproved
			}
		}

		updated, updErr := grantStore.ApplyExecutionGrantNarrowing(ctx, store.ApplyExecutionGrantNarrowingParams{
			GrantID:          live.ID,
			Spec:             spec,
			ScopeDigest:      nextDigest,
			ReplaceApprovals: replaceApprovals,
			Approvals:        approvalEval.Approvals,
			KeepServiceIDs:   approvalEval.LockedServiceIDs,
			KeepAppFamilyIDs: approvalEval.LockedAppFamilyIDs,
			ApprovalStatus:   nextStatus,
		})
		if updErr != nil {
			writeExecutionGrantWriteError(w, ctx, span, "grant_config_apply", updErr)
			return
		}
		// Synchronously fence the previous revision across local caches (both static and minted), /mcp sessions, SSE streams, and peer replicas.
		if deps.Broadcaster != nil {
			deps.Broadcaster.InvalidateGrant(ctx, updated.ID, updated.GrantRev, false)
		}
		if err := finalizeGrantConfigPlan(ctx, configStore, plan, actor.AccountID, lease.ID, authorizedRev, updated.ID); err != nil {
			slog.ErrorContext(ctx, "failed to finalize tightened grant config plan", slog.String("error_code", "grant_config_plan_finalize_failed"))
		}
		committed = true
		if updated.ApprovalStatus == store.ExecutionGrantPendingApproval {
			span.SetAttributes(attribute.String("outcome", "pending_approval"), attribute.Int64("grant.rev", updated.GrantRev))
			writeJSONStatus(w, http.StatusAccepted, map[string]any{"status": "pending_approval", "grant": updated})
			return
		}
		span.SetAttributes(attribute.String("outcome", "applied"), attribute.Int64("grant.rev", updated.GrantRev))
		writeJSONStatus(w, http.StatusOK, map[string]any{"status": "applied", "grant": updated})
	}
}

// resolveGrantOIDCBindingInput validates one OIDC trust binding request against provider usage policies and anti-confused-deputy rules.
func resolveGrantOIDCBindingInput(
	ctx context.Context,
	providerStore store.OIDCProviderStore,
	actor accesscontrol.Actor,
	payload GrantOIDCBindingCreateRequest,
) (store.CreateGrantOIDCBindingParams, int, string, string, string) {
	name := strings.TrimSpace(payload.Name)
	// Every OIDC trust binding requires a unique non-empty name within its Grant.
	if name == "" {
		return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "invalid_oidc_binding", "OIDC trust binding name is required.", "Provide a non-empty name for each OIDC trust binding."
	}
	providerRef := strings.TrimSpace(payload.OIDCProviderID)
	if providerRef == "" {
		providerRef = strings.TrimSpace(payload.Provider)
	}
	provider, err := providerStore.GetOIDCProvider(ctx, providerRef)
	if errors.Is(err, store.ErrOIDCProviderNotFound) {
		return store.CreateGrantOIDCBindingParams{}, http.StatusNotFound, "oidc_provider_not_found", "The referenced OIDC provider was not found.", "Create the OIDC provider first via POST /v1/oidc-providers."
	}
	if err != nil {
		return store.CreateGrantOIDCBindingParams{}, http.StatusInternalServerError, "grant_oidc_binding_add_failed", "The Engine could not load the referenced OIDC provider.", "Retry and inspect Engine logs if the issue persists."
	}
	// Enforce workload provider usage separation so consumer actor IdPs cannot authenticate backend workloads.
	if !provider.Usage.AllowsWorkload() {
		return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "invalid_oidc_binding", "The selected OIDC provider is restricted to actor tokens and cannot authenticate workload assertions.", "Use an OIDC provider with usage 'workload' or 'both'."
	}
	// Enforce universal and provider-specific anti-confused-deputy guardrails fail-closed BEFORE persistence.
	if err := oidcverify.ValidateTrustBindingRules(provider.Issuer, payload.ClaimRules); err != nil {
		return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "unsafe_oidc_trust_binding", err.Error(), "Pin strong immutable identity claims matching the provider's anti-confused-deputy requirements."
	}

	var actorProviderID *uuid.UUID
	actorRef := strings.TrimSpace(payload.ActorProviderID)
	if actorRef == "" {
		actorRef = strings.TrimSpace(payload.ActorProvider)
	}
	if actorRef != "" {
		actorProv, aErr := providerStore.GetOIDCProvider(ctx, actorRef)
		if errors.Is(aErr, store.ErrOIDCProviderNotFound) {
			return store.CreateGrantOIDCBindingParams{}, http.StatusNotFound, "actor_oidc_provider_not_found", "The referenced actor OIDC provider was not found.", "Create the actor OIDC provider first via POST /v1/oidc-providers."
		}
		if aErr != nil {
			return store.CreateGrantOIDCBindingParams{}, http.StatusInternalServerError, "grant_oidc_binding_add_failed", "The Engine could not load the actor OIDC provider.", "Retry and inspect Engine logs if the issue persists."
		}
		// Enforce actor provider usage separation so workload-only IdPs cannot assert end-user identities.
		if !actorProv.Usage.AllowsActor() {
			return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "invalid_oidc_binding", "The selected actor OIDC provider does not allow actor usage.", "Use an OIDC provider with usage 'actor' or 'both'."
		}
		idCopy := actorProv.ID
		actorProviderID = &idCopy
	}

	// Validate every optional actor claim predicate strictly.
	if len(payload.ActorClaimRules) > oidcverify.MaxClaimRules {
		return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "invalid_oidc_binding", "actor_claim_rules exceeds the maximum of 32 rules.", "Reduce actor_claim_rules to at most 32 rules."
	}
	for i, rule := range payload.ActorClaimRules {
		if err := oidcverify.ValidateClaimRule(rule); err != nil {
			return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "invalid_oidc_binding", fmt.Sprintf("actor_claim_rules[%d]: %v", i, err), "Use supported non-regex claim operators."
		}
	}
	if payload.MaxTTLOverrideSec != nil && (*payload.MaxTTLOverrideSec < 60 || *payload.MaxTTLOverrideSec > 3600) {
		return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "invalid_oidc_binding", "max_ttl_override_sec must be between 60 and 3600 seconds.", "Choose a bounded TTL override between 60 and 3600 seconds."
	}

	claimRulesRaw, err := json.Marshal(payload.ClaimRules)
	if err != nil {
		return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "invalid_oidc_binding", "claim_rules could not be encoded.", "Verify claim_rules JSON values."
	}
	actorClaimRulesRaw := json.RawMessage(`[]`)
	if len(payload.ActorClaimRules) > 0 {
		actorClaimRulesRaw, err = json.Marshal(payload.ActorClaimRules)
		if err != nil {
			return store.CreateGrantOIDCBindingParams{}, http.StatusBadRequest, "invalid_oidc_binding", "actor_claim_rules could not be encoded.", "Verify actor_claim_rules JSON values."
		}
	}

	enabled := true
	// Default omitted enabled flag to true so bindings are active unless explicitly disabled.
	if payload.Enabled != nil {
		enabled = *payload.Enabled
	}
	endUserClaim := strings.TrimSpace(payload.ActorEndUserRefClaim)
	// Default omitted actor_end_user_ref_claim to standard OIDC "sub".
	if endUserClaim == "" {
		endUserClaim = "sub"
	}
	return store.CreateGrantOIDCBindingParams{
		ID:                    uuid.New(),
		OIDCProviderID:        provider.ID,
		Name:                  name,
		ClaimRules:            claimRulesRaw,
		ActorProviderID:       actorProviderID,
		ActorExpectedAudience: strings.TrimSpace(payload.ActorExpectedAudience),
		ActorClaimRules:       actorClaimRulesRaw,
		ActorEndUserRefClaim:  endUserClaim,
		MaxTTLOverrideSec:     payload.MaxTTLOverrideSec,
		Enabled:               enabled,
		CreatedBySubject:      optionalActorID(actor.SubjectID),
	}, http.StatusOK, "", "", ""
}

// resolveDeclarativeOIDCBindings validates every oidc_bindings[] entry on a declarative Grant config and rejects duplicate names.
func resolveDeclarativeOIDCBindings(
	ctx context.Context,
	s store.Store,
	actor accesscontrol.Actor,
	inputs []GrantOIDCBindingCreateRequest,
) ([]store.CreateGrantOIDCBindingParams, int, string, string, string) {
	// Skip OIDC provider lookup when the Grant declares zero OIDC trust bindings.
	if len(inputs) == 0 {
		return []store.CreateGrantOIDCBindingParams{}, http.StatusOK, "", "", ""
	}
	providerStore := oidcProviderStoreFrom(s)
	if providerStore == nil {
		return nil, http.StatusServiceUnavailable, "oidc_provider_store_unavailable", "OIDC provider storage is unavailable.", "Retry after Engine storage recovers."
	}
	out := make([]store.CreateGrantOIDCBindingParams, 0, len(inputs))
	seenNames := make(map[string]struct{}, len(inputs))
	for _, input := range inputs {
		resolved, status, code, msg, rem := resolveGrantOIDCBindingInput(ctx, providerStore, actor, input)
		if status != http.StatusOK {
			return nil, status, code, msg, rem
		}
		if _, dup := seenNames[resolved.Name]; dup {
			return nil, http.StatusBadRequest, "duplicate_oidc_binding_name", fmt.Sprintf("Duplicate oidc_bindings name %q in Grant config.", resolved.Name), "Assign a unique name to each entry in oidc_bindings."
		}
		seenNames[resolved.Name] = struct{}{}
		out = append(out, resolved)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, http.StatusOK, "", "", ""
}

// buildGrantSpecFromConfigDoc normalizes a declarative GrantConfigDocument into a full ProposedGrantSpec.
func buildGrantSpecFromConfigDoc(
	ctx context.Context,
	s store.Store,
	doc GrantConfigDocument,
	ownerTeamID *uuid.UUID,
) (store.ProposedGrantSpec, error) {
	writeReq := ExecutionGrantWriteRequest{
		Name:               doc.Name,
		DefaultBucketID:    doc.DefaultBucketID,
		DefaultBucket:      doc.DefaultBucket,
		ServiceBuckets:     doc.ServiceBuckets,
		WebhookBuckets:     doc.WebhookBuckets,
		Allow:              doc.Allow,
		VersionPins:        doc.VersionPins,
		Events:             doc.Events,
		Transports:         doc.Transports,
		BindingMode:        doc.BindingMode,
		Bindings:           doc.Bindings,
		ActorMode:          doc.ActorMode,
		DefaultTTLSec:      doc.DefaultTTLSec,
		MaxTTLSec:          doc.MaxTTLSec,
		CapTTLToSubjectExp: doc.CapTTLToSubjectExp,
		AllowStaticTokens:  doc.AllowStaticTokens,
		AllowDeveloperMint: doc.AllowDeveloperMint,
		CanDelegate:        doc.CanDelegate,
		MaxChildTTLSec:     doc.MaxChildTTLSec,
		RateLimitRPM:       doc.RateLimitRPM,
		ConcurrencyLimit:   doc.ConcurrencyLimit,
	}
	// Pass existing=nil because declarative config always specifies the full desired Grant state.
	spec, err := buildGrantSpecFromRequest(ctx, s, writeReq, nil)
	if err != nil {
		return store.ProposedGrantSpec{}, err
	}
	// Validate core Grant invariants (non-empty allow/events, TTL bounds [60..3600], positive limits) at plan time.
	if len(spec.AllowedOperations) == 0 && len(spec.AllowedEvents) == 0 {
		return store.ProposedGrantSpec{}, fmt.Errorf("%w: at least one allow operation or event is required", store.ErrExecutionGrantInvalid)
	}
	if spec.DefaultTTLSec < 60 || spec.DefaultTTLSec > 3600 || spec.MaxTTLSec < 60 || spec.MaxTTLSec > 3600 || spec.DefaultTTLSec > spec.MaxTTLSec {
		return store.ProposedGrantSpec{}, fmt.Errorf("%w: default_ttl_sec and max_ttl_sec must be within [60, 3600] with default_ttl_sec <= max_ttl_sec", store.ErrExecutionGrantInvalid)
	}
	if spec.MaxChildTTLSec != nil && (*spec.MaxChildTTLSec <= 0 || *spec.MaxChildTTLSec > spec.MaxTTLSec) {
		return store.ProposedGrantSpec{}, fmt.Errorf("%w: max_child_ttl_sec must be positive and <= max_ttl_sec", store.ErrExecutionGrantInvalid)
	}
	if spec.RateLimitRPM != nil && *spec.RateLimitRPM <= 0 {
		return store.ProposedGrantSpec{}, fmt.Errorf("%w: rate_limit_rpm must be positive", store.ErrExecutionGrantInvalid)
	}
	if spec.ConcurrencyLimit != nil && *spec.ConcurrencyLimit <= 0 {
		return store.ProposedGrantSpec{}, fmt.Errorf("%w: concurrency_limit must be positive", store.ErrExecutionGrantInvalid)
	}
	spec.UpdateOwnerTeam = true
	spec.OwnerTeamID = ownerTeamID
	spec.ReplaceFixed = true
	return spec, nil
}

// projectCreateOIDCBindingsForDigest converts resolved OIDC create params into GrantOIDCBinding rows for canonical scope hashing and diffing.
func projectCreateOIDCBindingsForDigest(params []store.CreateGrantOIDCBindingParams) []store.GrantOIDCBinding {
	out := make([]store.GrantOIDCBinding, 0, len(params))
	for _, b := range params {
		out = append(out, store.GrantOIDCBinding{
			ID:                    b.ID,
			OIDCProviderID:        b.OIDCProviderID,
			Name:                  b.Name,
			ClaimRules:            b.ClaimRules,
			ActorProviderID:       b.ActorProviderID,
			ActorExpectedAudience: b.ActorExpectedAudience,
			ActorClaimRules:       b.ActorClaimRules,
			ActorEndUserRefClaim:  b.ActorEndUserRefClaim,
			MaxTTLOverrideSec:     b.MaxTTLOverrideSec,
			Enabled:               b.Enabled,
		})
	}
	return out
}

// classifyDeclarativeGrantPlan compares existing Grant state against the planned declarative spec to produce
// the exact action (create, tighten, stage_widening, noop), human-readable changes, warnings, and pending team slugs.
func classifyDeclarativeGrantPlan(
	existing *store.ExecutionGrant,
	spec store.ProposedGrantSpec,
	ownerTeamID *uuid.UUID,
	desiredOIDC []store.GrantOIDCBinding,
	nextDigest string,
	approvalEval *grantServiceApprovalEval,
	now time.Time,
) (string, []string, []string, []string) {
	warnings := make([]string, 0)
	// Surface a security warning whenever long-lived static tokens are explicitly enabled on a Grant.
	if spec.AllowStaticTokens {
		warnings = append(warnings, "allow_static_tokens is enabled; prefer short-lived OIDC token exchange for production workloads")
	}

	// Case 1: Brand-new Execution Grant creation.
	if existing == nil {
		changes := []string{fmt.Sprintf("create execution grant %q", spec.BindingMode)}
		if len(spec.AllowedOperations) > 0 {
			changes = append(changes, fmt.Sprintf("allow %d operation(s)", len(spec.AllowedOperations)))
		}
		if len(spec.AllowedEvents) > 0 {
			changes = append(changes, fmt.Sprintf("allow %d event(s)", len(spec.AllowedEvents)))
		}
		if len(desiredOIDC) > 0 {
			changes = append(changes, fmt.Sprintf("attach %d OIDC trust binding(s)", len(desiredOIDC)))
		}
		return grantPlanActionCreate, changes, warnings, approvalEval.PendingTeamSlugs
	}

	// Warn if an existing staged change request is already pending on this Grant.
	if existing.PendingChangeRequest != nil {
		warnings = append(warnings, "a pending staged change request already exists on this grant")
	}

	ownerUnchanged := optionalUUIDPtrEqual(existing.OwnerTeamID, ownerTeamID)
	// Case 2: Semantic no-op (scope_digest and owner_team_id match existing Grant identically).
	if existing.ScopeDigest == nextDigest && ownerUnchanged {
		if existing.ApprovalStatus == store.ExecutionGrantPendingApproval {
			warnings = append(warnings, "execution grant is still pending owning-team approval")
		}
		return grantPlanActionNoop, []string{}, warnings, []string{}
	}

	changes := summarizeGrantSpecChanges(*existing, spec, ownerTeamID, desiredOIDC)
	pureNarrowing := isDeclarativeGrantPureNarrowing(*existing, spec, desiredOIDC, now)

	// Case 3: Widening an already-approved Grant that requires external owning-team review -> zero-downtime stage_widening.
	if existing.ApprovalStatus == store.ExecutionGrantApproved && !pureNarrowing && approvalEval.PendingCount > 0 {
		return grantPlanActionStageWidening, changes, warnings, approvalEval.PendingTeamSlugs
	}

	// Case 4: Immediate update (pure narrowing -> "tighten"; unlocked/self-owned widening or pending edit -> "update").
	reqTeams := []string{}
	if existing.ApprovalStatus != store.ExecutionGrantApproved && approvalEval.PendingCount > 0 {
		reqTeams = approvalEval.PendingTeamSlugs
	}
	// Only label the plan "tighten" when every authority dimension stays monotonically narrowed.
	if pureNarrowing {
		return grantPlanActionTighten, changes, warnings, reqTeams
	}
	return grantPlanActionUpdate, changes, warnings, reqTeams
}

// isDeclarativeGrantPureNarrowing returns true only when BOTH the base Grant spec AND every declarative OIDC trust binding
// and owner_team change stay monotonically within the currently approved Grant authority.
func isDeclarativeGrantPureNarrowing(
	current store.ExecutionGrant,
	nextSpec store.ProposedGrantSpec,
	desiredOIDC []store.GrantOIDCBinding,
	now time.Time,
) bool {
	// First check all base Grant dimensions (allow, events, pins, buckets, bindings, transports, TTLs, quotas, flags).
	if !isPureExecutionGrantNarrowing(current, nextSpec, now) {
		return false
	}
	// Changing owner_team to a different team while allow_developer_mint is active grants mint access to new members -> widening.
	if nextSpec.AllowDeveloperMint && nextSpec.OwnerTeamID != nil && !optionalUUIDPtrEqual(current.OwnerTeamID, nextSpec.OwnerTeamID) {
		return false
	}
	// Adding or modifying OIDC trust bindings (other than removing or disabling an existing binding) widens trust roots.
	return oidcBindingsDoNotWiden(current.OIDCBindings, desiredOIDC)
}

// oidcBindingsDoNotWiden reports whether desired only keeps, disables, or removes existing OIDC bindings without adding or altering trust rules.
func oidcBindingsDoNotWiden(current, desired []store.GrantOIDCBinding) bool {
	curByName := make(map[string]store.GrantOIDCBinding, len(current))
	for _, b := range current {
		curByName[b.Name] = b
	}
	for _, d := range desired {
		cur, exists := curByName[d.Name]
		// Introducing a brand-new OIDC trust binding widens which external workloads can exchange tokens.
		if !exists {
			return false
		}
		// Re-enabling a previously disabled trust binding widens access.
		if d.Enabled && !cur.Enabled {
			return false
		}
		// Changing provider, claim rules, actor rules, end-user claim, or audience requires team re-approval.
		if cur.OIDCProviderID != d.OIDCProviderID ||
			!optionalUUIDPtrEqual(cur.ActorProviderID, d.ActorProviderID) ||
			cur.ActorExpectedAudience != d.ActorExpectedAudience ||
			cur.ActorEndUserRefClaim != d.ActorEndUserRefClaim ||
			!canonicalJSONEqual(cur.ClaimRules, d.ClaimRules) ||
			!canonicalJSONEqual(cur.ActorClaimRules, d.ActorClaimRules) {
			return false
		}
		// Relaxing a per-binding TTL override widens token lifetime.
		if optionalCeilingWidens(cur.MaxTTLOverrideSec, d.MaxTTLOverrideSec) {
			return false
		}
	}
	return true
}

// canonicalJSONEqual reports whether two JSON raw values represent identical canonical JSON structures.
func canonicalJSONEqual(a, b json.RawMessage) bool {
	ca, errA := canonicalizeRawJSONForCompare(a)
	cb, errB := canonicalizeRawJSONForCompare(b)
	if errA != nil || errB != nil {
		return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
	}
	return bytes.Equal(ca, cb)
}

// canonicalizeRawJSONForCompare canonically re-encodes raw JSON for order-insensitive equality checks.
func canonicalizeRawJSONForCompare(raw json.RawMessage) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	// Normalize empty/null JSON arrays to [] for stable actor_claim_rules comparison.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []byte("[]"), nil
	}
	return canonicaljson.Canonicalize(trimmed)
}

// summarizeGrantSpecChanges produces concise, secret-free human-readable diff lines for CLI plan review.
func summarizeGrantSpecChanges(
	cur store.ExecutionGrant,
	next store.ProposedGrantSpec,
	nextOwnerTeamID *uuid.UUID,
	nextOIDC []store.GrantOIDCBinding,
) []string {
	var changes []string
	if !optionalUUIDPtrEqual(cur.OwnerTeamID, nextOwnerTeamID) {
		changes = append(changes, "update owner_team")
	}
	if !reflect.DeepEqual(cur.AllowedOperations, next.AllowedOperations) {
		changes = append(changes, formatGrantListChange("allow operations", cur.AllowedOperations, next.AllowedOperations))
	}
	if !reflect.DeepEqual(cur.AllowedEvents, next.AllowedEvents) {
		changes = append(changes, formatGrantListChange("allowed events", cur.AllowedEvents, next.AllowedEvents))
	}
	if !reflect.DeepEqual(cur.VersionPins, next.VersionPins) {
		changes = append(changes, "update version_pins")
	}
	if !reflect.DeepEqual(cur.AllowedTransports, next.AllowedTransports) {
		changes = append(changes, "update transports")
	}
	if !optionalUUIDPtrEqual(cur.DefaultBucketID, next.DefaultBucketID) ||
		!reflect.DeepEqual(cur.ServiceBuckets, next.ServiceBuckets) ||
		!reflect.DeepEqual(cur.WebhookBuckets, next.WebhookBuckets) {
		changes = append(changes, "update bucket bindings")
	}
	if cur.BindingMode != next.BindingMode || cur.ActorMode != next.ActorMode {
		changes = append(changes, "update binding_mode / actor_mode")
	}
	if cur.DefaultTTLSec != next.DefaultTTLSec || cur.MaxTTLSec != next.MaxTTLSec || cur.CapTTLToSubjectExp != next.CapTTLToSubjectExp {
		changes = append(changes, "update TTL policy")
	}
	if cur.AllowStaticTokens != next.AllowStaticTokens || cur.AllowDeveloperMint != next.AllowDeveloperMint || cur.CanDelegate != next.CanDelegate || !optionalIntPtrEqual(cur.MaxChildTTLSec, next.MaxChildTTLSec) {
		changes = append(changes, "update issuance/delegation flags")
	}
	if !optionalIntPtrEqual(cur.RateLimitRPM, next.RateLimitRPM) || !optionalIntPtrEqual(cur.ConcurrencyLimit, next.ConcurrencyLimit) {
		changes = append(changes, "update rate_limit_rpm / concurrency_limit")
	}
	if !oidcBindingsEqual(cur.OIDCBindings, nextOIDC) {
		changes = append(changes, fmt.Sprintf("reconcile oidc_bindings (%d -> %d)", len(cur.OIDCBindings), len(nextOIDC)))
	}
	if len(changes) == 0 {
		changes = append(changes, "update fixed bindings or grant specification")
	}
	return changes
}

// formatGrantListChange builds a concise diff line naming added (+) and removed (-) items
// so Grant plan reviews clearly show which operations or events changed.
func formatGrantListChange(label string, before, after []string) string {
	beforeSet := make(map[string]struct{}, len(before))
	for _, item := range before {
		beforeSet[item] = struct{}{}
	}
	afterSet := make(map[string]struct{}, len(after))
	for _, item := range after {
		afterSet[item] = struct{}{}
	}
	var added, removed []string
	for _, item := range after {
		// Record entries newly introduced in the desired Grant list.
		if _, existed := beforeSet[item]; !existed {
			added = append(added, "+"+item)
		}
	}
	for _, item := range before {
		// Record entries removed from the live Grant list.
		if _, kept := afterSet[item]; !kept {
			removed = append(removed, "-"+item)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	deltas := append(added, removed...)
	// Fall back to count-only wording if the lists differed only by ordering or duplicates.
	if len(deltas) == 0 {
		return fmt.Sprintf("update %s (%d -> %d)", label, len(before), len(after))
	}
	const maxListed = 5
	// Cap inline item names so wide Grant changes remain readable in terminal output.
	if len(deltas) > maxListed {
		shown := strings.Join(deltas[:maxListed], ", ")
		return fmt.Sprintf("update %s (%d -> %d): %s, +%d more", label, len(before), len(after), shown, len(deltas)-maxListed)
	}
	return fmt.Sprintf("update %s (%d -> %d): %s", label, len(before), len(after), strings.Join(deltas, ", "))
}

// oidcBindingsEqual reports whether two sets of OIDC trust bindings have identical configurations independent of DB UUIDs.
func oidcBindingsEqual(a, b []store.GrantOIDCBinding) bool {
	if len(a) != len(b) {
		return false
	}
	return oidcBindingsDoNotWiden(a, b) && oidcBindingsDoNotWiden(b, a)
}

// canonicalGrantConfigHashAndJSON canonically serializes doc and returns its "sha256:<hex>" digest and raw JSON.
func canonicalGrantConfigHashAndJSON(doc GrantConfigDocument) (string, json.RawMessage, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", nil, err
	}
	canon, err := canonicaljson.Canonicalize(raw)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), json.RawMessage(canon), nil
}

// marshalGrantPlanRequiredPermissions builds the canonical accesscontrol required_permissions snapshot stored on the Grant ConfigPlan.
func marshalGrantPlanRequiredPermissions(workspaceID uuid.UUID, existing *store.ExecutionGrant, spec store.ProposedGrantSpec) (json.RawMessage, error) {
	reqs := []accesscontrol.Requirement{{
		Permission: accesscontrol.PermissionTokenManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	}}
	outbound := make(map[uuid.UUID]struct{})
	webhookOnly := make(map[uuid.UUID]struct{})
	collectGrantBuckets := func(def *uuid.UUID, sb, wb map[string]uuid.UUID) {
		if def != nil && *def != uuid.Nil {
			outbound[*def] = struct{}{}
		}
		for _, id := range sb {
			if id != uuid.Nil {
				outbound[id] = struct{}{}
			}
		}
		for _, id := range wb {
			if id != uuid.Nil {
				webhookOnly[id] = struct{}{}
			}
		}
	}
	collectGrantBuckets(spec.DefaultBucketID, spec.ServiceBuckets, spec.WebhookBuckets)
	if existing != nil {
		collectGrantBuckets(existing.DefaultBucketID, existing.ServiceBuckets, existing.WebhookBuckets)
	}
	for id := range outbound {
		delete(webhookOnly, id)
	}
	for _, id := range sortedUUIDSlice(outbound) {
		reqs = append(reqs, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionBucketUse,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: id},
		})
	}
	for _, id := range sortedUUIDSlice(webhookOnly) {
		reqs = append(reqs, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionBucketWebhooksSubscribe,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: id},
		})
	}
	raw, err := accesscontrol.MarshalRequiredPermissions(reqs)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// finalizeGrantConfigPlan marks the leased Grant ConfigPlan applied and updates fused_config_states cleanly.
func finalizeGrantConfigPlan(
	ctx context.Context,
	configStore store.ConfigRepository,
	plan *store.ConfigPlan,
	accountID, leaseID uuid.UUID,
	expectedRevision int,
	grantID uuid.UUID,
) error {
	_, err := configStore.ApplyConfigPlan(ctx, store.ApplyConfigPlanParams{
		State: store.UpsertConfigStateParams{
			ConfigKey:        plan.ConfigKey,
			ConfigType:       store.ConfigTypeGrant,
			SourceHash:       plan.SourceHash,
			DesiredState:     plan.DesiredState,
			ManagedResources: json.RawMessage(`{}`),
			LatestResourceID: &grantID,
			UpdatedBy:        accountID,
		},
		PlanID:           plan.ID,
		BaseGeneration:   plan.BaseGeneration,
		ExpectedRevision: expectedRevision,
		ApplyLeaseID:     leaseID,
	})
	return err
}

// writeGrantConfigPlanError translates Grant validation, team, and dependency errors into clean HTTP plan responses.
func writeGrantConfigPlanError(w http.ResponseWriter, ctx context.Context, span interface{ SetStatus(codes.Code, string) }, err error) {
	switch {
	case errors.Is(err, store.ErrTeamNotFound), errors.Is(err, store.ErrTeamArchived):
		span.SetStatus(codes.Error, "invalid_team")
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_owner_team", "The specified owner_team does not exist or is archived.", "Specify an active team UUID or slug.")
	case errors.Is(err, store.ErrBucketNotFound):
		span.SetStatus(codes.Error, "invalid_bucket")
		writeControlAPIError(w, ctx, http.StatusBadRequest, "bucket_not_found", "One or more referenced buckets were not found.", "Verify default_bucket, service_buckets, and webhook_buckets against existing buckets.")
	default:
		span.SetStatus(codes.Error, "invalid_grant_config")
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_grant_config", err.Error(), "Verify grant scope, buckets, version_pins, TTL bounds, and workspace services.")
	}
}

// optionalUUIDPtrEqual compares two nullable UUID pointers by value.
func optionalUUIDPtrEqual(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// optionalIntPtrEqual compares two nullable integer pointers by value.
func optionalIntPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
