package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

// SchedulePromotionWarning describes one enabled schedule automatically disabled after a promotion
// removed its target entry or broke compatibility with its saved input schema.
type SchedulePromotionWarning struct {
	ScheduleID string `json:"schedule_id"`
	Name       string `json:"name"`
	EntryID    string `json:"entry_id,omitempty"`
	Reason     string `json:"reason"`
	Message    string `json:"message"`
}

// UnifiedAppTrafficHandler shares traffic discovery and explicit promotion between UI and CLI.
func UnifiedAppTrafficHandler(s store.Store, masterKeys ...[]byte) http.HandlerFunc {
	var masterKey []byte
	// Accept the master key optionally so older callers and tests without schedule validation keep compiling.
	if len(masterKeys) > 0 {
		masterKey = masterKeys[0]
	}
	// Every request rechecks actor authority before reading or changing the family target.
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.unified_app.traffic")
		defer span.End()
		actor, app, err := lifecycleActorAndApp(ctx, s, r)
		// Exact workspace ownership precedes family permission checks.
		if err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		permission := accesscontrol.PermissionAppUnifiedAppRead
		// Promotion changes runtime behavior and requires family management authority.
		if r.Method == http.MethodPost {
			permission = accesscontrol.PermissionAppUnifiedAppManage
		}
		err = (accesscontrol.SnapshotAuthorizer{}).CheckAll(ctx, actor, accesscontrol.Requirement{Permission: permission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: app.AppFamilyID}})
		// An authenticated reader must never gain write access through this shared route.
		if err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		repository, ok := s.(store.UnifiedAppPromotionStore)
		// Older storage adapters fail closed instead of acknowledging an in-memory change.
		if !ok {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: 503, message: "Unified App traffic control unavailable"})
			return
		}
		target, err := repository.UnifiedAppTrafficTarget(ctx, app.AppFamilyID)
		// The store also rejects non-Unified App families and archived identities.
		if err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		var scheduleWarnings []SchedulePromotionWarning
		// Reads never activate a version, including a family with no current target.
		if r.Method == http.MethodPost {
			expected, decodeErr := decodeUnifiedAppPromotion(w, r)
			if decodeErr != nil {
				writeSDKConfigError(w, decodeErr)
				return
			}
			err = repository.PromoteUnifiedAppVersion(ctx, app.AppFamilyID, app.AppID, expected)
			// Readiness and concurrent traffic changes are reviewable conflicts, not successful promotions.
			if err != nil {
				writeAppLifecycleError(w, span, unifiedAppPromotionError(err))
				return
			}
			// Close live transport sessions after the durable pointer and session rows commit.
			if target != uuid.Nil && target != app.AppID {
				sandbox.TerminateMCPSessionsForApp(target.String())
			}
			target = app.AppID
			// Validate enabled schedules against the newly promoted version and disable incompatible ones.
			scheduleWarnings = validateSchedulesAfterPromotion(ctx, s, actor.AccountID, app.AppFamilyID, app.AppID, masterKey)
		}
		span.SetAttributes(attribute.String("app.id", app.AppID.String()), attribute.String("app.family_id", app.AppFamilyID.String()), attribute.String("outcome", "succeeded"))
		response := map[string]any{
			"app_family_id": app.AppFamilyID.String(),
			"active_app_id": optionalUUIDString(target),
		}
		// Include schedule_warnings only when at least one schedule was disabled by this promotion.
		if len(scheduleWarnings) > 0 {
			response["schedule_warnings"] = scheduleWarnings
		}
		writeJSON(w, response)
	}
}

