package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/google/uuid"
)

const maxUnifiedAppSelectedOperations = 64

// unifiedAppManifest carries only the durable snapshot/recovery policy extracted from a verified Manifest v2 entry.
type unifiedAppManifest struct {
	Snapshot bool                           `json:"snapshot,omitempty"`
	Recovery *store.ExecutionRecoveryPolicy `json:"recovery,omitempty"`
}

type capabilityHostFetchRequest struct {
	IdempotencyKey string                      `json:"idempotencyKey,omitempty"`
	Service        string                      `json:"service"`
	Operation      string                      `json:"operation"`
	Input          map[string]any              `json:"input"`
	Selector       capabilityHostFetchSelector `json:"selector"`
	Pagination     *capabilityHostPagination   `json:"pagination,omitempty"`
}

type capabilityHostPagination struct {
	MaxPages int `json:"maxPages"`
}

type capabilityHostFetchSelector struct {
	Environment string `json:"environment"`
	EndUserRef  string `json:"endUserRef"`
	AuthType    string `json:"authType"`
	AuthName    string `json:"authName"`
	ResourceID  string `json:"resourceId"`
}

type executionCapabilityHost struct {
	automaticSnapshot bool
	snapshotRunID     uuid.UUID
	recovery          store.ExecutionRecoveryStore
	stepStore         store.UnifiedAppStepStore
	masterKey         []byte
	snapshotMu        sync.Mutex
	cancelAttempt     context.CancelFunc
	apps              *EngineGRPCServer
	runtime           *sandbox.EngineGRPCServer
	identity          auth.RuntimeIdentity
	bucketID          *uuid.UUID
	executionID       uuid.UUID
	entryID           string
	publicOperation   string
	bindings          map[string]sandbox.ExactOperationBinding
	cacheMeta         map[string]operationCacheMeta
	mu                sync.Mutex
	callCount         int
	called            bool
	calledServices    []string
}

// parseRawSchemaVersion extracts a literal non-negative integer schemaVersion from raw JSON bytes
// that have already passed canonicaljson validation (preserving exact number spelling so 2.0 is rejected).
func parseRawSchemaVersion(raw []byte) (int, error) {
	version, hasVersion, err := store.ParseManifestSchemaVersion(raw)
	// Map non-object roots onto ManifestV2ErrInvalidJSON while mapping schemaVersion errors onto ManifestV2ErrUnsupportedSchema.
	if err != nil {
		if errors.Is(err, store.ErrManifestRootNotObject) {
			return 0, newManifestV2Error(ManifestV2ErrInvalidJSON, "", err.Error())
		}
		return 0, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", err.Error())
	}
	// Omitted schemaVersion cannot default silently to v1 or v2.
	if !hasVersion {
		return 0, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", "schemaVersion is required")
	}
	return version, nil
}

// parseUnifiedAppManifestVersionHeader reads and validates the top-level schemaVersion within the 1 MiB ceiling.
func parseUnifiedAppManifestVersionHeader(raw []byte) (int, error) {
	// Bound inspection to the canonical JSON ordinary input limit before allocating parser state.
	if len(raw) == 0 || len(raw) > canonicaljson.MaxInputBytes {
		return 0, newManifestV2Error(ManifestV2ErrTooLarge, "", fmt.Sprintf("manifest exceeds %d bytes or is empty", canonicaljson.MaxInputBytes))
	}
	// Reject duplicate keys (including duplicate schemaVersion), invalid UTF-8, and trailing tokens before version dispatch.
	if _, err := canonicaljson.Canonicalize(raw); err != nil {
		return 0, newManifestV2Error(ManifestV2ErrInvalidJSON, "", err.Error())
	}
	return parseRawSchemaVersion(raw)
}

