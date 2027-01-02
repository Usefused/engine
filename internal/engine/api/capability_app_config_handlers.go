package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/applifecycle"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonical"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const maxCapabilityAppConfigRequestBytes = 512 << 10

// capabilityAppConfigDoc is the clean v1 Capability App deployment document.
// It intentionally contains no SDK generation fields, no bucket bindings,
// no webhook attachments, no token issuance flags, no pinned service selections,
// and no caller-supplied bundle_digest (Engine is the sole authoritative compiler).
type capabilityAppConfigDoc struct {
	APIVersion  string `json:"apiVersion"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source"`
	OwnerTeam   string `json:"owner_team,omitempty"`
}

// capabilityAppPlanRequest is the HTTP payload accepted by POST /unified-app-config/plan.
type capabilityAppPlanRequest struct {
	ConfigKey string          `json:"config_key,omitempty"`
	Config    json.RawMessage `json:"config"`
}

// capabilityAppApplyRequest is the HTTP payload accepted by POST /unified-app-config/apply.
type capabilityAppApplyRequest struct {
	PlanID       string `json:"plan_id"`
	PlanRevision int    `json:"plan_revision"`
	SourceHash   string `json:"source_hash"`
}

// capabilityAppResolvedPayload stores the reviewed desired state and Engine-compiled bundle inside a pending plan.
type capabilityAppResolvedPayload struct {
	AuthorizationAppID uuid.UUID              `json:"authorization_app_id,omitempty"`
	Name               string                 `json:"name"`
	CanonicalName      string                 `json:"canonical_name"`
	Version            string                 `json:"version"`
	Description        string                 `json:"description,omitempty"`
	BundleDigest       string                 `json:"bundle_digest"`
	InlineSource       bool                   `json:"inline_source"`
	CompiledArtifact   *executionPlanArtifact `json:"compiled_artifact,omitempty"`
}

// capabilityAppPlanResponse is the JSON body returned by POST /unified-app-config/plan.
type capabilityAppPlanResponse struct {
	PlanID         string                    `json:"plan_id"`
	PlanRevision   int                       `json:"plan_revision"`
	ConfigKey      string                    `json:"config_key"`
	SourceHash     string                    `json:"source_hash"`
	BaseGeneration int                       `json:"base_generation"`
	Name           string                    `json:"name"`
	Version        string                    `json:"version"`
	BundleDigest   string                    `json:"bundle_digest"`
	Entries        []string                  `json:"entries,omitempty"`
	Actions        []capabilityAppPlanAction `json:"actions"`
	Warnings       []string                  `json:"warnings"`
	Blockers       []string                  `json:"blockers"`
}

// capabilityAppPlanAction describes one human-readable planned mutation for CLI review.
type capabilityAppPlanAction struct {
	Type    string `json:"type"`
	Target  string `json:"target"`
	Summary string `json:"summary"`
}

// capabilityAppApplyResponse is the JSON body returned by POST /unified-app-config/apply.
type capabilityAppApplyResponse struct {
	Status         string `json:"status"`
	AppID          string `json:"app_id"`
	AppFamilyID    string `json:"app_family_id"`
	Name           string `json:"name"`
	Version        string `json:"version"`
	BundleDigest   string `json:"bundle_digest"`
	VersionCreated bool   `json:"version_created"`
}

// UnifiedAppConfigPlanHandler compiles and validates a v1 Capability App config,
// persists an immutable pending plan, and returns its digest and entry summary.
func UnifiedAppConfigPlanHandler(configStore store.ConfigRepository, s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.capability_app.plan")
		defer span.End()

		actor, err := requireWorkspaceControlActor(ctx, s)
		// Authenticated workspace control identity is mandatory before compiling user source.
		if err != nil {
			span.SetStatus(codes.Error, "unauthorized")
			writeSDKConfigError(w, err, ctx)
			return
		}

		doc, canonicalName, displayName, err := decodeAndValidateCapabilityAppConfig(w, r)
		// Reject malformed JSON, unknown legacy fields, or invalid versions before planning.
		if err != nil {
			span.SetStatus(codes.Error, "invalid_config")
			writeSDKConfigError(w, err, ctx)
			return
		}

		configKey := "unified_app:" + canonicalName + ":" + doc.Version
		existingState, err := configStore.GetConfigState(ctx, configKey)
		// Abort planning when current config state cannot be read reliably.
		if err != nil {
			span.SetStatus(codes.Error, "state_lookup_failed")
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to read capability app state"}, ctx)
			return
		}

		owner, existingAnchorAppID, requiredPermsBytes, err := authorizeCapabilityAppPlan(ctx, s, actor, existingState, canonicalName, doc.OwnerTeam)
		// Enforce immutable ownership, caller grants, and team preflight before compiling source or persisting a plan.
		if err != nil {
			span.SetStatus(codes.Error, "authorization_failed")
			writeSDKConfigError(w, err, ctx)
			return
		}

		artifact, err := compileCapabilityAppSource(ctx, doc.Source, canonicalName, doc.Version, doc.OwnerTeam)
		// Compilation or QuickJS WASM inspection errors stop planning before persisting anything.
		if err != nil {
			span.SetStatus(codes.Error, "compile_failed")
			writeSDKConfigError(w, err, ctx)
			return
		}
		// Fail closed if compilation unexpectedly returned no canonical digest-pinned bundle artifact.
		if artifact == nil || !store.IsCanonicalUnifiedAppBundleDigest(artifact.Digest) {
			span.SetStatus(codes.Error, "compile_artifact_missing")
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "capability app compiled artifact is unavailable"}, ctx)
			return
		}
		// Adopt manifest ownerTeam when config omitted owner_team, then re-run team ownership preflight fail-closed.
		if doc.OwnerTeam == "" && strings.TrimSpace(artifact.ParsedManifest.App.OwnerTeam) != "" {
			doc.OwnerTeam = strings.TrimSpace(artifact.ParsedManifest.App.OwnerTeam)
			owner, existingAnchorAppID, requiredPermsBytes, err = authorizeCapabilityAppPlan(ctx, s, actor, existingState, canonicalName, doc.OwnerTeam)
			// Reject adopted manifest ownerTeam if the team is unknown, archived, disagrees with existing ownership, or lacks caller membership.
			if err != nil {
				span.SetStatus(codes.Error, "authorization_failed")
				writeSDKConfigError(w, err, ctx)
				return
			}
		}

		plan, resp, err := persistCapabilityAppPlan(ctx, configStore, actor, owner, existingState, existingAnchorAppID, doc, canonicalName, displayName, configKey, requiredPermsBytes, artifact)
		// Propagate persistence conflicts or database failures cleanly.
		if err != nil {
			span.SetStatus(codes.Error, "plan_persist_failed")
			writeSDKConfigError(w, err, ctx)
			return
		}

		span.SetAttributes(
			attribute.String("plan.id", plan.ID.String()),
			attribute.String("app.version", doc.Version),
			attribute.String("outcome", "planned"),
		)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// UnifiedAppConfigApplyHandler atomically applies a reviewed v1 Capability App plan,
