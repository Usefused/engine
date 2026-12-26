package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

type unifiedAppSource struct {
	scope    *store.AppRuntime
	identity auth.RuntimeIdentity
	appID    uuid.UUID
	result   *store.ExecutionResult
}

// loadUnifiedAppSource enforces the same app token and read handle for rerun and replay.
func (s *EngineGRPCServer) loadUnifiedAppSource(ctx context.Context, request *http.Request) (unifiedAppSource, *restExecutionError) {
	// Names resolve to a token-scoped family before the shared ID-based authorization path.
	appID, requestErr := s.resolveRESTAppReference(request)
	if requestErr != nil {
		return unifiedAppSource{}, requestErr
	}
	scope, identity, requestErr := s.authenticateRESTEndpoint(request.WithContext(ctx), appID)
	if requestErr != nil {
		return unifiedAppSource{}, requestErr
	}
	// Rerun and replay belong to authored Unified Apps, never ordinary SDK raw results.
	if scope.Kind != store.AppKindUnifiedApp {
		return unifiedAppSource{}, newRESTExecutionError(http.StatusForbidden, "app_scope_unavailable", "Unified App scope is unavailable")
	}
	// A retained source is readable after promotion, but replay and rerun create new traffic.
	if requestErr := s.admitUnifiedAppTraffic(ctx, identity.AppID); requestErr != nil {
		return unifiedAppSource{}, requestErr
	}
	sourceID, err := uuid.Parse(chi.URLParam(request, "execution_id"))
	// A malformed source cannot select another app's retained input or replay evidence.
	if err != nil || sourceID == uuid.Nil {
		return unifiedAppSource{}, newRESTExecutionError(http.StatusBadRequest, "invalid_request", "execution_id must be a UUID")
	}
	result, requestErr := s.authorizedEndpointExecutionResult(ctx, request, scope, appID, sourceID)
	if requestErr != nil {
		return unifiedAppSource{}, requestErr
	}
	// Retained input and replay evidence belong to their original code contract; never silently reinterpret them.
	if result.AppID != identity.AppID {
		return unifiedAppSource{}, newRESTExecutionError(http.StatusConflict, "app_version_not_current", "source execution belongs to a different version; submit a new execution to use current traffic")
	}
	return unifiedAppSource{scope: scope, identity: identity, appID: identity.AppID, result: result}, nil
}

// handleCapabilityRerun recovers saved progress when available, retaining caller authorization and idempotency.
func (s *EngineGRPCServer) handleCapabilityRerun(writer http.ResponseWriter, request *http.Request) {
	ctx, span := otel.Tracer("engine").Start(request.Context(), "engine.unified_app.rerun")
	defer span.End()
	span.SetAttributes(attribute.String("execution.trigger", "caller"), attribute.String("execution.mode", "rerun"))
	source, requestErr := s.loadUnifiedAppSource(ctx, request)
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return
	}
	// Recovery-enabled runs share one snapshot-aware path for manual and automatic attempts.
	if s.trySnapshotRerun(writer, request.WithContext(ctx), span, source) {
		return
	}
	// A still-running source has no stable retained input/outcome for explicit rerun.
	if source.result.Status == "queued" || source.result.Status == "running" {
		writeCapabilityError(writer, span, newRESTExecutionError(http.StatusConflict, "execution_pending", "execution has not completed"))
		return
	}
	keyHash, requestErr := rerunIdempotencyKeyHash(request)
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return
	}
	bundle, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, source.appID)
	// Rerun requires the same exact-version authored bundle that created the source.
	if !found && requestErr == nil {
		requestErr = newRESTExecutionError(http.StatusNotFound, "bundle_not_found", "unified app bundle is unavailable")
	}
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return
	}
	resolvedEntry, resolveErr := resolveReplayEntry(bundle.Manifest, manifest, source.result)
	// Rerun must execute strictly the same Manifest v2 entry as the original run.
	if resolveErr != nil {
		writeCapabilityError(writer, span, newRESTExecutionError(http.StatusConflict, "rerun_unavailable", "execution entry cannot be resolved for rerun"))
		return
	}
	result, requestErr := s.executeCapabilityRun(ctx, capabilityRunSpec{
		identity: source.identity, version: source.scope.Version, bundle: bundle,
		manifest: synthesizeV2RunManifest(resolvedEntry), resolvedEntry: resolvedEntry,
		EntryID: resolvedEntry.EntryID, PublicOperation: resolvedEntry.PublicPath,
		input: source.result.Input, mode: "rerun", bucketID: source.result.BucketID,
		sourceExecutionID: &source.result.ID, idempotencyKeyHash: keyHash,
	})
	writeCapabilityRun(writer, span, result, requestErr)
}

// rerunIdempotencyKeyHash binds duplicate submissions without persisting the caller's raw key.
func rerunIdempotencyKeyHash(request *http.Request) (string, *restExecutionError) {
	values := request.Header.Values("Idempotency-Key")
	// Exactly one bounded visible key is required because a rerun may repeat provider mutations.
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 256 || strings.TrimSpace(values[0]) != values[0] {
		return "", newRESTExecutionError(http.StatusBadRequest, "idempotency_key_required", "a valid Idempotency-Key is required")
	}
	for _, character := range values[0] {
		// Control characters cannot cross a header or become a stable retry identity.
		if character < 0x21 || character > 0x7e {
			return "", newRESTExecutionError(http.StatusBadRequest, "idempotency_key_required", "a valid Idempotency-Key is required")
		}
	}
	digest := sha256.Sum256([]byte(values[0]))
	return hex.EncodeToString(digest[:]), nil
}