// validateUnifiedAppManifestAnyVersion validates strictly Manifest v2 documents and rejects legacy schemaVersion 1.
func validateUnifiedAppManifestAnyVersion(raw []byte) (int, error) {
	version, err := parseUnifiedAppManifestVersionHeader(raw)
	// Abort dispatch on invalid JSON, duplicate keys, or oversized manifests.
	if err != nil {
		return 0, err
	}
	// Only Manifest v2 is admitted after removal of v1 Unified Apps.
	if version != UnifiedAppManifestV2SchemaVersion {
		return 0, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", fmt.Sprintf("unsupported manifest schemaVersion %d; Manifest v2 is required", version))
	}
	// Skip repeating canonicalization and schemaVersion header parsing already completed above.
	if _, err := parseUnifiedAppManifestV2AfterHeader(raw); err != nil {
		return 0, err
	}
	return UnifiedAppManifestV2SchemaVersion, nil
}

// verifyUnifiedAppRuntimeBundle verifies immutable app identity, source hash, pinned bundle digest,
// strict Manifest v2 validity, and the Engine-sealed ApprovalRecord before promotion or runtime use.
func verifyUnifiedAppRuntimeBundle(app *store.App, bundle *store.UnifiedAppBundle) (*UnifiedAppManifestV2, *UnifiedAppApprovalRecord, error) {
	// Require matching non-nil app and bundle identities so artifacts cannot cross app versions.
	if app == nil || bundle == nil || app.AppID == uuid.Nil || bundle.AppID != app.AppID {
		return nil, nil, errors.New("unified app bundle identity mismatch")
	}
	// Require exact source hash parity between fused_apps and fused_unified_app_bundles.
	if strings.TrimSpace(app.SourceHash) == "" || app.SourceHash != bundle.SourceHash {
		return nil, nil, errors.New("unified app bundle source hash mismatch")
	}
	computedBundleDigest := store.UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	// Constant-time compare the app row's planned bundle_digest against the compiled script digest.
	if subtle.ConstantTimeCompare([]byte(app.BundleDigest), []byte(computedBundleDigest)) != 1 {
		return nil, nil, errors.New("unified app bundle digest does not match app record")
	}
	manifest, canonicalManifest, err := parseUnifiedAppManifestV2Canonical(bundle.Manifest)
	// Reject non-v2 or malformed manifests before evaluating approval seals.
	if err != nil {
		return nil, nil, err
	}
	manifestDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(canonicalManifest))
	record, err := VerifyUnifiedAppApprovalRecord(bundle.ApprovalRecord, bundle.ApprovalDigest, computedBundleDigest, manifestDigest)
	// Fail closed whenever the approval record is missing, tampered, or bound to different digests.
	if err != nil {
		return nil, nil, err
	}
	return manifest, record, nil
}

// loadAndVerifyUnifiedAppBundle loads app and bundle rows from s and enforces verifyUnifiedAppRuntimeBundle.
func loadAndVerifyUnifiedAppBundle(ctx context.Context, s store.Store, appID uuid.UUID) (*store.App, *store.UnifiedAppBundle, *UnifiedAppManifestV2, *UnifiedAppApprovalRecord, error) {
	bundleStore, ok := s.(store.UnifiedAppBundleStore)
	// Fail closed when the store adapter cannot provide immutable Unified App bundles.
	if !ok {
		return nil, nil, nil, nil, errors.New("unified app bundle store unavailable")
	}
	bundle, err := bundleStore.GetUnifiedAppBundle(ctx, appID)
	// Propagate missing-bundle and store digest-verification failures directly.
	if err != nil {
		return nil, nil, nil, nil, err
	}
	app, err := s.GetApp(ctx, appID)
	// Missing app rows cannot authorize promotion or execution of an attached bundle.
	if err != nil || app == nil {
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return nil, nil, nil, nil, store.ErrAppNotFound
	}
	manifest, record, err := verifyUnifiedAppRuntimeBundle(app, bundle)
	// Reject unsealed, non-v2, or digest-mismatched bundles fail-closed.
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("%w: %v", store.ErrUnifiedAppBundleDigestMismatch, err)
	}
	return app, bundle, manifest, record, nil
}