// publishing the immutable version and its QuickJS-verified compiled bundle together.
func UnifiedAppConfigApplyHandler(configStore store.ConfigRepository, s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.capability_app.apply")
		defer span.End()

		actor, err := requireWorkspaceControlActor(ctx, s)
		// Authenticated workspace control identity is mandatory before mutating runtime apps.
		if err != nil {
			span.SetStatus(codes.Error, "unauthorized")
			writeSDKConfigError(w, err, ctx)
			return
		}

		req, planID, err := decodeCapabilityAppApplyRequest(w, r)
		// Reject malformed apply payloads before querying pending plans.
		if err != nil {
			span.SetStatus(codes.Error, "invalid_request")
			writeSDKConfigError(w, err, ctx)
			return
		}

		authorizedRev, ok := AuthorizedPlanRevisionFromContext(ctx)
		// Apply requires the exact plan revision previously inspected by authorization middleware.
		if !ok {
			span.SetStatus(codes.Error, "authorization_snapshot_missing")
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusForbidden, message: "authorized plan revision unavailable"}, ctx)
			return
		}
		// Reject apply requests whose caller-supplied revision disagrees with the middleware-authorized revision.
		if req.PlanRevision != authorizedRev {
			span.SetStatus(codes.Error, "plan_revision_mismatch")
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_revision_changed"}, ctx)
			return
		}

		plan, state, payload, err := loadCapabilityAppPlanForApply(ctx, configStore, planID, req)
		// Enforce pending status, source hash, revision, generation, and kind match.
		if err != nil {
			span.SetStatus(codes.Error, "plan_invalid")
			writeSDKConfigError(w, err, ctx)
			return
		}

		// Re-verify caller grants and immutable ownership before acquiring the apply lease or mutating state.
		if err := authorizeCapabilityAppApply(ctx, s, actor, plan, state); err != nil {
			span.SetStatus(codes.Error, "forbidden")
			writeSDKConfigError(w, err, ctx)
			return
		}

		lease, err := configStore.ReserveConfigPlanApply(ctx, plan.ID, authorizedRev)
		// Fence concurrent apply attempts on the exact reviewed revision before touching runtime tables.
		if err != nil {
			span.SetStatus(codes.Error, "apply_lease_failed")
			writeSDKConfigError(w, configPlanApplyReservationHTTPError(err), ctx)
			return
		}
		committed := false
		defer func() {
			// Release the apply lease on any pre-commit failure so callers can safely retry.
			if !committed {
				releaseWorkspaceApplyLease(configStore, plan.ID, authorizedRev, lease.ID)
			}
		}()

		appID := uuid.New()
		// Reuse existing latest resource ID when re-applying an identical immutable version.
		if state != nil && state.LatestResourceID != nil && *state.LatestResourceID != uuid.Nil && state.SourceHash == plan.SourceHash {
			appID = *state.LatestResourceID
		}
		bundle, err := executionPlanBundleForApply(payload.BundleDigest, payload.CompiledArtifact, plan.SourceHash, appID)
		// Fail closed if the reviewed Engine-compiled bundle is missing or fails SHA-256 verification.
		if err != nil {
			span.SetStatus(codes.Error, "bundle_invalid")
			writeSDKConfigError(w, err, ctx)
			return
		}

		// Derive V3 service selections from the compiled manifest's AST-verified `entries[].operations`
		// so connected services and operations are persisted on every newly applied Fused App version.
		selectionsJSON := json.RawMessage(`[]`)
		if derivedSelections, _, deriveErr := deriveCapabilityAppSelectionsFromManifest(ctx, s, bundle.Manifest); deriveErr == nil && len(derivedSelections) > 0 {
			// Only replace the empty JSON array when serialization succeeds cleanly.
			if encoded, marshalErr := json.Marshal(derivedSelections); marshalErr == nil && len(encoded) > 0 {
				selectionsJSON = encoded
			}
		}

		params := store.ApplyAppConfigPlanParams{
			Plan: store.ApplyConfigPlanParams{
				State: store.UpsertConfigStateParams{
					ConfigKey:        plan.ConfigKey,
					ConfigType:       store.ConfigTypeUnifiedApp,
					OwnerSubjectID:   plan.OwnerSubjectID,
					OwnerTeamID:      plan.OwnerTeamID,
					SourceHash:       plan.SourceHash,
					DesiredState:     plan.DesiredState,
					ManagedResources: json.RawMessage(`{}`),
					LatestResourceID: &appID,
					UpdatedBy:        actor.AccountID,
				},
				PlanID:           plan.ID,
				BaseGeneration:   plan.BaseGeneration,
				ExpectedRevision: authorizedRev,
				ApplyLeaseID:     lease.ID,
			},
			Scope: store.AppRuntime{
				AccountID:          actor.AccountID,
				AppID:              appID,
				OwnerSubjectID:     planOwnerSubjectID(plan),
				OwnerTeamID:        planOwnerTeamID(plan),
				Selections:         selectionsJSON,
				ScopeSchemaVersion: models.AppScopeSchemaVersion,
				Status:             store.AppStatusActive,
				Kind:               store.AppKindUnifiedApp,
				Name:               payload.Name,
				Description:        payload.Description,
				Version:            payload.Version,
				ConfigKey:          plan.ConfigKey,
				BundleDigest:       payload.BundleDigest,
			},
			TargetLanguage:  "typescript",
			AppStatus:       store.AppStatusActive,
			ExecutionBundle: bundle,
		}

		result, err := applifecycle.New(s).ApplyConfigPlan(ctx, configStore, params)
		// Translate persistence sentinels (quota limit, version immutability, stale plan) cleanly.
		if err != nil {
			span.SetStatus(codes.Error, "apply_failed")
			writeSDKConfigError(w, appApplyPersistenceError(ctx, err, appID), ctx)
			return
		}
		committed = true

		span.SetAttributes(
			attribute.String("app.id", result.AppID.String()),
			attribute.String("app.family_id", result.AppFamilyID.String()),
			attribute.String("outcome", "applied"),
		)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(capabilityAppApplyResponse{
			Status:         "applied",
			AppID:          result.AppID.String(),
			AppFamilyID:    result.AppFamilyID.String(),
			Name:           payload.Name,
			Version:        payload.Version,
			BundleDigest:   payload.BundleDigest,
			VersionCreated: result.VersionCreated,
		})
	}
}

