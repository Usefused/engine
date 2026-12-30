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
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	maxExecutionGrantBodyBytes = 128 << 10
	defaultGrantTTLSec         = 600
	defaultGrantMaxTTLSec      = 900
	issuedExecutionTokenType   = "urn:fused:params:oauth:token-type:execution_token"
)

// ExecutionGrantInvalidationBroadcaster synchronously evicts local caches/sessions and notifies peer Engine replicas.
type ExecutionGrantInvalidationBroadcaster interface {
	InvalidateGrant(ctx context.Context, grantID uuid.UUID, minGrantRev int64, revoked bool) int
}

// ExecutionGrantControlDeps bundles store, signer, invalidation fanout, and catalog dependencies for Grant endpoints.
type ExecutionGrantControlDeps struct {
	Store         store.Store
	KeyRing       *auth.SigningKeyRing
	Broadcaster   ExecutionGrantInvalidationBroadcaster
	TokenExecutor *sandbox.TokenRuntimeExecutor
	PublicURL     string
}

// ExecutionGrantWriteRequest is the control-plane JSON payload for POST /v1/grants and PUT /v1/grants/{grant_id}.
type ExecutionGrantWriteRequest struct {
	Name               string                          `json:"name,omitempty"`
	OwnerTeamID        string                          `json:"owner_team_id,omitempty"`
	DefaultBucketID    *uuid.UUID                      `json:"default_bucket_id,omitempty"`
	DefaultBucket      string                          `json:"default_bucket,omitempty"`
	ServiceBuckets     map[string]string               `json:"service_buckets,omitempty"`
	WebhookBuckets     map[string]string               `json:"webhook_buckets,omitempty"`
	Allow              []string                        `json:"allow,omitempty"`
	VersionPins        map[string]string               `json:"version_pins,omitempty"`
	Events             []string                        `json:"events,omitempty"`
	Transports         []string                        `json:"transports,omitempty"`
	BindingMode        store.ExecutionTokenBindingMode `json:"binding_mode,omitempty"`
	Bindings           []ExecutionTokenBindingInput    `json:"bindings,omitempty"`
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
}

// GrantOIDCBindingCreateRequest is the control-plane JSON payload for POST /v1/grants/{grant_id}/oidc-bindings
// and declarative oidc_bindings[] entries inside POST /grant-config/plan.
type GrantOIDCBindingCreateRequest struct {
	Name                  string                 `json:"name"`
	OIDCProviderID        string                 `json:"oidc_provider_id,omitempty"`
	Provider              string                 `json:"provider,omitempty"`
	ClaimRules            []oidcverify.ClaimRule `json:"claim_rules"`
	ActorProviderID       string                 `json:"actor_provider_id,omitempty"`
	ActorProvider         string                 `json:"actor_provider,omitempty"`
	ActorExpectedAudience string                 `json:"actor_expected_audience,omitempty"`
	ActorClaimRules       []oidcverify.ClaimRule `json:"actor_claim_rules,omitempty"`
	ActorEndUserRefClaim  string                 `json:"actor_end_user_ref_claim,omitempty"`
	MaxTTLOverrideSec     *int                   `json:"max_ttl_override_sec,omitempty"`
	Enabled               *bool                  `json:"enabled,omitempty"`
}

// GrantApprovalDecisionRequest is the optional JSON body for approve/reject/revoke Grant approval endpoints.
type GrantApprovalDecisionRequest struct {
	Service         string `json:"service,omitempty"`
	App             string `json:"app,omitempty"`
	Team            string `json:"team,omitempty"`
	ChangeRequestID string `json:"change_request_id,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// GrantStaticTokenCreateRequest is the control-plane JSON payload for POST /v1/grants/{grant_id}/tokens.
// All narrowing fields are optional; omitted fields inherit the full approved Execution Grant scope.
type GrantStaticTokenCreateRequest struct {
	Name             string                          `json:"name"`
	Allow            []string                        `json:"allow,omitempty"`
	Events           []string                        `json:"events,omitempty"`
	Transports       []string                        `json:"transports,omitempty"`
	VersionPins      map[string]string               `json:"version_pins,omitempty"`
	BindingMode      store.ExecutionTokenBindingMode `json:"binding_mode,omitempty"`
	Bindings         []ExecutionTokenBindingInput    `json:"bindings,omitempty"`
	ExpiresIn        *int64                          `json:"expires_in,omitempty"`
	ExpiresAt        *time.Time                      `json:"expires_at,omitempty"`
	RateLimitRPM     *int                            `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit *int                            `json:"concurrency_limit,omitempty"`
	CanDelegate      *bool                           `json:"can_delegate,omitempty"`
	MaxChildTTLSec   *int                            `json:"max_child_ttl_sec,omitempty"`
}