// validateRecoveryPolicy validates bounded retry policy metadata on Manifest v2 entries.
func validateRecoveryPolicy(policy *store.ExecutionRecoveryPolicy) error {
	// Absent recovery policies are valid when snapshot durability is not enabled.
	if policy == nil {
		return nil
	}
	return policy.Validate()
}

// unifiedAppBundleInspectionError separates unavailable worker isolation from invalid authored code.
func unifiedAppBundleInspectionError(err error) error {
	// Global inspection admission failures should be retried rather than blamed on authored code.
	if errors.Is(err, sandbox.ErrCapabilityWorkerOverloaded) {
		return workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "unified app worker is busy; retry later"}
	}
	// A missing OS isolation boundary is an Engine deployment fault, so retrying other bundle bytes cannot help.
	if errors.Is(err, sandbox.ErrCapabilityWorkerUnavailable) {
		return workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "unified app worker is unavailable"}
	}
	return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "bundle declaration is invalid"}
}

// validateUnifiedAppSearchable bounds immutable data filters to scalar object paths.
func validateUnifiedAppSearchable(paths []string) error {
	// Search index policy shares the Manifest v2 authored data path ceiling per app version.
	if len(paths) > MaxManifestV2SearchablePaths {
		return errors.New("too many searchable data paths")
	}
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		// The same path syntax is enforced again by execution-result search.
		if !store.ValidExecutionDataPath(path) {
			return errors.New("invalid searchable data path")
		}
		// Duplicate searchable paths waste index budget and make manifest declarations ambiguous.
		if _, duplicate := seen[path]; duplicate {
			return errors.New("duplicate searchable data path")
		}
		seen[path] = struct{}{}
	}
	return nil
}

// executionOperationKey keeps the author-facing service and operation pair exact and collision-free.
func executionOperationKey(service, operation string) string {
	return service + "\x00" + operation
}

// Fetch routes recorded effects through either the selected app or physical operation boundary.
func (host *executionCapabilityHost) Fetch(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	// Every host effect rechecks recovery ownership before reaching provider or snapshot storage.
	if host.recovery != nil {
		if err := host.recovery.CheckExecutionAttempt(ctx, host.identity.AccountID, host.identity.AppID, host.executionID); err != nil {
			host.cancelAttempt()
			return nil, errors.New("execution attempt is no longer active")
		} // A lost fence cancels even if authored code catches this error.
	}
	// A dedicated discriminator keeps hosted inputs separate from provider selectors and credentials.
	var kind map[string]json.RawMessage
	// Decode the discriminator once so malformed payloads fall through to strict workspace request parsing.
	if json.Unmarshal(raw, &kind) == nil {
		// Snapshot calls share recorded replay transport without being dispatched to a provider.
		if kind["snapshot"] != nil {
			return host.executeSnapshot(ctx, raw)
		}
		// Hosted app calls retain their existing selected dependency boundary.
		if kind["unifiedApp"] != nil {
			return host.callUnifiedApp(ctx, raw)
		}
		// Local effects use the same recorded fetch channel and immutable alias admission.
		if kind["bridge"] != nil {
			return host.callBridge(ctx, raw)
		}
	}
	return host.fetchWorkspaceOperation(ctx, raw)
}