// authorizeCapabilityAppPlan loads an existing family once, enforces owner inheritance,
// checks caller snapshot grants, and runs ownership preflight before compilation or plan storage.
func authorizeCapabilityAppPlan(
	ctx context.Context,
	s store.Store,
	actor accesscontrol.Actor,
	existingState *store.ConfigState,
	canonicalName, requestedOwnerTeam string,
) (configOwner, *uuid.UUID, []byte, error) {
	existingFamily, err := lookupCapabilityAppFamily(ctx, s, actor.AccountID, canonicalName)
	// Propagate database failures instead of silently treating an existing family as newly created.
	if err != nil {
		return configOwner{}, nil, nil, err
	}

	ownerState := configOwnerStateFromFamily(existingState, existingFamily)
	owner, err := resolveConfigPlanOwner(ctx, s, ownerState, actor, requestedOwnerTeam)
	// Fail closed if the requested owner team is missing, archived, or disagrees with existing family ownership.
	if err != nil {
		return configOwner{}, nil, nil, err
	}

	requirements, err := capabilityAppPlanRequirements(actor, existingFamily)
	// Require concrete workspace or family authorization targets before running snapshot checks.
	if err != nil {
		return configOwner{}, nil, nil, err
	}
	// Enforce the caller's effective snapshot grants before invoking ownership preflight or compilation.
	if err := (accesscontrol.SnapshotAuthorizer{}).CheckAll(ctx, actor, requirements...); err != nil {
		return configOwner{}, nil, nil, err
	}

	requiredPermsBytes, err := accesscontrol.MarshalRequiredPermissions(requirements)
	// Fail closed if the reviewed permission snapshot cannot be serialized for preflight and storage.
	if err != nil {
		return configOwner{}, nil, nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to encode plan permissions"}
	}

	existingAnchorAppID, err := capabilityAppAuthorizationAnchor(ctx, s, existingState, existingFamily)
	// Propagate anchor lookup errors so shared family managers never fail spuriously or bypass ownership checks.
	if err != nil {
		return configOwner{}, nil, nil, err
	}
	// Verify actor membership and owning-team intersection before compiling source or saving a pending plan.
	if err := preflightConfigOwnership(ctx, s, actor, owner, existingAnchorAppID, requiredPermsBytes); err != nil {
		return configOwner{}, nil, nil, err
	}
	return owner, existingAnchorAppID, requiredPermsBytes, nil
}

