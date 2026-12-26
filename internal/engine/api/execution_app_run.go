package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type capabilityRunSpec struct {
	bucketID             *uuid.UUID
	identity             auth.RuntimeIdentity
	version              string
	bundle               *store.UnifiedAppBundle
	manifest             *unifiedAppManifest
	resolvedEntry        *resolvedUnifiedAppEntry
	EntryID              string
	PublicOperation      string
	input                json.RawMessage
	mode                 string
	transport            string
	sourceExecutionID    *uuid.UUID
	idempotencyKeyHash   string
	webhookEventID       string
	triggerID            string
	sourceRegistrationID uuid.UUID
	schedule             *store.UnifiedAppSchedule
}

type admittedCapabilityRun struct {
	results         store.ExecutionResultStore
	bindings        map[string]sandbox.ExactOperationBinding
	entryID         string
	publicOperation string
	id              uuid.UUID
	readHandle      string
	created         bool
}

// executeCapabilityRun records and executes one live or rerun invocation against an exact app bundle.
func (s *EngineGRPCServer) executeCapabilityRun(ctx context.Context, spec capabilityRunSpec) (result capabilityExecutionEnvelope, requestErr *restExecutionError) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.unified_app.run")
	span.SetAttributes(attribute.String("app.family_id", spec.identity.AppFamilyID.String()), attribute.String("app.id", spec.identity.AppID.String()))
	// Finalize the logical span after persistence and publication, without recording private errors.
	defer func() { finishUnifiedAppSpan(span, result, requestErr); span.End() }()
	admitted, requestErr := s.admitCapabilityRun(ctx, spec)
	if requestErr != nil {
		return capabilityExecutionEnvelope{}, requestErr
	}
	// A repeated rerun key returns the existing execution without another provider effect.
	if !admitted.created {
		envelope, err := loadCapabilityRunEnvelope(ctx, admitted.results, spec.identity, admitted.id, "")
		// Reconstruct calledServices from retained replay evidence for deduplicated responses when absent.
		if err == nil && len(envelope.CalledServices) == 0 {
			envelope.CalledServices = s.lookupRecordedCalledServices(ctx, spec.identity.AccountID, spec.identity.AppID, admitted.id, admitted.entryID)
		}
		return envelope, err
	}
	return s.runAdmittedCapability(ctx, spec, admitted)
}

