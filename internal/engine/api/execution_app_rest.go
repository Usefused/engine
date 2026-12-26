package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type capabilityExecutionEnvelope struct {
	Operation            string                  `json:"operation,omitempty"`
	RunID                *uuid.UUID              `json:"runId,omitempty"`
	Attempt              int                     `json:"attempt,omitempty"`
	BucketID             *uuid.UUID              `json:"bucketId,omitempty"`
	ExecutionID          uuid.UUID               `json:"executionId"`
	AppID                uuid.UUID               `json:"-"`
	AppFamilyID          uuid.UUID               `json:"appFamilyId"`
	Version              string                  `json:"version"`
	Status               string                  `json:"status"`
	Mode                 string                  `json:"mode"`
	SourceExecutionID    *uuid.UUID              `json:"sourceExecutionId,omitempty"`
	SourceScheduleID     *uuid.UUID              `json:"sourceScheduleId,omitempty"`
	SourceWebhookEventID string                  `json:"sourceWebhookEventId,omitempty"`
	ReadHandle           string                  `json:"readHandle,omitempty"`
	Output               json.RawMessage         `json:"output,omitempty"`
	Error                *restExecutionErrorBody `json:"error,omitempty"`
	CreatedAt            time.Time               `json:"createdAt"`
	CompletedAt          *time.Time              `json:"completedAt,omitempty"`
}

// MountUnifiedAppRoutes adds recovery history, rerun and replay to the existing execution endpoint.
func MountUnifiedAppRoutes(router chi.Router, server *EngineGRPCServer) {
	// A missing server cannot accidentally publish a route without authentication.
	if router == nil || server == nil {
		return
	}
	router.Post("/v1/apps/{app_id}/executions/{execution_id}/rerun", server.handleCapabilityRerun)
	router.Get("/v1/apps/{app_id}/executions/{execution_id}/attempts", server.handleCapabilityAttempts)
	router.Post("/v1/apps/{app_id}/executions/{execution_id}/replay", server.handleCapabilityReplay)
}

// tryUnifiedAppRun resolves and invokes a Unified App operation strictly through its
// immutable Manifest v2 (manifest.Exports) contract.
func (s *EngineGRPCServer) tryUnifiedAppRun(writer http.ResponseWriter, request *http.Request, scope *store.AppRuntime, identity auth.RuntimeIdentity, decoded restExecutionRequest, canonical []byte) bool {
	ctx, span := otel.Tracer("engine").Start(request.Context(), "engine.unified_app.execute")
	defer span.End()
	span.SetAttributes(attribute.String("execution.trigger", "caller"), attribute.String("execution.mode", "live"))
	bundle, resolvedEntry, found, requestErr := s.findUnifiedAppBundleForOperation(ctx, identity, scope.Version, decoded.Operation)
	// Without a bundle no authored operation can execute on this app version.
	if !found && requestErr == nil {
		return false
	}
	// Preserve resolved runtime errors (auth, version conflict, or invalid bundle) instead of falling through.
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return true
	}
	// Parse bounded Idempotency-Key BEFORE checking expected_app_id or current-version schema rules
	// so retries of an earlier version always locate and replay their original fence.
	rawKey, keyHash, requestErr := parseOptionalAppRequestIdempotencyKey(request)
	// Reject malformed or unbounded idempotency headers before dispatching any work.
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return true
	}
	wait, requested, requestErr := capabilityWaitBudget(request)
	// Reject invalid wait header bounds before executing or queuing the operation.
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return true
	}
	// Coordinate fused_app_requests fencing for keyed "on"/"required" entries.
	if handled, fencedResult, fencedErr := s.executeUnifiedAppWithRequestFence(writer, request.WithContext(ctx), appRequestAdmissionContext{
		scope: scope, identity: identity, bundle: bundle, resolvedEntry: resolvedEntry,
		decoded: decoded, canonical: canonical, rawKey: rawKey, keyHash: keyHash,
		wait: wait, waitRequested: requested,
	}); handled {
		writeCapabilityRun(writer, span, fencedResult, fencedErr)
		return true
	}
	// A schema-bound client must never run a promoted replacement between selection and dispatch.
	if requestErr = validateUnifiedAppExpectedVersion(decoded.ExpectedAppID, identity.AppID); requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return true
	}
	result, requestErr := s.dispatchUnifiedAppEntry(ctx, identity, scope.Version, bundle, resolvedEntry, decoded, canonical, rawKey, models.EngineExecutionTransportREST, wait, requested)
	writeCapabilityRun(writer, span, result, requestErr)
	return true
}