// validateSchedulesAfterPromotion inspects every enabled schedule for familyID against the newly
// promoted appID's Manifest v2 entries and InputSchema, optimistically disabling incompatible rows.
func validateSchedulesAfterPromotion(ctx context.Context, s store.Store, accountID, familyID, appID uuid.UUID, masterKey []byte) []SchedulePromotionWarning {
	// Skip schedule validation when the Engine master key was not supplied by older test wiring.
	if len(masterKey) == 0 {
		return nil
	}
	scheduleStore, ok := s.(store.UnifiedAppScheduleStore)
	if !ok {
		slog.WarnContext(ctx, "Skipping post-promotion schedule validation: schedule store unavailable", slog.String("app_family_id", familyID.String()), slog.String("app_id", appID.String()))
		return nil
	}
	bundleStore, ok := s.(store.UnifiedAppBundleStore)
	if !ok {
		slog.WarnContext(ctx, "Skipping post-promotion schedule validation: bundle store unavailable", slog.String("app_family_id", familyID.String()), slog.String("app_id", appID.String()))
		return nil
	}
	disabler, hasDisabler := s.(store.UnifiedAppScheduleDisabler)
	if !hasDisabler {
		slog.WarnContext(ctx, "Skipping post-promotion schedule validation: schedule disabler unavailable", slog.String("app_family_id", familyID.String()), slog.String("app_id", appID.String()))
		return nil
	}
	bundle, err := bundleStore.GetUnifiedAppBundle(ctx, appID)
	// Emit a bounded warning without failing an already-committed promotion when bundle loading fails.
	if err != nil || bundle == nil {
		slog.WarnContext(ctx, "Skipping post-promotion schedule validation: bundle unavailable", slog.String("app_family_id", familyID.String()), slog.String("app_id", appID.String()))
		return nil
	}
	manifest, err := ParseUnifiedAppManifestV2(bundle.Manifest)
	// Emit a bounded warning when the promoted bundle lacks a parseable Manifest v2 document.
	if err != nil || manifest == nil {
		slog.WarnContext(ctx, "Skipping post-promotion schedule validation: manifest invalid", slog.String("app_family_id", familyID.String()), slog.String("app_id", appID.String()))
		return nil
	}
	schedules, err := scheduleStore.ListUnifiedAppSchedules(ctx, accountID, familyID, masterKey)
	// Log a bounded warning rather than failing silently when schedule discovery errors.
	if err != nil {
		slog.WarnContext(ctx, "Skipping post-promotion schedule validation: schedule list failed", slog.String("app_family_id", familyID.String()), slog.String("app_id", appID.String()))
		return nil
	}
	var warnings []SchedulePromotionWarning
	for _, sched := range schedules {
		// Leave already-disabled schedules untouched so operators only see warnings for runs stopped by this promotion.
		if !sched.Enabled {
			continue
		}
		entry := resolveScheduleManifestEntry(manifest, sched.EntryID)
		// Disable schedules whose target entry no longer exists on the promoted version.
		if entry == nil {
			// Log bounded diagnostics on disable failure without failing an already-committed promotion.
			if _, disableErr := disabler.DisableIncompatibleUnifiedAppSchedule(ctx, accountID, familyID, sched.ID, sched.Revision); disableErr != nil {
				slog.WarnContext(ctx, "Failed to disable incompatible schedule after promotion", slog.String("app_family_id", familyID.String()), slog.String("app_id", appID.String()), slog.String("schedule_id", sched.ID.String()))
			} else {
				warnings = append(warnings, SchedulePromotionWarning{
					ScheduleID: sched.ID.String(),
					Name:       sched.Name,
					EntryID:    sched.EntryID,
					Reason:     "entry_removed",
					Message:    "Schedule was disabled because its target entry no longer exists in the promoted version",
				})
			}
			continue
		}
		rawSchema, marshalErr := json.Marshal(entry.InputSchema)
		// Disable schedules whose saved input can no longer be validated against or no longer satisfies the new schema.
		if marshalErr != nil || validateScheduleSchema(rawSchema, sched.Input) != nil {
			// Log bounded diagnostics on disable failure without failing an already-committed promotion.
			if _, disableErr := disabler.DisableIncompatibleUnifiedAppSchedule(ctx, accountID, familyID, sched.ID, sched.Revision); disableErr != nil {
				slog.WarnContext(ctx, "Failed to disable incompatible schedule after promotion", slog.String("app_family_id", familyID.String()), slog.String("app_id", appID.String()), slog.String("schedule_id", sched.ID.String()))
			} else {
				warnings = append(warnings, SchedulePromotionWarning{
					ScheduleID: sched.ID.String(),
					Name:       sched.Name,
					EntryID:    sched.EntryID,
					Reason:     "input_schema_incompatible",
					Message:    "Schedule was disabled because its saved input does not match the promoted version's input schema",
				})
			}
		}
	}
	return warnings
}

// decodeUnifiedAppPromotion requires the exact target observed by the caller before changing traffic.
func decodeUnifiedAppPromotion(w http.ResponseWriter, r *http.Request) (uuid.UUID, error) {
	var input struct {
		Expected *string `json:"expected_active_app_id"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	// Missing state must not turn a stale request into an unconditional overwrite.
	if err := decoder.Decode(&input); err != nil || input.Expected == nil {
		return uuid.Nil, workspaceConfigHTTPError{status: 400, message: "expected_active_app_id is required"}
	}
	var extra any
	// Exactly one document is accepted at this mutation boundary.
	if err := decoder.Decode(&extra); err != io.EOF {
		return uuid.Nil, workspaceConfigHTTPError{status: 400, message: "invalid promotion request"}
	}
	// Empty explicitly represents a family whose serving version was deleted.
	if *input.Expected == "" {
		return uuid.Nil, nil
	}
	expected, err := uuid.Parse(*input.Expected)
	// A malformed previous identity cannot authorize changing the deployment.
	if err != nil {
		return uuid.Nil, workspaceConfigHTTPError{status: 400, message: "expected_active_app_id must be a UUID or empty"}
	}
	return expected, nil
}

// unifiedAppPromotionError keeps deployment conflicts distinct from infrastructure failures.
func unifiedAppPromotionError(err error) error {
	// A competing promotion must be reviewed before another mutation is attempted.
	if errors.Is(err, store.ErrUnifiedAppTrafficChanged) {
		return workspaceConfigHTTPError{status: 409, message: err.Error()}
	}
	// A deleted or corrupt retained bundle cannot receive new traffic.
	if errors.Is(err, store.ErrUnifiedAppBundleNotFound) || errors.Is(err, store.ErrUnifiedAppBundleDigestMismatch) {
		return workspaceConfigHTTPError{status: 409, message: "version is not ready to receive traffic"}
	}
	return err
}