// fetchWorkspaceOperation preserves exact provider selection and supplies opt-in replay identity.
func (host *executionCapabilityHost) fetchWorkspaceOperation(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	request, err := decodeCapabilityWorkspaceRequest(raw)
	// Malformed inputs cannot reach either binding lookup or physical dispatch.
	if err != nil {
		return nil, err
	}
	pagination, err := capabilityProviderPagination(request)
	// Invalid page limits cannot reach provider resolution.
	if err != nil {
		return nil, err
	}
	binding, allowed := host.bindings[executionOperationKey(request.Service, request.Operation)]
	// Manifest admission precedes any physical resolver or outbound traffic.
	if !allowed {
		return nil, errors.New("unified app workspace operation is not selected")
	}
	host.mu.Lock()
	host.callCount++
	callNumber := host.callCount
	host.mu.Unlock()
	// An invocation gets distinct physical idempotency keys for its selected calls.
	if callNumber > maxCapabilityFetchCalls {
		return nil, errors.New("unified app workspace operation limit exceeded")
	}
	selectors := sandbox.PhysicalExecutionSelectors{
		Environment: request.Selector.Environment, EndUserRef: request.Selector.EndUserRef,
		AuthType: request.Selector.AuthType, AuthName: request.Selector.AuthName, ResourceID: request.Selector.ResourceID,
	}
	// Fall back to validated MCP handshake connected-auth selectors when authored code omits them.
	mcpSel, selErr := mcpAuthSelectors(ctx)
	if selErr != nil {
		return nil, errors.New(selErr.message)
	}
	if mcpSel != nil {
		// Preserve explicit authored selectors instead of overwriting them with handshake defaults.
		if selectors.EndUserRef == "" {
			selectors.EndUserRef = mcpSel.EndUserRef
		}
		if selectors.ResourceID == "" {
			selectors.ResourceID = mcpSel.ResourceID
		}
	}
	host.mu.Lock()
	host.called = true
	host.appendCalledServiceLocked(request.Service)
	host.mu.Unlock()
	// Unified App calls wait for shared provider capacity instead of failing
	// when another invocation currently occupies the account's physical slots.
	ctx = sandbox.WithUnifiedAppPhysicalQueue(ctx)
	// Link the existing provider receipt to the authored run without creating another provider event.
	ordinal, hasOrdinal := sandbox.CapabilityCallOrdinal(ctx)
	// Worker ordinals also include database calls and stay stable when concurrent calls race.
	if !hasOrdinal {
		ordinal = callNumber
	}
	ctx = executionevent.WithUnifiedChild(ctx, host.executionID, fmt.Sprintf("call_%d", ordinal), "forward")
	providerKey, err := host.providerIdempotencyKey(request, ordinal)
	// Invalid authored keys cannot dispatch or alias another call's retained response.
	if err != nil {
		return nil, err
	}
	stepKey, err := host.localStepKey(request, ordinal)
	// A missing run identity cannot silently degrade checkpointed calls.
	if err != nil {
		return nil, err
	}
	// Retention belongs to the logical run, independently of its individual attempt IDs.
	if host.automaticSnapshot {
		ctx = sandbox.WithIdempotencyRun(ctx, host.snapshotRunID)
	}
	// Fail closed when physical dispatch lacks an Engine-issued entry invocation context.
	if _, hasInvocation := internalEntryInvocationFromContext(ctx); !hasInvocation {
		return nil, errors.New("missing trusted entry invocation context")
	}
	// Attach verified Manifest v2 cache policy, reverse clearedBy invalidations, and service/operation execution policies before step/physical dispatch.
	ctx = attachOperationExecutionMeta(ctx, host.identity.AppID, host.cacheMeta, binding, false, host.masterKey)
	// Check durable step checkpoint BEFORE dispatching to the provider when step recovery is active.
	if host.stepStore != nil && host.snapshotRunID != uuid.Nil {
		return host.executeCheckpointedWorkspaceOperation(ctx, ordinal, binding, request, selectors, pagination, providerKey, stepKey)
	}
	result, callErr := host.runtime.ExecuteCapabilityWorkspaceOperation(ctx, host.identity, sandbox.CapabilityWorkspaceOperationRequest{
		Binding: binding, Input: request.Input, Selectors: selectors, Pagination: pagination,
		IdempotencyKey: providerKey, StepCheckpointKey: stepKey,
	})
	// A caught provider/checkpoint error cannot turn an uncertain automatic attempt into success.
	if host.automaticSnapshot && callErr != nil {
		host.cancelAttempt()
	}
	return result, callErr
}