// dispatchUnifiedAppEntry routes native exports to the zero-JS physical fast path
// and function exports to the durable JS/WASM capability executor.
func (s *EngineGRPCServer) dispatchUnifiedAppEntry(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	version string,
	bundle *store.UnifiedAppBundle,
	resolvedEntry *resolvedUnifiedAppEntry,
	decoded restExecutionRequest,
	canonical []byte,
	idempotencyKey string,
	transport string,
	wait time.Duration,
	waitRequested bool,
) (capabilityExecutionEnvelope, *restExecutionError) {
	// Enforce entry-kind-specific control rules before touching any runtime or store.
	if requestErr := validateUnifiedAppRESTControls(decoded, resolvedEntry.EntryKind); requestErr != nil {
		return capabilityExecutionEnvelope{}, requestErr
	}
	// Hydrate precomputed Manifest v2 cache and service/operation execution policy metadata only when nil on struct literals.
	if resolvedEntry != nil && resolvedEntry.CacheMeta == nil && bundle != nil && len(bundle.Manifest) > 0 {
		copiedEntry := *resolvedEntry
		copiedEntry.CacheMeta = ensureManifestOperationMeta(resolvedEntry.CacheMeta, bundle)
		resolvedEntry = &copiedEntry
	}
	// Native exports execute purely in Go without allocating a JS/WASM worker.
	if resolvedEntry.EntryKind == "native" {
		return s.executeNativeUnifiedAppEntry(ctx, identity, version, resolvedEntry, decoded, canonical, idempotencyKey, transport)
	}
	manifest := synthesizeV2RunManifest(resolvedEntry)
	spec := capabilityRunSpec{
		transport: transport,
		identity:  identity, version: version, bundle: bundle,
		manifest: manifest, resolvedEntry: resolvedEntry,
		EntryID: resolvedEntry.EntryID, PublicOperation: resolvedEntry.PublicPath,
		input: decoded.Input, mode: "live", bucketID: decoded.BucketID,
	}
	// A caller asking for a wait budget receives a durable pending handle when that budget ends.
	if waitRequested {
		return s.executeCapabilityRunWithWait(ctx, spec, wait)
	}
	return s.executeCapabilityRun(ctx, spec)
}