// authorizeCapabilityAppApply verifies stored plan permissions against the actor snapshot and runs ownership preflight.
func authorizeCapabilityAppApply(ctx context.Context, s store.Store, actor accesscontrol.Actor, plan *store.ConfigPlan, state *store.ConfigState) error {
	requiredPerms, err := accesscontrol.UnmarshalRequiredPermissions(plan.RequiredPermissions)
	// Reject plans whose reviewed permission snapshot cannot be decoded.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "plan permissions are invalid"}
	}
	// Enforce the actor's effective snapshot grants against every reviewed plan requirement.
	if err := (accesscontrol.SnapshotAuthorizer{}).CheckAll(ctx, actor, requiredPerms...); err != nil {
		return err
	}
	// Enforce owning-team intersection and prevent cross-subject takeover of pending personal plans.
	return preflightStoredConfigPlan(ctx, s, actor, plan, state)
}

// lookupCapabilityAppFamily loads the live Capability App family for canonicalName, returning nil when absent.
func lookupCapabilityAppFamily(ctx context.Context, s store.Store, accountID uuid.UUID, canonicalName string) (*store.AppFamily, error) {
	family, err := s.GetAppFamilyByIdentity(ctx, accountID, store.AppKindUnifiedApp.String(), canonicalName)
	// Treat a missing live family as a new-family creation path rather than an internal error.
	if errors.Is(err, store.ErrAppFamilyNotFound) {
		return nil, nil
	}
	// Propagate unexpected database failures so existing families are never misclassified as creates.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to look up capability app family"}
	}
	return family, nil
}

// configOwnerStateFromFamily derives an immutable owner reference from existingState or,
// when publishing a new version onto an existing family, from the persisted family owner.
func configOwnerStateFromFamily(existingState *store.ConfigState, existingFamily *store.AppFamily) *store.ConfigState {
	// Prefer existing version-scoped state when re-planning the same version key.
	if existingState != nil {
		return existingState
	}
	// Brand-new families have no prior owner to inherit or enforce.
	if existingFamily == nil {
		return nil
	}
	var ownerSubjectID, ownerTeamID *uuid.UUID
	// Carry forward personal subject ownership from the existing family.
	if existingFamily.OwnerSubjectID != uuid.Nil {
		ownerSubjectID = uuidPointer(existingFamily.OwnerSubjectID)
	}
	// Carry forward team ownership from the existing family so v2+ plans need not repeat owner_team.
	if existingFamily.OwnerTeamID != uuid.Nil {
		ownerTeamID = uuidPointer(existingFamily.OwnerTeamID)
	}
	return &store.ConfigState{
		OwnerSubjectID: ownerSubjectID,
		OwnerTeamID:    ownerTeamID,
	}
}

// capabilityAppAuthorizationAnchor resolves an existing live app_id in the family to anchor
// ownership preflight for version 2+ publications where the new version has no ConfigState yet.
func capabilityAppAuthorizationAnchor(ctx context.Context, s store.Store, existingState *store.ConfigState, existingFamily *store.AppFamily) (*uuid.UUID, error) {
	// Re-planning an existing version already pins its concrete published app_id.
	if id := existingConfigResourceID(existingState); id != nil {
		return id, nil
	}
	// Brand-new families have no existing version anchor yet.
	if existingFamily == nil {
		return nil, nil
	}
	// Prefer the family's promoted traffic target when the store supports single-row target lookup.
	if promoStore, ok := s.(store.UnifiedAppPromotionStore); ok {
		targetID, err := promoStore.UnifiedAppTrafficTarget(ctx, existingFamily.AppFamilyID)
		// Propagate unexpected lookup failures rather than silently dropping the anchor.
		if err != nil && !errors.Is(err, store.ErrAppFamilyNotFound) {
			return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to look up capability app deployment anchor"}
		}
		// Use the promoted active version when one is already assigned to the family.
		if err == nil && targetID != uuid.Nil {
			return uuidPointer(targetID), nil
		}
	}
	apps, err := s.ListApps(ctx, existingFamily.AppFamilyID)
	// Propagate database failures fail-closed instead of bypassing shared-manager anchor verification.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to look up capability app versions"}
	}
	// Anchor against the newest live version in the family when no promoted version pointer exists yet.
	if len(apps) > 0 && apps[0].AppID != uuid.Nil {
		return uuidPointer(apps[0].AppID), nil
	}
	return nil, nil
}

// derefOptionalUUID safely dereferences an optional UUID pointer, returning uuid.Nil when absent.
func derefOptionalUUID(id *uuid.UUID) uuid.UUID {
	// Treat nil anchor pointers as empty UUIDs when serializing plan payloads.
	if id == nil {
		return uuid.Nil
	}
	return *id
}

// requireWorkspaceControlActor returns the authenticated control actor after verifying workspace ownership.
func requireWorkspaceControlActor(ctx context.Context, s store.Store) (accesscontrol.Actor, error) {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	// Unauthenticated requests fail closed before touching any database state.
	if !ok {
		return accesscontrol.Actor{}, accesscontrol.ErrAuthenticationRequired
	}
	// Verify the authenticated principal belongs to the singleton workspace owned by this Engine.
	if err := s.VerifyWorkspaceOwner(ctx, actor.AccountID); err != nil {
		return accesscontrol.Actor{}, workspaceConfigHTTPError{status: http.StatusForbidden, message: "workspace owner mismatch"}
	}
	return actor, nil
}