// computeStepRequestFingerprint builds the canonical SHA-256 fingerprint for one
// outbound step comparing service, version, endpoint, args, and routing identity.
func computeStepRequestFingerprint(
	binding sandbox.ExactOperationBinding,
	args map[string]any,
	selectors sandbox.PhysicalExecutionSelectors,
	bucketID *uuid.UUID,
	serviceBucketRefs ...string,
) (string, error) {
	bucket := ""
	// Encode explicit nonzero bucket overrides first, falling back to any Manifest v2 per-service BucketRef.
	if bucketID != nil && *bucketID != uuid.Nil {
		bucket = bucketID.String()
	} else if len(serviceBucketRefs) > 0 && strings.TrimSpace(serviceBucketRefs[0]) != "" {
		bucket = "ref:" + strings.TrimSpace(serviceBucketRefs[0])
	}
	return canonicaljson.SHA256Hex(struct {
		ServiceID        uuid.UUID                          `json:"service_id"`
		ServiceVersionID uuid.UUID                          `json:"service_version_id"`
		EndpointID       uuid.UUID                          `json:"endpoint_id"`
		Args             map[string]any                     `json:"args"`
		Selectors        sandbox.PhysicalExecutionSelectors `json:"selectors"`
		BucketID         string                             `json:"bucket_id,omitempty"`
	}{
		ServiceID:        binding.ServiceID,
		ServiceVersionID: binding.ServiceVersionID,
		EndpointID:       binding.EndpointID,
		Args:             args,
		Selectors:        selectors,
		BucketID:         bucket,
	})
}