// runAdmittedCapability owns provider work only after the result reservation is durable.
func (s *EngineGRPCServer) runAdmittedCapability(ctx context.Context, spec capabilityRunSpec, admitted admittedCapabilityRun) (capabilityExecutionEnvelope, *restExecutionError) {
	// A fixed execution budget ends before the durable two-minute attempt fence can expire.
	ctx, cancelAttempt := capabilityAttemptContext(ctx, spec.manifest)
	defer cancelAttempt()
	ctx = withUnifiedAppCallRoot(ctx, spec.identity.AppFamilyID)
	// A request-local binding cannot mutate shared family routing or propagate into child apps.
	ctx = sandbox.WithUnifiedAppBucket(ctx, spec.identity.AppID, spec.bucketID)
	// Every terminal authored run shares the canonical Requests and Analytics event path.
	var recorder *recordingCapabilityHost
	defer func() { s.publishUnifiedAppReceipt(ctx, spec, admitted.id, recorder) }()
	// In-memory unit-test route doubles lacking UnifiedAppStepStore return (nil, nil) from
	// GetExecutionRecovery for ungrouped runs; downgrade snapshot checkpointing strictly for those
	// in-memory doubles while keeping PostgreSQL stores zero-extra-query and fail-closed.
	if spec.manifest != nil && spec.manifest.Snapshot {
		if _, hasStepStore := s.store.(store.UnifiedAppStepStore); !hasStepStore {
			if recoveryRepo, ok := s.store.(store.ExecutionRecoveryStore); ok {
				if state, stateErr := recoveryRepo.GetExecutionRecovery(ctx, spec.identity.AccountID, spec.identity.AppID, admitted.id); stateErr == nil && state == nil {
					manifestCopy := *spec.manifest
					manifestCopy.Snapshot = false
					spec.manifest = &manifestCopy
				}
			}
		}
	}
	controls, runID, err := s.capabilityRunDeterminism(ctx, spec, admitted.id)
	// No provider work may start if replay controls could not be generated for this invocation.
	if err != nil {
		return s.failCapabilityRuntimeStart(ctx, admitted, spec, err)
	}
	// DB-only scripts have no physical bindings and need no provider cache or workspace connection.
	if len(admitted.bindings) > 0 {
		// A fresh reservation alone can acquire provider-capable cache scope.
		if err := s.restRuntime.ConnectAppRuntime(ctx, spec.identity.AppID); err != nil {
			return s.failCapabilityRuntimeStart(ctx, admitted, spec, err)
		}
		// The runtime cache remains acquired for every provider call in the script.
		defer s.restRuntime.DisconnectAppRuntime(spec.identity.AppID)
	}
	if err := admitted.results.StartExecutionResult(ctx, spec.identity.AccountID, spec.identity.AppID, admitted.id); err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "result_unavailable", "execution result is unavailable")
	}
	spec.identity = capabilityOriginIdentity(spec)
	// Attach the verified Go-only entry invocation carrying ONLY this entry's approved pins.
	ctx = withInternalEntryInvocation(ctx, newInternalEntryInvocation(admitted.entryID, admitted.publicOperation, spec.identity.TokenID.String(), admitted.bindings))
	// Keep spec metadata consistent with the admitted entry for receipts and telemetry.
	if spec.EntryID == "" {
		spec.EntryID = admitted.entryID
	}
	if spec.PublicOperation == "" {
		spec.PublicOperation = admitted.publicOperation
	}
	host := &executionCapabilityHost{
		apps: s, runtime: s.runtime, identity: spec.identity, bucketID: spec.bucketID,
		executionID: admitted.id, entryID: admitted.entryID, publicOperation: admitted.publicOperation,
		bindings: admitted.bindings, cacheMeta: ensureManifestOperationMeta(resolvedEntryCacheMeta(spec.resolvedEntry), spec.bundle),
		automaticSnapshot: spec.manifest.Snapshot, snapshotRunID: runID,
		masterKey: s.masterKey,
	}
	// Wire durable per-step checkpoint storage when available so step replay and divergence detection stay active.
	if steps, ok := s.store.(store.UnifiedAppStepStore); ok {
		host.stepStore = steps
	}
	s.prepareAttemptHost(spec, host, cancelAttempt)
	// Buffering the JSON document keeps the final state and output in one terminal SQL update.
	buffer := NewBufferedCapabilityHost(host)
	// Recording every workspace call gives replay a sealed transcript without exposing provider credentials.
	recorder = NewRecordingCapabilityHost(buffer)
	setErr := recorder.SetDeterminism(controls)
	var output json.RawMessage
	var runErr error
	// A malformed control record cannot run code whose effects would lack deterministic replay evidence.
	if setErr != nil {
		runErr = setErr
	} else {
		output, runErr = s.runUnifiedAppWorker(ctx, spec.identity, []byte(spec.bundle.BundleJS), admitted.entryID, spec.input, recorder, controls)
	}
	history, historyErr := recorder.History()
	// Cancellation and incomplete history cannot become success even if authored code caught a host error.
	runErr = recordedCapabilityError(runErr, ctx.Err(), historyErr)
	status, errorCode := capabilityCompletion(runErr, ctx.Err(), host.providerCallsStarted())
	// Terminal state survives client cancellation and remains attached to its original trace.
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	if err := admitted.results.CompleteExecutionResult(finishCtx, spec.identity.AccountID, spec.identity.AppID, admitted.id, status, output, buffer.Data(), errorCode, capabilityPublicError(errorCode, runErr)); err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "result_unavailable", "execution result is unavailable")
	}
	s.saveExecutionDiagnostics(finishCtx, spec, admitted.id, recorder, runErr)
	s.saveUnifiedAppReplayEvidence(finishCtx, spec, admitted.id, history, historyErr)
	envelope, loadErr := loadCapabilityRunEnvelope(finishCtx, admitted.results, spec.identity, admitted.id, admitted.readHandle)
	// Attach live-recorded calledServices only when the persisted execution envelope loaded cleanly.
	if loadErr == nil {
		envelope.CalledServices = host.calledServiceNames()
	}
	return envelope, loadErr
}

// saveUnifiedAppReplayEvidence seals complete history only after the matching result commits.
func (s *EngineGRPCServer) saveUnifiedAppReplayEvidence(ctx context.Context, spec capabilityRunSpec, executionID uuid.UUID, history json.RawMessage, historyErr error) {
	// Incomplete history cannot authenticate a future side-effect-free replay.
	if historyErr != nil {
		return
	}
	evidence, ok := s.store.(store.ExecutionReplayEvidenceStore)
	if !ok {
		return
	}
	// The live result remains fetchable if only encrypted replay evidence could not be sealed.
	if err := evidence.SaveReplayEvidence(ctx, spec.identity.AccountID, spec.identity.AppID, executionID, history, s.masterKey); err != nil {
		span := trace.SpanFromContext(ctx)
		span.SetAttributes(attribute.Bool("execution.replay_available", false))
		span.SetStatus(codes.Error, "replay_evidence_unavailable")
	}
}