// decodeAndValidateCapabilityAppConfig strictly parses a Capability App plan request envelope,
// rejecting unknown envelope fields, mismatched config_key values, and retired legacy fields.
func decodeAndValidateCapabilityAppConfig(w http.ResponseWriter, r *http.Request) (capabilityAppConfigDoc, string, string, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCapabilityAppConfigRequestBytes))
	// Bound request body allocation before decoding JSON.
	if err != nil || len(body) == 0 {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid or oversized capability app config request"}
	}
	var wrapper capabilityAppPlanRequest
	// Enforce the canonical {"config": {...}, "config_key": "..."} envelope shared with authorization middleware.
	if err := decodeOneStrictJSON(bytes.NewReader(body), &wrapper); err != nil {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("invalid capability app plan envelope: %v", err)}
	}
	trimmedConfig := bytes.TrimSpace(wrapper.Config)
	// Require a non-null config document inside the envelope before validating fields.
	if len(trimmedConfig) == 0 || bytes.Equal(trimmedConfig, []byte("null")) {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "capability app config object is required"}
	}
	var doc capabilityAppConfigDoc
	// Reject legacy SDK/MCP fields (bucket, services, webhook_attachment, skip_token, etc.) via DisallowUnknownFields.
	if err := decodeOneStrictJSON(bytes.NewReader(trimmedConfig), &doc); err != nil {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: fmt.Sprintf("invalid capability app config: %v", err)}
	}
	// Require canonical apiVersion so draft schemas fail closed.
	if strings.TrimSpace(doc.APIVersion) != "fused/v1" {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "apiVersion must be fused/v1"}
	}
	// Require canonical unified_app kind so retired SDK/MCP kinds fail closed.
	if strings.TrimSpace(doc.Kind) != store.AppKindUnifiedApp.String() {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "kind must be unified_app"}
	}
	canonicalName, displayName, err := canonical.AppName(doc.Name)
	// Enforce canonical app slug grammar so flat catalog names stay unambiguous.
	if err != nil {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid capability app name"}
	}
	doc.Name = displayName
	doc.Version = strings.TrimSpace(doc.Version)
	doc.Description = strings.TrimSpace(doc.Description)
	doc.OwnerTeam = strings.TrimSpace(doc.OwnerTeam)
	// Enforce non-empty bounded immutable version label.
	if doc.Version == "" || len([]rune(doc.Version)) > 128 {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "version must be between 1 and 128 characters"}
	}
	expectedConfigKey := "unified_app:" + canonicalName + ":" + doc.Version
	// Reject caller-supplied config_key values that disagree with the canonical document identity.
	if providedKey := strings.TrimSpace(wrapper.ConfigKey); providedKey != "" && providedKey != expectedConfigKey {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "config_key does not match unified_app:<name>:<version>"}
	}
	// Require non-empty bounded inline TypeScript source; Engine is the sole authoritative compiler.
	if err := validateCapabilityAppSourceMode(doc); err != nil {
		return capabilityAppConfigDoc{}, "", "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	return doc, canonicalName, displayName, nil
}

// capabilityAppPlanRequirements resolves the exact create or manage permission required for planning this app.
func capabilityAppPlanRequirements(actor accesscontrol.Actor, existingFamily *store.AppFamily) ([]accesscontrol.Requirement, error) {
	// Existing families require app.unified_app.manage on the family resource.
	if existingFamily != nil {
		return []accesscontrol.Requirement{{
			Permission: accesscontrol.PermissionAppUnifiedAppManage,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: existingFamily.AppFamilyID},
		}}, nil
	}
	// Workspace identity is mandatory to evaluate workspace-scoped app creation permissions.
	if actor.WorkspaceID == uuid.Nil {
		return nil, workspaceConfigHTTPError{status: http.StatusForbidden, message: "workspace identity is required"}
	}
	return []accesscontrol.Requirement{{
		Permission: accesscontrol.PermissionAppUnifiedAppCreate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
	}}, nil
}