// executeCheckpointedWorkspaceOperation replays matching saved steps in authored
// ordinal order, rejects any divergence with step_replay_diverged (never falling
// through to the live provider), and pins unknown outcomes as unresolved.
func (host *executionCapabilityHost) executeCheckpointedWorkspaceOperation(
	ctx context.Context,
	ordinal int,
	binding sandbox.ExactOperationBinding,
	request capabilityHostFetchRequest,
	selectors sandbox.PhysicalExecutionSelectors,
	pagination *engine.PaginationIntent,
	providerKey, stepKey string,
) (json.RawMessage, error) {
	// Include the execution's active runtime bucket or per-service BucketRef so step replay cannot cross credential scopes.
	fp, err := computeStepRequestFingerprint(binding, request.Input, selectors, host.bucketID, manifestServiceBucketRefForBinding(host.cacheMeta, binding))
	if err != nil {
		return nil, err
	}
	var tokenPtr *uuid.UUID
	// Record audit token attribution only when a concrete token ID is bound.
	if host.identity.TokenID != uuid.Nil {
		tid := host.identity.TokenID
		tokenPtr = &tid
	}
	var provKeyPtr *string
	// Persist only explicit non-synthetic provider idempotency keys.
	if providerKey != "" {
		pk := providerKey
		provKeyPtr = &pk
	}
	step := store.UnifiedAppStep{
		AppID:                  host.identity.AppID,
		RunID:                  host.snapshotRunID,
		EntryID:                host.entryID,
		CallOrdinal:            ordinal,
		AccountID:              host.identity.AccountID,
		CallerPrincipalID:      host.identity.PrincipalID,
		AppTokenID:             tokenPtr,
		ServiceID:              binding.ServiceID,
		ServiceVersionID:       binding.ServiceVersionID,
		EndpointID:             binding.EndpointID,
		RequestFingerprint:     fp,
		ProviderIdempotencyKey: provKeyPtr,
	}
	existing, created, err := host.stepStore.ReserveUnifiedAppStep(ctx, step, host.masterKey)
	// Fail closed if the step checkpoint cannot be reserved before outbound dispatch.
	if err != nil {
		return nil, err
	}
	// Existing step: verify exact identity & args BEFORE consuming or rejecting.
	if !created {
		if existing.ServiceID != binding.ServiceID ||
			existing.ServiceVersionID != binding.ServiceVersionID ||
			existing.EndpointID != binding.EndpointID ||
			existing.RequestFingerprint != fp {
			return nil, errors.New("step_replay_diverged: saved step does not match current call")
		}
		// Never repeat a write whose outcome is pending or unresolved.
		if existing.Status == "unresolved" || existing.Status == "pending" {
			return nil, errors.New("idempotency_unresolved: previous step outcome is unresolved")
		}
		// Replay previously sealed successful responses directly without contacting the provider.
		if existing.Status == "succeeded" {
			return existing.Response, nil
		}
		return nil, errors.New("step_replay_failed: " + existing.ErrorMessage)
	}
	result, callErr := host.runtime.ExecuteCapabilityWorkspaceOperation(ctx, host.identity, sandbox.CapabilityWorkspaceOperationRequest{
		Binding: binding, Input: request.Input, Selectors: selectors, Pagination: pagination,
		IdempotencyKey: providerKey, StepCheckpointKey: stepKey,
	})
	finishCtx := context.WithoutCancel(ctx)
	if callErr != nil {
		// Timeout or cancellation after dispatch leaves the provider outcome unknown.
		if ctx.Err() != nil || errors.Is(callErr, context.DeadlineExceeded) || errors.Is(callErr, context.Canceled) {
			if markErr := host.stepStore.MarkUnifiedAppStepUnresolved(finishCtx, step.AppID, step.RunID, step.EntryID, step.CallOrdinal, "execution_interrupted", callErr.Error()); markErr != nil {
				slog.ErrorContext(ctx, "Failed to mark unified app step unresolved", slog.String("app_id", step.AppID.String()), slog.String("run_id", step.RunID.String()), slog.Int("call_ordinal", step.CallOrdinal), slog.Any("error", markErr))
			}
		} else {
			// Definite provider rejection fails the step; keep step pending if persistence fails so retries stay blocked.
			if completeErr := host.stepStore.CompleteUnifiedAppStep(finishCtx, step.AppID, step.RunID, step.EntryID, step.CallOrdinal, "failed", 0, "", nil, "provider_error", callErr.Error(), host.masterKey); completeErr != nil {
				slog.ErrorContext(ctx, "Failed to persist failed unified app step", slog.String("app_id", step.AppID.String()), slog.String("run_id", step.RunID.String()), slog.Int("call_ordinal", step.CallOrdinal), slog.Any("error", completeErr))
			}
		}
		// Cancel automatic snapshot attempts on any error so caught failures cannot masquerade as success.
		if host.automaticSnapshot {
			host.cancelAttempt()
		}
		return nil, callErr
	}
	// If saving the succeeded checkpoint fails, log loudly; the row remains pending so retries stay fail-closed.
	if completeErr := host.stepStore.CompleteUnifiedAppStep(finishCtx, step.AppID, step.RunID, step.EntryID, step.CallOrdinal, "succeeded", http.StatusOK, "json", result, "", "", host.masterKey); completeErr != nil {
		slog.ErrorContext(ctx, "Failed to persist succeeded unified app step", slog.String("app_id", step.AppID.String()), slog.String("run_id", step.RunID.String()), slog.Int("call_ordinal", step.CallOrdinal), slog.Any("error", completeErr))
	}
	return result, nil
}

// decodeCapabilityWorkspaceRequest admits named provider input without caller-controlled routing fields.
func decodeCapabilityWorkspaceRequest(raw json.RawMessage) (capabilityHostFetchRequest, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var request capabilityHostFetchRequest
	// Names and an object input are mandatory; physical IDs, URLs and credentials remain Engine-owned.
	if err := decoder.Decode(&request); err != nil || request.Service == "" || request.Operation == "" || request.Input == nil {
		return request, errors.New("unified app workspace operation request is invalid")
	}
	return request, nil
}