// GrantDeveloperMintRequest is the optional JSON narrowing body for POST /v1/grants/{grant_id}/mint.
type GrantDeveloperMintRequest struct {
	Name             string                       `json:"name,omitempty"`
	Allow            []string                     `json:"allow,omitempty"`
	VersionPins      map[string]string            `json:"version_pins,omitempty"`
	Events           []string                     `json:"events,omitempty"`
	Transports       []string                     `json:"transports,omitempty"`
	Bindings         []ExecutionTokenBindingInput `json:"bindings,omitempty"`
	ExpiresIn        *int64                       `json:"expires_in,omitempty"`
	RateLimitRPM     *int                         `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit *int                         `json:"concurrency_limit,omitempty"`
}

// TokenExchangeResponse is the unified RFC 8693-compatible response returned by /v1/tokens/exchange and /v1/grants/{id}/mint.
type TokenExchangeResponse struct {
	AccessToken     string    `json:"access_token"`
	IssuedTokenType string    `json:"issued_token_type"`
	TokenType       string    `json:"token_type"`
	ExpiresIn       int64     `json:"expires_in"`
	ExpiresAt       time.Time `json:"expires_at"`
	Scope           string    `json:"scope"`
	TokenID         uuid.UUID `json:"token_id"`
	GrantID         uuid.UUID `json:"grant_id"`
	GrantRev        int64     `json:"grant_rev"`
	PrincipalID     uuid.UUID `json:"principal_id"`
	CanDelegate     bool      `json:"can_delegate"`
}

// MountExecutionGrantControlRoutes registers all Execution Grant mutation, OIDC binding, team approval, static token issuance, developer mint, and catalog routes.
// Control-plane Grant, approval, and static token reads live on Engine GraphQL (/engine/graphql).
func MountExecutionGrantControlRoutes(r chi.Router, deps ExecutionGrantControlDeps) {
	r.Post("/v1/grants", CreateExecutionGrantHandler(deps))
	r.Put("/v1/grants/{grant_id}", UpdateExecutionGrantHandler(deps))
	r.Delete("/v1/grants/{grant_id}", DeleteExecutionGrantHandler(deps))
	r.Post("/v1/grants/{grant_id}/revoke", RevokeExecutionGrantHandler(deps))
	r.Post("/v1/grants/{grant_id}/tokens", CreateGrantStaticTokenHandler(deps))
	r.Post("/v1/grants/{grant_id}/oidc-bindings", AddGrantOIDCBindingHandler(deps))
	r.Delete("/v1/grants/{grant_id}/oidc-bindings/{binding_id}", DeleteGrantOIDCBindingHandler(deps))
	r.Post("/v1/grants/{grant_id}/approvals/approve", DecideGrantServiceApprovalHandler(deps, true))
	r.Post("/v1/grants/{grant_id}/approvals/reject", DecideGrantServiceApprovalHandler(deps, false))
	r.Post("/v1/grants/{grant_id}/approvals/revoke", RevokeGrantServiceApprovalHandler(deps))
	r.Post("/v1/grants/{grant_id}/approvals/{service_id}/approve", DecideGrantServiceApprovalHandler(deps, true))
	r.Post("/v1/grants/{grant_id}/approvals/{service_id}/reject", DecideGrantServiceApprovalHandler(deps, false))
	r.Post("/v1/grants/{grant_id}/approvals/{service_id}/revoke", RevokeGrantServiceApprovalHandler(deps))
	r.Post("/v1/grants/{grant_id}/mint", DeveloperMintGrantTokenHandler(deps))
	r.Get("/v1/grants/{grant_id}/catalog", GetExecutionGrantCatalogHandler(deps))
}

// executionGrantStoreFrom unwraps ExecutionGrantStore from store.Store fail-closed.
func executionGrantStoreFrom(s store.Store) store.ExecutionGrantStore {
	repo, ok := s.(store.ExecutionGrantStore)
	// Fail closed when a test store does not implement ExecutionGrantStore.
	if !ok {
		return nil
	}
	return repo
}

// CreateExecutionGrantHandler validates scope, resolves transitive locked services, computes scope_digest, and persists an Execution Grant.
func CreateExecutionGrantHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_grants.create")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to create an Execution Grant.", "Log in or provide a valid Fused credential.", "execution_grant_create", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.", "Retry after Engine storage recovers.", "execution_grant_create", "", "not_committed", "")
			return
		}

		var payload ExecutionGrantWriteRequest
		// Strictly decode one bounded JSON request without unknown fields.
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxExecutionGrantBodyBytes), &payload); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_execution_grant", "The Execution Grant request body is invalid.", "Verify JSON syntax and supported fields.", "execution_grant_create", "", "not_committed", "")
			return
		}
		name := strings.TrimSpace(payload.Name)
		if name == "" {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_execution_grant", "Execution Grant name is required.", "Provide a unique non-empty Grant name.", "execution_grant_create", "", "not_committed", "")
			return
		}

		ownerTeamID, err := resolveOptionalTeamID(ctx, deps.Store, payload.OwnerTeamID)
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "execution_grant_create", err)
			return
		}
		spec, err := buildGrantSpecFromRequest(ctx, deps.Store, payload, nil)
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "execution_grant_create", err)
			return
		}

		now := time.Now().UTC()
		// Evaluate direct and transitive Capability App locked services; pin resolved Capability App versions before hashing digest.
		approvalEval, err := evaluateGrantServiceApprovals(ctx, deps.Store, actor, &spec, nil, now)
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "execution_grant_create", err)
			return
		}

		scopeDigest := ComputeExecutionGrantScopeDigest(spec, nil)
		for i := range approvalEval.Approvals {
			approvalEval.Approvals[i].ScopeDigest = scopeDigest
		}

		approvalStatus := store.ExecutionGrantApproved
		// Hold the Grant in pending_approval whenever at least one external owning team has not yet approved.
		if approvalEval.PendingCount > 0 {
			approvalStatus = store.ExecutionGrantPendingApproval
		}

		created, err := grantStore.CreateExecutionGrant(ctx, store.CreateExecutionGrantParams{
			Grant: store.ExecutionGrant{
				Name:               name,
				OwnerSubjectID:     optionalActorID(actor.SubjectID),
				OwnerTeamID:        ownerTeamID,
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
			Approvals:     approvalEval.Approvals,
		})
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "execution_grant_create", err)
			return
		}
		span.SetAttributes(
			attribute.String("outcome", "created"),
			attribute.String("grant.id", created.ID.String()),
			attribute.String("grant.approval_status", string(created.ApprovalStatus)),
		)
		writeJSONStatus(w, http.StatusCreated, map[string]any{"grant": created})
	}
}

// UpdateExecutionGrantHandler applies pure tightening immediately (bumping grant_rev + killing wider tokens)
// OR stages widening diffs against locked services into fused_grant_change_requests with zero downtime.
func UpdateExecutionGrantHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_grants.update")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to update an Execution Grant.", "Log in or provide a valid Fused credential.", "execution_grant_update", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.", "Retry after Engine storage recovers.", "execution_grant_update", "", "not_committed", "")
			return
		}
		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		current, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant IDs or names.", "execution_grant_update", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "execution_grant_update_failed", "The Engine could not load the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "execution_grant_update", "", "not_committed", "")
			return
		}
		if current.ApprovalStatus == store.ExecutionGrantRevoked || current.RevokedAt != nil {
			writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_revoked", "Revoked Execution Grants cannot be modified.", "Create a new Execution Grant instead.", "execution_grant_update", "", "not_committed", "")
			return
		}
		// Defense-in-depth RBAC: require bucket.use / bucket.webhooks.subscribe on ALL buckets already bound to the existing Grant.
		if authzErr := authorizeExecutionGrantBuckets(ctx, actor, current.DefaultBucketID, current.ServiceBuckets, current.WebhookBuckets); authzErr != nil {
			accesscontrol.WriteAuthorizationMutationError(w, authzErr, "authorization", "", "not_committed", ctx)
			return
		}

		var payload ExecutionGrantWriteRequest
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxExecutionGrantBodyBytes), &payload); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_execution_grant", "The Execution Grant update body is invalid.", "Verify JSON syntax and supported fields.", "execution_grant_update", "", "not_committed", "")
			return
		}

		nextSpec, err := buildGrantSpecFromRequest(ctx, deps.Store, payload, current)
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "execution_grant_update", err)
			return
		}
		// Defense-in-depth RBAC: require bucket.use / bucket.webhooks.subscribe on ALL buckets bound in the updated Grant specification.
		if authzErr := authorizeExecutionGrantBuckets(ctx, actor, nextSpec.DefaultBucketID, nextSpec.ServiceBuckets, nextSpec.WebhookBuckets); authzErr != nil {
			accesscontrol.WriteAuthorizationMutationError(w, authzErr, "authorization", "", "not_committed", ctx)
			return
		}

		now := time.Now().UTC()
		approvalEval, err := evaluateGrantServiceApprovals(ctx, deps.Store, actor, &nextSpec, current.OIDCBindings, now)
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "execution_grant_update", err)
			return
		}

		nextDigest := ComputeExecutionGrantScopeDigest(nextSpec, current.OIDCBindings)
		for i := range approvalEval.Approvals {
			approvalEval.Approvals[i].ScopeDigest = nextDigest
		}

		pureNarrowing := isPureExecutionGrantNarrowing(*current, nextSpec, now)

		// Stage a zero-downtime change request when widening an already-approved Grant that touches external locked services.
		if current.ApprovalStatus == store.ExecutionGrantApproved && !pureNarrowing && approvalEval.PendingCount > 0 {
			cr, stageErr := grantStore.StageExecutionGrantChange(ctx, store.StageExecutionGrantChangeParams{
				GrantID:             current.ID,
				BaseGrantRev:        current.GrantRev,
				ProposedSpec:        nextSpec,
				ProposedScopeDigest: nextDigest,
				RequestedBySubject:  optionalActorID(actor.SubjectID),
				Approvals:           approvalEval.Approvals,
			})
			if stageErr != nil {
				writeExecutionGrantWriteError(w, ctx, span, "execution_grant_update", stageErr)
				return
			}
			span.SetAttributes(attribute.String("outcome", "staged"), attribute.String("grant.change_request_id", cr.ID.String()))
			writeJSONStatus(w, http.StatusAccepted, map[string]any{
				"status":         "pending_approval",
				"staged":         true,
				"grant":          current,
				"change_request": cr,
			})
			return
		}

		// Apply immediately: pure narrowing on approved Grant, unlocked/self-owned widening, or in-place update on pending Grant.
		replaceApprovals := current.ApprovalStatus != store.ExecutionGrantApproved || !pureNarrowing
		nextStatus := current.ApprovalStatus
		if replaceApprovals {
			if approvalEval.PendingCount > 0 {
				nextStatus = store.ExecutionGrantPendingApproval
			} else {
				nextStatus = store.ExecutionGrantApproved
			}
		}

		updated, err := grantStore.ApplyExecutionGrantNarrowing(ctx, store.ApplyExecutionGrantNarrowingParams{
			GrantID:          current.ID,
			Spec:             nextSpec,
			ScopeDigest:      nextDigest,
			ReplaceApprovals: replaceApprovals,
			Approvals:        approvalEval.Approvals,
			KeepServiceIDs:   approvalEval.LockedServiceIDs,
			KeepAppFamilyIDs: approvalEval.LockedAppFamilyIDs,
			ApprovalStatus:   nextStatus,
		})
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "execution_grant_update", err)
			return
		}

		// Synchronously fence the previous revision so older, wider minted tokens are rejected immediately.
		if deps.Broadcaster != nil {
			deps.Broadcaster.InvalidateGrant(ctx, updated.ID, updated.GrantRev, false)
		}
		span.SetAttributes(attribute.String("outcome", "updated"), attribute.Int64("grant.rev", updated.GrantRev))
		writeJSONStatus(w, http.StatusOK, map[string]any{"grant": updated, "staged": false})
	}
}

// DeleteExecutionGrantHandler deletes an Execution Grant and synchronously tears down live minted tokens and sessions.
func DeleteExecutionGrantHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_grants.delete")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		if _, err := controlActorAccount(ctx); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to delete an Execution Grant.", "Log in or provide a valid Fused credential.", "execution_grant_delete", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.", "Retry after Engine storage recovers.", "execution_grant_delete", "", "not_committed", "")
			return
		}
		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		existing, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Refresh the Grant list before retrying.", "execution_grant_delete", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "execution_grant_delete_failed", "The Engine could not resolve the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "execution_grant_delete", "", "not_committed", "")
			return
		}

		minRev, err := grantStore.DeleteExecutionGrant(ctx, existing.ID)
		if errors.Is(err, store.ErrExecutionGrantInUse) {
			writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_in_use", "The Execution Grant is still referenced by static tokens or triggers.", "Revoke or detach dependent static tokens and triggers first.", "execution_grant_delete", "", "not_committed", "")
			return
		}
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Refresh the Grant list before retrying.", "execution_grant_delete", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "execution_grant_delete_failed", "The Engine could not delete the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "execution_grant_delete", "", "unknown", "")
			return
		}

		// Synchronously tear down all cached tokens, /mcp sessions, and SSE streams for this deleted Grant.
		if deps.Broadcaster != nil {
			deps.Broadcaster.InvalidateGrant(ctx, existing.ID, minRev, true)
		}
		span.SetAttributes(attribute.String("outcome", "deleted"))
		w.WriteHeader(http.StatusNoContent)
	}
}

// RevokeExecutionGrantHandler marks an Execution Grant revoked, bumps grant_rev, and kills all live sessions before returning 200.
func RevokeExecutionGrantHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_grants.revoke")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to revoke an Execution Grant.", "Log in or provide a valid Fused credential.", "execution_grant_revoke", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.", "Retry after Engine storage recovers.", "execution_grant_revoke", "", "not_committed", "")
			return
		}
		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		existing, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant IDs or names.", "execution_grant_revoke", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "execution_grant_revoke_failed", "The Engine could not resolve the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "execution_grant_revoke", "", "not_committed", "")
			return
		}

		revoked, err := grantStore.RevokeExecutionGrant(ctx, existing.ID, optionalActorID(actor.SubjectID))
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "execution_grant_revoke", err)
			return
		}

		// Synchronously execute local invalidation + peer JetStream broadcast BEFORE returning HTTP 200.
		if deps.Broadcaster != nil {
			deps.Broadcaster.InvalidateGrant(ctx, revoked.ID, revoked.GrantRev, true)
		}
		span.SetAttributes(attribute.String("outcome", "revoked"), attribute.Int64("grant.rev", revoked.GrantRev))
		writeJSONStatus(w, http.StatusOK, map[string]any{"grant": revoked})
	}
}

// AddGrantOIDCBindingHandler validates anti-confused-deputy claim rules and attaches (or stages for team re-approval) an OIDC trust binding.
func AddGrantOIDCBindingHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.grant_oidc_bindings.add")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to add an OIDC trust binding.", "Log in or provide a valid Fused credential.", "grant_oidc_binding_add", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		providerStore := oidcProviderStoreFrom(deps.Store)
		if grantStore == nil || providerStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant or OIDC provider storage is unavailable.", "Retry after Engine storage recovers.", "grant_oidc_binding_add", "", "not_committed", "")
			return
		}

		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		grant, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant IDs or names.", "grant_oidc_binding_add", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_oidc_binding_add_failed", "The Engine could not load the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "grant_oidc_binding_add", "", "not_committed", "")
			return
		}
		if grant.ApprovalStatus == store.ExecutionGrantRevoked || grant.RevokedAt != nil {
			writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_revoked", "Revoked Execution Grants cannot accept new OIDC trust bindings.", "Create a new Execution Grant instead.", "grant_oidc_binding_add", "", "not_committed", "")
			return
		}
		// Enforce bucket.use / bucket.webhooks.subscribe on every bucket already bound to this Grant before attaching an OIDC trust binding.
		if authzErr := authorizeExecutionGrantBuckets(ctx, actor, grant.DefaultBucketID, grant.ServiceBuckets, grant.WebhookBuckets); authzErr != nil {
			accesscontrol.WriteAuthorizationMutationError(w, authzErr, "authorization", "", "not_committed", ctx)
			return
		}

		var payload GrantOIDCBindingCreateRequest
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxExecutionGrantBodyBytes), &payload); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_oidc_binding", "The OIDC trust binding request body is invalid.", "Provide name, oidc_provider_id, and non-empty claim_rules.", "grant_oidc_binding_add", "", "not_committed", "")
			return
		}
		bindingParams, status, errCode, errMsg, remediation := resolveGrantOIDCBindingInput(ctx, providerStore, actor, payload)
		if status != http.StatusOK {
			writeControlAPIMutationError(w, ctx, status, errCode, errMsg, remediation, "grant_oidc_binding_add", "", "not_committed", "")
			return
		}

		// Recompute scope_digest WITH the new OIDC trust binding included (trust bindings are part of the approved scope!).
		nextBindings := append([]store.GrantOIDCBinding(nil), grant.OIDCBindings...)
		nextBindings = append(nextBindings, store.GrantOIDCBinding{
			ID:                    bindingParams.ID,
			GrantID:               grant.ID,
			OIDCProviderID:        bindingParams.OIDCProviderID,
			Name:                  bindingParams.Name,
			ClaimRules:            bindingParams.ClaimRules,
			ActorProviderID:       bindingParams.ActorProviderID,
			ActorExpectedAudience: bindingParams.ActorExpectedAudience,
			ActorClaimRules:       bindingParams.ActorClaimRules,
			ActorEndUserRefClaim:  bindingParams.ActorEndUserRefClaim,
			MaxTTLOverrideSec:     bindingParams.MaxTTLOverrideSec,
			Enabled:               bindingParams.Enabled,
		})
		currentSpec := grantToProposedSpec(*grant)
		nextDigest := ComputeExecutionGrantScopeDigest(currentSpec, nextBindings)

		// CRITICAL INVARIANT: adding an OIDC trust binding on an approved Grant touching external locked services MUST stage re-approval!
		now := time.Now().UTC()
		approvalEval, err := evaluateGrantServiceApprovals(ctx, deps.Store, actor, &currentSpec, nextBindings, now)
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "grant_oidc_binding_add", err)
			return
		}
		for i := range approvalEval.Approvals {
			approvalEval.Approvals[i].ScopeDigest = nextDigest
		}

		if grant.ApprovalStatus == store.ExecutionGrantApproved && approvalEval.PendingCount > 0 {
			stagedSpec := currentSpec
			stagedSpec.AddOIDCBinding = &bindingParams
			cr, stageErr := grantStore.StageExecutionGrantChange(ctx, store.StageExecutionGrantChangeParams{
				GrantID:             grant.ID,
				BaseGrantRev:        grant.GrantRev,
				ProposedSpec:        stagedSpec,
				ProposedScopeDigest: nextDigest,
				RequestedBySubject:  optionalActorID(actor.SubjectID),
				Approvals:           approvalEval.Approvals,
			})
			if stageErr != nil {
				writeExecutionGrantWriteError(w, ctx, span, "grant_oidc_binding_add", stageErr)
				return
			}
			span.SetAttributes(attribute.String("outcome", "staged"), attribute.String("grant.change_request_id", cr.ID.String()))
			writeJSONStatus(w, http.StatusAccepted, map[string]any{
				"status":         "pending_approval",
				"staged":         true,
				"grant":          grant,
				"change_request": cr,
			})
			return
		}

		// Reset pending approvals if modifying a pending Grant so teams always approve the latest trust bindings.
		resetPending := grant.ApprovalStatus == store.ExecutionGrantPendingApproval
		createdBinding, updatedGrant, err := grantStore.AddGrantOIDCBinding(ctx, grant.ID, bindingParams, nextDigest, resetPending)
		if err != nil {
			writeExecutionGrantWriteError(w, ctx, span, "grant_oidc_binding_add", err)
			return
		}
		// Refresh GrantStateCache revision fence after bumping grant_rev.
		if deps.Broadcaster != nil {
			deps.Broadcaster.InvalidateGrant(ctx, updatedGrant.ID, updatedGrant.GrantRev, false)
		}
		span.SetAttributes(attribute.String("outcome", "created"), attribute.String("grant.oidc_binding_id", createdBinding.ID.String()))
		writeJSONStatus(w, http.StatusCreated, map[string]any{"binding": createdBinding, "grant": updatedGrant})
	}
}

// DeleteGrantOIDCBindingHandler removes an OIDC trust binding (strict narrowing), bumps grant_rev, and invalidates older tokens.
func DeleteGrantOIDCBindingHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.grant_oidc_bindings.delete")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		if _, err := controlActorAccount(ctx); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to remove an OIDC trust binding.", "Log in or provide a valid Fused credential.", "grant_oidc_binding_delete", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.", "Retry after Engine storage recovers.", "grant_oidc_binding_delete", "", "not_committed", "")
			return
		}

		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		grant, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant IDs or names.", "grant_oidc_binding_delete", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_oidc_binding_delete_failed", "The Engine could not load the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "grant_oidc_binding_delete", "", "not_committed", "")
			return
		}

		bindingID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "binding_id")))
		if err != nil || bindingID == uuid.Nil {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_binding_id", "The OIDC binding ID is not a valid UUID.", "Use a binding ID from GET /v1/grants/{id}.", "grant_oidc_binding_delete", "", "not_committed", "")
			return
		}

		remaining := make([]store.GrantOIDCBinding, 0, len(grant.OIDCBindings))
		found := false
		for _, b := range grant.OIDCBindings {
			if b.ID == bindingID {
				found = true
				continue
			}
			remaining = append(remaining, b)
		}
		if !found {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "grant_oidc_binding_not_found", "The requested OIDC trust binding was not found on this Grant.", "Refresh GET /v1/grants/{id} before retrying.", "grant_oidc_binding_delete", "", "not_committed", "")
			return
		}

		newDigest := ComputeExecutionGrantScopeDigest(grantToProposedSpec(*grant), remaining)
		newRev, err := grantStore.DeleteGrantOIDCBinding(ctx, grant.ID, bindingID, newDigest)
		if errors.Is(err, store.ErrGrantOIDCBindingNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "grant_oidc_binding_not_found", "The requested OIDC trust binding was not found on this Grant.", "Refresh GET /v1/grants/{id} before retrying.", "grant_oidc_binding_delete", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_oidc_binding_delete_failed", "The Engine could not remove the OIDC trust binding.", "Retry and inspect Engine logs if the issue persists.", "grant_oidc_binding_delete", "", "unknown", "")
			return
		}

		// Removing an OIDC trust binding bumps grant_rev so tokens minted via the removed binding are invalidated immediately.
		if deps.Broadcaster != nil {
			deps.Broadcaster.InvalidateGrant(ctx, grant.ID, newRev, false)
		}
		span.SetAttributes(attribute.String("outcome", "deleted"), attribute.Int64("grant.rev", newRev))
		w.WriteHeader(http.StatusNoContent)
	}
}

// CreateGrantStaticTokenHandler mints one static opaque Execution Token ("fused-tok-...") strictly under an approved Execution Grant
// with allow_static_tokens = true, inheriting the Grant's principal, grant_id, grant_rev, buckets, and quotas with optional monotonic narrowing.
func CreateGrantStaticTokenHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_grants.create_static_token")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		// Minting Grant-backed static tokens requires an authenticated control-plane actor.
		if !ok {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to create a static token under an Execution Grant.", "Log in or provide a valid Fused credential.", "grant_static_token_create", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		tokenRepo := executionTokenRepo(deps.Store)
		// Fail closed when either Grant or token persistence is unavailable.
		if grantStore == nil || tokenRepo == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_token_store_unavailable", "Execution Grant or token storage is unavailable.", "Retry after Engine storage recovers.", "grant_static_token_create", "", "not_committed", "")
			return
		}

		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		grant, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant names or IDs.", "grant_static_token_create", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_static_token_create_failed", "The Engine could not load the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "grant_static_token_create", "", "not_committed", "")
			return
		}

		// Defense-in-depth RBAC: enforce token.manage plus bucket.use / bucket.webhooks.subscribe on all Grant buckets.
		if !actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionTokenManage) {
			accesscontrol.WriteAuthorizationMutationError(w, &accesscontrol.PermissionDeniedError{
				Missing: []accesscontrol.Requirement{{
					Permission: accesscontrol.PermissionTokenManage,
					Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
				}},
			}, "authorization", "", "not_committed", ctx)
			return
		}
		if authzErr := authorizeExecutionGrantBuckets(ctx, actor, grant.DefaultBucketID, grant.ServiceBuckets, grant.WebhookBuckets); authzErr != nil {
			accesscontrol.WriteAuthorizationMutationError(w, authzErr, "authorization", "", "not_committed", ctx)
			return
		}

		// Fail closed whenever the Execution Grant is not approved and active.
		if grant.ApprovalStatus != store.ExecutionGrantApproved || grant.RevokedAt != nil {
			writeControlAPIMutationError(w, ctx, http.StatusForbidden, "grant_not_approved", "This Execution Grant is not approved and active.", "Complete all required owning-team approvals before issuing static tokens.", "grant_static_token_create", "", "not_committed", "")
			return
		}
		// Fail closed whenever static token issuance is disabled on this Execution Grant.
		if !grant.AllowStaticTokens {
			writeControlAPIMutationError(w, ctx, http.StatusForbidden, "grant_static_tokens_disabled", "Static tokens are disabled on this Execution Grant.", "Enable allow_static_tokens on the Grant or use short-lived OIDC token exchange.", "grant_static_token_create", "", "not_committed", "")
			return
		}
		// Defense-in-depth: static tokens carry no verified end-user actor_token and must never bypass actor_mode=required.
		if grant.ActorMode == store.ExecutionGrantActorRequired {
			writeControlAPIMutationError(w, ctx, http.StatusForbidden, "grant_actor_required", "Static tokens cannot be issued for an Execution Grant with actor_mode=required.", "Use OIDC token exchange with a verified end-user actor_token instead.", "grant_static_token_create", "", "not_committed", "")
			return
		}

		var payload GrantStaticTokenCreateRequest
		// Strictly decode one bounded JSON payload without unknown fields.
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxExecutionTokenBodyBytes), &payload); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_execution_token_request", "The static token request body is invalid.", "Provide a non-empty name and valid optional narrowing parameters.", "grant_static_token_create", "", "not_committed", "")
			return
		}

		now := time.Now().UTC()
		rootTok, bindings, status, errCode, errMsg := buildGrantStaticTokenFromRequest(ctx, tokenRepo, *grant, actor, payload, now)
		if status != http.StatusOK {
			span.SetStatus(codes.Error, errCode)
			writeControlAPIMutationError(w, ctx, status, errCode, errMsg, "Ensure requested operations, events, transports, pins, delegation, bindings, and quotas stay within the approved Execution Grant.", "grant_static_token_create", "", "not_committed", "")
			return
		}

		plaintext, tokenHash, err := auth.NewRootExecutionToken()
		// Abort if CSPRNG token generation fails.
		if err != nil {
			slog.ErrorContext(ctx, "failed to generate grant static execution token", slog.String("error_code", "grant_static_token_generate_failed"))
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_static_token_create_failed", "The Engine could not generate the static execution token.", "Retry and inspect Engine logs if the issue persists.", "grant_static_token_create", "", "not_committed", "")
			return
		}

		stored, err := tokenRepo.CreateRootToken(ctx, store.ExecutionTokenIssue{
			Token:     rootTok,
			TokenHash: tokenHash,
			Bindings:  bindings,
		})
		if err != nil {
			writeGrantStaticTokenPersistError(w, ctx, span, err)
			return
		}

		span.SetAttributes(
			attribute.String("outcome", "created"),
			attribute.String("grant.id", grant.ID.String()),
			attribute.Int64("grant.rev", grant.GrantRev),
			attribute.String("token.binding_mode", string(stored.BindingMode)),
			attribute.Int("token.binding_count", len(bindings)),
		)
		setOneTimeSecretResponseHeaders(w)
		writeJSONStatus(w, http.StatusCreated, projectExecutionTokenResponse(*stored, bindings, plaintext))
	}
}

// buildGrantStaticTokenFromRequest validates optional static-token narrowing against the approved Grant
// projected as a virtual parent and builds the root ExecutionToken + bindings ready for persistence.
func buildGrantStaticTokenFromRequest(
	ctx context.Context,
	tokenRepo store.ExecutionTokenRepository,
	grant store.ExecutionGrant,
	actor accesscontrol.Actor,
	req GrantStaticTokenCreateRequest,
	now time.Time,
) (store.ExecutionToken, []store.ExecutionTokenBinding, int, string, string) {
	name := strings.TrimSpace(req.Name)
	// Every static token requires a non-empty audit name.
	if name == "" {
		return store.ExecutionToken{}, nil, http.StatusBadRequest, "invalid_execution_token_request", "A non-empty static token name is required."
	}

	// Validate optional delegation narrowing strictly against the Grant's delegation policy.
	canDelegate := grant.CanDelegate
	if req.CanDelegate != nil {
		// Static tokens cannot enable delegation when the backing Grant disables can_delegate.
		if *req.CanDelegate && !grant.CanDelegate {
			return store.ExecutionToken{}, nil, http.StatusForbidden, "token_narrowing_violation", "Static token cannot enable delegation when the backing Execution Grant disables can_delegate."
		}
		canDelegate = *req.CanDelegate
	}
	var maxChildTTL *int
	if req.MaxChildTTLSec != nil {
		// Reject invalid or non-delegable max_child_ttl_sec settings fail-closed.
		if *req.MaxChildTTLSec <= 0 {
			return store.ExecutionToken{}, nil, http.StatusBadRequest, "invalid_execution_token_request", "max_child_ttl_sec must be positive."
		}
		if !canDelegate {
			return store.ExecutionToken{}, nil, http.StatusBadRequest, "invalid_execution_token_request", "max_child_ttl_sec requires can_delegate to be enabled."
		}
		if (grant.MaxChildTTLSec != nil && *req.MaxChildTTLSec > *grant.MaxChildTTLSec) || *req.MaxChildTTLSec > grant.MaxTTLSec {
			return store.ExecutionToken{}, nil, http.StatusForbidden, "token_narrowing_violation", "Requested max_child_ttl_sec exceeds the backing Execution Grant ceiling."
		}
		copied := *req.MaxChildTTLSec
		maxChildTTL = &copied
	} else if canDelegate && grant.MaxChildTTLSec != nil {
		copied := *grant.MaxChildTTLSec
		maxChildTTL = &copied
	}

	expiresIn, err := tokenExpiryDuration(req.ExpiresIn)
	// Reject non-positive or overflow-prone relative expirations before narrowing checks.
	if err != nil {
		return store.ExecutionToken{}, nil, http.StatusBadRequest, "invalid_execution_token_request", "The requested expires_in value is invalid."
	}

	parentTok := auth.ProjectGrantToStaticParentToken(grant)
	parentFixed := make([]store.ExecutionTokenBinding, 0, len(grant.FixedBindings))
	for _, b := range grant.FixedBindings {
		parentFixed = append(parentFixed, b.ToExecutionTokenBinding())
	}

	// Default every omitted narrowing field to the full approved Execution Grant scope.
	reqAllow := grant.AllowedOperations
	if req.Allow != nil {
		reqAllow = req.Allow
	}
	reqEvents := grant.AllowedEvents
	if req.Events != nil {
		reqEvents = req.Events
	}
	reqTransports := grant.AllowedTransports
	if req.Transports != nil {
		reqTransports = req.Transports
	}

	narrowReq := auth.SubstituteNarrowingRequest{
		Name:             name,
		Allow:            reqAllow,
		Events:           reqEvents,
		Transports:       reqTransports,
		VersionPins:      req.VersionPins,
		BindingMode:      req.BindingMode,
		CanDelegate:      false,
		ExpiresIn:        expiresIn,
		ExpiresAt:        req.ExpiresAt,
		RateLimitRPM:     req.RateLimitRPM,
		ConcurrencyLimit: req.ConcurrencyLimit,
	}

	// Enforce scope, pins, events, transports, expiry, and quotas purely in memory before resolving any bindings.
	scope, err := auth.ValidateSubstituteScopeAndLimits(parentTok, narrowReq, now)
	if err != nil {
		if errors.Is(err, auth.ErrNarrowingViolation) {
			return store.ExecutionToken{}, nil, http.StatusForbidden, "token_narrowing_violation", "Static token scope, pins, transports, or limits cannot widen the backing Execution Grant."
		}
		return store.ExecutionToken{}, nil, http.StatusBadRequest, "invalid_execution_token_request", "The requested static token narrowing parameters are invalid."
	}

	// Resolve optional fixed bindings strictly inside the Grant's authorized services and outbound buckets.
	var resolvedBindings []store.ExecutionTokenBinding
	if len(req.Bindings) > 0 || grant.BindingMode == store.ExecutionTokenBindingFixed {
		virtualParentIdentity, idErr := auth.BuildExecutionTokenIdentity(&store.AuthorizedExecutionToken{
			Token:    parentTok,
			Bindings: parentFixed,
		}, now)
		if idErr != nil {
			return store.ExecutionToken{}, nil, http.StatusInternalServerError, "grant_static_token_create_failed", "The Engine could not evaluate Grant bindings."
		}
		resolvedBindings, err = resolveSubstituteBindingInputs(ctx, tokenRepo, virtualParentIdentity, scope, req.BindingMode, req.Bindings)
		if err != nil {
			if errors.Is(err, auth.ErrNarrowingViolation) {
				return store.ExecutionToken{}, nil, http.StatusForbidden, "token_narrowing_violation", "Static token bindings cannot widen or probe connections outside the backing Execution Grant."
			}
			return store.ExecutionToken{}, nil, http.StatusBadRequest, "invalid_token_binding", "One or more fixed end-user bindings could not be resolved in the Grant's bound buckets."
		}
	}
	narrowReq.Bindings = resolvedBindings

	narrowed, err := auth.ValidateSubstituteNarrowing(parentTok, parentFixed, narrowReq, now)
	if err != nil {
		if errors.Is(err, auth.ErrNarrowingViolation) {
			return store.ExecutionToken{}, nil, http.StatusForbidden, "token_narrowing_violation", "Static token parameters cannot widen the backing Execution Grant."
		}
		return store.ExecutionToken{}, nil, http.StatusBadRequest, "invalid_execution_token_request", "The requested static token parameters are invalid."
	}

	grantIDCopy := grant.ID
	grantRevCopy := grant.GrantRev
	rootTok := narrowed.Token
	// Static tokens issued under a Grant are root tokens (ParentTokenID == nil) linked via GrantID + GrantRev.
	rootTok.ParentTokenID = nil
	rootTok.GrantID = &grantIDCopy
	rootTok.GrantRev = &grantRevCopy
	rootTok.PrincipalID = grant.PrincipalID
	rootTok.CanDelegate = canDelegate
	rootTok.MaxChildTTLSec = maxChildTTL
	rootTok.IssuedBySubject = optionalActorID(actor.SubjectID)
	return rootTok, narrowed.Bindings, http.StatusOK, "", ""
}

// writeGrantStaticTokenPersistError maps store-level TOCTOU and persistence errors from CreateRootToken onto stable HTTP errors.
func writeGrantStaticTokenPersistError(w http.ResponseWriter, ctx context.Context, span interface{ SetStatus(codes.Code, string) }, err error) {
	// Distinguish Grant state transitions detected under FOR SHARE from structural or storage failures.
	switch {
	case errors.Is(err, store.ErrExecutionGrantNotFound):
		span.SetStatus(codes.Error, "not_found")
		writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for active Grants.", "grant_static_token_create", "", "not_committed", "")
	case errors.Is(err, store.ErrExecutionTokenGrantNotApproved):
		span.SetStatus(codes.Error, "grant_not_approved")
		writeControlAPIMutationError(w, ctx, http.StatusForbidden, "grant_not_approved", "This Execution Grant is not approved and active.", "Complete required team approvals before issuing static tokens.", "grant_static_token_create", "", "not_committed", "")
	case errors.Is(err, store.ErrExecutionTokenGrantStaticDisabled):
		span.SetStatus(codes.Error, "grant_static_tokens_disabled")
		writeControlAPIMutationError(w, ctx, http.StatusForbidden, "grant_static_tokens_disabled", "Static tokens are disabled on this Execution Grant.", "Enable allow_static_tokens on the Grant or use short-lived OIDC exchange.", "grant_static_token_create", "", "not_committed", "")
	case errors.Is(err, store.ErrExecutionGrantConflict):
		span.SetStatus(codes.Error, "conflict")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_conflict", "The Execution Grant revision changed while creating the static token.", "Retry the request against the latest Grant revision.", "grant_static_token_create", "", "not_committed", "")
	case errors.Is(err, store.ErrExecutionTokenBindingInvalid):
		span.SetStatus(codes.Error, "invalid_binding")
		writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_token_binding", "One or more fixed end-user bindings are invalid or unavailable.", "Verify each connection exists in the Grant's bound bucket.", "grant_static_token_create", "", "not_committed", "")
	case errors.Is(err, store.ErrExecutionTokenInvalid):
		span.SetStatus(codes.Error, "invalid")
		writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_execution_token_request", "The static execution token parameters are invalid.", "Check token name, scope, bindings, and positive limits.", "grant_static_token_create", "", "not_committed", "")
	default:
		span.SetStatus(codes.Error, "failed")
		slog.ErrorContext(ctx, "failed to create grant static execution token", slog.String("error_code", "grant_static_token_create_failed"))
		writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_static_token_create_failed", "The Engine could not create the static execution token.", "Inspect GET /v1/grants/{id}/tokens before retrying.", "grant_static_token_create", "", "unknown", "")
	}
}

// DecideGrantServiceApprovalHandler lets an active member of a locked service's or Capability App's owning team
// approve or reject a Grant or staged change request, supporting both path-targeted and ergonomic optional-target routes.
func DecideGrantServiceApprovalHandler(deps ExecutionGrantControlDeps, approve bool) http.HandlerFunc {
	action := "grant_service_approval_reject"
	if approve {
		action = "grant_service_approval_approve"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api."+action)
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to decide a Grant approval.", "Log in or provide a valid Fused credential.", action, "", "not_committed", "")
			return
		}
		// Bootstrap admin is never a member of user-managed teams and cannot bypass owning-team approval.
		if actor.Kind == accesscontrol.SubjectBootstrap || actor.SubjectID == uuid.Nil {
			writeControlAPIMutationError(w, ctx, http.StatusForbidden, "team_membership_required", "Only an active member of an owning team may approve or reject this Grant.", "Authenticate as an active member of the owning team.", action, "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.", "Retry after Engine storage recovers.", action, "", "not_committed", "")
			return
		}

		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		grant, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant IDs or names.", action, "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, action+"_failed", "The Engine could not resolve the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", action, "", "not_committed", "")
			return
		}

		var body GrantApprovalDecisionRequest
		if r.Body != nil {
			if err := decodeStrictEmptyOrJSON(http.MaxBytesReader(w, r.Body, maxExecutionGrantBodyBytes), &body); err != nil {
				writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_approval_decision", "The approval decision request body is invalid.", "Provide optional service, app, team, change_request_id, and reason fields.", action, "", "not_committed", "")
				return
			}
		}
		var changeReqID *uuid.UUID
		if strings.TrimSpace(body.ChangeRequestID) != "" {
			parsed, pErr := uuid.Parse(strings.TrimSpace(body.ChangeRequestID))
			if pErr != nil || parsed == uuid.Nil {
				writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_change_request_id", "change_request_id must be a valid UUID.", "Use a pending change_request_id from GET /v1/grants/{id}/approvals.", action, "", "not_committed", "")
				return
			}
			changeReqID = &parsed
		}

		serviceID, appFamilyID, teamID, targetStatus, targetCode, targetMsg := resolveGrantApprovalActionTarget(
			ctx, deps.Store, actor, *grant, chi.URLParam(r, "service_id"), body, changeReqID, false,
		)
		if targetStatus != http.StatusOK {
			span.SetStatus(codes.Error, targetCode)
			writeControlAPIMutationError(w, ctx, targetStatus, targetCode, targetMsg, "Inspect GET /v1/grants/{id}/approvals or specify service, app, or team.", action, "", "not_committed", "")
			return
		}

		updatedGrant, updatedCR, revBumped, err := grantStore.DecideGrantServiceApproval(ctx, store.DecideGrantServiceApprovalParams{
			GrantID:         grant.ID,
			ServiceID:       serviceID,
			AppFamilyID:     appFamilyID,
			TeamID:          teamID,
			ChangeRequestID: changeReqID,
			ActorSubjectID:  actor.SubjectID,
			Approve:         approve,
			Reason:          strings.TrimSpace(body.Reason),
			ResolveDependencies: func(depCtx context.Context, allowedOps, allowedEvents []string, versionPins map[string]string) ([]uuid.UUID, []uuid.UUID, error) {
				// Re-resolve direct + transitive workspace service and Capability App dependencies inside the locked TX to detect owner drift.
				return resolveGrantDependencyIDs(depCtx, deps.Store, actor.AccountID, allowedOps, allowedEvents, versionPins)
			},
		})
		if err != nil {
			writeGrantApprovalDecisionError(w, ctx, span, action, err)
			return
		}

		// When a staged change request promoted atomically to grant_rev+1, notify local cache and peers cleanly.
		if revBumped && deps.Broadcaster != nil {
			deps.Broadcaster.InvalidateGrant(ctx, updatedGrant.ID, updatedGrant.GrantRev, false)
		}
		span.SetAttributes(
			attribute.String("outcome", "decided"),
			attribute.Bool("grant.rev_bumped", revBumped),
			attribute.String("grant.approval_status", string(updatedGrant.ApprovalStatus)),
		)
		resp := map[string]any{"grant": updatedGrant}
		if updatedCR != nil {
			resp["change_request"] = updatedCR
		}
		writeJSONStatus(w, http.StatusOK, resp)
	}
}

// RevokeGrantServiceApprovalHandler withdraws owning-team approval for a locked service, Capability App, or owning team,
// revokes the Grant, bumps grant_rev, and SYNCHRONOUSLY kills all live minted JWTs, static tokens, /mcp sessions, and SSE streams.
func RevokeGrantServiceApprovalHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.grant_service_approval_revoke")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to revoke a Grant approval.", "Log in or provide a valid Fused credential.", "grant_service_approval_revoke", "", "not_committed", "")
			return
		}
		// Only an active member of an owning team can withdraw team approval.
		if actor.Kind == accesscontrol.SubjectBootstrap || actor.SubjectID == uuid.Nil {
			writeControlAPIMutationError(w, ctx, http.StatusForbidden, "team_membership_required", "Only an active member of an owning team may revoke approval.", "Authenticate as an active member of the owning team.", "grant_service_approval_revoke", "", "not_committed", "")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.", "Retry after Engine storage recovers.", "grant_service_approval_revoke", "", "not_committed", "")
			return
		}

		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		grant, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant IDs or names.", "grant_service_approval_revoke", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "grant_service_approval_revoke_failed", "The Engine could not resolve the Execution Grant.", "Retry and inspect Engine logs if the issue persists.", "grant_service_approval_revoke", "", "not_committed", "")
			return
		}

		var body GrantApprovalDecisionRequest
		if r.Body != nil {
			if err := decodeStrictEmptyOrJSON(http.MaxBytesReader(w, r.Body, maxExecutionGrantBodyBytes), &body); err != nil {
				writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_approval_decision", "The revoke request body is invalid.", "Provide optional service, app, team, and reason fields.", "grant_service_approval_revoke", "", "not_committed", "")
				return
			}
		}

		serviceID, appFamilyID, teamID, targetStatus, targetCode, targetMsg := resolveGrantApprovalActionTarget(
			ctx, deps.Store, actor, *grant, chi.URLParam(r, "service_id"), body, nil, true,
		)
		if targetStatus != http.StatusOK {
			span.SetStatus(codes.Error, targetCode)
			writeControlAPIMutationError(w, ctx, targetStatus, targetCode, targetMsg, "Inspect GET /v1/grants/{id}/approvals or specify service, app, or team.", "grant_service_approval_revoke", "", "not_committed", "")
			return
		}

		// Resolve direct + transitive service and Capability App IDs against the FOR UPDATE locked Grant
		// so unrelated owning teams can never revoke a Grant that does not depend on their resources.
		resolveDeps := func(depCtx context.Context, lockedGrant store.ExecutionGrant) ([]uuid.UUID, []uuid.UUID, error) {
			return resolveGrantDependencyIDs(depCtx, deps.Store, actor.AccountID, lockedGrant.AllowedOperations, lockedGrant.AllowedEvents, lockedGrant.VersionPins)
		}

		revokedGrant, err := grantStore.RevokeGrantServiceApproval(ctx, store.RevokeGrantApprovalParams{
			GrantID:             grant.ID,
			ServiceID:           serviceID,
			AppFamilyID:         appFamilyID,
			TeamID:              teamID,
			ActorSubjectID:      actor.SubjectID,
			Reason:              strings.TrimSpace(body.Reason),
			ResolveDependencies: resolveDeps,
		})
		if err != nil {
			writeGrantApprovalDecisionError(w, ctx, span, "grant_service_approval_revoke", err)
			return
		}

		// CRITICAL INVARIANT: synchronously kill local GrantStateCache, cached minted JWTs, static tokens, /mcp sessions,
		// and SSE streams AND broadcast JetStream ExecutionGrantInvalidatedEvent BEFORE returning HTTP 200!
		evicted := 0
		if deps.Broadcaster != nil {
			evicted = deps.Broadcaster.InvalidateGrant(ctx, revokedGrant.ID, revokedGrant.GrantRev, true)
		}
		span.SetAttributes(
			attribute.String("outcome", "revoked"),
			attribute.Int64("grant.rev", revokedGrant.GrantRev),
			attribute.Int("auth.runtime_entries_invalidated", evicted),
		)
		writeJSONStatus(w, http.StatusOK, map[string]any{"grant": revokedGrant})
	}
}

// DeveloperMintGrantTokenHandler mints a short-lived Ed25519 JWT for local development (`fused-cli auth mint --grant`)
// when allow_developer_mint is enabled and the caller holds token.manage, owns the Grant, or belongs to owner_team_id.
func DeveloperMintGrantTokenHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_grants.developer_mint")
		defer span.End()
		setOneTimeSecretResponseHeaders(w)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to mint a local developer runtime token.", "Run `fused-cli login` first.")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil || deps.KeyRing == nil {
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "token_mint_unavailable", "Execution Grant token minting is temporarily unavailable.", "Retry after Engine initializes its signing key ring.")
			return
		}

		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		grant, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant names or IDs.")
			return
		}
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_mint_failed", "The Engine could not load the Execution Grant.", "Retry and inspect Engine logs if the issue persists.")
			return
		}

		// Require approved, non-revoked Grant with explicit allow_developer_mint opt-in.
		if grant.ApprovalStatus != store.ExecutionGrantApproved || grant.RevokedAt != nil {
			writeControlAPIError(w, ctx, http.StatusForbidden, "grant_not_approved", "This Execution Grant is not approved and active.", "Complete required team approvals before minting tokens.")
			return
		}
		if !grant.AllowDeveloperMint {
			writeControlAPIError(w, ctx, http.StatusForbidden, "developer_mint_forbidden", "Developer token minting is disabled on this Execution Grant.", "Enable allow_developer_mint on a development Grant or use OIDC workload exchange.")
			return
		}
		// Developer minting issues actor-less JWTs and must fail closed when the Grant mandates a verified end-user actor_token.
		if grant.ActorMode == store.ExecutionGrantActorRequired {
			writeControlAPIError(w, ctx, http.StatusForbidden, "grant_actor_required", "Developer token minting is forbidden for an Execution Grant with actor_mode=required.", "Use OIDC token exchange with a verified end-user actor_token instead.")
			return
		}

		eligible, err := actorCanDeveloperMintGrant(ctx, deps.Store, actor, *grant)
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_mint_failed", "The Engine could not evaluate developer mint eligibility.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		if !eligible {
			writeControlAPIError(w, ctx, http.StatusForbidden, "developer_mint_forbidden", "You are not authorized to mint developer tokens for this Execution Grant.", "You must hold token.manage, own the Grant, or belong to its owner_team_id.")
			return
		}
		// Enforce bucket.use on outbound buckets and bucket.webhooks.subscribe on webhook-only buckets before minting a developer JWT.
		if authzErr := authorizeExecutionGrantBuckets(ctx, actor, grant.DefaultBucketID, grant.ServiceBuckets, grant.WebhookBuckets); authzErr != nil {
			accesscontrol.WriteAuthorizationError(w, authzErr, ctx)
			return
		}

		var req GrantDeveloperMintRequest
		if r.Body != nil {
			if err := decodeStrictEmptyOrJSON(http.MaxBytesReader(w, r.Body, maxExecutionGrantBodyBytes), &req); err != nil {
				writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_mint_request", "The developer mint request body is invalid.", "Provide valid optional narrowing fields.")
				return
			}
		}

		issuer := CanonicalEngineIssuer(ctx, deps.PublicURL)
		if issuer == "" {
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "engine_public_url_unconfigured", "Engine public URL is not configured for JWT minting.", "Configure FUSED_ENGINE_PUBLIC_URL.")
			return
		}

		subjectDigest := sha256.Sum256([]byte(canonicalControlActorKey(actor)))
		resp, status, errCode, errMsg := mintSignedJWTFromGrant(ctx, deps.Store, deps.KeyRing, issuer, *grant, mintGrantOptions{
			Subject:          "dev:sha256:" + hex.EncodeToString(subjectDigest[:8]),
			Name:             req.Name,
			Allow:            req.Allow,
			VersionPins:      req.VersionPins,
			Events:           req.Events,
			EventsSet:        req.Events != nil,
			Transports:       req.Transports,
			Bindings:         req.Bindings,
			ExpiresInSec:     req.ExpiresIn,
			RateLimitRPM:     req.RateLimitRPM,
			ConcurrencyLimit: req.ConcurrencyLimit,
			EffectiveMaxTTL:  grant.MaxTTLSec,
		}, time.Now().UTC())
		if status != http.StatusOK {
			writeRuntimeTokenError(w, status, errCode, errMsg)
			return
		}
		span.SetAttributes(attribute.String("outcome", "minted"), attribute.String("grant.id", grant.ID.String()), attribute.Int64("grant.rev", grant.GrantRev))
		writeJSONStatus(w, http.StatusOK, resp)
	}
}

// GetExecutionGrantCatalogHandler projects an Execution Grant's approved scope into the exact GET /v1/catalog response format.
func GetExecutionGrantCatalogHandler(deps ExecutionGrantControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_grants.catalog")
		defer span.End()

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeControlAPIError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to inspect a Grant catalog.", "Log in or provide a valid Fused credential.")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.", "Retry after Engine storage recovers.")
			return
		}
		ref := normalizeGrantRefParam(chi.URLParam(r, "grant_id"))
		grant, err := grantStore.GetExecutionGrant(ctx, ref)
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			writeControlAPIError(w, ctx, http.StatusNotFound, "execution_grant_not_found", "The requested Execution Grant was not found.", "Inspect GET /v1/grants for valid Grant IDs or names.")
			return
		}
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_catalog_failed", "The Engine could not load the Execution Grant.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		visible, err := actorCanViewGrant(ctx, deps.Store, actor, *grant)
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_catalog_failed", "The Engine could not verify Grant visibility.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		if !visible {
			writeControlAPIError(w, ctx, http.StatusForbidden, "execution_grant_forbidden", "You do not have permission to inspect this Grant's catalog.", "Request token.read or membership in an owning/approving team.")
			return
		}

		executor := deps.TokenExecutor
		// Fall back cleanly to a lightweight catalog-only executor if no shared runtime executor was injected.
		if executor == nil {
			resolver := sandbox.NewFlatCatalogResolver(deps.Store, actor.AccountID)
			executor = sandbox.NewTokenRuntimeExecutor(resolver, nil, nil, nil)
		}
		identity, err := buildGrantCatalogIdentity(*grant)
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "grant_catalog_failed", "The Engine could not project the Grant catalog scope.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		catalog, err := executor.Catalog(ctx, identity)
		if err != nil {
			span.SetStatus(codes.Error, "catalog_failed")
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "catalog_unavailable", "The Grant catalog could not be resolved.", "Retry after workspace services finish loading.")
			return
		}
		writeRESTExecutionJSON(w, http.StatusOK, catalog)
	}
}

// --- Shared Execution Grant Helpers (Scope Digest, Narrowing Check, Approvals, Visibility) ---

// ComputeExecutionGrantScopeDigest derives a canonical lowercase SHA-256 hex digest binding every
// capability, bucket, TTL, quota, actor policy, and OIDC trust binding on a Grant.
func ComputeExecutionGrantScopeDigest(spec store.ProposedGrantSpec, oidcBindings []store.GrantOIDCBinding) string {
	type kvPair struct {
		K string `json:"k"`
		V string `json:"v"`
	}
	type fixedPair struct {
		ServiceID        string `json:"s"`
		AuthName         string `json:"a"`
		AuthConnectionID string `json:"c"`
		ResourceID       string `json:"r,omitempty"`
	}
	type oidcTuple struct {
		ProviderID            string `json:"p"`
		Name                  string `json:"n"`
		Enabled               bool   `json:"e"`
		ClaimRules            string `json:"cr"`
		ActorProviderID       string `json:"ap,omitempty"`
		ActorExpectedAudience string `json:"aa,omitempty"`
		ActorClaimRules       string `json:"acr,omitempty"`
		ActorEndUserRefClaim  string `json:"ac"`
		MaxTTLOverrideSec     *int   `json:"ttl,omitempty"`
	}

	sortUUIDMap := func(m map[string]uuid.UUID) []kvPair {
		out := make([]kvPair, 0, len(m))
		for k, v := range m {
			out = append(out, kvPair{K: strings.ToLower(strings.TrimSpace(k)), V: v.String()})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].K < out[j].K })
		return out
	}
	sortStrMap := func(m map[string]string) []kvPair {
		out := make([]kvPair, 0, len(m))
		for k, v := range m {
			out = append(out, kvPair{K: strings.ToLower(strings.TrimSpace(k)), V: strings.TrimSpace(v)})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].K < out[j].K })
		return out
	}

	ops := append([]string(nil), spec.AllowedOperations...)
	sort.Strings(ops)
	events := append([]string(nil), spec.AllowedEvents...)
	sort.Strings(events)
	transports := append([]string(nil), spec.AllowedTransports...)
	sort.Strings(transports)

	fixed := make([]fixedPair, 0, len(spec.FixedBindings))
	for _, b := range spec.FixedBindings {
		res := ""
		if b.ResourceID != nil && *b.ResourceID != uuid.Nil {
			res = b.ResourceID.String()
		}
		fixed = append(fixed, fixedPair{
			ServiceID:        b.ServiceID.String(),
			AuthName:         b.AuthName,
			AuthConnectionID: b.AuthConnectionID.String(),
			ResourceID:       res,
		})
	}
	sort.Slice(fixed, func(i, j int) bool {
		if fixed[i].ServiceID != fixed[j].ServiceID {
			return fixed[i].ServiceID < fixed[j].ServiceID
		}
		return fixed[i].AuthName < fixed[j].AuthName
	})

	bindings := make([]oidcTuple, 0, len(oidcBindings))
	for _, b := range oidcBindings {
		apID := ""
		if b.ActorProviderID != nil && *b.ActorProviderID != uuid.Nil {
			apID = b.ActorProviderID.String()
		}
		bindings = append(bindings, oidcTuple{
			ProviderID:            b.OIDCProviderID.String(),
			Name:                  strings.TrimSpace(b.Name),
			Enabled:               b.Enabled,
			ClaimRules:            canonicalJSONBytes(b.ClaimRules),
			ActorProviderID:       apID,
			ActorExpectedAudience: strings.TrimSpace(b.ActorExpectedAudience),
			ActorClaimRules:       canonicalJSONBytes(b.ActorClaimRules),
			ActorEndUserRefClaim:  strings.TrimSpace(b.ActorEndUserRefClaim),
			MaxTTLOverrideSec:     b.MaxTTLOverrideSec,
		})
	}
	sort.Slice(bindings, func(i, j int) bool {
		if bindings[i].ProviderID != bindings[j].ProviderID {
			return bindings[i].ProviderID < bindings[j].ProviderID
		}
		return bindings[i].Name < bindings[j].Name
	})

	defaultBucket := ""
	if spec.DefaultBucketID != nil && *spec.DefaultBucketID != uuid.Nil {
		defaultBucket = spec.DefaultBucketID.String()
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		DefaultBucket      string                          `json:"default_bucket,omitempty"`
		ServiceBuckets     []kvPair                        `json:"service_buckets,omitempty"`
		WebhookBuckets     []kvPair                        `json:"webhook_buckets,omitempty"`
		AllowedOperations  []string                        `json:"allowed_operations"`
		VersionPins        []kvPair                        `json:"version_pins,omitempty"`
		AllowedEvents      []string                        `json:"allowed_events"`
		AllowedTransports  []string                        `json:"allowed_transports"`
		BindingMode        store.ExecutionTokenBindingMode `json:"binding_mode"`
		FixedBindings      []fixedPair                     `json:"fixed_bindings,omitempty"`
		ActorMode          store.ExecutionGrantActorMode   `json:"actor_mode"`
		DefaultTTLSec      int                             `json:"default_ttl_sec"`
		MaxTTLSec          int                             `json:"max_ttl_sec"`
		CapTTLToSubjectExp bool                            `json:"cap_ttl_to_subject_exp"`
		AllowStaticTokens  bool                            `json:"allow_static_tokens"`
		AllowDeveloperMint bool                            `json:"allow_developer_mint"`
		CanDelegate        bool                            `json:"can_delegate"`
		MaxChildTTLSec     *int                            `json:"max_child_ttl_sec,omitempty"`
		RateLimitRPM       *int                            `json:"rate_limit_rpm,omitempty"`
		ConcurrencyLimit   *int                            `json:"concurrency_limit,omitempty"`
		OIDCBindings       []oidcTuple                     `json:"oidc_bindings,omitempty"`
	}{
		DefaultBucket:      defaultBucket,
		ServiceBuckets:     sortUUIDMap(spec.ServiceBuckets),
		WebhookBuckets:     sortUUIDMap(spec.WebhookBuckets),
		AllowedOperations:  ops,
		VersionPins:        sortStrMap(spec.VersionPins),
		AllowedEvents:      events,
		AllowedTransports:  transports,
		BindingMode:        spec.BindingMode,
		FixedBindings:      fixed,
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
		OIDCBindings:       bindings,
	})
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

// canonicalJSONBytes normalizes raw JSON bytes so semantically identical JSON produces identical digests.
func canonicalJSONBytes(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var parsed any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return string(trimmed)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(parsed); err != nil {
		return string(trimmed)
	}
	return strings.TrimSpace(buf.String())
}

// isPureExecutionGrantNarrowing returns true iff next strictly preserves or tightens every authority dimension of current.
func isPureExecutionGrantNarrowing(current store.ExecutionGrant, next store.ProposedGrantSpec, now time.Time) bool {
	// Loosening actor_mode (e.g. required -> optional or optional -> none) is always a widening diff.
	if actorModeStrictness(next.ActorMode) < actorModeStrictness(current.ActorMode) {
		return false
	}
	// Raising default or maximum minted JWT lifetimes widens exposure.
	if next.DefaultTTLSec > current.DefaultTTLSec || next.MaxTTLSec > current.MaxTTLSec {
		return false
	}
	// Loosening boolean security restrictions (subject-exp cap, static tokens, dev mint, delegation) is always widening.
	if (current.CapTTLToSubjectExp && !next.CapTTLToSubjectExp) ||
		(!current.AllowStaticTokens && next.AllowStaticTokens) ||
		(!current.AllowDeveloperMint && next.AllowDeveloperMint) ||
		(!current.CanDelegate && next.CanDelegate) {
		return false
	}
	// Raising or removing rate, concurrency, or child-TTL ceilings is widening.
	if optionalCeilingWidens(current.RateLimitRPM, next.RateLimitRPM) ||
		optionalCeilingWidens(current.ConcurrencyLimit, next.ConcurrencyLimit) ||
		optionalCeilingWidens(current.MaxChildTTLSec, next.MaxChildTTLSec) {
		return false
	}

	// Reuse auth.ValidateSubstituteNarrowing to check operations, events, version pins, buckets, transports, and fixed bindings.
	parentExp := now.Add(time.Duration(current.MaxTTLSec) * time.Second).UTC()
	parentTok := auth.ProjectGrantToVirtualParentToken(current, parentExp)
	parentFixed := make([]store.ExecutionTokenBinding, 0, len(current.FixedBindings))
	for _, b := range current.FixedBindings {
		parentFixed = append(parentFixed, b.ToExecutionTokenBinding())
	}
	nextFixed := make([]store.ExecutionTokenBinding, 0, len(next.FixedBindings))
	for _, b := range next.FixedBindings {
		nextFixed = append(nextFixed, b.ToExecutionTokenBinding())
	}
	// Preserve empty-vs-nil distinction for fixed bindings when next is fixed.
	var reqBindings []store.ExecutionTokenBinding
	if next.BindingMode == store.ExecutionTokenBindingFixed {
		reqBindings = nextFixed
	}

	// Binding-mode downgrade (fixed -> dynamic) or stripping any existing fixed connection binding is always widening.
	if current.BindingMode == store.ExecutionTokenBindingFixed || len(current.FixedBindings) > 0 {
		if next.BindingMode != store.ExecutionTokenBindingFixed {
			return false
		}
		if !fixedBindingsPreserveExisting(current.FixedBindings, next.FixedBindings) {
			return false
		}
	}

	req := auth.SubstituteNarrowingRequest{
		Name:             current.Name,
		Allow:            next.AllowedOperations,
		VersionPins:      next.VersionPins,
		Events:           next.AllowedEvents,
		Transports:       next.AllowedTransports,
		DefaultBucketID:  next.DefaultBucketID,
		ServiceBuckets:   next.ServiceBuckets,
		WebhookBuckets:   next.WebhookBuckets,
		BindingMode:      next.BindingMode,
		Bindings:         reqBindings,
		CanDelegate:      false,
		ExpiresAt:        &parentExp,
		RateLimitRPM:     next.RateLimitRPM,
		ConcurrencyLimit: next.ConcurrencyLimit,
	}
	validated, err := auth.ValidateSubstituteNarrowing(parentTok, parentFixed, req, now)
	if err != nil {
		return false
	}
	// ValidateSubstituteNarrowing auto-inherits omitted parent version pins into validated.Token.VersionPins;
	// verify next.VersionPins explicitly preserves every required pin (direct and transitive) so PUT can NEVER strip a pin.
	nextPins, err := auth.NormalizeVersionPins(next.VersionPins)
	if err != nil {
		return false
	}
	for target, requiredPin := range validated.Token.VersionPins {
		if actualPin, ok := nextPins[target]; !ok || actualPin != requiredPin {
			return false
		}
	}
	return true
}

// fixedBindingsPreserveExisting reports whether next retains every fixed connection pin from current without widening resource_id.
func fixedBindingsPreserveExisting(current, next []store.GrantFixedBinding) bool {
	type bindingKey struct {
		serviceID uuid.UUID
		authName  string
	}
	nextByKey := make(map[bindingKey]store.GrantFixedBinding, len(next))
	for _, b := range next {
		nextByKey[bindingKey{serviceID: b.ServiceID, authName: strings.TrimSpace(b.AuthName)}] = b
	}
	for _, cur := range current {
		nxt, exists := nextByKey[bindingKey{serviceID: cur.ServiceID, authName: strings.TrimSpace(cur.AuthName)}]
		// Dropping or switching an existing fixed connection pin widens binding authority.
		if !exists || nxt.AuthConnectionID != cur.AuthConnectionID {
			return false
		}
		// Dropping or changing a previously pinned resource_id widens resource authority.
		if cur.ResourceID != nil && *cur.ResourceID != uuid.Nil {
			if nxt.ResourceID == nil || *nxt.ResourceID != *cur.ResourceID {
				return false
			}
		}
	}
	return true
}

// authorizeExecutionGrantBuckets enforces bucket.use on outbound buckets and bucket.webhooks.subscribe on webhook-only buckets
// matching POST /v1/tokens and POST /v1/token-requests/{id}/claim.
func authorizeExecutionGrantBuckets(
	ctx context.Context,
	actor accesscontrol.Actor,
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	webhookBuckets map[string]uuid.UUID,
) error {
	outbound := make(map[uuid.UUID]struct{})
	// Require bucket.use on default_bucket_id when set.
	if defaultBucketID != nil && *defaultBucketID != uuid.Nil {
		outbound[*defaultBucketID] = struct{}{}
	}
	// Require bucket.use on every per-service outbound bucket.
	for _, bktID := range serviceBuckets {
		if bktID != uuid.Nil {
			outbound[bktID] = struct{}{}
		}
	}
	webhookOnly := make(map[uuid.UUID]struct{})
	// Require bucket.webhooks.subscribe on buckets bound exclusively for webhook delivery.
	for _, bktID := range webhookBuckets {
		if bktID == uuid.Nil {
			continue
		}
		if _, alreadyOutbound := outbound[bktID]; !alreadyOutbound {
			webhookOnly[bktID] = struct{}{}
		}
	}
	requirements := make([]accesscontrol.Requirement, 0, len(outbound)+len(webhookOnly))
	for _, bktID := range sortedUUIDSlice(outbound) {
		requirements = append(requirements, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionBucketUse,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bktID},
		})
	}
	for _, bktID := range sortedUUIDSlice(webhookOnly) {
		requirements = append(requirements, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionBucketWebhooksSubscribe,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bktID},
		})
	}
	if len(requirements) == 0 {
		return nil
	}
	return accesscontrol.SnapshotAuthorizer{}.CheckAll(ctx, actor, requirements...)
}

// actorModeStrictness ranks actor_mode security strictness: none (0) < optional (1) < required (2).
func actorModeStrictness(m store.ExecutionGrantActorMode) int {
	switch m {
	case store.ExecutionGrantActorRequired:
		return 2
	case store.ExecutionGrantActorOptional:
		return 1
	default:
		return 0
	}
}

// optionalCeilingWidens reports whether next relaxes a previously configured positive ceiling (including setting it to nil/unlimited).
func optionalCeilingWidens(current, next *int) bool {
	// Adding a new ceiling where none existed before is always tightening.
	if current == nil {
		return false
	}
	// Removing an existing ceiling (nil = unlimited) or raising it above current is widening.
	return next == nil || *next > *current
}

// grantServiceApprovalEval captures per-service and per-app locked approval rows and pending team labels resolved for a Grant spec.
type grantServiceApprovalEval struct {
	Approvals          []store.CreateGrantServiceApprovalParams
	LockedServiceIDs   []uuid.UUID
	LockedAppFamilyIDs []uuid.UUID
	PendingTeamSlugs   []string
	PendingCount       int
}

// evaluateGrantServiceApprovals resolves all direct and transitive workspace services and Capability App families touched by spec,
// pins resolved Capability App releases, and builds per-service and per-app owning-team approval rows.
func evaluateGrantServiceApprovals(
	ctx context.Context,
	s store.Store,
	actor accesscontrol.Actor,
	spec *store.ProposedGrantSpec,
	_ []store.GrantOIDCBinding,
	now time.Time,
) (*grantServiceApprovalEval, error) {
	ownerStore := workspaceServiceOwnerRepo(s)
	// Skip team-approval gating only on minimal pre-existing unit-test doubles lacking WorkspaceServiceOwnerStore.
	if ownerStore == nil {
		return &grantServiceApprovalEval{}, nil
	}

	resolver := sandbox.NewFlatCatalogResolver(s, actor.AccountID)
	depRes, err := resolver.ResolveTokenServiceDependencies(ctx, sandbox.TokenServiceDependencyInput{
		AllowedOperations: spec.AllowedOperations,
		AllowedEvents:     spec.AllowedEvents,
		VersionPins:       spec.VersionPins,
	})
	// Fail closed on unresolved targets, ambiguous service slugs, corrupt manifests, or recursion breaches.
	if err != nil {
		return nil, err
	}

	// ALWAYS pin exact resolved Capability App versions whenever ANY Capability App is in scope (even if zero
	// locked services or apps currently exist!) so a future release cannot sneak in a newly locked dependency.
	if len(depRes.AppVersionPins) > 0 {
		if spec.VersionPins == nil {
			spec.VersionPins = make(map[string]string, len(depRes.AppVersionPins))
		}
		for appSlug, pinned := range depRes.AppVersionPins {
			if strings.TrimSpace(pinned.Version) != "" {
				spec.VersionPins[appSlug] = pinned.Version
			}
		}
	}

	serviceIDs := make([]uuid.UUID, 0, len(depRes.Services))
	for _, svc := range depRes.Services {
		serviceIDs = append(serviceIDs, svc.ServiceID)
	}
	ownersByService, err := ownerStore.GetWorkspaceServiceOwners(ctx, serviceIDs)
	if err != nil {
		return nil, err
	}

	var lockedServices []sandbox.ResolvedServiceDependency
	for _, svc := range depRes.Services {
		owner := ownersByService[svc.ServiceID]
		// Any workspace service with an assigned owner_team_id requires owning-team approval.
		if owner.OwnerTeamID != nil && *owner.OwnerTeamID != uuid.Nil {
			lockedServices = append(lockedServices, svc)
		}
	}

	appFamilyIDs := make([]uuid.UUID, 0, len(depRes.Apps))
	for _, appDep := range depRes.Apps {
		if appDep.AppFamilyID != uuid.Nil {
			appFamilyIDs = append(appFamilyIDs, appDep.AppFamilyID)
		}
	}
	ownersByApp := make(map[uuid.UUID]store.AppFamilyOwner, len(appFamilyIDs))
	// Prefer live AppFamilyOwnerStore metadata when available so team slugs and live ownership stay authoritative.
	if len(appFamilyIDs) > 0 {
		if appOwnerStore := appFamilyOwnerRepo(s); appOwnerStore != nil {
			loadedApps, appErr := appOwnerStore.GetAppFamilyOwners(ctx, appFamilyIDs)
			if appErr != nil {
				return nil, appErr
			}
			ownersByApp = loadedApps
		}
	}

	type lockedAppEntry struct {
		appFamilyID uuid.UUID
		teamID      uuid.UUID
		teamSlug    string
	}
	var lockedApps []lockedAppEntry
	for _, appDep := range depRes.Apps {
		if appDep.AppFamilyID == uuid.Nil {
			continue
		}
		var teamID *uuid.UUID
		var teamSlug string
		if live, ok := ownersByApp[appDep.AppFamilyID]; ok {
			teamID = live.OwnerTeamID
			teamSlug = live.OwnerTeamSlug
		} else {
			teamID = appDep.OwnerTeamID
		}
		// Any Capability App family with an owning team requires that owning team's approval.
		if teamID != nil && *teamID != uuid.Nil {
			if teamSlug == "" {
				teamSlug = resolveTeamSlugBestEffort(ctx, s, *teamID)
			}
			lockedApps = append(lockedApps, lockedAppEntry{
				appFamilyID: appDep.AppFamilyID,
				teamID:      *teamID,
				teamSlug:    teamSlug,
			})
		}
	}

	// Zero locked services and zero team-owned Capability Apps mean immediate auto-approval (with Capability App pins sealed above).
	if len(lockedServices) == 0 && len(lockedApps) == 0 {
		return &grantServiceApprovalEval{}, nil
	}

	actorTeams, err := activeTeamIDsForActor(ctx, ownerStore, actor)
	if err != nil {
		return nil, err
	}
	actorTeamSet := make(map[uuid.UUID]struct{}, len(actorTeams))
	for _, id := range actorTeams {
		actorTeamSet[id] = struct{}{}
	}

	eval := &grantServiceApprovalEval{
		Approvals:          make([]store.CreateGrantServiceApprovalParams, 0, len(lockedServices)+len(lockedApps)),
		LockedServiceIDs:   make([]uuid.UUID, 0, len(lockedServices)),
		LockedAppFamilyIDs: make([]uuid.UUID, 0, len(lockedApps)),
	}
	pendingTeams := make(map[string]struct{})
	actorSubjectPtr := optionalActorID(actor.SubjectID)

	for _, svc := range lockedServices {
		owner := ownersByService[svc.ServiceID]
		teamID := *owner.OwnerTeamID
		svcIDCopy := svc.ServiceID
		eval.LockedServiceIDs = append(eval.LockedServiceIDs, svc.ServiceID)
		// Active members of the service's owning team auto-satisfy that service's gate with explicit audit attribution.
		if _, isMember := actorTeamSet[teamID]; isMember {
			decidedAt := now
			eval.Approvals = append(eval.Approvals, store.CreateGrantServiceApprovalParams{
				ServiceID:        &svcIDCopy,
				ApprovingTeamID:  teamID,
				Status:           store.GrantServiceApprovalApproved,
				DecidedBySubject: actorSubjectPtr,
				DecisionReason:   "auto-approved: requester is an active member of the owning team",
				DecidedAt:        &decidedAt,
			})
			continue
		}
		eval.PendingCount++
		teamLabel := strings.TrimSpace(owner.OwnerTeamSlug)
		if teamLabel == "" {
			teamLabel = resolveTeamSlugBestEffort(ctx, s, teamID)
		}
		pendingTeams[teamLabel] = struct{}{}
		eval.Approvals = append(eval.Approvals, store.CreateGrantServiceApprovalParams{
			ServiceID:       &svcIDCopy,
			ApprovingTeamID: teamID,
			Status:          store.GrantServiceApprovalPending,
		})
	}

	for _, appEntry := range lockedApps {
		appIDCopy := appEntry.appFamilyID
		eval.LockedAppFamilyIDs = append(eval.LockedAppFamilyIDs, appEntry.appFamilyID)
		// Active members of the Capability App's owning team auto-satisfy that app's gate with explicit audit attribution.
		if _, isMember := actorTeamSet[appEntry.teamID]; isMember {
			decidedAt := now
			eval.Approvals = append(eval.Approvals, store.CreateGrantServiceApprovalParams{
				AppFamilyID:      &appIDCopy,
				ApprovingTeamID:  appEntry.teamID,
				Status:           store.GrantServiceApprovalApproved,
				DecidedBySubject: actorSubjectPtr,
				DecisionReason:   "auto-approved: requester is an active member of the owning team",
				DecidedAt:        &decidedAt,
			})
			continue
		}
		eval.PendingCount++
		pendingTeams[appEntry.teamSlug] = struct{}{}
		eval.Approvals = append(eval.Approvals, store.CreateGrantServiceApprovalParams{
			AppFamilyID:     &appIDCopy,
			ApprovingTeamID: appEntry.teamID,
			Status:          store.GrantServiceApprovalPending,
		})
	}

	if len(pendingTeams) > 0 {
		eval.PendingTeamSlugs = make([]string, 0, len(pendingTeams))
		for label := range pendingTeams {
			eval.PendingTeamSlugs = append(eval.PendingTeamSlugs, label)
		}
		sort.Strings(eval.PendingTeamSlugs)
	}
	return eval, nil
}

// resolveTeamSlugBestEffort maps a team UUID to its human slug when TeamRepository is available, falling back to UUID string.
func resolveTeamSlugBestEffort(ctx context.Context, s store.Store, teamID uuid.UUID) string {
	if teamRepo, ok := s.(store.TeamRepository); ok {
		if team, err := teamRepo.GetTeam(ctx, teamID); err == nil && strings.TrimSpace(team.Slug) != "" {
			return team.Slug
		}
	}
	return teamID.String()
}

// resolveGrantDependencyIDs resolves all direct and transitive workspace service and Capability App family UUIDs for a Grant spec.
func resolveGrantDependencyIDs(
	ctx context.Context,
	s store.Store,
	accountID uuid.UUID,
	allowedOps, allowedEvents []string,
	versionPins map[string]string,
) ([]uuid.UUID, []uuid.UUID, error) {
	resolver := sandbox.NewFlatCatalogResolver(s, accountID)
	depRes, err := resolver.ResolveTokenServiceDependencies(ctx, sandbox.TokenServiceDependencyInput{
		AllowedOperations: allowedOps,
		AllowedEvents:     allowedEvents,
		VersionPins:       versionPins,
	})
	if err != nil {
		return nil, nil, err
	}
	svcIDs := make([]uuid.UUID, 0, len(depRes.Services))
	for _, svc := range depRes.Services {
		svcIDs = append(svcIDs, svc.ServiceID)
	}
	appIDs := make([]uuid.UUID, 0, len(depRes.Apps))
	for _, appDep := range depRes.Apps {
		if appDep.AppFamilyID != uuid.Nil {
			appIDs = append(appIDs, appDep.AppFamilyID)
		}
	}
	return svcIDs, appIDs, nil
}

// buildGrantSpecFromRequest validates and normalizes all Grant fields, bucket refs, TTL bounds, and optional fixed bindings.
func buildGrantSpecFromRequest(
	ctx context.Context,
	s store.Store,
	req ExecutionGrantWriteRequest,
	existing *store.ExecutionGrant,
) (store.ProposedGrantSpec, error) {
	var spec store.ProposedGrantSpec
	// Seed defaults from existing Grant on PUT updates, or safe zero-secret defaults on POST create.
	if existing != nil {
		spec = grantToProposedSpec(*existing)
	} else {
		spec = store.ProposedGrantSpec{
			ServiceBuckets:     map[string]uuid.UUID{},
			WebhookBuckets:     map[string]uuid.UUID{},
			VersionPins:        map[string]string{},
			AllowedOperations:  []string{},
			AllowedEvents:      []string{},
			BindingMode:        store.ExecutionTokenBindingDynamic,
			ActorMode:          store.ExecutionGrantActorNone,
			DefaultTTLSec:      defaultGrantTTLSec,
			MaxTTLSec:          defaultGrantMaxTTLSec,
			CapTTLToSubjectExp: true,
			AllowStaticTokens:  false,
			AllowDeveloperMint: false,
			CanDelegate:        false,
		}
	}

	// Resolve default_bucket_id / default_bucket when supplied on create or update.
	if req.DefaultBucketID != nil || strings.TrimSpace(req.DefaultBucket) != "" {
		bktID, err := resolveOptionalBucketRef(ctx, s, req.DefaultBucketID, req.DefaultBucket)
		if err != nil {
			return store.ProposedGrantSpec{}, fmt.Errorf("%w: %v", store.ErrExecutionGrantInvalid, err)
		}
		spec.DefaultBucketID = bktID
	}
	if req.ServiceBuckets != nil {
		sb, err := resolveBucketRefMap(ctx, s, req.ServiceBuckets)
		if err != nil {
			return store.ProposedGrantSpec{}, fmt.Errorf("%w: %v", store.ErrExecutionGrantInvalid, err)
		}
		spec.ServiceBuckets = sb
	}
	if req.WebhookBuckets != nil {
		wb, err := resolveBucketRefMap(ctx, s, req.WebhookBuckets)
		if err != nil {
			return store.ProposedGrantSpec{}, fmt.Errorf("%w: %v", store.ErrExecutionGrantInvalid, err)
		}
		spec.WebhookBuckets = wb
	}
	if req.Allow != nil {
		ops, err := auth.NormalizeAllowedOperations(req.Allow)
		if err != nil {
			return store.ProposedGrantSpec{}, fmt.Errorf("%w: %v", store.ErrExecutionGrantInvalid, err)
		}
		spec.AllowedOperations = ops
	}
	if req.Events != nil {
		evs, err := auth.NormalizeAllowedEvents(req.Events)
		if err != nil {
			return store.ProposedGrantSpec{}, fmt.Errorf("%w: %v", store.ErrExecutionGrantInvalid, err)
		}
		spec.AllowedEvents = evs
	}
	if req.VersionPins != nil {
		pins, err := auth.NormalizeVersionPins(req.VersionPins)
		if err != nil {
			return store.ProposedGrantSpec{}, fmt.Errorf("%w: %v", store.ErrExecutionGrantInvalid, err)
		}
		spec.VersionPins = pins
	}
	// Normalize transports (defaulting to runtime+mcp on creation when omitted).
	if req.Transports != nil || existing == nil {
		tr, err := auth.NormalizeAllowedTransports(req.Transports, existing == nil)
		if err != nil {
			return store.ProposedGrantSpec{}, fmt.Errorf("%w: %v", store.ErrExecutionGrantInvalid, err)
		}
		spec.AllowedTransports = tr
	}

	if req.BindingMode != "" {
		spec.BindingMode = req.BindingMode
	} else if existing == nil && len(req.Bindings) > 0 {
		spec.BindingMode = store.ExecutionTokenBindingFixed
	}
	if req.ActorMode != "" {
		spec.ActorMode = req.ActorMode
	}
	if req.DefaultTTLSec != nil {
		spec.DefaultTTLSec = *req.DefaultTTLSec
	}
	if req.MaxTTLSec != nil {
		spec.MaxTTLSec = *req.MaxTTLSec
	}
	if req.CapTTLToSubjectExp != nil {
		spec.CapTTLToSubjectExp = *req.CapTTLToSubjectExp
	}
	if req.AllowStaticTokens != nil {
		spec.AllowStaticTokens = *req.AllowStaticTokens
	}
	if req.AllowDeveloperMint != nil {
		spec.AllowDeveloperMint = *req.AllowDeveloperMint
	}
	if req.CanDelegate != nil {
		spec.CanDelegate = *req.CanDelegate
	}
	if req.MaxChildTTLSec != nil {
		copied := *req.MaxChildTTLSec
		spec.MaxChildTTLSec = &copied
	}
	if req.RateLimitRPM != nil {
		copied := *req.RateLimitRPM
		spec.RateLimitRPM = &copied
	}
	if req.ConcurrencyLimit != nil {
		copied := *req.ConcurrencyLimit
		spec.ConcurrencyLimit = &copied
	}

	// Resolve fixed connection bindings inside the Grant's exact outbound buckets when supplied.
	if req.Bindings != nil {
		spec.ReplaceFixed = true
		if len(req.Bindings) == 0 {
			spec.FixedBindings = nil
		} else {
			repo := executionTokenRepo(s)
			if repo == nil {
				return store.ProposedGrantSpec{}, fmt.Errorf("%w: fixed binding resolver unavailable", store.ErrExecutionGrantInvalid)
			}
			resolved, err := resolveBindingInputsForToken(ctx, repo, spec.DefaultBucketID, spec.ServiceBuckets, req.Bindings)
			if err != nil {
				return store.ProposedGrantSpec{}, fmt.Errorf("%w: %v", store.ErrExecutionGrantInvalid, err)
			}
			fixed := make([]store.GrantFixedBinding, 0, len(resolved))
			for _, b := range resolved {
				fixed = append(fixed, store.GrantFixedBinding{
					ServiceID:        b.ServiceID,
					AuthName:         b.AuthName,
					AuthConnectionID: b.AuthConnectionID,
					ResourceID:       b.ResourceID,
				})
			}
			spec.FixedBindings = fixed
		}
	}

	// Enforce fixed-mode non-empty bindings invariant when creating or switching to fixed mode.
	if spec.BindingMode == store.ExecutionTokenBindingFixed && len(spec.FixedBindings) == 0 {
		return store.ProposedGrantSpec{}, fmt.Errorf("%w: fixed binding_mode requires at least one fixed binding", store.ErrExecutionGrantInvalid)
	}
	if spec.BindingMode == store.ExecutionTokenBindingDynamic && len(spec.FixedBindings) > 0 {
		spec.FixedBindings = nil
		spec.ReplaceFixed = true
	}
	// Static tokens carry no verified end-user actor_token, so actor_mode='required' must forbid allow_static_tokens.
	if spec.ActorMode == store.ExecutionGrantActorRequired && spec.AllowStaticTokens {
		return store.ProposedGrantSpec{}, fmt.Errorf("%w: actor_mode=required cannot be combined with allow_static_tokens", store.ErrExecutionGrantInvalid)
	}
	return spec, nil
}

// grantToProposedSpec copies all mutable fields of an ExecutionGrant into a ProposedGrantSpec.
func grantToProposedSpec(g store.ExecutionGrant) store.ProposedGrantSpec {
	sb := make(map[string]uuid.UUID, len(g.ServiceBuckets))
	for k, v := range g.ServiceBuckets {
		sb[k] = v
	}
	wb := make(map[string]uuid.UUID, len(g.WebhookBuckets))
	for k, v := range g.WebhookBuckets {
		wb[k] = v
	}
	vp := make(map[string]string, len(g.VersionPins))
	for k, v := range g.VersionPins {
		vp[k] = v
	}
	fixed := append([]store.GrantFixedBinding(nil), g.FixedBindings...)
	return store.ProposedGrantSpec{
		DefaultBucketID:    g.DefaultBucketID,
		ServiceBuckets:     sb,
		WebhookBuckets:     wb,
		AllowedOperations:  append([]string(nil), g.AllowedOperations...),
		VersionPins:        vp,
		AllowedEvents:      append([]string(nil), g.AllowedEvents...),
		AllowedTransports:  append([]string(nil), g.AllowedTransports...),
		BindingMode:        g.BindingMode,
		ActorMode:          g.ActorMode,
		DefaultTTLSec:      g.DefaultTTLSec,
		MaxTTLSec:          g.MaxTTLSec,
		CapTTLToSubjectExp: g.CapTTLToSubjectExp,
		AllowStaticTokens:  g.AllowStaticTokens,
		AllowDeveloperMint: g.AllowDeveloperMint,
		CanDelegate:        g.CanDelegate,
		MaxChildTTLSec:     g.MaxChildTTLSec,
		RateLimitRPM:       g.RateLimitRPM,
		ConcurrencyLimit:   g.ConcurrencyLimit,
		FixedBindings:      fixed,
	}
}

// resolveOptionalTeamID resolves an optional active team UUID or slug into a team UUID pointer.
func resolveOptionalTeamID(ctx context.Context, s store.Store, teamRef string) (*uuid.UUID, error) {
	trimmed := strings.TrimSpace(teamRef)
	// Omitted owner_team leaves team ownership unset.
	if trimmed == "" {
		return nil, nil
	}
	teamRepo, ok := s.(store.TeamRepository)
	if !ok {
		return nil, fmt.Errorf("%w: team repository unavailable", store.ErrExecutionGrantInvalid)
	}
	var team store.Team
	var err error
	// Dispatch valid non-nil UUIDs to GetTeam and human slugs to GetTeamBySlug.
	if parsed, parseErr := uuid.Parse(trimmed); parseErr == nil && parsed != uuid.Nil {
		team, err = teamRepo.GetTeam(ctx, parsed)
	} else {
		team, err = teamRepo.GetTeamBySlug(ctx, trimmed)
	}
	if err != nil {
		return nil, err
	}
	// Reject archived or inactive teams fail-closed.
	if team.Status != store.TeamStatusActive {
		return nil, store.ErrTeamArchived
	}
	id := team.ID
	return &id, nil
}

// resolveGrantApprovalActionTarget resolves the service, Capability App, or owning team target for both
// path-targeted (/approvals/{target_id}/...) and ergonomic optional-target (/approvals/{approve,reject,revoke}) endpoints.
func resolveGrantApprovalActionTarget(
	ctx context.Context,
	s store.Store,
	actor accesscontrol.Actor,
	grant store.ExecutionGrant,
	pathTarget string,
	body GrantApprovalDecisionRequest,
	changeReqID *uuid.UUID,
	isRevoke bool,
) (*uuid.UUID, *uuid.UUID, *uuid.UUID, int, string, string) {
	trimmedPath := strings.TrimSpace(pathTarget)
	trimmedSvc := strings.TrimSpace(body.Service)
	trimmedApp := strings.TrimSpace(body.App)
	trimmedTeam := strings.TrimSpace(body.Team)

	// Path-targeted routes resolve {service_id} as either a workspace service OR a Capability App family.
	if trimmedPath != "" {
		// Disallow conflicting body target selectors when the path already named a target.
		if trimmedSvc != "" || trimmedApp != "" || trimmedTeam != "" {
			return nil, nil, nil, http.StatusBadRequest, "invalid_approval_decision", "Cannot combine path target with body service, app, or team selectors."
		}
		svcID, appID, err := resolveGrantApprovalTargetRef(ctx, s, grant, trimmedPath)
		if err != nil {
			return nil, nil, nil, http.StatusNotFound, "approval_target_not_found", "The requested workspace service or Capability App was not found."
		}
		return svcID, appID, nil, http.StatusOK, "", ""
	}

	// Enforce at most one explicit selector among service, app, and team on ergonomic approval routes.
	selectorCount := 0
	if trimmedSvc != "" {
		selectorCount++
	}
	if trimmedApp != "" {
		selectorCount++
	}
	if trimmedTeam != "" {
		selectorCount++
	}
	if selectorCount > 1 {
		return nil, nil, nil, http.StatusBadRequest, "invalid_approval_decision", "Specify at most one of service, app, or team."
	}

	// Explicit service selector resolves strictly to a workspace service UUID.
	if trimmedSvc != "" {
		svcID, err := resolveGrantApprovalServiceID(ctx, s, trimmedSvc)
		if err != nil {
			return nil, nil, nil, http.StatusNotFound, "service_not_found", "The requested workspace service was not found."
		}
		return &svcID, nil, nil, http.StatusOK, "", ""
	}
	// Explicit app selector resolves strictly to an active Capability App family UUID.
	if trimmedApp != "" {
		appID, err := resolveGrantApprovalAppFamilyID(ctx, s, grant, trimmedApp)
		if err != nil {
			return nil, nil, nil, http.StatusNotFound, "capability_app_not_found", "The requested Capability App was not found."
		}
		return nil, &appID, nil, http.StatusOK, "", ""
	}
	// Explicit team selector resolves strictly to an active team UUID for team-wide atomic approval/rejection/revocation.
	if trimmedTeam != "" {
		teamID, err := resolveOptionalTeamID(ctx, s, trimmedTeam)
		if err != nil || teamID == nil {
			return nil, nil, nil, http.StatusNotFound, "team_not_found", "The requested owning team was not found."
		}
		return nil, nil, teamID, http.StatusOK, "", ""
	}

	// Zero explicit target selectors: auto-select caller's single matching owning team on this Grant, or fail with 400 if ambiguous.
	return resolveImplicitActorApprovalTeam(ctx, s, actor, grant, changeReqID, isRevoke)
}

// resolveImplicitActorApprovalTeam identifies the single active owning team the caller belongs to on this Grant,
// returning 400 when multiple teams match so callers disambiguate explicitly, or 403/404/409 when zero match.
func resolveImplicitActorApprovalTeam(
	ctx context.Context,
	s store.Store,
	actor accesscontrol.Actor,
	grant store.ExecutionGrant,
	changeReqID *uuid.UUID,
	isRevoke bool,
) (*uuid.UUID, *uuid.UUID, *uuid.UUID, int, string, string) {
	ownerStore := workspaceServiceOwnerRepo(s)
	if ownerStore == nil {
		return nil, nil, nil, http.StatusServiceUnavailable, "service_owner_store_unavailable", "Team ownership storage is unavailable."
	}
	actorTeams, err := activeTeamIDsForActor(ctx, ownerStore, actor)
	if err != nil {
		return nil, nil, nil, http.StatusInternalServerError, "team_lookup_failed", "The Engine could not resolve your active team memberships."
	}
	actorTeamSet := make(map[uuid.UUID]struct{}, len(actorTeams))
	for _, id := range actorTeams {
		actorTeamSet[id] = struct{}{}
	}

	candidateSet := make(map[uuid.UUID]struct{})
	if isRevoke {
		// Collect caller's active teams present in live Grant approvals OR owning any live Grant dependency (post-creation lock).
		for _, a := range grant.Approvals {
			if _, ok := actorTeamSet[a.ApprovingTeamID]; ok {
				candidateSet[a.ApprovingTeamID] = struct{}{}
			}
		}
		svcIDs, appIDs, depErr := resolveGrantDependencyIDs(ctx, s, actor.AccountID, grant.AllowedOperations, grant.AllowedEvents, grant.VersionPins)
		if depErr == nil {
			if owners, oErr := ownerStore.GetWorkspaceServiceOwners(ctx, svcIDs); oErr == nil {
				for _, owner := range owners {
					if owner.OwnerTeamID != nil {
						if _, ok := actorTeamSet[*owner.OwnerTeamID]; ok {
							candidateSet[*owner.OwnerTeamID] = struct{}{}
						}
					}
				}
			}
			if appOwnerStore := appFamilyOwnerRepo(s); appOwnerStore != nil && len(appIDs) > 0 {
				if appOwners, aErr := appOwnerStore.GetAppFamilyOwners(ctx, appIDs); aErr == nil {
					for _, owner := range appOwners {
						if owner.OwnerTeamID != nil {
							if _, ok := actorTeamSet[*owner.OwnerTeamID]; ok {
								candidateSet[*owner.OwnerTeamID] = struct{}{}
							}
						}
					}
				}
			}
		}
		if len(candidateSet) == 0 {
			if len(grant.Approvals) > 0 {
				return nil, nil, nil, http.StatusForbidden, "team_membership_required", "You are not an active member of any owning team on this Grant."
			}
			return nil, nil, nil, http.StatusNotFound, "grant_service_approval_not_found", "No owning-team approval gates were found on this Grant."
		}
	} else {
		// Select the target approval set (explicit change_request_id, live pending Grant, or active pending change request).
		var targetApprovals []store.GrantServiceApproval
		if changeReqID != nil {
			if grant.PendingChangeRequest != nil && grant.PendingChangeRequest.ID == *changeReqID {
				targetApprovals = grant.PendingChangeRequest.Approvals
			}
		} else if grant.ApprovalStatus == store.ExecutionGrantApproved && grant.PendingChangeRequest != nil {
			targetApprovals = grant.PendingChangeRequest.Approvals
		} else {
			targetApprovals = grant.Approvals
		}
		if len(targetApprovals) == 0 {
			return nil, nil, nil, http.StatusNotFound, "grant_service_approval_not_found", "No pending approval gates were found on this Grant."
		}
		anyActorTeamRow := false
		for _, a := range targetApprovals {
			if _, ok := actorTeamSet[a.ApprovingTeamID]; !ok {
				continue
			}
			anyActorTeamRow = true
			if a.Status == store.GrantServiceApprovalPending {
				candidateSet[a.ApprovingTeamID] = struct{}{}
			}
		}
		if len(candidateSet) == 0 {
			if anyActorTeamRow {
				return nil, nil, nil, http.StatusConflict, "grant_approval_conflict", "Your team has no pending approval gates remaining on this Grant."
			}
			return nil, nil, nil, http.StatusForbidden, "team_membership_required", "You are not an active member of any owning team with pending approvals on this Grant."
		}
	}

	candidates := sortedUUIDSlice(candidateSet)
	// Require explicit disambiguation whenever the caller belongs to more than one matching owning team.
	if len(candidates) > 1 {
		return nil, nil, nil, http.StatusBadRequest, "approval_target_ambiguous", "You belong to multiple owning teams on this Grant; specify team, service, or app to disambiguate."
	}
	teamID := candidates[0]
	return nil, nil, &teamID, http.StatusOK, "", ""
}

// resolveGrantApprovalTargetRef resolves a path target as either a workspace service OR an active Capability App family.
func resolveGrantApprovalTargetRef(ctx context.Context, s store.Store, grant store.ExecutionGrant, rawRef string) (*uuid.UUID, *uuid.UUID, error) {
	trimmed := strings.TrimSpace(rawRef)
	if trimmed == "" {
		return nil, nil, store.ErrGrantServiceApprovalNotFound
	}
	// Prefer exact match against live or staged approval rows on this Grant when a UUID or slug is unambiguous.
	if svcID, appID, found := matchGrantApprovalRowRef(grant, trimmed); found {
		return svcID, appID, nil
	}
	// Fall back to workspace service store resolution (covers post-creation locked services).
	if svcID, err := resolveGrantApprovalServiceID(ctx, s, trimmed); err == nil {
		return &svcID, nil, nil
	}
	// Fall back to active Capability App family resolution (covers post-creation team-owned apps).
	if appID, err := resolveGrantApprovalAppFamilyID(ctx, s, grant, trimmed); err == nil {
		return nil, &appID, nil
	}
	return nil, nil, store.ErrGrantServiceApprovalNotFound
}

// matchGrantApprovalRowRef checks whether rawRef matches a service or Capability App directly on the Grant's approval rows.
func matchGrantApprovalRowRef(grant store.ExecutionGrant, rawRef string) (*uuid.UUID, *uuid.UUID, bool) {
	allRows := append([]store.GrantServiceApproval(nil), grant.Approvals...)
	if grant.PendingChangeRequest != nil {
		allRows = append(allRows, grant.PendingChangeRequest.Approvals...)
	}
	parsedUUID, parseErr := uuid.Parse(rawRef)
	lowerRef := strings.ToLower(rawRef)
	for _, row := range allRows {
		if row.ServiceID != nil && *row.ServiceID != uuid.Nil {
			if (parseErr == nil && *row.ServiceID == parsedUUID) || (row.ServiceSlug != "" && strings.ToLower(row.ServiceSlug) == lowerRef) {
				id := *row.ServiceID
				return &id, nil, true
			}
		}
		if row.AppFamilyID != nil && *row.AppFamilyID != uuid.Nil {
			if (parseErr == nil && *row.AppFamilyID == parsedUUID) || (row.AppSlug != "" && strings.ToLower(row.AppSlug) == lowerRef) {
				id := *row.AppFamilyID
				return nil, &id, true
			}
		}
	}
	return nil, nil, false
}

// resolveGrantApprovalAppFamilyID resolves an active Capability App family by app_family_id UUID or canonical slug.
func resolveGrantApprovalAppFamilyID(ctx context.Context, s store.Store, grant store.ExecutionGrant, rawRef string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(rawRef)
	if trimmed == "" {
		return uuid.Nil, store.ErrAppNotFound
	}
	if appOwnerStore := appFamilyOwnerRepo(s); appOwnerStore != nil {
		appOwner, err := appOwnerStore.ResolveAppFamilyByRef(ctx, trimmed)
		if err != nil {
			return uuid.Nil, err
		}
		return appOwner.AppFamilyID, nil
	}
	// Minimal test store fallback: match against Grant approval rows or valid UUID.
	if _, appID, found := matchGrantApprovalRowRef(grant, trimmed); found && appID != nil {
		return *appID, nil
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, store.ErrAppNotFound
	}
	return parsed, nil
}

// resolveGrantApprovalServiceID resolves {service_id} by UUID or workspace service slug.
func resolveGrantApprovalServiceID(ctx context.Context, s store.Store, rawRef string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(rawRef)
	if trimmed == "" {
		return uuid.Nil, store.ErrWorkspaceServiceNotFound
	}
	// Resolve via WorkspaceServiceOwnerStore when available so slugs and UUIDs resolve consistently.
	if ownerStore := workspaceServiceOwnerRepo(s); ownerStore != nil {
		svc, err := ownerStore.ResolveWorkspaceServiceByRef(ctx, trimmed)
		if err != nil {
			return uuid.Nil, err
		}
		return svc.ServiceID, nil
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, store.ErrWorkspaceServiceNotFound
	}
	return parsed, nil
}

// actorCanViewGrant reports whether actor holds token.read/access.manage, owns the Grant, or belongs to an owning/approving team.
func actorCanViewGrant(ctx context.Context, s store.Store, actor accesscontrol.Actor, grant store.ExecutionGrant) (bool, error) {
	// Operators with token.read or access.manage can inspect all workspace Execution Grants.
	if actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionTokenRead) ||
		actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionAccessManage) {
		return true, nil
	}
	if grant.OwnerSubjectID != nil && actor.SubjectID != uuid.Nil && *grant.OwnerSubjectID == actor.SubjectID {
		return true, nil
	}
	ownerStore := workspaceServiceOwnerRepo(s)
	if ownerStore == nil {
		return false, nil
	}
	teamIDs, err := activeTeamIDsForActor(ctx, ownerStore, actor)
	if err != nil {
		return false, err
	}
	teamSet := make(map[uuid.UUID]struct{}, len(teamIDs))
	for _, id := range teamIDs {
		teamSet[id] = struct{}{}
	}
	if grant.OwnerTeamID != nil {
		if _, ok := teamSet[*grant.OwnerTeamID]; ok {
			return true, nil
		}
	}
	for _, a := range grant.Approvals {
		if _, ok := teamSet[a.ApprovingTeamID]; ok {
			return true, nil
		}
	}
	if grant.PendingChangeRequest != nil {
		for _, a := range grant.PendingChangeRequest.Approvals {
			if _, ok := teamSet[a.ApprovingTeamID]; ok {
				return true, nil
			}
		}
	}
	return false, nil
}

// actorCanDeveloperMintGrant reports whether actor is eligible to mint local dev JWTs on an allow_developer_mint Grant.
func actorCanDeveloperMintGrant(ctx context.Context, s store.Store, actor accesscontrol.Actor, grant store.ExecutionGrant) (bool, error) {
	// Operators with token.manage are always eligible when allow_developer_mint is enabled on the Grant.
	if actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionTokenManage) {
		return true, nil
	}
	if grant.OwnerSubjectID != nil && actor.SubjectID != uuid.Nil && *grant.OwnerSubjectID == actor.SubjectID {
		return true, nil
	}
	if grant.OwnerTeamID == nil || *grant.OwnerTeamID == uuid.Nil {
		return false, nil
	}
	ownerStore := workspaceServiceOwnerRepo(s)
	if ownerStore == nil {
		return false, nil
	}
	teamIDs, err := activeTeamIDsForActor(ctx, ownerStore, actor)
	if err != nil {
		return false, err
	}
	for _, id := range teamIDs {
		if id == *grant.OwnerTeamID {
			return true, nil
		}
	}
	return false, nil
}

// buildGrantCatalogIdentity projects an ExecutionGrant into an auth.ExecutionTokenIdentity for GET /v1/grants/{id}/catalog.
func buildGrantCatalogIdentity(grant store.ExecutionGrant) (auth.ExecutionTokenIdentity, error) {
	now := time.Now().UTC()
	exp := now.Add(time.Minute)
	fixed := make([]store.ExecutionTokenBinding, 0, len(grant.FixedBindings))
	for _, b := range grant.FixedBindings {
		fixed = append(fixed, b.ToExecutionTokenBinding())
	}
	return auth.BuildExecutionTokenIdentity(&store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                grant.ID,
			Name:              grant.Name,
			PrincipalID:       grant.PrincipalID,
			DefaultBucketID:   grant.DefaultBucketID,
			ServiceBuckets:    grant.ServiceBuckets,
			WebhookBuckets:    grant.WebhookBuckets,
			AllowedOperations: grant.AllowedOperations,
			VersionPins:       grant.VersionPins,
			AllowedEvents:     grant.AllowedEvents,
			AllowedTransports: grant.AllowedTransports,
			BindingMode:       grant.BindingMode,
			ExpiresAt:         &exp,
		},
		Bindings: fixed,
	}, now)
}

// normalizeGrantRefParam trims whitespace and strips an optional RFC 8693 "fused:grant:" resource prefix.
func normalizeGrantRefParam(raw string) string {
	trimmed := strings.TrimSpace(raw)
	return strings.TrimPrefix(trimmed, "fused:grant:")
}

// writeExecutionGrantWriteError maps Grant validation, dependency, team, and conflict errors to safe HTTP responses.
func writeExecutionGrantWriteError(w http.ResponseWriter, ctx context.Context, span interface{ SetStatus(codes.Code, string) }, op string, err error) {
	switch {
	case errors.Is(err, store.ErrExecutionGrantConflict), errors.Is(err, store.ErrGrantOIDCBindingConflict), errors.Is(err, store.ErrGrantChangeRequestConflict):
		span.SetStatus(codes.Error, "conflict")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "execution_grant_conflict", err.Error(), "Use a unique name or resolve any pending change request first.", op, "", "not_committed", "")
	case errors.Is(err, store.ErrTeamNotFound), errors.Is(err, store.ErrTeamArchived):
		span.SetStatus(codes.Error, "invalid_team")
		writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_owner_team", "The specified owning team does not exist or is archived.", "Specify an active team UUID or slug.", op, "", "not_committed", "")
	case errors.Is(err, store.ErrExecutionGrantInvalid),
		errors.Is(err, sandbox.ErrFlatCatalogOperationInvalid),
		errors.Is(err, sandbox.ErrFlatCatalogOperationNotFound),
		errors.Is(err, sandbox.ErrFlatCatalogTargetAmbiguous),
		errors.Is(err, sandbox.ErrFlatCatalogVersionNotFound),
		errors.Is(err, sandbox.ErrCapabilityBundleInvalid),
		errors.Is(err, sandbox.ErrCapabilityRecursionLimitExceeded):
		span.SetStatus(codes.Error, "invalid")
		writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_execution_grant", err.Error(), "Verify operations, events, version pins, buckets, TTL bounds, and workspace services.", op, "", "not_committed", "")
	default:
		span.SetStatus(codes.Error, "failed")
		slog.ErrorContext(ctx, "execution grant write failed", slog.String("error_code", op+"_failed"))
		writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, op+"_failed", "The Engine could not persist the Execution Grant change.", "Retry and inspect Engine logs if the issue persists.", op, "", "unknown", "")
	}
}

// writeGrantApprovalDecisionError maps approval decision domain errors to deterministic HTTP status codes.
func writeGrantApprovalDecisionError(w http.ResponseWriter, ctx context.Context, span interface{ SetStatus(codes.Code, string) }, op string, err error) {
	switch {
	case errors.Is(err, store.ErrExecutionGrantForbidden):
		span.SetStatus(codes.Error, "forbidden")
		writeControlAPIMutationError(w, ctx, http.StatusForbidden, "team_membership_required", "You must be an active member of the service's owning team to perform this action.", "Verify active membership in the owning team.", op, "", "not_committed", "")
	case errors.Is(err, store.ErrGrantServiceApprovalNotFound), errors.Is(err, store.ErrExecutionGrantNotFound):
		span.SetStatus(codes.Error, "not_found")
		writeControlAPIMutationError(w, ctx, http.StatusNotFound, "grant_service_approval_not_found", "No matching service approval gate was found for this Grant and service.", "Inspect GET /v1/grants/{id}/approvals.", op, "", "not_committed", "")
	case errors.Is(err, store.ErrExecutionGrantConflict):
		span.SetStatus(codes.Error, "conflict")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "grant_approval_conflict", err.Error(), "Refresh GET /v1/grants/{id}/approvals before retrying.", op, "", "not_committed", "")
	default:
		span.SetStatus(codes.Error, "failed")
		slog.ErrorContext(ctx, "grant service approval action failed", slog.String("error_code", op+"_failed"))
		writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, op+"_failed", "The Engine could not record the approval decision.", "Retry and inspect Engine logs if the issue persists.", op, "", "unknown", "")
	}
}

var _ ExecutionGrantInvalidationBroadcaster = (*apptokeninvalidation.ExecutionGrantBroadcaster)(nil)