// executeNativeUnifiedAppEntry invokes a single pinned physical operation with zero
// JS/WASM execution and projects the result into the v2 execution envelope.
func (s *EngineGRPCServer) executeNativeUnifiedAppEntry(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	version string,
	resolvedEntry *resolvedUnifiedAppEntry,
	decoded restExecutionRequest,
	canonical []byte,
	idempotencyKey string,
	transport string,
) (capabilityExecutionEnvelope, *restExecutionError) {
	binding, ok := singleExactOperationBinding(resolvedEntry)
	// Fail closed unless this native entry pins exactly one immutable physical endpoint.
	if !ok {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_invalid", "native unified app entry must pin exactly one operation")
	}
	// Guard against unwired runtime adapters before allocating execution context.
	if s.restRuntime == nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app runtime is unavailable")
	}
	// Attach Go-only entry authorization before runtime calls so physical dispatch enforces exact pins.
	ctx = withInternalEntryInvocation(ctx, newInternalEntryInvocation(resolvedEntry.EntryID, resolvedEntry.PublicPath, identity.TokenID.String(), resolvedEntry.AllowedOperationPins))
	// Preserve REST transport context on REST ingress so downstream accounting matches SDK REST.
	physTransport := transport
	if physTransport == "" || physTransport == models.EngineExecutionTransportREST {
		ctx = sandbox.ContextWithRESTExecutionTransport(ctx)
		physTransport = models.EngineExecutionTransportREST
	}
	// Acquire the app runtime connection for the duration of exact-pin resolution and dispatch.
	if err := s.restRuntime.ConnectAppRuntime(ctx, identity.AppID); err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app runtime is unavailable")
	}
	defer s.restRuntime.DisconnectAppRuntime(identity.AppID)
	resolvedOps, err := s.restRuntime.ResolveExactPhysicalOperations(ctx, identity.AppID, []sandbox.ExactOperationBinding{binding})
	// Missing or failed exact pin resolution cannot fall back to name-based lookup.
	if err != nil {
		return capabilityExecutionEnvelope{}, restErrorFromExecution(err)
	}
	// Fail closed unless resolution returned exactly the single pinned endpoint.
	if len(resolvedOps) != 1 {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app runtime is unavailable")
	}
	// Derive a deterministic replay hash even for in-process callers (MCP/attached) without raw HTTP bytes.
	hashSource := canonical
	if len(hashSource) == 0 {
		if encoded, marshalErr := json.Marshal(decoded); marshalErr == nil {
			hashSource = encoded
		}
	}
	createdAt := time.Now().UTC()
	executionID := uuid.New()
	// Attach verified Manifest v2 cache policy, reverse clearedBy invalidations, and service/operation execution policies (never expanding grants).
	ctx = attachOperationExecutionMeta(ctx, identity.AppID, resolvedEntry.CacheMeta, binding, decoded.ForceRefresh, s.masterKey)
	result, requestErr := s.executePhysicalRESTCall(ctx, identity, resolvedOps[0], decoded, hashSource, idempotencyKey, physTransport)
	// Propagate validation or physical execution failures unchanged.
	if requestErr != nil {
		return capabilityExecutionEnvelope{}, requestErr
	}
	completedAt := time.Now().UTC()
	return capabilityExecutionEnvelope{
		Operation:   resolvedEntry.PublicPath,
		BucketID:    decoded.BucketID,
		ExecutionID: executionID,
		AppID:       identity.AppID,
		AppFamilyID: identity.AppFamilyID,
		Version:     version,
		Status:      "succeeded",
		Mode:        "live",
		Output:      json.RawMessage(result.Body),
		CreatedAt:   createdAt,
		CompletedAt: &completedAt,
	}, nil
}

// admitUnifiedAppTraffic rejects old exact versions after their family promotes a ready replacement.
func (s *EngineGRPCServer) admitUnifiedAppTraffic(ctx context.Context, appID uuid.UUID) *restExecutionError {
	targets, ok := s.store.(store.UnifiedAppTargetStore)
	// A missing authoritative target store cannot establish the active version.
	if !ok {
		return newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "unified app target is unavailable")
	}
	active, err := targets.IsUnifiedAppTrafficTarget(ctx, appID)
	// Persistence errors cannot permit execution through a stale app ID.
	if err != nil {
		return newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "unified app target is unavailable")
	}
	// A promoted sibling may keep historical records while this version stops receiving traffic.
	if !active {
		return newRESTExecutionError(http.StatusConflict, "app_version_not_current", "unified app version is not current")
	}
	return nil
}

// validateUnifiedAppRESTControls allows provider selector/pagination only on native exports
// and keeps them out of authored function contracts.
func validateUnifiedAppRESTControls(request restExecutionRequest, entryKind string) *restExecutionError {
	// Native exports map directly to a single pinned physical endpoint and accept provider controls.
	if entryKind == "native" {
		return nil
	}
	// Authored functions own their selected workspace calls and selectors.
	if request.Selector != nil || request.Pagination != nil {
		return newRESTExecutionError(http.StatusBadRequest, "invalid_request", "function exports accept only operation, input and optional bucket_id")
	}
	return nil
}