const maxCapabilityFetchCalls = 32

// DBGet rejects direct access because only the buffered wrapper owns an execution's mutable document.
func (host *executionCapabilityHost) DBGet(context.Context) (json.RawMessage, error) {
	return nil, errors.New("unified app data requires the buffered execution host")
}

// DBSet rejects direct writes so no intermediate document can escape the atomic terminal commit.
func (host *executionCapabilityHost) DBSet(context.Context, json.RawMessage) error {
	return errors.New("unified app data requires the buffered execution host")
}

// providerCallsStarted indicates that a failure may follow a provider side effect.
func (host *executionCapabilityHost) providerCallsStarted() bool {
	host.mu.Lock()
	defer host.mu.Unlock()
	return host.called
}

// recordCalledServices records manifest-admitted or delegated child services in invocation order without duplicates.
func (host *executionCapabilityHost) recordCalledServices(services ...string) {
	// Ignore empty batches or nil hosts so callers can propagate child results unconditionally.
	if host == nil || len(services) == 0 {
		return
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	for _, svc := range services {
		host.appendCalledServiceLocked(svc)
	}
}

// appendCalledServiceLocked appends a non-empty service key while preserving first-invocation ordering without duplicates.
func (host *executionCapabilityHost) appendCalledServiceLocked(service string) {
	// Ignore blank service names so malformed or synthetic calls never pollute receipts.
	if service == "" {
		return
	}
	for _, existing := range host.calledServices {
		// Preserve first-call ordering rather than duplicating already-recorded services.
		if existing == service {
			return
		}
	}
	host.calledServices = append(host.calledServices, service)
}

// calledServiceNames returns a copy of the distinct services invoked during this execution.
func (host *executionCapabilityHost) calledServiceNames() []string {
	// Nil hosts have no recorded runtime invocations.
	if host == nil {
		return nil
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	// Return nil rather than an empty slice so omitempty suppresses empty JSON arrays.
	if len(host.calledServices) == 0 {
		return nil
	}
	return append([]string(nil), host.calledServices...)
}

// sortedDistinctStrings trims, deduplicates, and sorts string values, returning nil
// when empty so optional metadata fields stay omitted.
func sortedDistinctStrings(values []string) []string {
	out := sortedUniqueStrings(values)
	// Return nil rather than an empty slice so callers omit empty metadata fields cleanly.
	if len(out) == 0 {
		return nil
	}
	return out
}

// manifestV2SelectedServices returns sorted distinct service keys declared on a Manifest v2 document.
func manifestV2SelectedServices(manifest *UnifiedAppManifestV2) []string {
	// Absent manifests bind zero workspace services.
	if manifest == nil {
		return nil
	}
	services := make([]string, 0, len(manifest.Services)+len(manifest.Operations))
	// Prefer explicit service bindings first, then union any operation-level service keys defensively.
	for _, svc := range manifest.Services {
		services = append(services, svc.ServiceKey)
	}
	for _, op := range manifest.Operations {
		services = append(services, op.Service)
	}
	return sortedDistinctStrings(services)
}

// manifestSelectedServices returns the sorted distinct service keys selected by a Manifest v2 or legacy v1 raw manifest.
func manifestSelectedServices(raw json.RawMessage) []string {
	// Skip empty manifests before inspecting the version header.
	if len(raw) == 0 {
		return nil
	}
	version, err := parseUnifiedAppManifestVersionHeader(raw)
	// Fail closed on malformed JSON or unsupported schema headers.
	if err != nil {
		return nil
	}
	// Dispatch manifest decoding by schema version so legacy attachments stay readable while v2 stays strict.
	switch version {
	case UnifiedAppManifestV2SchemaVersion:
		v2, parseErr := parseUnifiedAppManifestV2AfterHeader(raw)
		// Only project service lists from valid Manifest v2 contracts.
		if parseErr != nil {
			return nil
		}
		return manifestV2SelectedServices(v2)
	case 1:
		var legacy struct {
			SelectedOperations []struct {
				Service string `json:"service"`
			} `json:"selectedOperations"`
		}
		// Decode legacy v1 selectedOperations only for historical attachment reads.
		if json.Unmarshal(raw, &legacy) != nil || len(legacy.SelectedOperations) == 0 {
			return nil
		}
		services := make([]string, 0, len(legacy.SelectedOperations))
		for _, selected := range legacy.SelectedOperations {
			services = append(services, selected.Service)
		}
		return sortedDistinctStrings(services)
	default:
		return nil
	}
}

// manifestV2OperationBindings extracts all verified exact operation bindings from a Manifest v2 document.
func manifestV2OperationBindings(manifest *UnifiedAppManifestV2) map[string]sandbox.ExactOperationBinding {
	// Return nil when no verified manifest operations exist.
	if manifest == nil || len(manifest.Operations) == 0 {
		return nil
	}
	bindings := make(map[string]sandbox.ExactOperationBinding, len(manifest.Operations))
	for _, op := range manifest.Operations {
		binding, err := parseManifestV2OperationPin(op)
		// Skip malformed pins defensively so corrupt rows cannot poison replay service filtering.
		if err != nil {
			continue
		}
		bindings[executionOperationKey(op.Service, op.Operation)] = binding
	}
	return bindings
}

// legacyV1OperationBindings extracts exact operation bindings from a historical schemaVersion 1 manifest for read-only replay reconstruction.
func legacyV1OperationBindings(raw json.RawMessage) map[string]sandbox.ExactOperationBinding {
	// Only decode v1 manifests explicitly matching schemaVersion 1.
	if version, err := parseUnifiedAppManifestVersionHeader(raw); err != nil || version != 1 {
		return nil
	}
	var legacy struct {
		SelectedOperations []struct {
			Service          string `json:"service"`
			Operation        string `json:"operation"`
			ServiceID        string `json:"serviceId"`
			ServiceVersionID string `json:"serviceVersionId"`
			EndpointID       string `json:"endpointId"`
		} `json:"selectedOperations"`
	}
	// Reject malformed or empty legacy operation lists.
	if json.Unmarshal(raw, &legacy) != nil || len(legacy.SelectedOperations) == 0 {
		return nil
	}
	bindings := make(map[string]sandbox.ExactOperationBinding, len(legacy.SelectedOperations))
	for _, selected := range legacy.SelectedOperations {
		serviceID, err1 := uuid.Parse(selected.ServiceID)
		versionID, err2 := uuid.Parse(selected.ServiceVersionID)
		endpointID, err3 := uuid.Parse(selected.EndpointID)
		// Skip incomplete or malformed legacy pins rather than widening the binding map.
		if err1 != nil || err2 != nil || err3 != nil || selected.Service == "" || selected.Operation == "" {
			continue
		}
		bindings[executionOperationKey(selected.Service, selected.Operation)] = sandbox.ExactOperationBinding{
			ServiceID:        serviceID,
			ServiceVersionID: versionID,
			EndpointID:       endpointID,
			EndpointName:     selected.Operation,
		}
	}
	return bindings
}

// capabilityProviderPagination translates the caller's page ceiling without changing Engine-owned pagination policy.
func capabilityProviderPagination(request capabilityHostFetchRequest) (*engine.PaginationIntent, error) {
	// Omission preserves the selected operation's default page policy.
	if request.Pagination == nil {
		return nil, nil
	}
	pagination := &engine.PaginationIntent{MaxPages: request.Pagination.MaxPages}
	return pagination, engine.ValidatePaginationIntent(pagination)
}