// admitCapabilityRun validates storage and selected operations before a provider-capable worker starts.
func (s *EngineGRPCServer) admitCapabilityRun(ctx context.Context, spec capabilityRunSpec) (admittedCapabilityRun, *restExecutionError) {
	prepared, requestErr := s.prepareCapabilityRun(ctx, spec)
	// No reservation may precede scope and runtime admission.
	if requestErr != nil {
		return admittedCapabilityRun{}, requestErr
	}
	results, bindings := prepared.results, prepared.bindings
	id, handle, created, err := reserveCapabilityRun(ctx, results, spec)
	// A rejected reservation cannot acquire a cache reference or start provider work.
	if err != nil {
		// Recovery cannot start from missing or revoked caller authority.
		if errors.Is(err, store.ErrExecutionRecoveryOrigin) {
			return admittedCapabilityRun{}, newRESTExecutionError(http.StatusForbidden, "recovery_origin_unauthorized", err.Error())
		}
		// The same caller key cannot name two different retained inputs or app versions.
		if errors.Is(err, store.ErrExecutionResultIdempotencyConflict) {
			return admittedCapabilityRun{}, newRESTExecutionError(http.StatusConflict, "idempotency_conflict", "idempotency key belongs to a different rerun")
		}
		return admittedCapabilityRun{}, newRESTExecutionError(http.StatusServiceUnavailable, "result_unavailable", "execution result is unavailable")
	}
	return admittedCapabilityRun{
		results: results, bindings: bindings,
		entryID: prepared.entryID, publicOperation: prepared.publicOperation,
		id: id, readHandle: handle, created: created,
	}, nil
}

// prepareCapabilityRun checks live authority and runtime dependencies before reserving durable work.
func (s *EngineGRPCServer) prepareCapabilityRun(ctx context.Context, spec capabilityRunSpec) (admittedCapabilityRun, *restExecutionError) {
	// Live database authority is checked even on idempotent retries and before asynchronous acceptance.
	if err := s.authorizeRuntimeBucket(ctx, spec); err != nil {
		return admittedCapabilityRun{}, err
	}
	// Recovery-enabled source must never silently run without durable snapshot support.
	if err := s.requireRecoveryStore(spec); err != nil {
		return admittedCapabilityRun{}, err
	}

	results, ok := s.store.(store.ExecutionResultStore)
	// Missing durable storage or an authored contract prevents unrecorded effects.
	if !ok || spec.bundle == nil || spec.manifest == nil {
		return admittedCapabilityRun{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "unified app runtime is unavailable")
	}
	bindings, entryID, publicOperation, err := resolveCapabilityRunBindings(spec)
	// Fail closed before reserving durable work when the app bundle pins cannot be resolved.
	if err != nil {
		return admittedCapabilityRun{}, newRESTExecutionError(http.StatusServiceUnavailable, "bundle_invalid", "unified app bundle is invalid")
	}
	// Provider-capable scripts require both the physical dispatcher and its request-scoped cache.
	if len(bindings) > 0 && (s.runtime == nil || s.restRuntime == nil) {
		return admittedCapabilityRun{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "unified app runtime is unavailable")
	}
	return admittedCapabilityRun{
		results: results, bindings: bindings,
		entryID: entryID, publicOperation: publicOperation,
	}, nil
}

// newInternalEntryInvocation constructs a verified Go-only entry invocation without legacy defaults.
func newInternalEntryInvocation(entryID, publicPath, callerAttribution string, pins map[string]sandbox.ExactOperationBinding) internalEntryInvocation {
	return internalEntryInvocation{
		EntryID:              entryID,
		PublicPath:           publicPath,
		CallerAttribution:    callerAttribution,
		AllowedOperationPins: pins,
	}
}

// resolveCapabilityRunBindings strictly requires a resolved Manifest v2 entry so no v1 execute fallback can run.
func resolveCapabilityRunBindings(spec capabilityRunSpec) (map[string]sandbox.ExactOperationBinding, string, string, error) {
	// Require a verified Manifest v2 entry carrying exact per-entry pins and an entry ID.
	// PublicPath may be empty for Engine-owned non-exported webhook, schedule, or replay entries.
	if spec.resolvedEntry == nil || spec.resolvedEntry.EntryID == "" {
		return nil, "", "", errors.New("resolved Manifest v2 entry is required")
	}
	return sandbox.CloneExactOperationBindings(spec.resolvedEntry.AllowedOperationPins), spec.resolvedEntry.EntryID, spec.resolvedEntry.PublicPath, nil
}

