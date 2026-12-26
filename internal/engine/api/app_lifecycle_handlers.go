package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/applifecycle"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type appDeprecationRequest struct {
	Message                 string `json:"message"`
	PlannedDeactivationDate string `json:"planned_deactivation_at,omitempty"`
}

type appLifecycleResponse struct {
	Status      string `json:"status"`
	AppFamilyID string `json:"app_family_id"`
	AppID       string `json:"app_id"`
}

type appFamilyArchiveResponse struct {
	Status      string `json:"status"`
	AppFamilyID string `json:"app_family_id"`
}

func DeprecateAppHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.app.deprecate")
		defer span.End()

		actor, app, err := lifecycleActorAndApp(ctx, s, r)
		if err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		request, plannedAt, err := decodeAppDeprecationRequest(r)
		if err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}

		span.SetAttributes(attribute.String("actor.type", string(actor.Kind)))
		if err := applifecycle.New(s).Deprecate(ctx, app.AppID, request.Message, plannedAt); err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		span.SetAttributes(attribute.String("outcome", "deprecated"))
		writeJSON(w, appLifecycleResponse{Status: "deprecated", AppFamilyID: app.AppFamilyID.String(), AppID: app.AppID.String()})
	}
}

func UndeprecateAppHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.app.undeprecate")
		defer span.End()

		actor, app, err := lifecycleActorAndApp(ctx, s, r)
		if err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		span.SetAttributes(attribute.String("actor.type", string(actor.Kind)))
		if err := applifecycle.New(s).Undeprecate(ctx, app.AppID); err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		span.SetAttributes(attribute.String("outcome", "active"))
		writeJSON(w, appLifecycleResponse{Status: "active", AppFamilyID: app.AppFamilyID.String(), AppID: app.AppID.String()})
	}
}

func DeactivateAppHandler(s store.Store, proxy Forwarder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.app.deactivate")
		defer span.End()

		actor, app, err := lifecycleActorAndApp(ctx, s, r)
		if err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		span.SetAttributes(attribute.String("actor.type", string(actor.Kind)))
		if err := applifecycle.New(s).Deactivate(ctx, app.AppID, actor.SubjectID); err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}

		cleanupDeactivatedAppRuntime(ctx, s, app, proxy)
		span.SetAttributes(attribute.String("outcome", "deactivated"))
		writeJSON(w, appLifecycleResponse{Status: "deactivated", AppFamilyID: app.AppFamilyID.String(), AppID: app.AppID.String()})
	}
}

// ArchiveAppFamilyHandler deletes an empty logical app while retaining its historical identity for the Archive view.
func ArchiveAppFamilyHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.app_family.archive")
		defer span.End()

		actor, ok := accesscontrol.ActorFromContext(ctx)
		// Family deletion is a user mutation and must never run without an exact workspace actor.
		if !ok || actor.AccountID == uuid.Nil || actor.SubjectID == uuid.Nil {
			writeAppLifecycleError(w, span, workspaceConfigHTTPError{status: http.StatusUnauthorized, message: "authenticated actor required"})
			return
		}
		appFamilyID, err := uuid.Parse(chi.URLParam(r, "app_family_id"))
		// Malformed identities must not be interpreted as a broad family mutation.
		if err != nil {
			writeAppLifecycleError(w, span, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "app_family_id must be a UUID"})
			return
		}
		requirement := accesscontrol.Requirement{
			Permission: accesscontrol.PermissionAppManage,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: appFamilyID},
		}
		// The family itself is the authorization boundary even after its final version is removed.
		if err := (accesscontrol.SnapshotAuthorizer{}).CheckAll(ctx, actor, requirement); err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		// Persistence owns the all-or-nothing token, grant, bucket, and identity transition.
		if err := s.ArchiveAppFamily(ctx, actor.AccountID, appFamilyID); err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		span.SetAttributes(attribute.String("app.family_id", appFamilyID.String()), attribute.String("outcome", "archived"))
		writeJSON(w, appFamilyArchiveResponse{Status: "archived", AppFamilyID: appFamilyID.String()})
	}
}

