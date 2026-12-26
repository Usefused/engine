package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

// handleCapabilityReplay runs the retained bundle and input against recorded calls without provider access.
func (s *EngineGRPCServer) handleCapabilityReplay(writer http.ResponseWriter, request *http.Request) {
	ctx, span := otel.Tracer("engine").Start(request.Context(), "engine.unified_app.replay")
	defer span.End()
	span.SetAttributes(attribute.String("execution.trigger", "caller"), attribute.String("execution.mode", "replay"))
	source, requestErr := s.loadUnifiedAppSource(ctx, request)
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return
	}
	// Pending and replay results have no admissible live transcript of their own.
	if source.result.Status == "queued" || source.result.Status == "running" || source.result.Status == "indeterminate" || source.result.Mode == "replay" {
		writeCapabilityError(writer, span, newRESTExecutionError(http.StatusConflict, "replay_unavailable", "execution cannot be replayed"))
		return
	}
	bundle, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, source.appID)
	// Replay cannot fall back to raw SDK operations when its authored bundle is absent.
	if !found && requestErr == nil {
		requestErr = newRESTExecutionError(http.StatusNotFound, "bundle_not_found", "unified app bundle is unavailable")
	}
	if requestErr != nil {
		writeCapabilityError(writer, span, requestErr)
		return
	}
	// The retained source must belong to the same immutable version selected by this token.
	if source.result.AppVersion != source.scope.Version {
		writeCapabilityError(writer, span, newRESTExecutionError(http.StatusConflict, "replay_unavailable", "execution cannot be replayed"))
		return
	}
	resolvedEntry, resolveErr := resolveReplayEntry(bundle.Manifest, manifest, source.result)
	if resolveErr != nil {
		writeCapabilityError(writer, span, newRESTExecutionError(http.StatusConflict, "replay_unavailable", "execution entry cannot be resolved for replay"))
		return
	}
	result, requestErr := s.executeCapabilityReplay(ctx, source.identity, source.scope.Version, bundle, resolvedEntry, source.result)
	writeCapabilityRun(writer, span, result, requestErr)
}

// resolveReplayEntry resolves the exact Manifest v2 entry that originally produced source.
func resolveReplayEntry(rawManifest []byte, manifest *UnifiedAppManifestV2, source *store.ExecutionResult) (*resolvedUnifiedAppEntry, error) {
	// Prefer exact recorded public export path when available.
	if source.PublicOperation != "" {
		return resolveUnifiedAppEntry(rawManifest, source.PublicOperation)
	}
	// Fall back to direct recorded entry ID (for trigger/lifecycle/schedule runs).
	if source.EntryID != "" {
		entry := findManifestV2Entry(manifest, source.EntryID)
		// Never fall back to another export when an explicit recorded EntryID is absent from the manifest.
		if entry == nil {
			return nil, ErrUnifiedAppExportNotFound
		}
		pins, err := entryBindingsForID(manifest, entry.ID)
		// Abort replay if the entry's operation pins cannot be reconstructed faithfully.
		if err != nil {
			return nil, err
		}
		// Preserve the entry's actual public export path when exported, or "" for non-exported entries.
		return buildResolvedUnifiedAppEntry(manifest, entry, exportPathForEntry(manifest, entry.ID), pins), nil
	}
	// When a single public export exists and legacy rows omitted entry attribution, select it cleanly.
	if exportPath, ok := soleManifestV2Export(manifest); ok {
		return resolveUnifiedAppEntry(rawManifest, exportPath)
	}
	return nil, ErrUnifiedAppExportNotFound
}

// executeCapabilityReplay records a new result while the replay host serves all effects from memory.
func (s *EngineGRPCServer) executeCapabilityReplay(ctx context.Context, identity auth.RuntimeIdentity, version string, bundle *store.UnifiedAppBundle, resolvedEntry *resolvedUnifiedAppEntry, source *store.ExecutionResult) (capabilityExecutionEnvelope, *restExecutionError) {
	evidence, ok := s.store.(store.ExecutionReplayEvidenceStore)
	// An installation without encrypted evidence cannot silently execute the provider again.
	if !ok {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusConflict, "replay_unavailable", "execution cannot be replayed")
	}
	history, err := evidence.GetReplayEvidence(ctx, identity.AccountID, identity.AppID, source.ID, s.masterKey)
	if err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusConflict, "replay_unavailable", "execution cannot be replayed")
	}
	host, err := NewReplayCapabilityHost(history)
	if err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusConflict, "replay_unavailable", "execution cannot be replayed")
	}
	spec := capabilityRunSpec{
		identity: identity, version: version, bundle: bundle,
		manifest: synthesizeV2RunManifest(resolvedEntry), resolvedEntry: resolvedEntry,
		EntryID: resolvedEntry.EntryID, PublicOperation: resolvedEntry.PublicPath,
		input: source.Input, mode: "replay", bucketID: source.BucketID, sourceExecutionID: &source.ID,
	}
	admitted, requestErr := s.admitCapabilityRun(ctx, spec)
	if requestErr != nil {
		return capabilityExecutionEnvelope{}, requestErr
	}
	// The replay worker receives no runtime cache or live workspace host, so provider calls are impossible.
	if err := admitted.results.StartExecutionResult(ctx, identity.AccountID, identity.AppID, admitted.id); err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "result_unavailable", "execution result is unavailable")
	}
	output, runErr := s.runUnifiedAppWorker(ctx, identity, []byte(bundle.BundleJS), admitted.entryID, source.Input, host, host.Determinism())
	status, code := replayCompletion(source, output, host, runErr)
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// The temporary replay document commits only with this new result's terminal state.
	if err := admitted.results.CompleteExecutionResult(finishCtx, identity.AccountID, identity.AppID, admitted.id, status, output, host.Data(), code, capabilityPublicError(code, runErr)); err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "result_unavailable", "execution result is unavailable")
	}
	envelope, loadErr := loadCapabilityRunEnvelope(finishCtx, admitted.results, identity, admitted.id, admitted.readHandle)
	// Attach replay-reconstructed calledServices only when the persisted execution envelope loaded cleanly.
	if loadErr == nil {
		envelope.CalledServices = host.calledServiceNames(admitted.bindings)
	}
	return envelope, loadErr
}

// replayCompletion requires matching calls, output, data, and status before reporting a reproducible result.
func replayCompletion(source *store.ExecutionResult, output json.RawMessage, host *replayCapabilityHost, runErr error) (string, string) {
	// Divergent or incomplete host use is an explicit replay failure, even if authored code handled the error.
	if host.Consumed() != nil || !sameCapabilityJSON(output, source.Output) || !sameCapabilityJSON(host.Data(), source.Data) || (runErr == nil) != (source.Status == "succeeded") {
		return "failed", "replay_diverged"
	}
	// A matching failed source remains a failed replay rather than being reclassified as success.
	if runErr != nil {
		return "failed", source.ErrorCode
	}
	return "succeeded", ""
}

// sameCapabilityJSON compares JSON meaning without depending on JSONB key order.
func sameCapabilityJSON(left, right json.RawMessage) bool {
	leftValue, leftErr := canonicalReplayValue(left, store.MaxExecutionDataBytes)
	rightValue, rightErr := canonicalReplayValue(right, store.MaxExecutionDataBytes)
	// Invalid or oversized retained values cannot be accepted as a matching replay.
	return leftErr == nil && rightErr == nil && bytes.Equal(leftValue, rightValue)
}