// persistCapabilityAppPlan hashes desired state, saves the pending plan, and builds the CLI plan response.
func persistCapabilityAppPlan(
	ctx context.Context,
	configStore store.ConfigRepository,
	actor accesscontrol.Actor,
	owner configOwner,
	existingState *store.ConfigState,
	existingAnchorAppID *uuid.UUID,
	doc capabilityAppConfigDoc,
	canonicalName, displayName, configKey string,
	requiredPermsBytes []byte,
	artifact *executionPlanArtifact,
) (*store.ConfigPlan, capabilityAppPlanResponse, error) {
	// Refuse to persist plans without an Engine-compiled bundle and canonical SHA-256 digest.
	if artifact == nil || !store.IsCanonicalUnifiedAppBundleDigest(artifact.Digest) {
		return nil, capabilityAppPlanResponse{}, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "capability app compiled artifact is unavailable"}
	}
	rawDesired, err := json.Marshal(doc)
	// Abort plan creation when the validated config cannot be encoded deterministically.
	if err != nil {
		return nil, capabilityAppPlanResponse{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to encode capability app config"}
	}
	canonicalDesired, err := canonicaljson.Canonicalize(rawDesired)
	// Canonical JSON guarantees equivalent documents yield the exact same source_hash.
	if err != nil {
		return nil, capabilityAppPlanResponse{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to canonicalize capability app config"}
	}
	sum := sha256.Sum256(canonicalDesired)
	sourceHash := "sha256:" + hex.EncodeToString(sum[:])

	resolvedBytes, err := json.Marshal(capabilityAppResolvedPayload{
		AuthorizationAppID: derefOptionalUUID(existingAnchorAppID),
		Name:               displayName,
		CanonicalName:      canonicalName,
		Version:            doc.Version,
		Description:        doc.Description,
		BundleDigest:       artifact.Digest,
		InlineSource:       true,
		CompiledArtifact:   artifact,
	})
	// Refuse to persist plans whose compiled artifact and anchor metadata cannot be serialized.
	if err != nil {
		return nil, capabilityAppPlanResponse{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to encode resolved capability app payload"}
	}

	actions := []capabilityAppPlanAction{{
		Type:    "publish_capability_app",
		Target:  canonicalName + "@" + doc.Version,
		Summary: fmt.Sprintf("Publish Capability App %s version %s", displayName, doc.Version),
	}}
	actionsBytes, _ := json.Marshal(actions)

	baseGeneration := currentGeneration(existingState)
	plan, err := configStore.CreateConfigPlan(ctx, store.CreateConfigPlanParams{
		ConfigKey:           configKey,
		ConfigType:          store.ConfigTypeUnifiedApp,
		OwnerSubjectID:      owner.subjectID,
		OwnerTeamID:         owner.teamID,
		SourceHash:          sourceHash,
		BaseGeneration:      baseGeneration,
		Actions:             actionsBytes,
		DesiredState:        canonicalDesired,
		ResolvedPayload:     resolvedBytes,
		Blockers:            json.RawMessage(`[]`),
		Warnings:            json.RawMessage(`[]`),
		RequiredPermissions: requiredPermsBytes,
		CreatedBy:           actor.AccountID,
		SupersedeExisting:   true,
	})
	// Map persistence conflicts (owner mismatch, archived team, active apply lease) onto bounded HTTP statuses.
	if err != nil {
		return nil, capabilityAppPlanResponse{}, appApplyPersistenceError(ctx, err, uuid.Nil)
	}

	entries := sortedCapabilityEntryNames(artifact.ParsedManifest.Entries)
	return plan, capabilityAppPlanResponse{
		PlanID:         plan.ID.String(),
		PlanRevision:   plan.Revision,
		ConfigKey:      configKey,
		SourceHash:     sourceHash,
		BaseGeneration: baseGeneration,
		Name:           displayName,
		Version:        doc.Version,
		BundleDigest:   artifact.Digest,
		Entries:        entries,
		Actions:        actions,
		Warnings:       []string{},
		Blockers:       []string{},
	}, nil
}

// decodeCapabilityAppApplyRequest parses and validates POST /unified-app-config/apply payloads.
func decodeCapabilityAppApplyRequest(w http.ResponseWriter, r *http.Request) (capabilityAppApplyRequest, uuid.UUID, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	// Reject empty, unreadable, or oversized apply requests before decoding JSON.
	if err != nil || len(body) == 0 {
		return capabilityAppApplyRequest{}, uuid.Nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid apply request body"}
	}
	var req capabilityAppApplyRequest
	// Reject unknown fields or trailing tokens so callers cannot smuggle unexpected apply options.
	if err := decodeOneStrictJSON(bytes.NewReader(body), &req); err != nil {
		return capabilityAppApplyRequest{}, uuid.Nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid apply request body"}
	}
	planID, err := uuid.Parse(strings.TrimSpace(req.PlanID))
	// Require a valid non-nil plan UUID before hitting config plan storage.
	if err != nil || planID == uuid.Nil {
		return capabilityAppApplyRequest{}, uuid.Nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid plan_id"}
	}
	// Require positive plan revision and non-empty source hash to pin the exact reviewed plan snapshot.
	if req.PlanRevision <= 0 || strings.TrimSpace(req.SourceHash) == "" {
		return capabilityAppApplyRequest{}, uuid.Nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "plan_revision and source_hash are required"}
	}
	return req, planID, nil
}

// loadCapabilityAppPlanForApply loads and validates a pending Capability App plan against revision, hash, and generation.
func loadCapabilityAppPlanForApply(ctx context.Context, configStore store.ConfigRepository, planID uuid.UUID, req capabilityAppApplyRequest) (*store.ConfigPlan, *store.ConfigState, capabilityAppResolvedPayload, error) {
	plan, err := configStore.GetConfigPlan(ctx, planID)
	// Map missing or unreadable plans onto bounded HTTP status errors.
	if err != nil {
		return nil, nil, capabilityAppResolvedPayload{}, planFetchHTTPError(err)
	}
	// Reject non-unified_app plans from being applied on this endpoint.
	if plan.ConfigType != store.ConfigTypeUnifiedApp {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan config type mismatch"}
	}
	// Surface superseded plans explicitly so operators know a newer plan replaced this receipt.
	if plan.Status == store.ConfigPlanStatusSuperseded {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_superseded"}
	}
	// Refuse plans that were already applied or otherwise left the pending state.
	if plan.Status != store.ConfigPlanStatusPending {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_stale"}
	}
	// Require exact source_hash parity between the reviewed receipt and stored plan.
	if plan.SourceHash != req.SourceHash {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "source_hash_mismatch"}
	}
	// Require exact revision parity so edited plans cannot be applied under a stale receipt.
	if plan.Revision != req.PlanRevision {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_revision_changed"}
	}
	state, err := configStore.GetConfigState(ctx, plan.ConfigKey)
	// Abort apply if current generation state cannot be verified safely.
	if err != nil {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to fetch config state"}
	}
	// Reject plans whose base generation drifted due to an intervening apply.
	if currentGeneration(state) != plan.BaseGeneration {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_stale"}
	}
	var doc capabilityAppConfigDoc
	// Refuse corrupted stored desired_state payloads fail-closed.
	if err := json.Unmarshal(plan.DesiredState, &doc); err != nil {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid planned desired state"}
	}
	var payload capabilityAppResolvedPayload
	// Refuse corrupted stored resolved_payload metadata fail-closed.
	if err := json.Unmarshal(plan.ResolvedPayload, &payload); err != nil {
		return nil, nil, capabilityAppResolvedPayload{}, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid planned resolved payload"}
	}
	return plan, state, payload, nil
}