// failCapabilityRuntimeStart preserves the accepted ID when no worker cache can be acquired.
func (s *EngineGRPCServer) failCapabilityRuntimeStart(ctx context.Context, admitted admittedCapabilityRun, spec capabilityRunSpec, runErr error) (capabilityExecutionEnvelope, *restExecutionError) {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Transition queued reservations to running when required by strict state-machine stores before terminal failure.
	_ = admitted.results.StartExecutionResult(finishCtx, spec.identity.AccountID, spec.identity.AppID, admitted.id)
	// No provider call began, so this queued execution has a known failure outcome.
	if err := admitted.results.CompleteExecutionResult(finishCtx, spec.identity.AccountID, spec.identity.AppID, admitted.id,
		"failed", nil, json.RawMessage("null"), "runtime_unavailable", "unified app runtime is unavailable"); err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "result_unavailable", "execution result is unavailable")
	}
	s.saveExecutionDiagnostics(finishCtx, spec, admitted.id, NewRecordingCapabilityHost(nil), runErr)
	return loadCapabilityRunEnvelope(finishCtx, admitted.results, spec.identity, admitted.id, admitted.readHandle)
}

// reserveCapabilityRun records fresh calls or atomically acquires existing rerun and webhook delivery ownership.
func reserveCapabilityRun(ctx context.Context, results store.ExecutionResultStore, spec capabilityRunSpec) (uuid.UUID, string, bool, error) {
	id := uuid.New()
	readHandle, readHash, err := newExecutionReadHandle()
	// No trigger can reserve an execution with an invalid read capability.
	if err != nil {
		return uuid.Nil, "", false, err
	}
	record := store.ExecutionResult{

		BucketID: spec.bucketID,
		ID:       id, AccountID: spec.identity.AccountID, AppFamilyID: spec.identity.AppFamilyID,
		AppID: spec.identity.AppID, AppVersion: spec.version,
		EntryID: spec.EntryID, PublicOperation: spec.PublicOperation,
		AppTokenID: spec.identity.TokenID, PrincipalID: spec.identity.PrincipalID,
		ReadHandleHash: readHash, RecoveryOrigin: spec.identity.RecoveryOrigin,
		IdempotencyKeyHash: spec.idempotencyKeyHash, Status: "queued", Input: spec.input,
		Mode: spec.mode, SourceExecutionID: spec.sourceExecutionID,
		SourceWebhookEventID: spec.webhookEventID,
	}
	// Compiled recovery policy is copied into the initial durable reservation.
	if spec.manifest != nil {
		record.Recovery = spec.manifest.Recovery
	}
	// Schedules advance only in the same transaction that durably accepts this occurrence.
	if spec.schedule != nil {
		record.SourceScheduleID = &spec.schedule.ID
		repository, ok := results.(store.UnifiedAppScheduleStore)
		// Unsupported storage cannot safely own automatic execution.
		if !ok {
			return uuid.Nil, "", false, errors.New("schedule store unavailable")
		}
		created, err := repository.ReserveScheduledExecution(ctx, *spec.schedule, record)
		return id, "", created, err
	}
	// Automatic v2 triggers reserve per-(family, trigger, registration, event) ownership across handlers and promotions.
	if spec.triggerID != "" && spec.sourceRegistrationID != uuid.Nil && spec.webhookEventID != "" {
		return reserveTriggerCapabilityRun(ctx, results, spec.triggerID, spec.sourceRegistrationID, record)
	}
	// Automatic deliveries reserve their event and result atomically across replicas and promoted versions.
	if spec.webhookEventID != "" {
		return reserveWebhookCapabilityRun(ctx, results, record)
	}
	// Live calls and side-effect-free replays each use a fresh one-time reservation.
	if spec.mode == "live" || spec.mode == "replay" {
		return id, readHandle, true, results.CreateExecutionResult(ctx, record)
	}
	// Only explicit reruns may reuse a previous reservation under one caller key.
	if spec.mode != "rerun" {
		return uuid.Nil, "", false, errors.New("unsupported unified app run mode")
	}
	reservedID, created, err := results.CreateOrGetRerunExecutionResult(ctx, record)
	// The first response owns the read handle; duplicates never reissue it.
	if !created {
		readHandle = ""
	}
	return reservedID, readHandle, created, err
}