func lifecycleActorAndApp(ctx context.Context, s store.Store, r *http.Request) (accesscontrol.Actor, *store.App, error) {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	if !ok || actor.AccountID == uuid.Nil || actor.SubjectID == uuid.Nil {
		return accesscontrol.Actor{}, nil, workspaceConfigHTTPError{status: http.StatusUnauthorized, message: "authenticated actor required"}
	}
	appID, err := uuid.Parse(chi.URLParam(r, "app_id"))
	if err != nil {
		return accesscontrol.Actor{}, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "app_id must be a UUID"}
	}
	app, err := appOwnedBy(ctx, s, actor.AccountID, appID)
	if err != nil {
		return accesscontrol.Actor{}, nil, err
	}
	return actor, app, nil
}

func appOwnedBy(ctx context.Context, s store.Store, accountID, appID uuid.UUID) (*store.App, error) {
	app, err := s.GetApp(ctx, appID)
	if errors.Is(err, store.ErrAppNotFound) {
		return nil, workspaceConfigHTTPError{status: http.StatusNotFound, message: "app not found"}
	}
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to load app"}
	}
	if app.AccountID != accountID {
		return nil, workspaceConfigHTTPError{status: http.StatusForbidden, message: "app is not available in this workspace"}
	}
	return app, nil
}

func decodeAppDeprecationRequest(r *http.Request) (appDeprecationRequest, *time.Time, error) {
	var request appDeprecationRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		return request, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid deprecation request"}
	}
	request.Message = strings.TrimSpace(request.Message)
	if request.Message == "" {
		return request, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "message is required"}
	}
	if strings.TrimSpace(request.PlannedDeactivationDate) == "" {
		return request, nil, nil
	}
	plannedAt, err := time.Parse(time.RFC3339, request.PlannedDeactivationDate)
	if err != nil {
		return request, nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "planned_deactivation_at must be RFC3339"}
	}
	return request, &plannedAt, nil
}

// cleanupDeactivatedAppRuntime deletes any generated package or v2 SDK artifacts and always terminates
// local MCP sessions bound to the deactivated app version.
func cleanupDeactivatedAppRuntime(ctx context.Context, s store.Store, app *store.App, proxy Forwarder) {
	// Guard nil app pointers defensively during partial test wiring.
	if app == nil {
		return
	}
	// External package cleanup applies only to generated SDKs and must never skip session teardown.
	if app.GeneratorVersion != "" {
		if err := deleteRegistryPackage(ctx, proxy, app.AppID); err != nil {
			// Engine authorization is already permanently denied. Package deletion
			// is external cleanup and must never roll the executable state back.
			slog.WarnContext(ctx, "app package cleanup pending", slog.Any("error", err), slog.String("app_id", app.AppID.String()))
		}
	}
	// Delete Registry v2 per-language artifacts for deactivated unified apps that staged them.
	if artStore, ok := s.(store.AppSDKArtifactStore); ok {
		if artifacts, err := artStore.ListAppSDKArtifacts(ctx, app.AppID); err == nil && len(artifacts) > 0 {
			if delErr := deleteRegistryResource(ctx, proxy, "/app-sdk-artifacts/", app.AppID); delErr != nil {
				// Deactivation is already committed locally; external artifact deletion stays best-effort.
				slog.WarnContext(ctx, "app SDK artifact cleanup pending", slog.Any("error", delErr), slog.String("app_id", app.AppID.String()))
			}
		}
	}
	// Always terminate hosted MCP sessions, including for generated SDKs with hosted_mcp enabled.
	sandbox.TerminateMCPSessionsForApp(app.AppID.String())
}

// deleteRegistryPackage removes a legacy SDK package record via the shared Registry delete helper.
func deleteRegistryPackage(ctx context.Context, proxy Forwarder, appID uuid.UUID) error {
	return deleteRegistryResource(ctx, proxy, "/sdk-packages/", appID)
}

// writeAppLifecycleError maps shared version and family outcomes to stable non-disclosing HTTP errors.
func writeAppLifecycleError(w http.ResponseWriter, span trace.Span, err error) {
	span.SetAttributes(attribute.String("outcome", "failed"))
	// Exact-version removal retains its established not-found contract.
	if errors.Is(err, store.ErrAppNotFound) {
		writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusNotFound, message: "app not found"})
		return
	}
	// Archived or cross-workspace family identities share the same non-disclosing response.
	if errors.Is(err, store.ErrAppFamilyNotFound) {
		writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusNotFound, message: "app family not found"})
		return
	}
	// Every immutable version must be deactivated before the logical family can release its name.
	if errors.Is(err, store.ErrAppFamilyNotEmpty) {
		writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusConflict, message: "deactivate every app version before deleting the app"})
		return
	}
	writeSDKConfigError(w, err)
}