// --- Shared JSON, error, and control-plane helpers ---

// decodeOneStrictJSON decodes exactly one JSON object without unknown fields or trailing tokens.
func decodeOneStrictJSON(reader io.Reader, target any) error {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	// Fail immediately on syntax errors or disallowed fields.
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	// Reject trailing JSON tokens so concatenated payloads cannot smuggle alternate objects.
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("config must contain exactly one JSON object")
	}
	return nil
}

// writeSDKConfigError formats control-plane authorization and config errors onto the shared error envelope.
func writeSDKConfigError(w http.ResponseWriter, err error, contexts ...context.Context) {
	// Authorization errors retain their reviewed permission details and correlation metadata.
	if isConfigAuthorizationError(err) {
		recordControlMutationFailure(err, contexts)
		var metadata workspaceConfigHTTPError
		// Preserve mutation phase and commit-state metadata when wrapped around an authorization denial.
		if errors.As(err, &metadata) && metadata.phase != "" {
			accesscontrol.WriteAuthorizationMutationError(w, err, metadata.phase, metadata.operationID, metadata.commitState, contexts...)
			return
		}
		accesscontrol.WriteAuthorizationError(w, err, contexts...)
		return
	}
	writeWorkspaceConfigError(w, err, contexts...)
}

// appApplyPersistenceError maps Capability App persistence errors into bounded HTTP error envelopes.
func appApplyPersistenceError(ctx context.Context, err error, appID uuid.UUID) error {
	slog.ErrorContext(ctx, "capability app apply persistence failed", slog.Any("error", err), slog.String("app.id", appID.String()))
	// Classify known storage sentinels onto deterministic HTTP conflict/entitlement envelopes.
	switch {
	case errors.Is(err, store.ErrUnifiedAppFamilyLimitExceeded):
		return workspaceConfigHTTPError{
			status: http.StatusForbidden, code: "unified_app_family_limit_exceeded", category: "entitlement",
			message:     "This workspace has reached its Capability App limit.",
			remediation: "Deactivate an unused Capability App or upgrade the workspace plan, then retry.",
		}
	case errors.Is(err, store.ErrAppVersionImmutable):
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "app version is immutable; publish a new version instead"}
	case errors.Is(err, store.ErrAppTombstoneExists):
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "app version was previously deactivated and cannot be reused"}
	case errors.Is(err, store.ErrAppOwnerMismatch):
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "app family owner mismatch"}
	case errors.Is(err, store.ErrConfigOwnerInactive):
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "config owner team is archived"}
	case errors.Is(err, store.ErrConfigPlanApplyInProgress):
		return configPlanApplyReservationHTTPError(err)
	case errors.Is(err, store.ErrConfigPlanNotFound), errors.Is(err, store.ErrConfigPlanRevisionMismatch):
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "plan_stale_or_mismatched"}
	default:
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to apply capability app config"}
	}
}

// planOwnerTeamID returns the optional team owner UUID from a persisted plan.
func planOwnerTeamID(plan *store.ConfigPlan) uuid.UUID {
	// Return uuid.Nil when the plan is absent or personally owned.
	if plan == nil || plan.OwnerTeamID == nil {
		return uuid.Nil
	}
	return *plan.OwnerTeamID
}

// planOwnerSubjectID returns the optional user subject owner UUID from a persisted plan.
func planOwnerSubjectID(plan *store.ConfigPlan) uuid.UUID {
	// Return uuid.Nil when the plan is absent or team-owned.
	if plan == nil || plan.OwnerSubjectID == nil {
		return uuid.Nil
	}
	return *plan.OwnerSubjectID
}

// stringSet converts a string slice into a deduplicated presence map.
func stringSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item] = true
	}
	return out
}

// appAuthReference represents a parsed ${bucket.auth.<service>.<authName>} or managed auth reference.
type appAuthReference struct {
	ServiceKey string
	AuthName   string
	Managed    bool
}