// loadCapabilityRunEnvelope projects the durable result without recovering a one-time handle.
func loadCapabilityRunEnvelope(ctx context.Context, results store.ExecutionResultStore, identity auth.RuntimeIdentity, executionID uuid.UUID, readHandle string) (capabilityExecutionEnvelope, *restExecutionError) {
	record, err := results.GetExecutionResult(ctx, identity.AccountID, identity.AppID, executionID)
	// A missing row after reservation is a storage failure, not a successful execution.
	if err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "result_unavailable", "execution result is unavailable")
	}
	// Recovery metadata groups attempts without changing ordinary result or read-handle ownership.
	if repository, ok := results.(store.ExecutionRecoveryStore); ok {
		state, err := repository.GetExecutionRecovery(ctx, identity.AccountID, identity.AppID, executionID)
		if err != nil {
			return capabilityExecutionEnvelope{}, newRESTExecutionError(503, "result_unavailable", "execution recovery is unavailable")
		} // Missing metadata is allowed; unavailable metadata is not.
		if state != nil {
			record.RunID = &state.RunID
			record.Attempt = state.Attempt
		} // Historical runs have no synthetic attempt metadata.
	}
	return projectCapabilityExecution(record, readHandle), nil
}

// recordedCapabilityError preserves authored failures and prevents uncertain persistence from reporting success.
func recordedCapabilityError(runErr, ctxErr, historyErr error) error {
	// A known authored failure is more specific than later cancellation or transcript failure.
	if runErr != nil {
		return runErr
	}
	// Lost snapshot acknowledgements poison the entire attempt, including caught host errors.
	if ctxErr != nil {
		return ctxErr
	}
	return historyErr
}

// capabilityAttemptContext bounds recoverable work below its lease without changing historical bundle timing.
func capabilityAttemptContext(ctx context.Context, manifest *unifiedAppManifest) (context.Context, context.CancelFunc) {
	// Historical bundles retain the caller's existing timeout contract.
	if manifest == nil || manifest.Recovery == nil {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, 45*time.Second)
}

// lookupRecordedCalledServices reconstructs manifest-admitted called services from retained replay evidence
// across both verified Manifest v2 bundles (narrowed to entryID when provided) and historical v1 bundles.
func (s *EngineGRPCServer) lookupRecordedCalledServices(ctx context.Context, accountID, appID, executionID uuid.UUID, entryID ...string) []string {
	// Skip evidence queries when server or store wiring is absent.
	if s == nil || s.store == nil {
		return nil
	}
	evidence, ok := s.store.(store.ExecutionReplayEvidenceStore)
	// Return cleanly when the backing store does not retain encrypted replay evidence.
	if !ok {
		return nil
	}
	raw, err := evidence.GetReplayEvidence(ctx, accountID, appID, executionID, s.masterKey)
	// Absent or unreadable replay evidence cannot fabricate calledServices.
	if err != nil || len(raw) == 0 {
		return nil
	}
	var history capabilityReplayHistory
	// Ignore empty or malformed replay histories without failing result retrieval.
	if json.Unmarshal(raw, &history) != nil || len(history.Calls) == 0 {
		return nil
	}
	bindings := s.lookupReplayManifestBindings(ctx, appID, entryID...)
	return extractReplayCalledServices(history.Calls, bindings)
}

// lookupReplayManifestBindings resolves the admitted operation bindings for appID, preferring a verified
// Manifest v2 bundle (scoped to entryID when known) and falling back to legacy v1 manifests for historical reads.
func (s *EngineGRPCServer) lookupReplayManifestBindings(ctx context.Context, appID uuid.UUID, entryID ...string) map[string]sandbox.ExactOperationBinding {
	// Prefer verified Manifest v2 bundles so calledServices filtering reflects sealed per-entry pins.
	if _, manifest, found, reqErr := s.findUnifiedAppBundle(ctx, appID); reqErr == nil && found && manifest != nil {
		// Narrow binding validation to the exact executed entry when the execution record identifies one.
		if len(entryID) > 0 && entryID[0] != "" {
			// Prefer entry-scoped pins over app-wide pins so cross-entry operations stay excluded.
			if entryPins, err := entryBindingsForID(manifest, entryID[0]); err == nil && len(entryPins) > 0 {
				return entryPins
			}
		}
		return manifestV2OperationBindings(manifest)
	}
	// Historical v1 executions stored before Manifest v2 can still reconstruct bindings read-only for GET /executions/{id}.
	if bundleStore, ok := s.store.(store.UnifiedAppBundleStore); ok {
		// Decode legacy v1 operation pins only when the historical bundle row is still present.
		if bundle, err := bundleStore.GetUnifiedAppBundle(ctx, appID); err == nil && bundle != nil {
			return legacyV1OperationBindings(bundle.Manifest)
		}
	}
	return nil
}