// findUnifiedAppBundleForOperation loads and verifies a Manifest v2 app bundle and resolves
// the requested public operation strictly through manifest.Exports with token enforcement.
func (s *EngineGRPCServer) findUnifiedAppBundleForOperation(ctx context.Context, identity auth.RuntimeIdentity, version string, publicPath string) (*store.UnifiedAppBundle, *resolvedUnifiedAppEntry, bool, *restExecutionError) {
	bundle, manifestVersion, found, requestErr := s.loadVerifiedUnifiedAppBundle(ctx, identity.AppID)
	if requestErr != nil || !found {
		return nil, nil, found, requestErr
	}
	// Reject legacy Manifest v1 bundles; only Manifest v2 is servable.
	if manifestVersion != UnifiedAppManifestV2SchemaVersion {
		return nil, nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_invalid", "unified app bundle must use Manifest v2")
	}
	resolved, err := resolveUnifiedAppEntry(bundle.Manifest, publicPath)
	// Unknown or private entry names fail closed with HTTP 404 before any execution or fallback.
	if errors.Is(err, ErrUnifiedAppExportNotFound) {
		return nil, nil, true, newRESTExecutionError(http.StatusNotFound, "operation_not_found", "operation is not exported by this unified app")
	}
	// Reject corrupt or inconsistent v2 bundles before admitting any execution.
	if err != nil {
		return nil, nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_invalid", "unified app bundle is invalid")
	}
	// Enforce restricted token allowlist strictly against the resolved public export path.
	if !identity.AllowsOperation(resolved.PublicPath) {
		return nil, nil, true, newRESTExecutionError(http.StatusForbidden, "operation_not_allowed", "token does not allow this operation")
	}
	resolved.AppID = identity.AppID
	resolved.AppFamilyID = identity.AppFamilyID
	resolved.Version = version
	return bundle, resolved, true, nil
}

// loadVerifiedUnifiedAppBundle fetches one Manifest v2 bundle via the shared store verifier,
// falling back to missingUnifiedAppBundle so legacy raw execute remains available for non-bundled SDKs.
func (s *EngineGRPCServer) loadVerifiedUnifiedAppBundle(ctx context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, int, bool, *restExecutionError) {
	bundle, manifest, found, reqErr := findVerifiedUnifiedAppBundleFromStore(ctx, s.store, appID)
	// Preserve digest, version-header, and strict Manifest v2 validation errors without falling through.
	if reqErr != nil {
		return nil, 0, true, reqErr
	}
	// Delegate absent storage or bundle rows to missingUnifiedAppBundle so raw execute stays allowed when unbundled.
	if !found {
		_, _, missingFound, missingErr := s.missingUnifiedAppBundle(ctx, appID)
		return nil, 0, missingFound, missingErr
	}
	return bundle, manifest.SchemaVersion, true, nil
}

// findVerifiedUnifiedAppBundleFromStore loads, digest-verifies, and strictly decodes a Manifest v2 bundle
// pinned to appID so HTTP start admission and runtime executors share one integrity check.
func findVerifiedUnifiedAppBundleFromStore(ctx context.Context, s store.Store, appID uuid.UUID) (*store.UnifiedAppBundle, *UnifiedAppManifestV2, bool, *restExecutionError) {
	bundles, ok := s.(store.UnifiedAppBundleStore)
	// Return not-found without error so legacy execute callers can apply missingUnifiedAppBundle while hook callers fail closed.
	if !ok {
		return nil, nil, false, nil
	}
	bundle, err := bundles.GetUnifiedAppBundle(ctx, appID)
	// Absent rows stay distinguishable so callers can decide whether raw execution is allowed.
	if errors.Is(err, store.ErrUnifiedAppBundleNotFound) {
		return nil, nil, false, nil
	}
	// Propagate storage outages distinctly from missing bundles so callers fail closed.
	if err != nil {
		return nil, nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_unavailable", "unified app bundle is unavailable")
	}
	app, err := s.GetApp(ctx, appID)
	// Missing app metadata cannot authorize execution of an attached bundle.
	if err != nil || app == nil {
		return nil, nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_invalid", "unified app bundle is invalid")
	}
	manifest, _, verifyErr := verifyUnifiedAppRuntimeBundle(app, bundle)
	// Corrupt, non-v2, or unsealed bundles fail closed before any execution or provider call.
	if verifyErr != nil {
		var v2Err *ManifestV2ValidationError
		// Preserve the distinct unsupported-schema diagnostic when a non-v2 manifest is rejected.
		if errors.As(verifyErr, &v2Err) && v2Err.Code == ManifestV2ErrUnsupportedSchema {
			return nil, nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_invalid", "unified app bundle must use Manifest v2")
		}
		return nil, nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_invalid", "unified app bundle is invalid")
	}
	return bundle, manifest, true, nil
}