// parseAppAuthReference parses a strict bucket auth reference token used by connect routing.
func parseAppAuthReference(value string) (appAuthReference, error) {
	const localPrefix = "${bucket.auth."
	const managedPrefix = "${fused.bucket.auth."
	trimmed := strings.TrimSpace(value)
	// Reject surrounding whitespace or missing closing brace.
	if value != trimmed || !strings.HasSuffix(value, "}") {
		return appAuthReference{}, errors.New("must use ${bucket.auth.<service>.<authName>} or ${fused.bucket.auth.<service>.<authName>}")
	}
	prefix := localPrefix
	managed := false
	// Distinguish managed Fused auth references from local workspace bucket auth references.
	if strings.HasPrefix(value, managedPrefix) {
		prefix = managedPrefix
		managed = true
	} else if !strings.HasPrefix(value, localPrefix) {
		return appAuthReference{}, errors.New("must use ${bucket.auth.<service>.<authName>} or ${fused.bucket.auth.<service>.<authName>}")
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(value, prefix), "}"), ".")
	// Require exactly one service segment and one auth scheme segment.
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return appAuthReference{}, errors.New("must name one service and auth scheme")
	}
	// Reject template metacharacters and whitespace inside service or scheme identifiers.
	if strings.ContainsAny(parts[0]+parts[1], " \t\r\n{}$") {
		return appAuthReference{}, errors.New("must name one service and auth scheme")
	}
	return appAuthReference{ServiceKey: parts[0], AuthName: parts[1], Managed: managed}, nil
}

// appAuthContractContainsSource reports whether auths declares a matching named scheme of targetType.
func appAuthContractContainsSource(auths fusedobject.AuthConfigs, targetType, sourceName string) bool {
	for _, auth := range auths {
		// Match both trimmed scheme name and canonicalized auth type to avoid scheme confusion.
		if strings.TrimSpace(auth.Name) == strings.TrimSpace(sourceName) && canonicalConnectAuthType(auth.Type) == canonicalConnectAuthType(targetType) {
			return true
		}
	}
	return false
}

// notificationInbox holds workspace and Registry drift notifications rendered by config plan flows.
type notificationInbox struct {
	Items    []workspaceNotificationInboxItem `json:"items"`
	Warnings []string                         `json:"warnings"`
}

// sameCanonicalAppState compares two persisted JSON desired states after canonicalizing both documents.
func sameCanonicalAppState(existing, candidate []byte) bool {
	// Reject empty inputs instead of treating missing desired state as equal.
	if len(existing) == 0 || len(candidate) == 0 {
		return false
	}
	canonicalExisting, err := canonicaljson.Canonicalize(existing)
	// Fail closed when stored desired state is not valid JSON.
	if err != nil {
		return false
	}
	canonicalCandidate, err := canonicaljson.Canonicalize(candidate)
	// Fail closed when candidate desired state is not valid JSON.
	if err != nil {
		return false
	}
	return string(canonicalExisting) == string(canonicalCandidate)
}

// sortedCapabilityEntryNames returns deterministic sorted function names from a parsed Capability App manifest.
func sortedCapabilityEntryNames(entries map[string]executionappvm.CapabilityEntryManifest) []string {
	// Return an empty slice when no entries exist so JSON serializes cleanly.
	if len(entries) == 0 {
		return []string{}
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// pointerUUIDString formats an optional UUID pointer as a string, returning empty for nil or uuid.Nil.
func pointerUUIDString(id *uuid.UUID) string {
	// Guard against nil pointers or zero UUIDs so optional drift references omit empty values.
	if id == nil || *id == uuid.Nil {
		return ""
	}
	return id.String()
}

// registryDriftInboxItem projects a Registry DriftSnapshot onto the workspace notification inbox shape.
func registryDriftInboxItem(snapshot models.DriftSnapshot) workspaceNotificationInboxItem {
	item := workspaceNotificationInboxItem{
		ID:                  "registry:" + snapshot.ID.String(),
		Source:              "registry",
		Type:                registryDriftType(snapshot),
		Severity:            driftSeverity(snapshot.Diff),
		Status:              snapshot.Status,
		ServiceID:           optionalUUIDString(snapshot.ServiceID),
		Message:             registryDriftMessage(snapshot),
		IntegrationObjectID: optionalUUIDString(snapshot.IntegrationObjectID),
		WebhookObjectID:     pointerUUIDString(snapshot.WebhookObjectID),
		Diff:                snapshot.Diff,
	}
	// Omit zero timestamps so callers can distinguish missing detection times from epoch.
	if !snapshot.DetectedAt.IsZero() {
		item.DetectedAt = snapshot.DetectedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	return item
}

// registryDriftType classifies whether a drift snapshot targets a webhook or an endpoint.
func registryDriftType(snapshot models.DriftSnapshot) string {
	// Webhook snapshots populate WebhookObjectID whereas endpoint snapshots leave it nil.
	if snapshot.WebhookObjectID != nil {
		return "webhook_drift"
	}
	return "endpoint_drift"
}

// driftSeverity returns "breaking" if any change in diff is breaking, otherwise "non-breaking".
func driftSeverity(diff models.DriftChanges) string {
	for _, change := range diff {
		// Escalate the overall snapshot severity as soon as any breaking contract change appears.
		if change.Severity == "breaking" {
			return "breaking"
		}
	}
	return "non-breaking"
}

// registryDriftMessage returns the first human-readable drift description or a bounded fallback.
func registryDriftMessage(snapshot models.DriftSnapshot) string {
	for _, change := range snapshot.Diff {
		// Prefer the first non-empty authored diff description for operator clarity.
		if strings.TrimSpace(change.Description) != "" {
			return change.Description
		}
	}
	// Reference the webhook object UUID when no diff description is present on webhook drift.
	if snapshot.WebhookObjectID != nil {
		return fmt.Sprintf("Drift detected for object %s", snapshot.WebhookObjectID.String())
	}
	return fmt.Sprintf("Drift detected for object %s", snapshot.IntegrationObjectID.String())
}
