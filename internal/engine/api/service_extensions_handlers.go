package api

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
)

const maxPublishServiceBodyBytes = 64 << 10

type publishServiceRequest struct {
	ServiceRef             string              `json:"service_ref"`
	Version                string              `json:"version"`
	OwnerTeamSlug          string              `json:"owner_team,omitempty"`
	ParentServiceID        string              `json:"parent_service_id"`
	ParentServiceVersionID string              `json:"parent_service_version_id"`
	DefaultHeaders         map[string]string   `json:"default_headers,omitempty"`
	RetryConfig            *retrypolicy.Config `json:"retry_config,omitempty"`
	TimeoutMs              *int                `json:"timeout_ms,omitempty"`
	SourceHash             string              `json:"source_hash"`
}

// PublishServiceHandler handles POST /services/publish to persist immutable cross-repo service defaults.
func PublishServiceHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.services.publish")
		defer span.End()

		actor, ok := requireConfigActor(w, ctx, span, "service_publish")
		// Unauthenticated callers cannot publish shared service extensions.
		if !ok {
			return
		}
		// Mirror catalogue publish handlers: publishing shared cross-repo service defaults
		// requires workspace-scoped catalogue.manage authority.
		if err := accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionCatalogueManage,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
		}); err != nil {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusForbidden, message: "permission denied"})
			return
		}
		repo, ok := s.(store.ServiceExtensionStore)
		// Fail explicitly when the backing store lacks published-service storage.
		if !ok {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "service extension storage is unavailable"})
			return
		}
		req, err := decodePublishServiceRequest(w, r)
		// Reject malformed or unknown-field payloads before resolving teams or mutating state.
		if err != nil {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()})
			return
		}
		owner, err := resolveConfigPlanOwner(ctx, s, nil, actor, req.OwnerTeamSlug)
		// Reject archived/unknown team slugs or missing subject identity before writing.
		if err != nil {
			writeSDKConfigError(w, err)
			return
		}
		svc, err := buildPublishedServiceFromRequest(req, owner)
		// Validate parent UUIDs, headers, retry policy, and timeout bounds before persistence.
		if err != nil {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()})
			return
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

// buildPublishedServiceFromRequest parses parent UUIDs and delegates header, retry,
// and timeout validation to store.ValidatePublishedService as the single source of truth.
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
		RetryConfig:            req.RetryConfig,
		TimeoutMs:              req.TimeoutMs,
		SourceHash:             strings.TrimSpace(req.SourceHash),
	}
	// Rely on store.ValidatePublishedService to normalize headers and enforce header/retry/timeout rules once.
	if err := store.ValidatePublishedService(&svc); err != nil {
		return store.PublishedService{}, err
	}
	return svc, nil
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