// findUnifiedAppBundle loads and validates a Manifest v2 bundle pinned to the exact app version,
// retaining missingUnifiedAppBundle fallback for legacy raw execute.
func (s *EngineGRPCServer) findUnifiedAppBundle(ctx context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, *UnifiedAppManifestV2, bool, *restExecutionError) {
	bundle, manifest, found, requestErr := findVerifiedUnifiedAppBundleFromStore(ctx, s.store, appID)
	// Preserve integrity and Manifest v2 validation errors before checking legacy unbundled fallback.
	if requestErr != nil {
		return nil, nil, true, requestErr
	}
	// Confirm whether an absent bundle permits legacy raw execute or indicates a planned-but-unattached version.
	if !found {
		_, _, missingFound, missingErr := s.missingUnifiedAppBundle(ctx, appID)
		return nil, nil, missingFound, missingErr
	}
	return bundle, manifest, true, nil
}

// missingUnifiedAppBundle permits raw execute only when the immutable app version never planned hosted code.
func (s *EngineGRPCServer) missingUnifiedAppBundle(ctx context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, *unifiedAppManifest, bool, *restExecutionError) {
	app, err := s.store.GetApp(ctx, appID)
	// A failed identity read cannot prove that raw execute is the intended version contract.
	if err != nil || app == nil {
		return nil, nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_unavailable", "unified app bundle is unavailable")
	}
	// Hosted code approved at apply must be attached before this app can run execute.
	if app.BundleDigest != "" {
		return nil, nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_unavailable", "unified app bundle is unavailable")
	}
	return nil, nil, false, nil
}

// newExecutionReadHandle creates an unguessable handle while storing only its digest.
func newExecutionReadHandle() (string, string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", "", err
	}
	handle := hex.EncodeToString(random[:])
	digest := sha256.Sum256([]byte(handle))
	return handle, hex.EncodeToString(digest[:]), nil
}

// capabilityCompletion distinguishes an interrupted provider call from an ordinary authored failure.
func capabilityCompletion(runErr, ctxErr error, providerStarted bool) (string, string) {
	// A completed, validated output is the only success state.
	if runErr == nil {
		return "succeeded", ""
	}
	// Cancellation after provider dispatch leaves its outcome uncertain.
	if ctxErr != nil && providerStarted {
		return "indeterminate", "execution_interrupted"
	}
	// Admission failures happen before authored code and remain safe, actionable public categories.
	if errors.Is(runErr, sandbox.ErrCapabilityAdmissionFull) || errors.Is(runErr, sandbox.ErrCapabilityWorkerOverloaded) {
		return "failed", "execution_capacity_exceeded"
	}
	if errors.Is(runErr, sandbox.ErrCapabilityAdmissionTimeout) {
		return "failed", "execution_queue_timeout"
	}
	// Error categories are bounded metadata; exception messages remain private.
	var diagnostic *executionappvm.DiagnosticError
	if errors.As(runErr, &diagnostic) {
		switch diagnostic.Phase {
		case "timeout":
			// Timed-out provider work may have committed a side effect and must not imply retry safety.
			if providerStarted {
				return "indeterminate", "execution_interrupted"
			}
			return "failed", "execution_timeout"
		case "input_validation":
			return "failed", "input_validation_failed"
		case "output_validation":
			return "failed", "output_validation_failed"
		}
	}
	return "failed", "execution_failed"
}

// capabilityPublicError returns the authored message without the private stack or response payload.
func capabilityPublicError(code string, failures ...error) string {
	// Successful records carry no public error message.
	if code == "" {
		return ""
	}
	// Infrastructure queue failures disclose no authored input, provider output, or exception details.
	switch code {
	case "execution_capacity_exceeded":
		return "Unified App execution capacity is full; try again later."
	case "execution_queue_timeout":
		return "Unified App execution did not start before the queue wait expired."
	}
	// Only interpreter exceptions are caller-facing; infrastructure errors retain a bounded explanation.
	if len(failures) > 0 && (code == "execution_failed" || code == "input_validation_failed" || code == "output_validation_failed") {
		var diagnostic *executionappvm.DiagnosticError
		// The VM separates message from stack and raw response before this projection.
		if errors.As(failures[0], &diagnostic) && strings.TrimSpace(diagnostic.Message) != "" {
			return executionappvm.BoundDiagnostic(diagnostic.Message)
		}
	}
	return "unified app did not complete successfully"
}

// projectCapabilityExecution returns the authored output and one-time read handle while keeping stored search data private.
func projectCapabilityExecution(record *store.ExecutionResult, readHandle string) capabilityExecutionEnvelope {
	projected := capabilityExecutionEnvelope{
		Operation: record.PublicOperation,
		RunID:     record.RunID, Attempt: record.Attempt,
		BucketID:    record.BucketID,
		ExecutionID: record.ID, AppID: record.AppID, AppFamilyID: record.AppFamilyID, Version: record.AppVersion,
		Status: record.Status, Mode: record.Mode,
		SourceExecutionID: record.SourceExecutionID, ReadHandle: readHandle,
		SourceWebhookEventID: record.SourceWebhookEventID,
		SourceScheduleID:     record.SourceScheduleID,
		Output:               record.Output,
		CreatedAt:            record.CreatedAt, CompletedAt: record.CompletedAt,
	}
	// Errors have a bounded public projection distinct from private provider diagnostics.
	if record.ErrorCode != "" {
		projected.Error = &restExecutionErrorBody{Code: record.ErrorCode, Message: record.ErrorMessage}
	}
	return projected
}

// writeCapabilityRun publishes the common execution envelope and bounded logical OTEL outcome.
func writeCapabilityRun(writer http.ResponseWriter, span trace.Span, result capabilityExecutionEnvelope, requestErr *restExecutionError) {
	// Rejections have no accepted execution ID and use the standard REST error projection.
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return
	}
	span.SetAttributes(attribute.String("app.id", result.AppID.String()),
		attribute.String("execution.id", result.ExecutionID.String()), attribute.String("execution.status", result.Status))
	// A failed authored run still returns its durable ID while OTEL marks the logical outcome.
	if result.Error != nil {
		span.SetStatus(codes.Error, result.Error.Code)
	}
	status := http.StatusOK
	// A queued or running execution is retrievable by ID while its worker continues.
	if result.Status == "queued" || result.Status == "running" {
		status = http.StatusAccepted
	}
	writeRESTExecutionJSON(writer, status, result)
}

// writeCapabilityError records a bounded OTEL failure before using the shared REST error envelope.
func writeCapabilityError(writer http.ResponseWriter, span trace.Span, err *restExecutionError) {
	// Handler errors are always classified without copying request or provider content into telemetry.
	if err == nil {
		return
	}
	span.SetAttributes(attribute.String("execution.status", "rejected"), attribute.String("error.code", err.code))
	span.SetStatus(codes.Error, err.code)
	writeRESTExecutionError(writer, err)
}
